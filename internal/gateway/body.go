package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	maxRequestBytes = 32 << 20
	maxValues       = 1_000_000 // JSON values in one body
	bodyBudget      = 256 << 20 // estimated memory of all the bodies in flight
	valueWeight     = 256       // bytes a decoded value and its redacted copies take, on top of the text
	budgetWait      = 2 * time.Second
	bodyReadTimeout = 60 * time.Second
)

var errBusy = errors.New("too many request bodies in flight")

// meteredBody takes the memory of a body from the budget of the server while the body arrives: a client that only announces a
// large body takes nothing. The handler gives it back when it ends, because it needs the decoded request until then.
type meteredBody struct {
	io.ReadCloser
	ctx    context.Context
	budget *semaphore.Weighted
	held   int64
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && !b.take(int64(n)) {
		return n, errBusy
	}
	return n, err
}

func (b *meteredBody) take(n int64) bool {
	if n = min(n, bodyBudget-b.held); n <= 0 {
		return true // a single request may use all of it
	}
	ctx, cancel := context.WithTimeout(b.ctx, budgetWait)
	defer cancel()
	if b.budget.Acquire(ctx, n) != nil {
		return false
	}
	b.held += n
	return true
}

// metered runs h with a request whose body counts for the budget.
func (s *Server) metered(w http.ResponseWriter, r *http.Request, h http.HandlerFunc) {
	b := &meteredBody{ReadCloser: r.Body, ctx: r.Context(), budget: s.bodies}
	defer func() { s.bodies.Release(b.held) }()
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

// readBody enforces the size limits and refuses what cannot be inspected.
func readBody(w http.ResponseWriter, r *http.Request) (map[string]any, *oai.Error) {
	bad := func(status int, code, msg string) *oai.Error {
		return &oai.Error{Status: status, Type: "invalid_request_error", Code: code, Message: msg}
	}
	busy := func() *oai.Error {
		return &oai.Error{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "gateway_busy",
			Message: "Too many large requests are in progress.", Extra: map[string]any{"retry_after": 5}}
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
			return nil, busy()
		}
		return nil, bad(http.StatusBadRequest, "unreadable_body", "The request body could not be read.")
	}
	_ = rc.SetReadDeadline(time.Time{})
	n := countValues(raw)
	if n > maxValues {
		return nil, bad(http.StatusRequestEntityTooLarge, "request_too_large", "The request body holds more than 1,000,000 JSON values.")
	}
	if b, ok := r.Body.(*meteredBody); ok && !b.take(int64(n)*valueWeight) {
		return nil, busy()
	}
	body, err := oai.DecodeObject(raw)
	if err != nil {
		return nil, bad(http.StatusBadRequest, "invalid_json", "The request body is not a valid JSON object.")
	}
	return body, nil
}

// countValues counts the values of a JSON document without decoding it: a body of tiny values takes about a hundred times its size
// in memory. The arguments of a tool call are JSON inside a string and get decoded too, so a string that looks like JSON adds an
// upper bound of what it holds. It stops soon after maxValues and does not notice invalid JSON.
func countValues(raw []byte) int {
	n, opened := 1, false
	for i := 0; i < len(raw) && n <= maxValues; i++ {
		c := raw[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		if opened && c != ']' && c != '}' {
			n++ // the first element
		}
		opened = c == '[' || c == '{'
		switch c {
		case ',':
			n++
		case '"':
			s := raw[i+1:]
			s = s[:stringEnd(s)]
			i += len(s) + 1
			n += countEmbedded(s)
		}
	}
	return n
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
