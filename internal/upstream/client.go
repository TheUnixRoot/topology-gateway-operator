package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Outcomes of an attempt.
const (
	OutcomeOK              = "ok"
	OutcomeTimeout         = "timeout"
	OutcomeNetwork         = "network"
	OutcomeHTTP5xx         = "http_5xx"
	OutcomeRateLimited     = "rate_limited"
	OutcomeAuth            = "auth"
	OutcomeNotFound        = "not_found"
	OutcomeClientError     = "client_error"
	OutcomeBreakerOpen     = "breaker_open"
	OutcomeInvalidResponse = "invalid_response"
	OutcomeCanceled        = "canceled" // the caller went away or its own deadline expired
)

var (
	errTimeout  = errors.New("backend timeout")
	errReleased = errors.New("released")

	headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

// Client calls the backends of one configuration snapshot. It is safe for concurrent use.
type Client struct {
	pool     *Pool
	cfg      *config.GatewayConfig
	tokens   map[string]string
	breakers map[string]*circuits // by backend name
	foreign  []string             // passthrough backends that must not see the credential of the client
}

// Requirement says which backends may serve a call and in which order they are preferred.
type Requirement struct {
	Capability string
	Dialect    string // config.DialectResponses, config.DialectMessages, or "" for every other endpoint
	Tier       string // "" = no preference
	LocalOnly  bool
	LoRA       string                     // adapter name, or ""
	PinModel   string                     // prefer backends whose model for the capability equals it
	BatchMode  string                     // "", config.BatchProvider or config.BatchOffpeak: also needs the batch capability in that mode
	Allow      func(*config.Backend) bool // extra filter, may be nil
	Prefer     func(*config.Backend) bool // goes before every other preference, may be nil
}

// Call is one logical request. It may need several attempts.
type Call struct {
	Requirement Requirement
	Path        string // "" = derived from the capability and the settings of the backend
	Method      string // default POST
	// Build returns the body for a backend and is called once per attempt; the client sets "model" afterwards. For the native
	// batch API of a provider (BatchMode == config.BatchProvider) "model" is only replaced when Build returned one. nil = no body.
	Build      func(b *config.Backend, model string) (map[string]any, error)
	Stream     bool
	ClientAuth string // Authorization value for passthrough backends
	ClientKey  string // x-api-key value for them, when the client has no Authorization
	// Version and Beta are the anthropic-version and anthropic-beta headers for native Anthropic backends. The caller checked them.
	Version, Beta string
}

// Attempt is one try against one backend.
type Attempt struct {
	Backend  string        `json:"backend"`
	Outcome  string        `json:"outcome"`
	Status   int           `json:"status,omitempty"`
	Duration time.Duration `json:"duration"` // until the whole JSON response, or the first event of a stream
	// Unreported means that the backend got the whole request and neither refused it nor answered in a usable way. It may have done the
	// work and charge for it, but nobody knows how much that is.
	Unreported bool `json:"unreported,omitempty"`
}

// Result of a call.
type Result struct {
	Backend *config.Backend
	Status  int
	Header  http.Header
	Body    []byte  // JSON answer; also the error body when Status is 4xx, even if a stream was asked for
	Stream  *Stream // set for a stream with a 2xx status; the caller must Close it
	// LoRA is the adapter the call asked for. LoRAFallback means that the answer was produced without it.
	LoRA         string
	LoRAFallback bool
	Attempts     []Attempt
	Model        string
	Wire         string // the format of the answer, as config.Backend.Wire returns it
}

// BackendStatus for the admin API and the readiness probe.
type BackendStatus struct {
	Name                string     `json:"name"`
	Breaker             string     `json:"breaker"` // closed | open | half-open
	ConsecutiveFailures int        `json:"consecutiveFailures"`
	OpenUntil           *time.Time `json:"openUntil,omitempty"`
	Requests            int64      `json:"requests"`
	Failures            int64      `json:"failures"`
	CredentialReady     bool       `json:"credentialReady"`
}

// Status of every backend, in the order of the configuration.
func (c *Client) Status() []BackendStatus {
	out := make([]BackendStatus, 0, len(c.cfg.Backends))
	for i := range c.cfg.Backends {
		b := &c.cfg.Backends[i]
		s := c.breakers[b.Name].status()
		s.CredentialReady = c.credentialReady(b)
		out = append(out, s)
	}
	return out
}

func (c *Client) credentialReady(b *config.Backend) bool {
	switch b.Auth {
	case config.AuthSecret:
		return c.tokens[b.Name] != ""
	case config.AuthPassthrough:
		return !slices.Contains(c.foreign, b.Name)
	case config.AuthNone:
		return true
	}
	return false
}

// Candidates returns the backends that may serve the requirement, best first. Backends with an open breaker are included;
// backends without a usable credential are not.
func (c *Client) Candidates(r Requirement) []*config.Backend {
	var lora *config.LoRA
	if r.LoRA != "" {
		if lora = c.cfg.LoRA(r.LoRA); lora == nil {
			return nil
		}
	}
	type ranked struct {
		b    *config.Backend
		rank [5]int
	}
	var l []ranked
	for i := range c.cfg.Backends {
		b := &c.cfg.Backends[i]
		home := lora != nil && lora.Backend == b.Name
		if _, ok := b.Wire(r.Dialect, r.Capability); !ok || (r.LocalOnly && !b.Local) || !batchMode(b, r.BatchMode) || !c.credentialReady(b) ||
			(lora != nil && !home && lora.Fallback == "fail") || (r.Allow != nil && !r.Allow(b)) {
			continue
		}
		preferred := r.Prefer == nil || r.Prefer(b)
		pinned := r.PinModel != "" && b.ModelFor(r.Dialect, r.Capability) == r.PinModel
		l = append(l, ranked{b, [5]int{btoi(!preferred), btoi(!pinned), tierDistance(r.Tier, b.Tier), btoi(!home), b.Priority}})
	}
	slices.SortStableFunc(l, func(x, y ranked) int {
		if d := slices.Compare(x.rank[:], y.rank[:]); d != 0 {
			return d
		}
		return strings.Compare(x.b.Name, y.b.Name)
	})
	out := make([]*config.Backend, len(l))
	for i := range l {
		out[i] = l[i].b
	}
	return out
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// tierDistance: same tier, then higher tiers ascending, then lower tiers descending.
func tierDistance(want, have string) int {
	w, h := config.TierRank(want), config.TierRank(have)
	switch {
	case w < 0:
		return 0
	case h >= w:
		return h - w
	}
	return len(config.Tiers) + w - h
}

func batchMode(b *config.Backend, mode string) bool {
	return mode == "" || (b.Has(config.CapBatch) && (b.Batch.Mode == mode || b.Batch.Mode == config.BatchBoth))
}

// Do serves a call, failing over between the candidates. The error is always *oai.Error; the result is never nil and carries
// the attempts also when there is an error.
func (c *Client) Do(ctx context.Context, call Call) (*Result, error) {
	r := call.Requirement
	res := &Result{LoRA: r.LoRA}
	var lora *config.LoRA
	if r.LoRA != "" {
		lora = c.cfg.LoRA(r.LoRA)
	}
	cands := c.Candidates(r)
	if len(cands) == 0 {
		if r.LoRA != "" && (lora == nil || lora.Fallback == "fail") {
			return res, errLoRA()
		}
		return res, &oai.Error{Status: 503, Type: "service_unavailable", Code: "no_backend_available",
			Message: "no configured backend can serve this request"}
	}
	for _, b := range cands {
		adapter := lora
		if lora != nil && lora.Backend != b.Name {
			adapter = nil
		}
		for {
			if ctx.Err() != nil {
				return res, errCanceled(ctx)
			}
			x, err := c.prepare(call, b, adapter)
			if err != nil {
				return res, err
			}
			rep, at := c.exchange(ctx, x)
			res.Attempts = append(res.Attempts, at)
			if at.Outcome == OutcomeCanceled {
				return res, errCanceled(ctx)
			}
			if adapter != nil && (at.Status == http.StatusBadRequest || at.Status == http.StatusNotFound) {
				if adapter.Fallback == "fail" {
					return res, errLoRA()
				}
				adapter = nil
				continue
			}
			if rep == nil {
				break
			}
			res.Backend, res.Model, res.LoRAFallback, res.Wire = b, x.model, r.LoRA != "" && adapter == nil, x.wire
			res.Status, res.Header, res.Body, res.Stream = rep.status, rep.header, rep.body, rep.stream
			return res, nil
		}
	}
	return res, c.exhausted(r.Capability, cands, res.Attempts)
}

func (c *Client) exhausted(capability string, cands []*config.Backend, attempts []Attempt) *oai.Error {
	open, timeouts := 0, 0
	for _, a := range attempts {
		switch a.Outcome {
		case OutcomeBreakerOpen:
			open++
		case OutcomeTimeout:
			timeouts++
		}
	}
	switch {
	case open == len(attempts):
		wait := c.breakers[cands[0].Name].of(capability).retryAfter()
		for _, b := range cands[1:] {
			wait = min(wait, c.breakers[b.Name].of(capability).retryAfter())
		}
		return &oai.Error{Status: 503, Type: "service_unavailable", Code: "backends_unavailable",
			Message: "every backend for this request is temporarily unavailable", Extra: map[string]any{"retry_after": wait}}
	case timeouts > 0 && open+timeouts == len(attempts):
		return &oai.Error{Status: 504, Type: "upstream_error", Code: "upstream_timeout", Message: "the backend did not answer in time"}
	}
	return &oai.Error{Status: 502, Type: "upstream_error", Code: "upstream_failed", Message: "every backend for this request failed"}
}

func errLoRA() *oai.Error {
	return &oai.Error{Status: 502, Type: "upstream_error", Code: "lora_adapter_unavailable", Message: "the adapter required by this request is not available"}
}

func errInternal(msg string) *oai.Error {
	return &oai.Error{Status: 500, Type: "api_error", Code: "internal_error", Message: msg}
}

func errCanceled(ctx context.Context) *oai.Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &oai.Error{Status: 504, Type: "upstream_error", Code: "upstream_timeout", Message: "the request ran out of time"}
	}
	return &oai.Error{Status: 499, Type: "invalid_request_error", Code: "client_closed_request", Message: "the client closed the request"}
}

