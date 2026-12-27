package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/upstream"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/vsr"
)

// DataHandler is the OpenAI-compatible port.
func (s *Server) DataHandler() http.Handler {
	mux := http.NewServeMux()
	on := func(pattern string, enabled func(config.Endpoints) bool, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !enabled(s.snap.Load().cfg.Endpoints) {
				writeError(w, &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "endpoint_disabled", Message: "This endpoint is disabled on this gateway."})
				return
			}
			s.metered(w, r, h)
		})
	}
	chat := func(e config.Endpoints) bool { return e.Chat }
	one := func(e config.Endpoints) bool { return e.SystemOne }
	images := func(e config.Endpoints) bool { return e.Images }
	msgs := func(e config.Endpoints) bool { return e.Messages }
	batches := func(e config.Endpoints) bool { return e.Batch.Enabled }
	tasks := func(e config.Endpoints) bool { return e.Batch.Enabled && e.Batch.StoreURL != "" }
	on("POST /v1/chat/completions", chat, s.handleChat)
	on("POST /v1/chat/routing-preview", chat, s.handlePreview)
	on("POST /v1/responses", func(e config.Endpoints) bool { return e.Responses }, s.handleResponses)
	on("POST /v1/messages", msgs, s.handleMessages)
	on("POST /v1/messages/count_tokens", msgs, s.handleCountTokens)
	on("POST /v1/systemone", one, s.handleSystemOne)
	on("POST /v1/decisions", one, s.handleSystemOne)
	on("POST /v1/images/generations", images, s.handleImages)
	on("POST /v1/batches", batches, s.handleBatchCreate)
	on("GET /v1/batches", batches, s.handleBatchList)
	on("GET /v1/batches/{id}", batches, s.handleBatchGet)
	on("POST /v1/batches/{id}/cancel", batches, s.handleBatchCancel)
	on("POST /v1/batch/tasks", tasks, s.handleTaskCreate)
	on("GET /v1/batch/tasks", tasks, s.handleTaskList)
	on("GET /v1/batch/tasks/{id}", tasks, s.handleTaskGet)
	on("DELETE /v1/batch/tasks/{id}", tasks, s.handleTaskDelete)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "not_found", Message: "Unknown endpoint or method."})
	})
	return s.recovered(s.discoverable(s.authenticated(oai.CleanPaths(mux))))
}

// boundedWriter gives the client a limited time to read an answer. Streams set a deadline of their own before every event.
type boundedWriter struct {
	http.ResponseWriter
	started bool
	dialect protocol.Dialect // of the errors, nil for the usual envelope
}

func (w *boundedWriter) start() {
	if !w.started {
		w.started = true
		_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(answerWriteTimeout)) // net/http clears it
	}
}

func (w *boundedWriter) WriteHeader(status int) {
	w.start()
	w.ResponseWriter.WriteHeader(status)
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	w.start()
	return w.ResponseWriter.Write(p)
}

func (w *boundedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recovered wraps both ports: it turns a panic into a 500 and bounds how long a client may take to send and to read.
func (s *Server) recovered(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = &boundedWriter{ResponseWriter: w, dialect: dialectFor(r.URL.Path)}
		if r.ContentLength != 0 {
			// net/http waits for a body that the handler did not read before it sends the answer. readBody clears the deadline. The
			// ReadTimeout of the server would not do: it also ends the event stream.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
		}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				// The value may quote the request, so only its type and the stack are logged.
				s.log.Error("panic while serving a request", "path", r.Pattern, "type", typeName(v), "stack", string(debug.Stack()))
				writeError(w, &oai.Error{Status: http.StatusInternalServerError, Type: "server_error", Code: "internal_error", Message: "Internal error."})
			}
		}()
		h.ServeHTTP(w, r)
	})
}

func (s *Server) authenticated(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, e := s.authenticate(s.snap.Load(), r)
		if e != nil {
			dropBody(r)
			if e.Status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", challenge)
			}
			writeError(w, e)
			return
		}
		if id != nil {
			r = r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
		}
		h.ServeHTTP(w, r)
	})
}

