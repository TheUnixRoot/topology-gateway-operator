package gateway

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol/messages"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol/responses"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/upstream"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/vsr"
)

const messagesPath = "/v1/messages"

func dialectOf(ep guard.Endpoint) protocol.Dialect {
	switch ep {
	case guard.EndpointResponses:
		return responses.Dialect
	case guard.EndpointMessages:
		return messages.Dialect
	}
	return nil
}

// dialectFor is the format of the errors of a path. The Responses API has the one of every other endpoint.
func dialectFor(path string) protocol.Dialect {
	if path == messagesPath || strings.HasPrefix(path, messagesPath+"/") {
		return messages.Dialect
	}
	return nil
}

func (t *turn) dialectName() string {
	if t.dialect == nil {
		return config.DialectChat
	}
	return t.dialect.Name()
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	s.converse(w, r, guard.EndpointResponses)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.converse(w, r, guard.EndpointMessages)
}

// converse serves the APIs of coding agents through the pipeline of chat completions.
func (s *Server) converse(w http.ResponseWriter, r *http.Request, ep guard.Endpoint) {
	t, e := s.begin(r, ep, config.CapChat, true)
	var body map[string]any
	if e == nil {
		body, e = readBody(w, r)
	}
	if e == nil {
		e = t.dialect.Validate(body)
	}
	if e == nil {
		if _, ok := body["stream"].(bool); !ok && body["stream"] != nil {
			e = &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_stream", Message: "stream must be a boolean."}
		}
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	t.fromHTTP(r, body)
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	s.answer(w, r, t)
}

// handleCountTokens estimates the size of a prompt. Nothing leaves the gateway.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	t, e := s.begin(r, guard.EndpointMessages, config.CapChat, false)
	var body map[string]any
	if e == nil {
		body, e = readBody(w, r)
	}
	if e == nil {
		e = messages.ValidateCount(body)
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	oai.WriteJSON(w, http.StatusOK, map[string]any{"input_tokens": messages.CountTokens(body)})
}

var (
	versionRE = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	betaRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
)

const maxBetas = 32

// fromDialect takes what only the APIs of agents have. The two headers of the Anthropic API are the only ones of a client that a
// backend sees, in a form that cannot carry personal data.
func (t *turn) fromDialect(r *http.Request, body map[string]any) {
	if chat, _ := t.dialect.ChatRequest(body); isVision(chat) {
		t.capability = config.CapVision
	}
	if t.dialect.Name() != config.DialectMessages {
		return
	}
	if v := r.Header.Get("Anthropic-Version"); versionRE.MatchString(v) {
		t.version = v
	}
	var betas []string
	for _, b := range strings.Split(strings.Join(r.Header.Values("Anthropic-Beta"), ","), ",") {
		if b = strings.TrimSpace(b); betaRE.MatchString(b) && len(guard.DetectPII(b)) == 0 && len(betas) < maxBetas {
			betas = append(betas, b)
		}
	}
	t.beta = strings.Join(betas, ",")
	// Claude Code changes its system prompt from call to call and names the session here.
	m, _ := body["metadata"].(map[string]any)
	if id, _ := m["user_id"].(string); strings.Contains(id, "session") && r.Header.Get("X-Session-Id") == "" && r.Header.Get("X-Conversation-Id") == "" {
		t.session = digest("b:" + id)
	}
}

// buildDialect renders the request for a backend, natively or as chat completions.
func (t *turn) buildDialect(b *config.Backend, src map[string]any) map[string]any {
	if wire, _ := b.Wire(t.dialect.Name(), t.capability); wire == config.DialectChat {
		body, _ := t.dialect.ChatRequest(src)
		cards.Compose(body, t.prompt, t.sel)
		return body
	}
	body := oai.Clone(src).(map[string]any)
	t.dialect.Compose(body, t.prompt, t.sel)
	t.dialect.Prepare(body)
	return body
}

// answerDialect is step 6 for the JSON answers of the dialects.
func (t *turn) answerDialect(res *upstream.Result) ([]byte, map[string]any) {
	m, err := oai.DecodeObject(res.Body)
	native := res.Wire != config.DialectChat
	switch {
	case err != nil:
		return res.Body, nil
	case res.Status >= 400 && native && t.onlyError(m):
		return res.Body, nil
	case res.Status >= 400:
		e := upstream.ErrorOf(res.Body)
		e.Status = res.Status
		if e.Type == "upstream_error" { // the backend said none
			e.Type = "invalid_request_error"
		}
		if e.Code == "upstream_failed" {
			e.Code = "upstream_rejected"
		}
		return oai.Encode(t.dialect.ErrorBody(e)), nil
	case native:
		usage := t.estimate(t.dialect.Usage(m), answerTokens(m), true)
		if a, ok := t.adapter.(protocol.Restorer); ok {
			a.Restore(m)
		}
		if t.rehydrates() {
			t.dialect.Rehydrate(t.insp.Redactor, m)
		}
		return oai.Encode(m), usage
	}
	usage, _ := m["usage"].(map[string]any)
	usage = t.estimate(usage, answerTokens(m), true)
	if t.rehydrates() {
		m, _ = guard.RehydrateJSON(t.insp.Redactor, m).(map[string]any)
	}
	return oai.Encode(t.adapter.Answer(m)), usage
}

// onlyError tells whether a body is the error envelope of the dialect and nothing else. A Responses backend may report an error in a whole
// response object, which repeats the request with the prompts and the cards of the gateway.
func (t *turn) onlyError(body map[string]any) bool {
	envelope := t.dialect.ErrorBody(&oai.Error{})
	for k := range body {
		if _, known := envelope[k]; !known && k != "request_id" {
			return false
		}
	}
	_, ok := body["error"].(map[string]any)
	return ok && body["type"] == envelope["type"]
}

// streamDialect relays a stream in the format of the client, whatever the backend speaks.
func (s *Server) streamDialect(w http.ResponseWriter, r *http.Request, t *turn, res *upstream.Result) {
	defer func() { _ = res.Stream.Close() }()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	send := func(events []protocol.Event) error {
		if len(events) == 0 {
			return nil
		}
		var buf bytes.Buffer
		for _, e := range events {
			if e.Name != "" {
				buf.WriteString("event: " + e.Name + "\n")
			}
			buf.WriteString("data: ")
			buf.Write(oai.Encode(e.Data)) // one line: JSON escapes the others
			buf.WriteString("\n\n")
		}
		_ = rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout))
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		return rc.Flush()
	}
	var red *guard.Redactor
	if t.rehydrates() {
		red = t.insp.Redactor
	}
	native := res.Wire != config.DialectChat
	var reh *guard.StreamRehydrator
	var relay protocol.Relay
	if native {
		relay = t.adapter.Native(red)
	} else {
		relay = t.adapter.FromChat()
		if red != nil {
			reh = guard.NewStreamRehydrator(red)
		}
	}
	// flush hands over the text that was held back because it looked like the start of a marker.
	flush := func() (out []protocol.Event) {
		if reh != nil {
			for _, c := range reh.Flush() {
				out = append(out, relay.Push(c)...)
			}
		}
		return out
	}
	loops := map[string]*vsr.TextLoop{}
	detect := t.sn.cfg.Policy.LoopGuard.DetectTextStreamLoops
	first, sent := true, streamed{}
	var reported map[string]any // by a backend that failed after some work
	end := func(status int) {
		if reported != nil {
			t.accountStream(res, reported, sent, true)
		} else {
			t.accountStream(res, relay.Usage(), sent, false)
		}
		t.finish(status)
	}
	fail := func(e *oai.Error, detail string) {
		t.ev.Detail = detail
		_ = send(append(flush(), relay.Fail(e)...))
		end(http.StatusBadGateway)
	}
	for {
		data, err := res.Stream.Next()
		switch {
		case errors.Is(err, io.EOF):
			_ = send(append(flush(), relay.End()...))
			t.accountStream(res, relay.Usage(), sent, true)
			t.finish(http.StatusOK)
			return
		case err != nil && r.Context().Err() != nil:
			end(499)
			return
		case errors.Is(err, upstream.ErrStalled):
			fail(&oai.Error{Status: http.StatusBadGateway, Type: "upstream_error", Code: "stream_stalled", Message: "The upstream stopped sending data."}, "stream_stalled")
			return
		case err != nil:
			fail(&oai.Error{Status: http.StatusBadGateway, Type: "upstream_error", Code: "stream_interrupted", Message: "The upstream closed the stream before it finished."}, "stream_interrupted")
			return
		case res.Stream.Failed():
			if event, err := oai.DecodeObject(data); err == nil && native {
				answer, _ := event["response"].(map[string]any) // only a failed event of the Responses API has it
				reported = t.dialect.Usage(answer)
			}
			fail(upstream.ErrorOf(data), "stream_error")
			return
		}
		if first {
			first = false
			ttft := time.Since(t.start)
			t.ev.TTFTMS = float64(ttft.Microseconds()) / 1000
			s.metrics.TTFT(string(t.ep), t.ev.Tier, res.Backend.Name, ttft)
		}
		event, derr := oai.DecodeObject(data)
		if derr != nil {
			continue // it cannot be translated, and nobody could check it
		}
		sent.add(event)
		if reh != nil {
			reh.Event(event)
		}
		events := relay.Push(event)
		reason := ""
		if detect && !t.json {
			for _, x := range relay.Texts() {
				l := loops[x.Channel]
				if l == nil && len(loops) < 256 {
					l = vsr.NewTextLoop()
					loops[x.Channel] = l
				}
				if l != nil && l.Push(x.Text) {
					reason = l.Reason()
					break
				}
			}
		}
		if send(events) != nil {
			end(499)
			return
		}
		if reason != "" {
			detect = false
			s.metrics.StreamLoop(reason)
			t.ev.Rule, t.ev.Detail = "text_stream_loop", reason
			if t.sn.cfg.Policy.FailMode == "audit" {
				continue
			}
			t.action = guard.BlockLoop
			_ = send(append(flush(), relay.Cut()...))
			end(http.StatusOK)
			return
		}
	}
}