// kind tells answerIn what an answer looks like.
func (x *exchange) kind() string { return or(x.wire, x.capability) }

// exchange is one HTTP request, ready to be sent.
type exchange struct {
	b          *config.Backend
	capability string
	method     string
	url        string
	model      string
	body       []byte // nil = no body
	stream     bool
	auth       string // Authorization value, "" = none
	apiKey     bool   // auth goes into x-api-key, without its scheme
	wire       string // config.Dialect*
	version    string // anthropic-version
	beta       string // anthropic-beta
	loraHeader string
	loraName   string
}

func (c *Client) prepare(call Call, b *config.Backend, lora *config.LoRA) (exchange, error) {
	r := call.Requirement
	x := exchange{b: b, capability: r.Capability, method: call.Method, stream: call.Stream, model: b.ModelFor(r.Dialect, r.Capability)}
	x.wire, _ = b.Wire(r.Dialect, r.Capability)
	if x.method == "" {
		x.method = http.MethodPost
	}
	if lora != nil {
		if lora.InjectionMode == "model-name" {
			x.model = lora.AdapterName
		} else {
			x.loraHeader, x.loraName = or(lora.HeaderName, "X-LoRA-Adapter"), lora.AdapterName
			if !headerName.MatchString(x.loraHeader) || !validHeaderValue(x.loraName) {
				return x, errLoRA()
			}
		}
	}
	path := call.Path
	if path == "" {
		path = defaultPath(b, r, x.wire)
	}
	var err error
	if x.url, err = joinURL(b.BaseURL, path); err != nil {
		return x, err
	}
	switch b.Auth {
	case config.AuthSecret:
		x.auth = "Bearer " + c.tokens[b.Name]
		x.apiKey = b.Protocol == config.ProtocolAnthropic
	case config.AuthPassthrough:
		if !validHeaderValue(call.ClientAuth) || !validHeaderValue(call.ClientKey) {
			return x, &oai.Error{Status: 400, Type: "invalid_request_error", Code: "invalid_request", Message: "malformed Authorization header"}
		}
		if x.auth = call.ClientAuth; x.auth == "" && call.ClientKey != "" {
			x.auth, x.apiKey = "Bearer "+call.ClientKey, b.Protocol == config.ProtocolAnthropic
		}
	}
	if b.Protocol == config.ProtocolAnthropic {
		x.version, x.beta = or(call.Version, anthropicVersion), call.Beta
	}
	if call.Build == nil {
		return x, nil
	}
	body, err := call.Build(b, x.model)
	if err != nil {
		if e, ok := errors.AsType[*oai.Error](err); ok {
			return x, e
		}
		return x, errInternal("the request for the backend could not be built")
	}
	body = maps.Clone(body) // Build may return a shared map
	if body == nil {
		body = map[string]any{}
	}
	if _, has := body["model"]; x.model != "" && (has || r.BatchMode != config.BatchProvider) {
		body["model"] = x.model
	}
	if r.Capability == config.CapDiffusion {
		fillDiffusion(body, b.Diffusion)
	}
	if x.body = oai.Encode(body); len(x.body) == 0 {
		return x, errInternal("the request for the backend could not be encoded")
	}
	return x, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// anthropicVersion is sent when the client names none. The API requires the header.
const anthropicVersion = "2023-06-01"

func defaultPath(b *config.Backend, r Requirement, wire string) string {
	switch wire {
	case config.DialectResponses:
		return "/responses"
	case config.DialectMessages:
		return "/messages"
	}
	if r.BatchMode == config.BatchProvider || r.Capability == config.CapBatch {
		return or(b.Batch.ProviderEndpoint, "/batches")
	}
	switch r.Capability {
	case config.CapEmbeddings:
		return "/embeddings"
	case config.CapDiffusion:
		return or(b.Diffusion.Endpoint, "/images/generations")
	case config.CapDecision:
		return or(b.Decision.Endpoint, "/systemone")
	}
	return "/chat/completions"
}

// joinURL refuses paths that would leave the host or the base path of the backend.
func joinURL(base, path string) (string, error) {
	s := strings.TrimRight(base, "/") + path
	u, err := url.Parse(s)
	if err != nil || !strings.HasPrefix(path, "/") || slices.Contains(strings.Split(u.Path, "/"), "..") {
		return "", errInternal("invalid upstream path")
	}
	return s, nil
}

// fillDiffusion applies the default size and the cap of inference steps.
func fillDiffusion(body map[string]any, d config.Diffusion) {
	if s, isString := body["size"].(string); d.DefaultSize != "" && (body["size"] == nil || (isString && s == "")) {
		body["size"] = d.DefaultSize
	}
	if d.MaxSteps <= 0 {
		return
	}
	for _, k := range []string{"num_inference_steps", "steps"} {
		if v, ok := body[k]; ok && exceeds(v, d.MaxSteps) {
			body[k] = d.MaxSteps
		}
	}
}

// exceeds also reads numeric strings, which lenient servers accept, and numbers too large for a float (parsed as +Inf).
func exceeds(v any, limit int) bool {
	var f float64
	switch x := v.(type) {
	case json.Number:
		f, _ = strconv.ParseFloat(x.String(), 64)
	case string:
		f, _ = strconv.ParseFloat(strings.TrimSpace(x), 64)
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	}
	return f > float64(limit)
}

// validHeaderValue refuses control characters, so that a bad credential fails before it is mistaken for a network error.
func validHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		if (s[i] < ' ' && s[i] != '\t') || s[i] == 0x7f {
			return false
		}
	}
	return true
}

