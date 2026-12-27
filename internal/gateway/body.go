package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	maxRequestBytes = 32 << 20
	maxValues       = 1_000_000 // JSON values in one body
	bodyReadTimeout = 60 * time.Second

	// The memory of a request has two parts, each with a budget for all the requests in flight. The factors were measured.
	bodyBudget = 256 << 20 // what a request holds until it is answered, which can take minutes
	workBudget = 256 << 20 // what it needs on top while it is decoded, inspected, routed and encoded
	maxWork    = 192 << 20 // of one request, so that small ones still pass next to the largest
	workWait   = 2 * time.Second

	textHeld    = 2   // copies of the text: the decoded one and the one sent upstream. Reading a body also needs two for a moment
	textWork    = 5   // more copies while the request is worked on
	valueMemory = 192 // bytes of a decoded value. The copy that is redacted or composed takes the same again
)

var errBusy = errors.New("too many request bodies in flight")

// meteredBody counts the memory of one request. What it holds is taken while the body arrives, so a client that only announces a
// large body takes nothing. That never waits: bodies that wait for each other with half of their memory would all be stuck. The
// work has a budget of its own, taken at once, where waiting is safe. The methods accept nil, for tasks without a body.
type meteredBody struct {
	io.ReadCloser
	ctx          context.Context
	bodies, work *semaphore.Weighted
	size         int64 // bytes read
	held         int64 // taken from bodies
	cost         int64 // of the work
	working      bool  // cost is taken from work
	translated   bool  // the request is also worked on as chat completions
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.size += int64(n)
		if !b.hold(int64(n) * textHeld) {
			b.keep(0) // before the next one is refused too
			return n, errBusy
		}
	}
	return n, err
}

func (b *meteredBody) hold(n int64) bool {
	if !b.bodies.TryAcquire(n) {
		return false
	}
	b.held += n
	return true
}

// keep gives back all but n of what is held.
func (b *meteredBody) keep(n int64) {
	if b != nil && n < b.held {
		b.bodies.Release(b.held - n)
		b.held = n
	}
}

// startWork waits a moment for the memory of the work and tells whether the request has it. It does not queue: small requests
// must not wait behind large ones.
func (b *meteredBody) startWork() bool {
	if b == nil || b.working {
		return true
	}
	for end := time.Now().Add(workWait); !b.work.TryAcquire(b.cost); {
		select {
		case <-b.ctx.Done():
			return false
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(end) {
			return false
		}
	}
	b.working = true
	return true
}

func (b *meteredBody) endWork() {
	if b != nil && b.working {
		b.work.Release(b.cost)
		b.working = false
	}
}

// untilSent returns a context for the call that the work was for: the work ends when that request is encoded and goes out.
func (b *meteredBody) untilSent(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(string) { b.endWork() }})
}

// dropBody reads the rest of the body of a refused request without keeping it. net/http would close the connection after 256 KiB, and
// a client that is still sending would see that instead of the answer. The read deadline of recovered or readBody applies.
func dropBody(r *http.Request) {
	if r.ContentLength > maxRequestBytes {
		return
	}
	var body io.Reader = r.Body
	if b, ok := r.Body.(*meteredBody); ok {
		body = b.ReadCloser
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxRequestBytes))
}

// metered runs h with a request whose body counts for the budgets.
func (s *Server) metered(w http.ResponseWriter, r *http.Request, h http.HandlerFunc) {
	b := &meteredBody{ReadCloser: r.Body, ctx: r.Context(), bodies: s.bodies, work: s.work,
		translated: r.URL.Path == "/v1/responses" || r.URL.Path == messagesPath}
	defer func() { b.endWork(); b.keep(0) }()
	r = r.WithContext(r.Context())
	r.Body = b
	h(w, r)
}

// limitBody caps a body. net/http only closes the connection behind a body over the limit when it gets its own writer.
func limitBody(w http.ResponseWriter, r *http.Request, n int64) io.Reader {
	if b, ok := w.(*boundedWriter); ok {
		w = b.ResponseWriter
	}
	return http.MaxBytesReader(w, r.Body, n)
}

func gatewayBusy() *oai.Error {
	return &oai.Error{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "gateway_busy",
		Message: "Too many large requests are in progress.", Extra: map[string]any{"retry_after": 5}}
}