// streamed measures an answer whose backend may never say how long it was: the client can leave before the last event.
type streamed struct{ events, bytes int64 }

func (s *streamed) add(event map[string]any) {
	n := textBytes(event["delta"])
	cs, _ := event["choices"].([]any)
	for _, c := range cs {
		m, _ := c.(map[string]any)
		n += textBytes(m["delta"])
	}
	if n > 0 {
		s.events++
		s.bytes += n
	}
}

func (s *streamed) tokens() int64 { return max(s.events, s.bytes/4) }

func textBytes(v any) (n int64) {
	switch x := v.(type) {
	case string:
		return int64(len(x))
	case []any:
		for _, e := range x {
			n += textBytes(e)
		}
	case map[string]any:
		for k, e := range x {
			if k != "type" && k != "role" && k != "id" && k != "signature" {
				n += textBytes(e)
			}
		}
	}
	return n
}

// answerTokens measures a JSON answer of any endpoint.
func answerTokens(m map[string]any) (n int64) {
	for _, k := range []string{"choices", "output", "content", "answers"} {
		n += textBytes(m[k])
	}
	return (n + 3) / 4
}

// A budget must not be avoidable by a backend that keeps its usage to itself, or by closing the connection before the usage arrives.
// So for a team the missing numbers are estimated: here, and in the two functions below.