type reply struct {
	status int
	header http.Header
	body   []byte
	stream *Stream
}

// exchange runs one attempt with its breaker accounting. A nil reply means that the next candidate should be tried.
func (c *Client) exchange(ctx context.Context, x exchange) (*reply, Attempt) {
	start, br := time.Now(), c.breakers[x.b.Name].of(x.capability)
	at := Attempt{Backend: x.b.Name}
	tok, ok := br.acquire()
	if !ok {
		at.Outcome = OutcomeBreakerOpen
		return nil, at
	}
	rep, v := c.send(ctx, x, &at)
	at.Duration = time.Since(start)
	if rep != nil && rep.stream != nil {
		rep.stream.br, rep.stream.tok = br, br.promote(tok)
	} else {
		br.done(tok, v, x.b.Breaker)
	}
	return rep, at
}

func (c *Client) send(parent context.Context, x exchange, at *Attempt) (*reply, verdict) {
	timeout := c.pool.timeout(x.b, x.capability)
	d := newDeadline(parent, timeout)
	keep := false
	defer func() {
		if !keep {
			d.release()
		}
	}()
	var body io.Reader
	if x.body != nil {
		body = bytes.NewReader(x.body)
	}
	var sent atomic.Bool // the transport writes in a goroutine of its own
	defer func() {
		at.Unreported = at.Outcome != OutcomeOK && sent.Load() && (at.Status == 0 || at.Status/100 == 2)
	}()
	ctx := httptrace.WithClientTrace(d.ctx, &httptrace.ClientTrace{WroteRequest: func(i httptrace.WroteRequestInfo) {
		if i.Err == nil {
			sent.Store(true)
		}
	}})
	req, err := http.NewRequestWithContext(ctx, x.method, x.url, body)
	if err != nil {
		at.Outcome = OutcomeInvalidResponse
		return nil, neutral
	}
	// The LoRA header goes first: whatever its configured name is, it cannot replace one of the others.
	if x.loraHeader != "" {
		req.Header.Set(x.loraHeader, x.loraName)
	}
	req.Header.Set("User-Agent", "topology-gateway")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Accept", "application/json")
	if x.stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Header.Del("Content-Type")
	if x.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Del("Authorization")
	req.Header.Del("X-Api-Key")
	switch {
	case x.auth == "":
	case x.apiKey:
		req.Header.Set("X-Api-Key", credential(x.auth))
	default:
		req.Header.Set("Authorization", x.auth)
	}
	if x.version != "" {
		req.Header.Set("Anthropic-Version", x.version)
	}
	if x.beta != "" {
		req.Header.Set("Anthropic-Beta", x.beta)
	}
	resp, err := c.pool.http.Do(req)
	if err != nil {
		return nil, broken(d, err, at)
	}
	defer func() {
		if !keep {
			_ = resp.Body.Close()
		}
	}()
	at.Status = resp.StatusCode
	if resp.StatusCode/100 != 2 {
		raw, tooLarge, err := readCapped(resp, maxErrorBody)
		if tooLarge || err != nil {
			raw = nil
		}
		return refused(x, resp.StatusCode, resp.Header, raw, at)
	}
	if !x.stream {
		raw, tooLarge, err := readCapped(resp, c.pool.maxResponse)
		if err != nil {
			return nil, broken(d, err, at)
		}
		if status := onlyError(raw, x.kind()); status != 0 {
			at.Status = status
			return refused(x, status, resp.Header, raw, at)
		}
		if tooLarge || !isObject(raw) || leaks(raw, x.auth, x.kind()) {
			at.Outcome = OutcomeInvalidResponse
			return nil, neutral
		}
		at.Outcome = OutcomeOK
		return &reply{status: resp.StatusCode, header: resp.Header, body: raw}, success
	}
	s := newStream(resp.Body, d, timeout, x.b.Breaker)
	first, err := s.read()
	if err != nil {
		if d.ctx.Err() == nil && (err == io.EOF || err == errTooLarge) {
			at.Outcome = OutcomeInvalidResponse
			return nil, failure
		}
		return nil, broken(d, err, at)
	}
	if !isObject(first) {
		at.Outcome = OutcomeInvalidResponse
		return nil, failure
	}
	if status := eventError(first, x.wire); status != 0 {
		at.Status = status
		return refused(x, status, resp.Header, first, at)
	}
	if !d.timer.Stop() { // expired in this very moment
		return nil, broken(d, errTimeout, at)
	}
	s.first, s.auth, s.mode, s.wire = first, x.auth, x.b.Auth, x.wire
	keep = true
	at.Outcome = OutcomeOK
	return &reply{status: resp.StatusCode, header: resp.Header, stream: s}, neutral
}