// discoverable serves the one public document: where to sign in. It holds nothing but settings that every token shows anyway.
func (s *Server) discoverable(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/topology-auth" || r.Method != http.MethodGet {
			h.ServeHTTP(w, r)
			return
		}
		cfg := s.snap.Load().cfg
		o := cfg.Auth.OIDC
		if o == nil {
			writeError(w, &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "oidc_disabled", Message: "This gateway does not use single sign-on."})
			return
		}
		paths := map[string]string{"models": "/v1/models"}
		for _, x := range []struct {
			on         bool
			name, path string
		}{{cfg.Endpoints.Chat, "chat", "/v1/chat/completions"}, {cfg.Endpoints.Responses, "responses", "/v1/responses"}, {cfg.Endpoints.Messages, "messages", messagesPath},
			{cfg.Endpoints.SystemOne, "systemOne", "/v1/systemone"}, {cfg.Endpoints.Images, "images", "/v1/images/generations"}, {cfg.Endpoints.Batch.Enabled, "batch", "/v1/batches"}} {
			if x.on {
				paths[x.name] = x.path
			}
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		oai.WriteJSON(w, http.StatusOK, map[string]any{"issuer": o.IssuerURL, "audience": o.Audience, "endpoints": paths})
	})
}

const challenge = `Bearer realm="topology-gateway"`

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", challenge)
	writeError(w, &oai.Error{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "unauthorized", Message: "Missing or invalid API key."})
}

func bearerToken(r *http.Request) (token string, ok bool) {
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.TrimSpace(tok), strings.EqualFold(scheme, "bearer")
}

// validBearer compares in constant time. No keys means that nobody gets in.
func validBearer(r *http.Request, keys []string) bool {
	tok, bearer := bearerToken(r)
	return bearer && validKey(tok, keys)
}

func validKey(tok string, keys []string) bool {
	got, ok := sha256.Sum256([]byte(tok)), 0
	for _, k := range keys {
		want := sha256.Sum256([]byte(k))
		ok |= subtle.ConstantTimeCompare(got[:], want[:])
	}
	return ok == 1
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	dry := strings.EqualFold(r.Header.Get("X-Dry-Run"), "true")
	t, body, ok := s.chatTurn(w, r, dry)
	if !ok {
		return
	}
	if dry {
		s.preview(w, r, t, body)
		return
	}
	if m := strings.ToLower(r.Header.Get("X-Execution-Mode")); (m == "offpeak" || m == "batch") && t.sn.store != nil {
		s.enqueue(w, r, t, body, 0)
		return
	}
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	s.answer(w, r, t)
}

// chatTurn reads and validates a chat body.
func (s *Server) chatTurn(w http.ResponseWriter, r *http.Request, dry bool) (*turn, map[string]any, bool) {
	t, e := s.begin(r, guard.EndpointChat, config.CapChat, !dry)
	var body map[string]any
	if e == nil {
		body, e = readBody(w, r)
	}
	if e == nil {
		e = validateChat(body)
	}
	if e != nil {
		t.fail(w, e)
		return nil, nil, false
	}
	if isVision(body) {
		t.capability = config.CapVision
	}
	t.fromHTTP(r, body)
	return t, body, true
}

func validateChat(body map[string]any) *oai.Error {
	if l, ok := body["messages"].([]any); !ok || len(l) == 0 || len(oai.Messages(body)) != len(l) {
		return &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_messages", Message: "messages must be a non-empty array of message objects."}
	}
	if _, ok := body["stream"].(bool); !ok && body["stream"] != nil { // a lenient backend would stream where the gateway expects JSON
		return &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_stream", Message: "stream must be a boolean."}
	}
	return nil
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	s.simple(w, r, guard.EndpointSystemOne, config.CapDecision, func(b map[string]any) *oai.Error { return asError(upstream.ValidateDecision(b)) })
}

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	s.simple(w, r, guard.EndpointImages, config.CapDiffusion, validateImage)
}

func validateImage(b map[string]any) *oai.Error {
	if p, _ := b["prompt"].(string); strings.TrimSpace(p) == "" {
		return &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_prompt", Message: "prompt must be a non-empty string."}
	}
	return nil
}

func asError(err error) *oai.Error {
	if err == nil {
		return nil
	}
	var e *oai.Error
	if errors.As(err, &e) {
		return e
	}
	return &oai.Error{Status: http.StatusBadGateway, Type: "server_error", Code: "internal_error", Message: "Internal error."}
}