// estimate completes the usage of an answer. seen is what the gateway saw of it, and counts for more than what a backend reported before
// the answer was complete.
func (t *turn) estimate(usage map[string]any, seen int64, complete bool) map[string]any {
	if t.team == nil {
		return usage
	}
	in, out := reported(usage)
	if in > 0 && out > 0 && complete {
		return usage
	}
	u := maps.Clone(usage)
	if u == nil {
		u = map[string]any{}
	}
	if in == 0 {
		in = t.usage.InputTokens + int64(oai.EstimateTokens(t.prompt.Identity)+oai.EstimateTokens(t.prompt.Domain)+t.sel.Tokens)
	}
	if out == 0 || !complete {
		out = max(out, seen)
	}
	u["prompt_tokens"], u["completion_tokens"] = in, out
	return u
}

// accountStream records what a stream cost. complete says that it reached its own end.
func (t *turn) accountStream(res *upstream.Result, usage map[string]any, sent streamed, complete bool) {
	if sent.events > 0 || !res.Stream.Failed() { // an error instead of an answer is a refusal, as it is with an HTTP status
		usage = t.estimate(usage, sent.tokens(), complete)
	}
	t.account(res.Backend, usage)
}

// accountUnreported records what the attempts cost that a backend worked on in vain, because the client left or the time was up. How much
// it had written by then is not known.
func (t *turn) accountUnreported(l []upstream.Attempt) {
	if t.team == nil {
		return
	}
	for _, a := range l {
		b := t.sn.cfg.Backend(a.Backend)
		switch {
		case !a.Unreported:
		case t.batchMode == config.BatchProvider: // the same as for a batch that was accepted
			t.srv.metrics.CostUSD(t.cost(b), t.worstCase(b))
		default:
			t.account(b, t.estimate(nil, 0, false))
		}
	}
}

// askUsage makes a backend report the usage of a stream when a budget depends on it. The client that did not ask does not see it.
func (t *turn) askUsage(body map[string]any) {
	if t.team == nil || !t.stream {
		return
	}
	o, _ := body["stream_options"].(map[string]any)
	if o["include_usage"] == true {
		return
	}
	o = maps.Clone(o)
	if o == nil {
		o = map[string]any{}
	}
	o["include_usage"] = true
	body["stream_options"], t.addUsage = o, true
}

// onlyUsage is the chunk that askUsage caused.
func onlyUsage(chunk map[string]any) bool {
	cs, ok := chunk["choices"].([]any)
	return (!ok || len(cs) == 0) && chunk["usage"] != nil
}