// broken classifies a call that ended without a usable response. The text of err is never used: it can contain the URL.
func broken(d *deadline, err error, at *Attempt) verdict {
	if d.parent.Err() != nil {
		at.Outcome = OutcomeCanceled
		return neutral
	}
	at.Outcome = OutcomeNetwork
	if ne, ok := errors.AsType[net.Error](err); d.expired() || (ok && ne.Timeout()) {
		at.Outcome = OutcomeTimeout
	}
	return failure
}

// refused classifies a status that is not 2xx. Only the errors that belong to the client produce a reply.
func refused(x exchange, status int, h http.Header, raw []byte, at *Attempt) (*reply, verdict) {
	outcome, v, pass := classify(status, x.b.Auth)
	at.Outcome = outcome
	if !pass {
		return nil, v
	}
	return &reply{status: status, header: h, body: clientError(x.auth, status, h, raw)}, v
}

// classify a status that is not 2xx for a backend with this authentication mode. pass means that the error is the client's.
func classify(status int, mode string) (outcome string, v verdict, pass bool) {
	switch {
	case status >= 500:
		return OutcomeHTTP5xx, failure, false
	case status == http.StatusTooManyRequests:
		if mode == config.AuthPassthrough { // the quota of one client must not open the circuit for everybody
			return OutcomeRateLimited, neutral, false
		}
		return OutcomeRateLimited, failure, false
	case status == http.StatusRequestTimeout:
		return OutcomeTimeout, failure, false
	case status == http.StatusNotFound:
		return OutcomeNotFound, success, false
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return OutcomeAuth, success, mode == config.AuthPassthrough // the credential is the client's own
	case status >= 400:
		return OutcomeClientError, success, true
	}
	return OutcomeInvalidResponse, neutral, false // redirects
}