// simple serves the endpoints that answer with one JSON document.
func (s *Server) simple(w http.ResponseWriter, r *http.Request, ep guard.Endpoint, capability string, validate func(map[string]any) *oai.Error) {
	t, e := s.begin(r, ep, capability, true)
	var body map[string]any
	if e == nil {
		body, e = readBody(w, r)
	}
	if e == nil {
		e = validate(body)
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	delete(body, "stream") // these endpoints answer with JSON: a stream would be thrown away and paid again on the next backend
	delete(body, "stream_options")
	t.fromHTTP(r, body)
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	s.answer(w, r, t)
}

// answer runs steps 4 to 7 for a request that passed the guard.
func (s *Server) answer(w http.ResponseWriter, r *http.Request, t *turn) {
	var res *upstream.Result
	e := t.routeRequest(r.Context())
	if e == nil {
		res, e = t.call(r.Context())
	}
	if e != nil {
		if r.Context().Err() != nil {
			t.finish(499) // the client left; nobody reads an answer
			return
		}
		t.fail(w, e)
		return
	}
	if t.dialect != nil {
		t.adapter = t.dialect.Adapter(t.insp.Redacted)
	}
	t.insp.Original, t.insp.Redacted, t.chat = nil, nil, nil // a stream may last for minutes, and there is no failover any more
	t.mem.keep(t.mem.size)                                   // the transport has the encoded request until the answer ends
	t.headers(w.Header(), res)
	if res.Stream != nil {
		if t.dialect != nil {
			s.streamDialect(w, r, t, res)
			return
		}
		s.streamAnswer(w, r, t, res)
		return
	}
	var out []byte
	var usage map[string]any
	if t.dialect != nil {
		out, usage = t.answerDialect(res)
	} else {
		out, usage = t.rehydrate(res.Status, res.Body)
	}
	if res.Status < 400 { // a rejected call is not charged
		t.account(res.Backend, usage)
	}
	w.Header().Set("Content-Type", "application/json")
	if ra := res.Header.Get("Retry-After"); ra != "" && res.Status >= 400 {
		w.Header().Set("Retry-After", ra)
	}
	w.WriteHeader(res.Status)
	_, _ = w.Write(out)
	t.finish(res.Status)
}

// rehydrate is step 6 for JSON answers.
func (t *turn) rehydrate(status int, raw []byte) ([]byte, map[string]any) {
	m, err := oai.DecodeObject(raw)
	if err != nil {
		return raw, nil
	}
	usage, _ := m["usage"].(map[string]any)
	if status < 400 {
		usage = t.estimate(usage, answerTokens(m), true)
	}
	if status >= 400 || !t.rehydrates() {
		return raw, usage
	}
	return oai.Encode(guard.RehydrateJSON(t.insp.Redactor, m)), usage
}

func (t *turn) rehydrates() bool {
	return t.sn.cfg.Policy.PII.Rehydrate && t.insp != nil && len(t.insp.Redactor.Map) > 0
}

// firstCount returns the first number of tokens that is there. Servers do not agree on the names.
func firstCount(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if n, ok := oai.Int(m[k]); ok {
			return max(n, 0)
		}
	}
	return 0
}

func reported(usage map[string]any) (in, out int64) {
	return firstCount(usage, "prompt_tokens", "input_tokens"), firstCount(usage, "completion_tokens", "output_tokens")
}

// account records tokens and cost when the upstream reported them.
func (t *turn) account(b *config.Backend, u map[string]any) {
	in, out := reported(u)
	cached := firstCount(u, "cache_read_input_tokens", "prompt_cache_hit_tokens")
	for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d, ok := u[k].(map[string]any); ok {
			cached = max(cached, firstCount(d, "cached_tokens"))
		}
	}
	cached = min(cached, in)
	if in+out > 0 {
		t.srv.metrics.Tokens(b.Name, in, out, cached)
	}
	discount := 1.0
	if t.mode == config.ModeBatch && b.Batch.DiscountFactor != nil {
		discount = *b.Batch.DiscountFactor
	}
	usd := guard.Cost(b.Pricing, t.ep, guard.Usage{InputTokens: in - cached, OutputTokens: out}, discount)
	cachedPrice := b.Pricing.CachedPer1M
	if cachedPrice == 0 {
		cachedPrice = b.Pricing.InputPer1M
	}
	usd += float64(cached) * cachedPrice / 1e6 * discount
	if usd > 0 {
		t.srv.metrics.CostUSD(t.cost(b), usd)
	}
}

