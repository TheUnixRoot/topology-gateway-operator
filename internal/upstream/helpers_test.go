package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const secret = "sk-very-secret-token"

// upstreamServer counts the calls it gets and keeps the last request.
type upstreamServer struct {
	*httptest.Server
	hits atomic.Int64
	mu   sync.Mutex
	hdr  http.Header
	path string
	body map[string]any
}

func (u *upstreamServer) last() (http.Header, string, map[string]any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hdr, u.path, u.body
}

func serve(t *testing.T, h http.HandlerFunc) *upstreamServer {
	t.Helper()
	u := &upstreamServer{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body, _ := oai.DecodeObject(raw)
		u.mu.Lock()
		u.hdr, u.path, u.body = r.Header.Clone(), r.URL.Path, body
		u.mu.Unlock()
		u.hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const okBody = `{"id":"x","choices":[{"index":0,"message":{"content":"hi"},"finish_reason":"stop"}]}`

func sse(parts ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, p := range parts {
			_, _ = io.WriteString(w, p)
			w.(http.Flusher).Flush()
		}
	}
}

func chunk(text string) string {
	return fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":null}]}\n\n", text)
}

const (
	finish = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	done   = "data: [DONE]\n\n"
)

func hang(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// backend returns a chat backend; prio also sets the order of the default candidates.
func backend(name, url string, prio int, edit ...func(*config.Backend)) config.Backend {
	b := config.Backend{Name: name, BaseURL: url + "/v1", Auth: config.AuthSecret, Tier: config.TierBase, Priority: prio,
		Capabilities: []string{config.CapChat}, Models: config.Models{Chat: "model-" + name}}
	for _, e := range edit {
		e(&b)
	}
	return b
}

func loaded(loras []config.LoRA, bs ...config.Backend) *config.Loaded {
	c := config.Default()
	c.Backends, c.LoRAs = bs, loras
	c.Normalize()
	if err := c.Validate(); err != nil {
		panic(err)
	}
	l := &config.Loaded{Config: &c, Tokens: map[string]string{}}
	for _, b := range bs {
		if b.Auth == config.AuthSecret {
			l.Tokens[b.Name] = secret
		}
	}
	return l
}

func testPool(t *testing.T, o PoolOptions) *Pool {
	p := NewPool(o)
	t.Cleanup(p.CloseIdleConnections)
	return p
}

func short(d time.Duration) func(*config.Backend, string) time.Duration {
	return func(*config.Backend, string) time.Duration { return d }
}

func client(t *testing.T, o PoolOptions, bs ...config.Backend) *Client {
	return testPool(t, o).Snapshot(loaded(nil, bs...))
}

func chat() Call {
	return Call{Requirement: Requirement{Capability: config.CapChat}, Build: func(*config.Backend, string) (map[string]any, error) {
		return map[string]any{"model": "auto", "messages": []any{map[string]any{"role": "user", "content": "private prompt"}}}, nil
	}}
}

func streaming() Call { c := chat(); c.Stream = true; return c }

func outcomes(r *Result) string {
	var l []string
	for _, a := range r.Attempts {
		l = append(l, a.Backend+":"+a.Outcome)
	}
	return strings.Join(l, " ")
}

func names(l []*config.Backend) string {
	var n []string
	for _, b := range l {
		n = append(n, b.Name)
	}
	return strings.Join(n, " ")
}

func wantErr(t *testing.T, err error, status int, code string) *oai.Error {
	t.Helper()
	e, ok := errors.AsType[*oai.Error](err)
	if !ok || e.Status != status || e.Code != code {
		t.Fatalf("got error %v, want %d %s", err, status, code)
	}
	for _, s := range []string{secret, "private prompt", "http://", "127.0.0.1", "api_key"} {
		if strings.Contains(e.Error(), s) || strings.Contains(string(oai.Encode(e.Body())), s) {
			t.Fatalf("the error leaks %q: %v", s, e)
		}
	}
	return e
}

func must(t *testing.T, c *Client, call Call) *Result {
	t.Helper()
	r, err := c.Do(context.Background(), call)
	if err != nil {
		t.Fatalf("%v (%s)", err, outcomes(r))
	}
	return r
}

// drain reads a stream to its end and returns the texts of the first choice.
func drain(s *Stream) (string, error) {
	var b strings.Builder
	for {
		data, err := s.Next()
		if err != nil {
			return b.String(), err
		}
		var c struct {
			Choices []struct {
				Delta struct{ Content string }
			}
		}
		if e := json.Unmarshal(data, &c); e != nil {
			return b.String(), e
		}
		if len(c.Choices) > 0 {
			b.WriteString(c.Choices[0].Delta.Content)
		}
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }
func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func breakerOf(c *Client, name string) BackendStatus {
	l := c.Status()
	return l[slices.IndexFunc(l, func(s BackendStatus) bool { return s.Name == name })]
}