// clientError returns the JSON body of an upstream error, or wraps it. A body that quotes the credential is replaced.
func clientError(auth string, status int, h http.Header, raw []byte) []byte {
	leaks := quotes(raw, auth)
	if !leaks && isObject(raw) {
		return raw
	}
	msg := "the backend rejected the request"
	if t := strings.TrimSpace(string(raw)); !leaks && t != "" && len(t) <= 1024 && utf8.ValidString(t) && strings.HasPrefix(h.Get("Content-Type"), "text/plain") {
		msg = t
	}
	return oai.Encode((&oai.Error{Status: status, Type: "invalid_request_error", Code: "upstream_rejected", Message: msg}).Body())
}

// minSecret is the length from which a credential is no dummy such as "none" or "EMPTY", which may be part of any text.
const minSecret = 16

// leaks reports whether something that arrived with a 2xx status quotes the credential. Proxies report errors in many forms, so a
// dummy is only fine in what is clearly an answer, and a real credential nowhere.
func leaks(raw []byte, auth, capability string) bool {
	if !quotes(raw, auth) {
		return false
	}
	var m map[string]json.RawMessage
	if len(credential(auth)) >= minSecret || json.Unmarshal(raw, &m) != nil || embeddedError(raw) != 0 ||
		(answerIn(m, capability) == nil && !present(m["usage"])) { // the last event of a stream may hold nothing but the usage
		return true
	}
	var choices []struct{ Error json.RawMessage }
	_ = json.Unmarshal(m["choices"], &choices)
	return slices.ContainsFunc(choices, func(c struct{ Error json.RawMessage }) bool { return !empty(c.Error) })
}