// streamAnswer relays an SSE stream event by event, rehydrating markers that arrive split across events.
func (s *Server) streamAnswer(w http.ResponseWriter, r *http.Request, t *turn, res *upstream.Result) {
	defer func() { _ = res.Stream.Close() }()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	send := func(data []byte) error {
		if bytes.ContainsAny(data, "\r\n") { // every line of an event needs the field name
			data = []byte(eventLines.Replace(string(data)))
		}
		buf := make([]byte, 0, len(data)+8)
		buf = append(append(append(buf, "data: "...), data...), "\n\n"...)
		_ = rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout))
		if _, err := w.Write(buf); err != nil {
			return err
		}
		return rc.Flush()
	}
	var reh *guard.StreamRehydrator
	if t.rehydrates() {
		reh = guard.NewStreamRehydrator(t.insp.Redactor)
	}
	var loops map[string]*vsr.TextLoop
	fields := []string{"reasoning_content", "reasoning", "content"}
	if t.json {
		fields = fields[:2] // equal rows are normal in a JSON document, and cutting it makes it invalid
	}
	if t.sn.cfg.Policy.LoopGuard.DetectTextStreamLoops {
		loops = map[string]*vsr.TextLoop{}
	}
	var usage map[string]any
	last := map[string]any{} // id, model... of the stream, for the events the gateway adds
	first, loopSeen := true, false
	open := map[int64]bool{} // choices seen; false once they have a finish_reason
	own := func(finish string, extra map[string]any) []byte {
		cs := []any{}
		for _, i := range slices.Sorted(maps.Keys(open)) {
			if open[i] {
				cs = append(cs, map[string]any{"index": i, "delta": map[string]any{}, "finish_reason": finish})
			}
		}
		if len(cs) == 0 {
			cs = append(cs, map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish})
		}
		c := map[string]any{"object": "chat.completion.chunk", "choices": cs}
		maps.Copy(c, last)
		maps.Copy(c, extra)
		return oai.Encode(c)
	}
	flush := func() error {
		if reh == nil {
			return nil
		}
		for _, c := range reh.Flush() {
			maps.Copy(c, last)
			if err := send(oai.Encode(c)); err != nil {
				return err
			}
		}
		return nil
	}
	var sent streamed
	end := func(status int) {
		t.accountStream(res, usage, sent, false)
		t.finish(status)
	}
	for {
		data, err := res.Stream.Next()
		if errors.Is(err, io.EOF) {
			if flush() == nil {
				_ = send([]byte("[DONE]"))
			}
			t.accountStream(res, usage, sent, true)
			t.finish(http.StatusOK)
			return
		}
		if err != nil {
			if r.Context().Err() != nil {
				end(499)
				return
			}
			if errors.Is(err, upstream.ErrBackend) { // the client already has the error event of the backend
				t.ev.Detail = "stream_error"
				if flush() == nil {
					_ = send([]byte("[DONE]"))
				}
				end(http.StatusBadGateway)
				return
			}
			code, msg := "stream_interrupted", "The upstream closed the stream before it finished."
			if errors.Is(err, upstream.ErrStalled) {
				code, msg = "stream_stalled", "The upstream stopped sending data."
			}
			t.ev.Detail = code
			// The 200 is already on the wire: the error travels as the last event.
			if flush() == nil && send(own("error", map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error", "param": nil, "code": code}})) == nil {
				_ = send([]byte("[DONE]"))
			}
			end(http.StatusBadGateway)
			return
		}
		if first {
			first = false
			ttft := time.Since(t.start)
			t.ev.TTFTMS = float64(ttft.Microseconds()) / 1000
			s.metrics.TTFT(string(t.ep), t.ev.Tier, res.Backend.Name, ttft)
		}
		chunk, derr := oai.DecodeObject(data)
		if derr != nil {
			if send(data) != nil {
				end(499)
				return
			}
			continue
		}
		for _, k := range []string{"id", "model", "created", "system_fingerprint"} {
			if v, ok := chunk[k]; ok && v != nil {
				last[k] = v
			}
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			usage = u
		}
		sent.add(chunk)
		if t.addUsage {
			if onlyUsage(chunk) {
				continue
			}
			if _, ok := chunk["usage"]; ok { // some servers put it, or null, in every chunk
				delete(chunk, "usage")
				data = oai.Encode(chunk)
			}
		}
		track(open, chunk)
		reason := ""
		if loops != nil && !loopSeen {
			reason = textLoop(loops, chunk, fields)
		}
		if (reh != nil && reh.Event(chunk)) || bytes.ContainsAny(data, "\r\n") { // simple clients only read events of one line
			data = oai.Encode(chunk)
		}
		if send(data) != nil {
			end(499)
			return
		}
		if reason != "" {
			loopSeen = true
			s.metrics.StreamLoop(reason)
			t.ev.Rule = "text_stream_loop"
			t.ev.Detail = reason
			if t.sn.cfg.Policy.FailMode == "audit" {
				continue
			}
			t.action = guard.BlockLoop
			if flush() == nil && send(own("stop", map[string]any{"topology_notice": map[string]any{"code": "text_stream_loop", "reason": reason, "message": "The answer was cut because the model was repeating itself."}})) == nil {
				_ = send([]byte("[DONE]"))
			}
			end(http.StatusOK)
			return
		}
	}
}