// readBody enforces the size limits and refuses what cannot be inspected.
func readBody(w http.ResponseWriter, r *http.Request) (map[string]any, *oai.Error) {
	bad := func(status int, code, msg string) *oai.Error {
		return &oai.Error{Status: status, Type: "invalid_request_error", Code: code, Message: msg}
	}
	if ce := r.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		return nil, bad(http.StatusUnsupportedMediaType, "unsupported_encoding", "Compressed bodies cannot be inspected; send the request uncompressed.")
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || strings.HasPrefix(mt, "multipart/") {
			return nil, bad(http.StatusUnsupportedMediaType, "unsupported_media_type", "Send the request as application/json.")
		}
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
	raw, err := io.ReadAll(limitBody(w, r, maxRequestBytes))
	if err != nil { // the deadline stays: net/http may still wait for the rest of the body
		var big *http.MaxBytesError
		switch {
		case errors.As(err, &big):
			return nil, bad(http.StatusRequestEntityTooLarge, "request_too_large", "The request body is over 32 MiB.")
		case errors.Is(err, errBusy):
			dropBody(r)
			return nil, gatewayBusy()
		}
		return nil, bad(http.StatusBadRequest, "unreadable_body", "The request body could not be read.")
	}
	_ = rc.SetReadDeadline(time.Time{})
	values, embedded := countValues(raw)
	if values+embedded > maxValues {
		return nil, bad(http.StatusRequestEntityTooLarge, "request_too_large", "The request body holds more than 1,000,000 JSON values.")
	}
	if b, ok := r.Body.(*meteredBody); ok {
		b.cost = b.size*textWork + int64(values+2*embedded)*valueMemory
		if b.translated {
			b.cost += b.size*2 + int64(values+2*embedded)*valueMemory // tool arguments are text there; the other texts are shared
		}
		b.cost = min(b.cost, maxWork)
		if !b.hold(int64(values)*valueMemory) || !b.startWork() {
			return nil, gatewayBusy()
		}
	}
	body, err := oai.DecodeObject(raw)
	if err != nil {
		return nil, bad(http.StatusBadRequest, "invalid_json", "The request body is not a valid JSON object.")
	}
	return body, nil
}

// countValues counts the values of a JSON document without decoding it: a body of tiny values takes about a hundred times its size
// in memory. The arguments of a tool call are JSON inside a string and get decoded too: embedded is an upper bound of what they
// hold. It stops soon after maxValues and does not notice invalid JSON.
func countValues(raw []byte) (values, embedded int) {
	values = 1
	opened := false
	var args []bool // for every open container: its strings are arguments
	for i := 0; i < len(raw) && values+embedded <= maxValues; i++ {
		c := raw[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		if opened && c != ']' && c != '}' {
			values++ // the first element
		}
		opened = c == '[' || c == '{'
		top := len(args) - 1
		switch c {
		case '[':
			args = append(args, top >= 0 && args[top])
		case '{':
			args = append(args, false)
		case ']', '}':
			args = args[:max(top, 0)]
		case ',':
			values++
		case '"':
			s := raw[i+1:]
			s = s[:stringEnd(s)]
			i += len(s) + 1
			if top < 0 {
				break
			}
			if rest := bytes.TrimLeft(raw[min(i+1, len(raw)):], " \t\r\n"); len(rest) > 0 && rest[0] == ':' {
				args[top] = string(s) == "arguments" || string(s) == "input" || bytes.IndexByte(s, '\\') >= 0 // an escaped name can be any
			} else if args[top] {
				embedded += countEmbedded(s)
			}
		}
	}
	return values, embedded
}

// stringEnd returns the position of the closing quote of a string, or its length without one.
func stringEnd(s []byte) int {
	for i := 0; ; i++ {
		j := bytes.IndexByte(s[i:], '"')
		if j < 0 {
			return len(s)
		}
		i += j
		k := i
		for k > 0 && s[k-1] == '\\' {
			k--
		}
		if (i-k)%2 == 0 {
			return i
		}
	}
}

func countEmbedded(s []byte) int {
	for {
		t := bytes.TrimLeft(s, " \t\r\n")
		for _, esc := range []string{`\n`, `\t`, `\r`} {
			t = bytes.TrimPrefix(t, []byte(esc))
		}
		if len(t) == len(s) {
			break
		}
		s = t
	}
	if len(s) == 0 || s[0] != '[' && s[0] != '{' && !bytes.HasPrefix(s, []byte(`\u00`)) {
		return 0
	}
	n := 0
	for _, sep := range []string{",", "[", "{", "u002c", "u002C", "u005b", "u005B", "u007b", "u007B"} {
		n += bytes.Count(s, []byte(sep))
	}
	return n
}