// messageEvents of the Anthropic API that carry an answer.
var messageEvents = []string{`"message_start"`, `"content_block_start"`, `"content_block_delta"`, `"content_block_stop"`, `"message_delta"`, `"message_stop"`, `"ping"`}

// answerIn returns the field that makes a document an answer, or nil. The capability is the wire format for the dialects.
func answerIn(m map[string]json.RawMessage, capability string) json.RawMessage {
	v := m["choices"]
	switch capability {
	case config.DialectResponses, config.DialectMessages:
		if t := string(m["type"]); capability == config.DialectResponses && strings.HasPrefix(t, `"response.`) ||
			capability == config.DialectMessages && slices.Contains(messageEvents, t) {
			return m["type"] // an event of a stream
		}
		if v = m["output"]; capability == config.DialectMessages {
			v = m["content"]
		}
	case config.CapDecision:
		v = m["answers"]
	case config.CapDiffusion, config.CapEmbeddings:
		v = m["data"]
	case config.CapBatch:
		if present(m["id"]) { // a batch, which may carry the error it ended with
			return m["id"]
		}
		v = m["data"]
	}
	if len(v) == 0 || (v[0] != '[' && v[0] != '{') { // some errors have their text there
		return nil
	}
	return v
}

// onlyError returns the status of an error that arrived as a JSON 200 without any answer, or 0.
func onlyError(raw []byte, capability string) int {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || !empty(answerIn(m, capability)) {
		return 0
	}
	return embeddedError(raw)
}