var eventLines = strings.NewReplacer("\r\n", "\ndata: ", "\r", "\ndata: ", "\n", "\ndata: ")

// track notes which choices of a stream still wait for their finish_reason.
func track(open map[int64]bool, chunk map[string]any) {
	cs, _ := chunk["choices"].([]any)
	for _, c := range cs {
		ch, _ := c.(map[string]any)
		i, _ := oai.Int(ch["index"])
		if _, seen := open[i]; !seen && len(open) < 128 {
			open[i] = true
		}
		if f, _ := ch["finish_reason"].(string); f != "" && open[i] {
			open[i] = false
		}
	}
}

// textLoop feeds the detectors of every choice and returns the reason the first time one fires.
func textLoop(loops map[string]*vsr.TextLoop, chunk map[string]any, fields []string) string {
	cs, _ := chunk["choices"].([]any)
	for _, c := range cs {
		ch, _ := c.(map[string]any)
		d, _ := ch["delta"].(map[string]any)
		idx, _ := oai.Int(ch["index"])
		for _, f := range fields {
			txt, _ := d[f].(string)
			if txt == "" || idx < 0 || idx > 127 {
				continue
			}
			key := f + string(rune('0'+idx))
			l := loops[key]
			if l == nil {
				l = vsr.NewTextLoop()
				loops[key] = l
			}
			if l.Push(txt) {
				return l.Reason()
			}
		}
	}
	return ""
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	sn := s.snap.Load()
	e := sn.cfg.Endpoints
	t, _ := s.begin(r, guard.EndpointChat, config.CapChat, false) // a team without chat may still use the others
	off := map[string]bool{config.CapResponses: !e.Responses, config.CapMessages: !e.Messages, config.CapChat: !e.Chat, config.CapVision: !e.Chat, config.CapDecision: !e.SystemOne, config.CapDiffusion: !e.Images, config.CapBatch: !e.Batch.Enabled}
	caps := map[string]bool{}
	tiers := map[string]map[string]bool{}
	for i := range sn.cfg.Backends {
		b := &sn.cfg.Backends[i]
		if !t.permits(b) {
			continue
		}
		for _, c := range b.Capabilities {
			if off[c] {
				continue
			}
			caps[c] = true
			if c == config.CapChat || c == config.CapVision || c == config.CapResponses || c == config.CapMessages {
				if tiers[b.Tier] == nil {
					tiers[b.Tier] = map[string]bool{}
				}
				tiers[b.Tier][c] = true
			}
		}
	}
	created := sn.loadedAt.Unix()
	model := func(id string, cs []string) map[string]any {
		return map[string]any{"id": id, "object": "model", "created": created, "owned_by": "topology-gateway", "capabilities": cs}
	}
	data := []any{}
	if len(tiers) > 0 {
		all := map[string]bool{}
		for _, m := range tiers {
			maps.Copy(all, m)
		}
		data = append(data, model("topology-auto", slices.Sorted(maps.Keys(all))))
	}
	for _, t := range config.Tiers {
		if m := tiers[t]; m != nil {
			data = append(data, model("topology-"+t, slices.Sorted(maps.Keys(m))))
		}
	}
	for _, v := range []struct{ id, capability string }{{"topology-systemone", config.CapDecision}, {"topology-diffusion", config.CapDiffusion}} {
		if caps[v.capability] {
			data = append(data, model(v.id, []string{v.capability}))
		}
	}
	w.Header().Set("X-Topology-Config-Hash", sn.loaded.Hash)
	// Codex reads the models of its own API from "models" and logs an error when the field is missing. Empty, it keeps its own list.
	oai.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "models": []any{}, "capabilities": slices.Sorted(maps.Keys(caps))})
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	if t, body, ok := s.chatTurn(w, r, true); ok {
		s.preview(w, r, t, body)
	}
}