func present(v json.RawMessage) bool { return len(v) > 0 && string(v) != "null" }

// empty also covers what servers send in a field they do not use.
func empty(v json.RawMessage) bool {
	return slices.Contains([]string{"", "null", "false", "0"}, string(bytes.Trim(v, "{}[]\" \t\r\n")))
}

// maxNesting bounds how many times JSON may have been packed into a JSON string, as proxies do with the error they got.
const maxNesting = 4

var escape = regexp.MustCompile(`\\(?:u[0-9A-Fa-f]{4}|.)`)

// credential of an Authorization value.
func credential(auth string) string {
	if _, v, ok := strings.Cut(auth, " "); ok && v != "" {
		return v
	}
	return auth
}

// quotes reports whether raw contains the credential of an Authorization value, also in the escaped forms of JSON.
func quotes(raw []byte, auth string) bool {
	cred := []byte(credential(auth))
	if len(cred) == 0 {
		return false
	}
	for range maxNesting {
		if bytes.Contains(raw, cred) {
			return true
		}
		if bytes.IndexByte(raw, '\\') < 0 {
			return false
		}
		raw = escape.ReplaceAllFunc(raw, func(e []byte) []byte {
			if len(e) < 6 {
				return e[1:]
			}
			n, _ := strconv.ParseUint(string(e[2:]), 16, 32)
			return utf8.AppendRune(nil, rune(n))
		})
	}
	return bytes.Contains(raw, cred)
}

func readCapped(resp *http.Response, limit int64) (raw []byte, tooLarge bool, err error) {
	if resp.ContentLength > limit {
		return nil, true, nil
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return raw, int64(len(raw)) > limit, err
}

func isObject(raw []byte) bool {
	t := bytes.TrimLeft(raw, " \t\r\n")
	return len(t) > 0 && t[0] == '{' && json.Valid(raw)
}