// preview runs the guard and the router without calling any chat backend. The messages it returns are the redacted ones.
func (s *Server) preview(w http.ResponseWriter, r *http.Request, t *turn, body map[string]any) {
	t.ev.Endpoint = "routing-preview"
	t.stream, t.dry = false, true
	if e := t.guardRequest(body, false); e != nil {
		t.fail(w, e)
		return
	}
	e := t.routeRequest(r.Context())
	if e == nil {
		e = t.costGuard()
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	breakers := map[string]string{}
	for _, b := range t.sn.client.Status() {
		breakers[b.Name] = b.Breaker
	}
	var chosen *config.Backend
	cands := []any{}
	for _, b := range t.candidates() {
		cands = append(cands, map[string]any{"backend": b.Name, "tier": b.Tier, "local": b.Local, "breaker": breakers[b.Name]})
		if chosen == nil && breakers[b.Name] != "open" {
			chosen = b
		}
	}
	list := []any{}
	for _, c := range t.sel.Cards {
		list = append(list, map[string]any{"name": c.Name, "slot": c.Slot, "tokens": c.Tokens, "truncated": c.Truncated, "reason": c.Reason})
	}
	final := oai.Clone(t.insp.Redacted).(map[string]any)
	cards.Compose(final, t.prompt, t.sel)
	pii := map[string]int{}
	maps.Copy(pii, t.insp.PII)
	out := map[string]any{
		"domain": t.route.Domain, "subdomain": t.route.Subdomain, "secondary": t.route.Secondary, "hybrid": t.route.Hybrid,
		"tier": t.vsr.Tier, "tierReason": t.vsr.Reason, "difficultyScore": t.vsr.Score, "signals": nonNil(t.vsr.Signals), "vision": t.vsr.Vision, "agentic": t.vsr.Agentic,
		"routingMode": t.route.Mode, "routingFallback": t.route.Fallback, "score": t.route.Score, "margin": t.route.Margin, "pinned": t.route.Pinned, "cache": t.route.Cache,
		"candidates": cands, "lora": "", "cards": list, "cardsDropped": append([]string{}, t.sel.Dropped...), "cardTokens": t.sel.Tokens,
		"guard": map[string]any{"action": t.action, "piiRedacted": t.ev.PIIRedacted, "pii": pii, "art9": t.insp.Art9,
			"art9Categories": append([]string{}, t.insp.Art9Categories...), "localOnly": t.localOnly},
		"backend": "", "model": "", "estimatedCostUSD": 0.0, "messages": final["messages"], "configHash": t.sn.loaded.Hash,
	}
	if chosen != nil {
		t.ev.Backend = chosen.Name
		out["backend"], out["model"], out["estimatedCostUSD"] = chosen.Name, chosen.Model(t.capability), t.worstCase(chosen)
		if l := t.sn.cfg.LoRA(t.lora); l != nil && l.Backend == chosen.Name {
			out["lora"] = l.Name
			if l.InjectionMode == "model-name" {
				out["model"] = l.AdapterName
			}
		}
	}
	t.headers(w.Header(), nil)
	raw := oai.Encode(out)
	t.mem.endWork() // the client may read slowly
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
	t.finish(http.StatusOK)
}

func nonNil[V any](m map[string]V) map[string]V {
	if m == nil {
		return map[string]V{}
	}
	return m
}

func sortedKeys(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

func typeName(v any) string { return fmt.Sprintf("%T", v) }

func isVision(body map[string]any) bool { return vsr.Vision(body) }
