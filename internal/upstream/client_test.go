package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func TestCandidates(t *testing.T) {
	tier := func(s string) func(*config.Backend) { return func(b *config.Backend) { b.Tier = s } }
	caps := func(c ...string) func(*config.Backend) { return func(b *config.Backend) { b.Capabilities = c } }
	local := func(b *config.Backend) { b.Local = true }
	mode := func(m string) func(*config.Backend) {
		return func(b *config.Backend) { b.Capabilities = append(b.Capabilities, config.CapBatch); b.Batch.Mode = m }
	}
	l := loaded([]config.LoRA{
		{Name: "soft", Backend: "base2", AdapterName: "a"},
		{Name: "hard", Backend: "base2", AdapterName: "a", Fallback: "fail"},
	},
		backend("small", "http://h", 0, tier("s"), mode(config.BatchOffpeak)),
		backend("base2", "http://h", 5, local),
		backend("base1", "http://h", 1, mode(config.BatchBoth)),
		backend("base0", "http://h", 5, mode(config.BatchProvider)),
		backend("large", "http://h", 0, tier("xl"), local),
		backend("huge", "http://h", 0, tier("xxl")),
		backend("eyes", "http://h", 0, caps(config.CapVision)),
		backend("nokey", "http://h", 0),
	)
	delete(l.Tokens, "nokey")
	c := testPool(t, PoolOptions{}).Snapshot(l)
	for _, tc := range []struct {
		name string
		r    Requirement
		want string
	}{
		{"no tier: priority then name", Requirement{Capability: "chat"}, "huge large small base1 base0 base2"},
		{"base: up, then down", Requirement{Capability: "chat", Tier: "base"}, "base1 base0 base2 large huge small"},
		{"xl: up, then down from the top", Requirement{Capability: "chat", Tier: "xl"}, "large huge base1 base0 base2 small"},
		{"s", Requirement{Capability: "chat", Tier: "s"}, "small base1 base0 base2 large huge"},
		{"xxl", Requirement{Capability: "chat", Tier: "xxl"}, "huge large base1 base0 base2 small"},
		{"capability", Requirement{Capability: "vision"}, "eyes"},
		{"local only", Requirement{Capability: "chat", Tier: "base", LocalOnly: true}, "base2 large"},
		{"pin goes first", Requirement{Capability: "chat", Tier: "base", PinModel: "model-small"}, "small base1 base0 base2 large huge"},
		{"lora goes before priority, after tier", Requirement{Capability: "chat", Tier: "base", LoRA: "soft"}, "base2 base1 base0 large huge small"},
		{"lora on a worse tier", Requirement{Capability: "chat", Tier: "xl", LoRA: "soft"}, "large huge base2 base1 base0 small"},
		{"lora fail", Requirement{Capability: "chat", Tier: "xl", LoRA: "hard"}, "base2"},
		{"unknown lora", Requirement{Capability: "chat", LoRA: "nope"}, ""},
		{"provider batch", Requirement{Capability: "chat", BatchMode: config.BatchProvider}, "base1 base0"},
		{"offpeak batch", Requirement{Capability: "chat", BatchMode: config.BatchOffpeak}, "small base1"},
		{"allow", Requirement{Capability: "chat", Allow: func(b *config.Backend) bool { return b.Tier == "xxl" }}, "huge"},
	} {
		if got := names(c.Candidates(tc.r)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRequestOnTheWire(t *testing.T) {
	a := serve(t, answer(200, okBody))
	c := client(t, PoolOptions{}, backend("a", a.URL, 0))
	r := must(t, c, chat())
	h, path, body := a.last()
	if path != "/v1/chat/completions" || body["model"] != "model-a" || r.Model != "model-a" || r.Backend.Name != "a" || string(r.Body) != okBody || r.Status != 200 {
		t.Fatalf("path %s body %v result %+v", path, body, r)
	}
	if h.Get("Authorization") != "Bearer "+secret || h.Get("User-Agent") != "topology-gateway" || h.Get("Accept-Encoding") != "identity" {
		t.Fatalf("headers: %v", h)
	}
	for k := range h {
		switch k {
		case "Authorization", "User-Agent", "Accept", "Accept-Encoding", "Content-Type", "Content-Length":
		default:
			t.Errorf("unexpected header %s", k)
		}
	}
}

func TestPaths(t *testing.T) {
	a := serve(t, answer(200, `{}`))
	c := client(t, PoolOptions{}, backend("a", a.URL, 0, func(b *config.Backend) {
		b.Capabilities = []string{"chat", "vision", "diffusion", "embeddings", "decision", "batch"}
		b.Models.Vision, b.Models.Decision = "eyes", "judge"
		b.Decision.Endpoint = "/judge"
		b.Batch.Mode = config.BatchProvider
	}))
	for _, tc := range []struct {
		r                 Requirement
		path, want, model string
	}{
		{Requirement{Capability: "vision"}, "", "/v1/chat/completions", "eyes"},
		{Requirement{Capability: "diffusion"}, "", "/v1/images/generations", "auto"},
		{Requirement{Capability: "embeddings"}, "", "/v1/embeddings", "auto"},
		{Requirement{Capability: "decision"}, "", "/v1/judge", "judge"},
		{Requirement{Capability: "chat", BatchMode: config.BatchProvider}, "", "/v1/batches", "model-a"},
		{Requirement{Capability: "chat"}, "/batches/b1", "/v1/batches/b1", "model-a"},
	} {
		call := chat()
		call.Requirement, call.Path = tc.r, tc.path
		must(t, c, call)
		if _, path, body := a.last(); path != tc.want || body["model"] != tc.model {
			t.Errorf("%+v: %s %v", tc.r, path, body["model"])
		}
	}
	// A native batch body does not get a model it did not have, and a GET has no body.
	call := chat()
	call.Requirement.BatchMode = config.BatchProvider
	call.Build = func(*config.Backend, string) (map[string]any, error) {
		return map[string]any{"input_file_id": "f"}, nil
	}
	must(t, c, call)
	if _, _, body := a.last(); len(body) != 1 {
		t.Errorf("batch body: %v", body)
	}
	call.Build, call.Method, call.Path = nil, http.MethodGet, "/batches/b1"
	must(t, c, call)
	if h, _, body := a.last(); body != nil || h.Get("Content-Type") != "" {
		t.Errorf("GET sent %v %v", body, h)
	}
	for _, p := range []string{".evil.example/x", "@evil.example/x", "/batches/../../admin", "/batches/%2e%2e/x", "/a b\x00"} {
		hits := a.hits.Load()
		call.Path = p
		_, err := c.Do(context.Background(), call)
		wantErr(t, err, 500, "internal_error")
		if a.hits.Load() != hits {
			t.Errorf("%q was sent", p)
		}
	}
}

func TestDiffusionDefaults(t *testing.T) {
	a := serve(t, answer(200, `{"data":[]}`))
	c := client(t, PoolOptions{}, backend("a", a.URL, 0, func(b *config.Backend) { b.Capabilities = []string{"diffusion"}; b.Models.Diffusion = "paint" }))
	for _, tc := range []struct{ in, want string }{
		{`{"prompt":"p"}`, `{"model":"paint","prompt":"p","size":"1024x1024"}`},
		{`{"size":"512x512","steps":12}`, `{"model":"paint","size":"512x512","steps":12}`},
		{`{"size":null,"steps":500,"num_inference_steps":29}`, `{"model":"paint","num_inference_steps":28,"size":"1024x1024","steps":28}`},
		{`{"size":"","steps":1e999,"num_inference_steps":"400"}`, `{"model":"paint","num_inference_steps":28,"size":"1024x1024","steps":28}`},
		{`{"steps":99999999999999999999}`, `{"model":"paint","size":"1024x1024","steps":28}`},
	} {
		in, _ := oai.DecodeObject([]byte(tc.in))
		before := string(oai.Encode(in))
		must(t, c, Call{Requirement: Requirement{Capability: "diffusion"}, Build: func(*config.Backend, string) (map[string]any, error) { return in, nil }})
		if _, _, body := a.last(); string(oai.Encode(body)) != tc.want {
			t.Errorf("%s: sent %s", tc.in, oai.Encode(body))
		}
		if string(oai.Encode(in)) != before {
			t.Error("the map of the caller was modified")
		}
	}
}

func TestFailover(t *testing.T) {
	closed := serve(t, answer(200, okBody))
	closed.Close()
	for _, tc := range []struct {
		name    string
		h       http.HandlerFunc // nil = nobody listens
		outcome string
		counted bool // for the breaker
	}{
		{"connection refused", nil, "network", true},
		{"connection reset", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "network", true},
		{"body cut short", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "500")
			_, _ = io.WriteString(w, `{"a":1}`)
		}, "network", true},
		{"no headers", hang, "timeout", true},
		{"no body", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"a":`)
			w.(http.Flusher).Flush()
			hang(w, r)
		}, "timeout", true},
		{"500", answer(500, `{}`), "http_5xx", true},
		{"503", answer(503, `{}`), "http_5xx", true},
		{"429", answer(429, `{}`), "rate_limited", true},
		{"408", answer(408, `{}`), "timeout", true},
		{"404", answer(404, `{}`), "not_found", false},
		{"401", answer(401, `{}`), "auth", false},
		{"403", answer(403, `{}`), "auth", false},
		{"304", answer(304, ``), "invalid_response", false},
		{"HTML", answer(200, `<html>login</html>`), "invalid_response", false},
		{"empty", answer(200, ``), "invalid_response", false},
		{"204", answer(204, ``), "invalid_response", false},
		{"not an object", answer(200, `"ok"`), "invalid_response", false},
		{"truncated JSON", answer(200, `{"a":1`), "invalid_response", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := closed.URL
			if tc.h != nil {
				url = serve(t, tc.h).URL
			}
			good := serve(t, answer(200, okBody))
			c := client(t, PoolOptions{Timeout: func(b *config.Backend, _ string) time.Duration {
				if b.Name == "bad" {
					return 400 * time.Millisecond
				}
				return 10 * time.Second
			}}, backend("bad", url, 0), backend("good", good.URL, 1))
			r := must(t, c, chat())
			if got := outcomes(r); got != "bad:"+tc.outcome+" good:ok" || r.Backend.Name != "good" || r.Model != "model-good" {
				t.Fatalf("%s from %s", got, r.Backend.Name)
			}
			if _, _, body := good.last(); body["model"] != "model-good" {
				t.Errorf("model %v", body["model"])
			}
			s := breakerOf(c, "bad")
			if (s.ConsecutiveFailures == 1) != tc.counted || (s.Failures == 1) != tc.counted || s.Requests != 1 {
				t.Errorf("breaker: %+v", s)
			}
		})
	}
}

func TestExhausted(t *testing.T) {
	slow, bad := serve(t, hang), serve(t, answer(500, `{}`))
	o := PoolOptions{Timeout: func(b *config.Backend, _ string) time.Duration {
		if b.BaseURL == bad.URL+"/v1" {
			return 10 * time.Second
		}
		return 50 * time.Millisecond
	}}
	r, err := client(t, o, backend("a", slow.URL, 0), backend("b", slow.URL, 1)).Do(context.Background(), chat())
	wantErr(t, err, 504, "upstream_timeout")
	if outcomes(r) != "a:timeout b:timeout" {
		t.Error(outcomes(r))
	}
	_, err = client(t, o, backend("a", slow.URL, 0), backend("b", bad.URL, 1)).Do(context.Background(), chat())
	wantErr(t, err, 502, "upstream_failed")
	call := chat()
	call.Requirement.Capability = config.CapVision
	r, err = client(t, o, backend("a", slow.URL, 0)).Do(context.Background(), call)
	wantErr(t, err, 503, "no_backend_available")
	if r == nil {
		t.Error("nil result")
	}
}

func TestClientErrorsDoNotFailOver(t *testing.T) {
	for _, tc := range []struct{ ctype, body, want string }{
		{"application/json", `{"error":{"message":"bad tools"}}`, `{"error":{"message":"bad tools"}}`},
		{"text/plain; charset=utf-8", "context too long\n", `"message":"context too long"`},
		{"text/html", "<h1>nope</h1>", "the backend rejected the request"},
		{"application/json", `{"error":{"message":"key ` + secret + ` is bad"}}`, "the backend rejected the request"},
		{"text/plain", "key " + secret, "the backend rejected the request"},
	} {
		for _, status := range []int{400, 402, 413, 422} {
			a := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, tc.body)
			})
			b := serve(t, answer(200, okBody))
			c := client(t, PoolOptions{}, backend("a", a.URL, 0), backend("b", b.URL, 1))
			for _, call := range []Call{chat(), streaming()} {
				r := must(t, c, call)
				if r.Status != status || r.Stream != nil || !strings.Contains(string(r.Body), tc.want) || !json.Valid(r.Body) || strings.Contains(string(r.Body), secret) || b.hits.Load() != 0 {
					t.Errorf("%d %s: %d %s", status, tc.body, r.Status, r.Body)
				}
			}
			if s := breakerOf(c, "a"); s.Failures != 0 {
				t.Errorf("counted: %+v", s)
			}
		}
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	target := serve(t, answer(200, okBody))
	for _, status := range []int{301, 302, 303, 307, 308} {
		a := serve(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal?api_key=x", status)
		})
		c := client(t, PoolOptions{}, backend("a", a.URL, 0))
		for _, call := range []Call{chat(), streaming()} {
			r, err := c.Do(context.Background(), call)
			wantErr(t, err, 502, "upstream_failed")
			if outcomes(r) != "a:invalid_response" || r.Attempts[0].Status != status {
				t.Errorf("%+v", r.Attempts)
			}
		}
		if _, err := c.Embedder(&c.cfg.Backends[0]).Embed(context.Background(), []string{"x"}); err == nil {
			t.Error("embeddings followed a redirect")
		}
	}
	if h, _, _ := target.last(); target.hits.Load() != 0 || h != nil {
		t.Fatalf("the target got %d calls", target.hits.Load())
	}
}

func TestMissingTokenIsNeverCalled(t *testing.T) {
	a := serve(t, answer(200, okBody))
	for _, tok := range []string{"", "bad\ntoken"} {
		l := loaded(nil, backend("a", a.URL, 0))
		l.Tokens["a"] = tok
		c := testPool(t, PoolOptions{}).Snapshot(l)
		_, err := c.Do(context.Background(), chat())
		wantErr(t, err, 503, "no_backend_available")
		_, err = c.Embedder(&l.Config.Backends[0]).Embed(context.Background(), []string{"x"})
		wantErr(t, err, 503, "no_backend_available")
		if c.Status()[0].CredentialReady {
			t.Error("credential reported as ready")
		}
	}
	if a.hits.Load() != 0 {
		t.Fatal("called without a token")
	}
}

func TestPassthrough(t *testing.T) {
	status := 200
	a := serve(t, func(w http.ResponseWriter, r *http.Request) { answer(status, okBody)(w, r) })
	b := serve(t, answer(200, okBody))
	pass := func(b *config.Backend) { b.Auth = config.AuthPassthrough }
	c := client(t, PoolOptions{}, backend("a", a.URL, 0, pass), backend("b", b.URL, 1))
	call := chat()
	call.ClientAuth = "Bearer client-key"
	must(t, c, call)
	if h, _, _ := a.last(); h.Get("Authorization") != "Bearer client-key" {
		t.Fatal(h)
	}
	for _, status = range []int{401, 403} {
		if r := must(t, c, call); r.Status != status || b.hits.Load() != 0 {
			t.Fatalf("a refused client credential must go back to the client: %s", outcomes(r))
		}
	}
	status = 500
	if r := must(t, c, call); r.Backend.Name != "b" {
		t.Fatal(outcomes(r))
	}
	if h, _, _ := b.last(); h.Get("Authorization") != "Bearer "+secret {
		t.Fatal("the client credential reached a backend with its own token")
	}
	call.ClientAuth = "Bearer x\r\nX-Evil: 1"
	_, err := c.Do(context.Background(), call)
	wantErr(t, err, 400, "invalid_request")
	if s := breakerOf(c, "a"); s.Failures != 1 {
		t.Errorf("%+v", s)
	}
}

func TestAuthNoneSendsNoCredential(t *testing.T) {
	a := serve(t, answer(200, okBody))
	c := client(t, PoolOptions{}, backend("a", a.URL, 0, func(b *config.Backend) { b.Auth = config.AuthNone }))
	call := chat()
	call.ClientAuth = "Bearer client-key"
	must(t, c, call)
	if h, _, _ := a.last(); h.Get("Authorization") != "" {
		t.Fatal(h)
	}
}

func TestResponseCap(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		a := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			if chunked {
				w.(http.Flusher).Flush()
			}
			_, _ = io.WriteString(w, `{"a":"`+strings.Repeat("x", 1000)+`"}`)
		})
		r, err := client(t, PoolOptions{MaxResponseBytes: 1000}, backend("a", a.URL, 0)).Do(context.Background(), chat())
		wantErr(t, err, 502, "upstream_failed")
		if outcomes(r) != "a:invalid_response" {
			t.Error(outcomes(r))
		}
		must(t, client(t, PoolOptions{MaxResponseBytes: 1008}, backend("a", a.URL, 0)), chat())
	}
}

func TestLoRA(t *testing.T) {
	rejected := 400
	home := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Adapter") != "" || r.Header.Get("X-Reject") != "" {
			answer(rejected, `{"error":{"message":"unknown adapter"}}`)(w, r)
			return
		}
		answer(200, okBody)(w, r)
	})
	other := serve(t, answer(200, okBody))
	l := loaded([]config.LoRA{
		{Name: "header", Backend: "home", AdapterName: "legal-v2"},
		{Name: "model", Backend: "home", AdapterName: "base:legal", InjectionMode: "model-name"},
		{Name: "gone", Backend: "home", AdapterName: "x", HeaderName: "X-Adapter"},
		{Name: "gone-hard", Backend: "home", AdapterName: "x", HeaderName: "X-Adapter", Fallback: "fail"},
		{Name: "evil", Backend: "home", AdapterName: "stolen", HeaderName: "Authorization"},
		{Name: "broken", Backend: "home", AdapterName: "x", HeaderName: "X Y"},
	}, backend("home", home.URL, 5), backend("other", other.URL, 0))
	c := testPool(t, PoolOptions{}).Snapshot(l)
	do := func(name string) (*Result, error) {
		call := chat()
		call.Requirement.LoRA = name
		return c.Do(context.Background(), call)
	}
	r, err := do("header")
	if h, _, body := home.last(); err != nil || h.Get("X-LoRA-Adapter") != "legal-v2" || body["model"] != "model-home" || r.LoRA != "header" || r.LoRAFallback {
		t.Fatalf("%v %v %v %+v", err, h, body, r)
	}
	r, err = do("model")
	if h, _, body := home.last(); err != nil || h.Get("X-LoRA-Adapter") != "" || body["model"] != "base:legal" || r.Model != "base:legal" {
		t.Fatalf("%v %v %v %+v", err, h, body, r)
	}
	for _, rejected = range []int{400, 404} {
		r, err = do("gone")
		if h, _, _ := home.last(); err != nil || h.Get("X-Adapter") != "" || !r.LoRAFallback || r.Backend.Name != "home" || len(r.Attempts) != 2 {
			t.Fatalf("%v %v %+v", err, h, r)
		}
		r, err = do("gone-hard")
		wantErr(t, err, 502, "lora_adapter_unavailable")
		if len(r.Attempts) != 1 {
			t.Error(outcomes(r))
		}
	}
	if _, err = do("evil"); err != nil {
		t.Fatal(err)
	}
	if h, _, _ := home.last(); h.Get("Authorization") != "Bearer "+secret {
		t.Fatal("the adapter header replaced the credential")
	}
	_, err = do("broken")
	wantErr(t, err, 502, "lora_adapter_unavailable")
	_, err = do("unknown")
	wantErr(t, err, 502, "lora_adapter_unavailable")
	if other.hits.Load() != 0 {
		t.Error("another backend was called")
	}
	// The home backend fails altogether: base-model goes elsewhere without the adapter, fail does not.
	home.Close()
	r, err = do("header")
	if h, _, _ := other.last(); err != nil || r.Backend.Name != "other" || !r.LoRAFallback || h.Get("X-LoRA-Adapter") != "" {
		t.Fatalf("%v %+v", err, r)
	}
	n := other.hits.Load()
	_, err = do("gone-hard")
	wantErr(t, err, 502, "upstream_failed")
	call := chat()
	call.Requirement.LoRA, call.Requirement.LocalOnly = "gone-hard", true
	_, err = c.Do(context.Background(), call)
	wantErr(t, err, 502, "lora_adapter_unavailable")
	if other.hits.Load() != n {
		t.Error("policy fail reached another backend")
	}
}

func TestBuildErrors(t *testing.T) {
	a := serve(t, answer(200, okBody))
	c := client(t, PoolOptions{}, backend("a", a.URL, 0))
	call := chat()
	call.Build = func(*config.Backend, string) (map[string]any, error) { return nil, errors.New("private prompt") }
	_, err := c.Do(context.Background(), call)
	wantErr(t, err, 500, "internal_error")
	call.Build = func(*config.Backend, string) (map[string]any, error) {
		return nil, &oai.Error{Status: 402, Code: "block_cost"}
	}
	_, err = c.Do(context.Background(), call)
	wantErr(t, err, 402, "block_cost")
	call.Build = func(*config.Backend, string) (map[string]any, error) { return map[string]any{"x": func() {}}, nil }
	_, err = c.Do(context.Background(), call)
	wantErr(t, err, 500, "internal_error")
	if a.hits.Load() != 0 || breakerOf(c, "a").Requests != 0 {
		t.Error("something was sent")
	}
}

func TestBreaker(t *testing.T) {
	var mu sync.Mutex
	status, entered, gate := 500, make(chan struct{}, 1), make(chan struct{})
	set := func(s int) { mu.Lock(); status = s; mu.Unlock() }
	a := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		s := status
		mu.Unlock()
		if s == 0 { // blocks until the test says so
			entered <- struct{}{}
			<-gate
			s = 200
		}
		answer(s, okBody)(w, r)
	})
	ck := newClock()
	var trans []string
	var c *Client
	c = client(t, PoolOptions{Now: ck.now, OnBreaker: func(b, from, to string) {
		_ = c.Status() // must not deadlock
		mu.Lock()
		defer mu.Unlock()
		trans = append(trans, b+" "+from+">"+to)
	}}, backend("a", a.URL, 0, func(b *config.Backend) { b.Breaker = config.Breaker{FailureThreshold: 3, OpenDurationSeconds: 30} }))
	do := func() (*Result, error) { return c.Do(context.Background(), chat()) }

	_, _ = do()
	_, _ = do()
	set(400) // a client error ends the streak
	_, _ = do()
	set(500)
	for range 3 {
		if breakerOf(c, "a").Breaker != StateClosed {
			t.Fatal("opened too early")
		}
		_, _ = do()
	}
	s := breakerOf(c, "a")
	if s.Breaker != StateOpen || s.OpenUntil == nil || !s.OpenUntil.Equal(ck.now().Add(30*time.Second)) || s.ConsecutiveFailures != 3 || s.Failures != 5 || s.Requests != 6 {
		t.Fatalf("%+v", s)
	}
	hits := a.hits.Load()
	ck.add(9500 * time.Millisecond)
	r, err := do()
	e := wantErr(t, err, 503, "backends_unavailable")
	if e.Extra["retry_after"] != 21 || a.hits.Load() != hits || outcomes(r) != "a:breaker_open" {
		t.Fatalf("%v %s", e.Extra, outcomes(r))
	}

	// The failed probe opens it again at once.
	ck.add(21 * time.Second)
	if s = breakerOf(c, "a"); s.Breaker != StateHalfOpen || s.OpenUntil != nil {
		t.Fatalf("%+v", s)
	}
	_, err = do()
	wantErr(t, err, 502, "upstream_failed")
	_, err = do()
	wantErr(t, err, 503, "backends_unavailable")
	if a.hits.Load() != hits+1 {
		t.Fatal("more than the probe went through")
	}

	// A probe in flight keeps everybody else out; its success closes the circuit.
	ck.add(30 * time.Second)
	set(0)
	probe := make(chan error, 1)
	go func() { _, err := do(); probe <- err }()
	<-entered
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := do(); err == nil || err.(*oai.Error).Code != "backends_unavailable" {
				t.Error("a second call went through:", err)
			}
		})
	}
	wg.Wait()
	close(gate)
	if err := <-probe; err != nil || a.hits.Load() != hits+2 {
		t.Fatal(err)
	}
	set(200)
	if _, err = do(); err != nil || breakerOf(c, "a").Breaker != StateClosed {
		t.Fatal(err)
	}
	want := "a closed>open a open>half-open a half-open>open a open>half-open a half-open>closed"
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(trans, " "); got != want {
		t.Errorf("transitions: %s", got)
	}
}

func TestBreakerIgnoresOldResultsAndReleasesTheProbe(t *testing.T) {
	ck, cfg := newClock(), config.Breaker{FailureThreshold: 1, OpenDurationSeconds: 10}
	b := newBreaker("a", ck.now, nil)
	old, _ := b.acquire()
	older, _ := b.acquire()
	bad, _ := b.acquire()
	b.done(bad, failure, cfg)
	ck.add(5 * time.Second)
	b.done(old, success, cfg)
	b.done(older, failure, cfg)
	if s := b.status(); s.Breaker != StateOpen || !s.OpenUntil.Equal(ck.now().Add(5*time.Second)) || s.ConsecutiveFailures != 1 || s.Failures != 2 {
		t.Fatalf("a call from before changed the open circuit: %+v", s)
	}
	ck.add(5 * time.Second)
	p, ok := b.acquire()
	if _, second := b.acquire(); !ok || second {
		t.Fatal("want exactly one probe")
	}
	b.done(p, neutral, cfg) // the client of the probe went away
	if p, ok = b.acquire(); !ok {
		t.Fatal("the probe slot leaked")
	}
	b.done(p, success, cfg)
	if s := b.status(); s.Breaker != StateClosed || s.ConsecutiveFailures != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestOpenBreakerIsSkipped(t *testing.T) {
	bad, good := serve(t, answer(500, `{}`)), serve(t, answer(200, okBody))
	c := client(t, PoolOptions{}, backend("bad", bad.URL, 0, func(b *config.Backend) { b.Breaker.FailureThreshold = 1 }), backend("good", good.URL, 1))
	must(t, c, chat())
	if r := must(t, c, chat()); outcomes(r) != "bad:breaker_open good:ok" || bad.hits.Load() != 1 {
		t.Fatal(outcomes(r))
	}
}

func TestSnapshotKeepsAndDropsBreakers(t *testing.T) {
	bad := serve(t, answer(500, `{}`))
	var got []string
	p := testPool(t, PoolOptions{OnBreaker: func(b, from, to string) { got = append(got, b+":"+to) }})
	one := func(b *config.Backend) { b.Breaker.FailureThreshold = 1 }
	c1 := p.Snapshot(loaded(nil, backend("a", bad.URL, 0, one)))
	_, _ = c1.Do(context.Background(), chat())
	c2 := p.Snapshot(loaded(nil, backend("a", bad.URL, 0), backend("b", bad.URL, 1)))
	if breakerOf(c2, "a").Breaker != StateOpen {
		t.Fatal("the reload closed the circuit")
	}
	c3 := p.Snapshot(loaded(nil, backend("a", bad.URL+"/other", 0)))
	if breakerOf(c3, "a").Breaker != StateClosed || len(p.breakers) != 1 {
		t.Fatal("a new URL must start with a closed circuit")
	}
	for range 5 { // the old snapshot keeps working, silently
		_, _ = c1.Do(context.Background(), chat())
	}
	if s := strings.Join(got, " "); s != "a:open a:closed" {
		t.Error(s)
	}
}

func TestClientCancelDoesNotCount(t *testing.T) {
	for _, call := range []Call{chat(), streaming()} {
		entered, left := make(chan struct{}, 1), make(chan struct{}, 1)
		a := serve(t, func(_ http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-r.Context().Done()
			left <- struct{}{}
		})
		b := serve(t, answer(200, okBody))
		c := client(t, PoolOptions{}, backend("a", a.URL, 0), backend("b", b.URL, 1))
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-entered; cancel() }()
		r, err := c.Do(ctx, call)
		wantErr(t, err, 499, "client_closed_request")
		select {
		case <-left:
		case <-time.After(5 * time.Second):
			t.Fatal("the upstream connection stayed open")
		}
		if s := breakerOf(c, "a"); s.Failures != 0 || outcomes(r) != "a:canceled" || b.hits.Load() != 0 {
			t.Fatalf("%+v %s", s, outcomes(r))
		}
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
		_, err = c.Do(ctx, call)
		cancel()
		wantErr(t, err, 504, "upstream_timeout")
		if s := breakerOf(c, "a"); s.Failures != 0 {
			t.Fatal("the deadline of the caller was counted")
		}
	}
}

func TestDefaults(t *testing.T) {
	tr := NewPool(PoolOptions{}).http.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout != 0 || !tr.ForceAttemptHTTP2 || tr.Proxy == nil || tr.MaxIdleConnsPerHost < 16 || tr.IdleConnTimeout == 0 || tr.MaxIdleConns == 0 {
		t.Errorf("transport: %+v", tr)
	}
	b := config.Backend{TimeoutSeconds: 40, Decision: config.Decision{TimeoutSeconds: 7}}
	if configuredTimeout(&b, "chat") != 40*time.Second || configuredTimeout(&b, "decision") != 7*time.Second || configuredTimeout(&config.Backend{}, "chat") != time.Minute {
		t.Error("timeouts")
	}
}

func TestConcurrentUseAndReload(t *testing.T) {
	a, b := serve(t, answer(500, `{}`)), serve(t, sse(chunk("x"), finish, done))
	p := testPool(t, PoolOptions{OnBreaker: func(string, string, string) {}})
	cfg := func() *config.Loaded { return loaded(nil, backend("a", a.URL, 0), backend("b", b.URL, 1)) }
	c := p.Snapshot(cfg())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				r, err := c.Do(context.Background(), streaming())
				if err != nil {
					t.Error(err)
					return
				}
				if txt, err := drain(r.Stream); txt != "x" || err != io.EOF {
					t.Error(txt, err)
				}
				_ = r.Stream.Close()
				p.Snapshot(cfg()).Status()
			}
		})
	}
	wg.Wait()
}

func TestNoGoroutineLeak(t *testing.T) {
	ok := serve(t, sse(chunk("x"), finish, done))
	stall := serve(t, func(w http.ResponseWriter, r *http.Request) { sse(chunk("x"))(w, r); hang(w, r) })
	cut := serve(t, sse(chunk("x")))
	slow := serve(t, hang)
	p := testPool(t, PoolOptions{Timeout: short(50 * time.Millisecond)})
	run := func(u *upstreamServer, read bool) {
		c := p.Snapshot(loaded(nil, backend("a", u.URL, 0)))
		r, err := c.Do(context.Background(), streaming())
		if err != nil {
			return
		}
		if read {
			_, _ = drain(r.Stream)
			return // no Close: the end of the stream releases it
		}
		_ = r.Stream.Close()
	}
	before := runtime.NumGoroutine()
	for range 5 {
		run(ok, true)
		run(ok, false)
		run(stall, true)
		run(stall, false)
		run(cut, true)
		run(slow, true)
	}
	eventually(t, "goroutines are released", func() bool {
		p.CloseIdleConnections()
		return runtime.NumGoroutine() <= before+2
	})
}

// The exhausted quota of one client must not open the circuit for the others.
func TestPassthroughQuotaIsNotABackendFailure(t *testing.T) {
	for auth, want := range map[string]string{config.AuthPassthrough: StateClosed, config.AuthSecret: StateOpen} {
		a := serve(t, answer(429, `{"error":{"message":"quota"}}`))
		c := client(t, PoolOptions{}, backend("a", a.URL, 1, func(b *config.Backend) { b.Auth = auth }))
		for range 5 {
			_, _ = c.Do(context.Background(), Call{Requirement: Requirement{Capability: config.CapChat}, ClientAuth: "Bearer x"})
		}
		if got := c.Status()[0].Breaker; got != want {
			t.Errorf("%s: breaker %s, want %s", auth, got, want)
		}
	}
}

// A provider key belongs to one provider: neither a failover nor the fan-out of the caller may show it to another one.
func TestPassthroughCredentialStaysWithOneOrigin(t *testing.T) {
	const key = "Bearer client-key"
	a, b, own := serve(t, answer(503, `{}`)), serve(t, answer(200, okBody)), serve(t, answer(200, okBody))
	pass := func(b *config.Backend) { b.Auth = config.AuthPassthrough }
	c := client(t, PoolOptions{}, backend("a", a.URL, 0, pass), backend("a2", a.URL+"/other", 1, pass), backend("b", b.URL, 2, pass, func(b *config.Backend) {
		b.Tier, b.Capabilities = config.TierXL, append(b.Capabilities, config.CapEmbeddings)
	}), backend("own", own.URL, 3))
	call := chat()
	call.ClientAuth, call.Requirement.Tier = key, config.TierXL
	if got := names(c.Candidates(call.Requirement)); got != "a a2 own" {
		t.Errorf("candidates: %s", got)
	}
	if r := must(t, c, call); outcomes(r) != "a:http_5xx a2:http_5xx own:ok" || a.hits.Load() != 2 {
		t.Errorf("%s", outcomes(r))
	}
	if h, _, _ := b.last(); h != nil {
		t.Errorf("another provider was called with %q", h.Get("Authorization"))
	}
	for name, want := range map[string]bool{"a": true, "a2": true, "b": false, "own": true} {
		if breakerOf(c, name).CredentialReady != want {
			t.Errorf("%s: credentialReady is not %v", name, want)
		}
	}
	// Embeddings never carry the credential of a client, so they do not need the right to it.
	_, _ = c.Embedder(c.cfg.Backend("b")).Embed(context.Background(), []string{"x"})
	if h, _, _ := b.last(); h == nil || h.Get("Authorization") != "" {
		t.Errorf("embeddings: %v", h)
	}
}

// Encoders escape the characters of ordinary base64 tokens, and proxies pack the JSON they got into a string.
func TestEchoedCredentialIsReplaced(t *testing.T) {
	const token = "tok/en+with/slashes+AbC="
	slashes := strings.ReplaceAll(token, "/", `\/`)
	unicode := strings.NewReplacer("/", `\/`, "+", `\u002B`, "=", `\u003d`).Replace(token)
	nested := strings.Trim(string(oai.Encode(string(oai.Encode(map[string]any{"message": token})))), `"`)
	nested = strings.ReplaceAll(nested, "/", `\\/`)
	const normal = `{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`
	for form, cred := range map[string]string{"as is": token, "slashes": slashes, "unicode": unicode, "nested": nested} {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			sse    bool
		}{
			{"400", 400, `{"error":{"message":"headers: Bearer ` + cred + `"}}`, false},
			{"400 as text", 400, "headers: Bearer " + cred, false},
			{"400 in a key", 400, `{"detail":{"` + cred + `":1}}`, false},
			{"200", 502, `{"error":{"message":"` + cred + `"}}`, false},
			{"200 with choices", 502, `{"choices":[{"index":0,"error":{"message":"` + cred + `"}}]}`, false},
			{"first event", 400, `data: {"error":{"code":400,"message":"` + cred + `"}}`, true},
			{"later event", 200, "data: " + normal + "\n\n" + `data: {"error":{"code":502,"message":"` + cred + `"}}`, true},
			{"later event with choices", 200, "data: " + normal + "\n\n" + `data: {"error":{"message":"` + cred + `"},"choices":[{"index":0,"delta":{},"finish_reason":"error"}]}`, true},
			{"event of a failed choice", 200, `data: {"choices":[{"index":0,"delta":{"content":""},"error":{"message":"` + cred + `"}}]}`, true},
			{"event that is not JSON", 200, "data: " + normal + "\n\ndata: upstream said " + cred, true},
		} {
			a := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.sse {
					sse(tc.body+"\n\n", done)(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			l := loaded(nil, backend("a", a.URL, 0))
			l.Tokens["a"] = token
			call := chat()
			call.Stream = tc.sse
			r, err := testPool(t, PoolOptions{}).Snapshot(l).Do(context.Background(), call)
			var out []string
			if e, ok := errors.AsType[*oai.Error](err); ok {
				r.Status, out = e.Status, []string{string(oai.Encode(e.Body()))}
			} else if r.Stream == nil {
				out = append(out, string(r.Body))
			} else {
				for data, err := r.Stream.Next(); err == nil; data, err = r.Stream.Next() {
					out = append(out, string(data))
				}
			}
			last := out[len(out)-1]
			if got := strings.Join(out, "\n"); r.Status != tc.status || strings.Contains(got, cred) || strings.Contains(got, token) || !strings.Contains(last, `{"error":{`) || !json.Valid([]byte(last)) {
				t.Errorf("%s, %s: %d %s", tc.name, form, r.Status, got)
			}
		}
	}
}

// Proxies report errors in many forms. A real credential is not even part of an answer.
func TestEchoedCredentialInAnyForm(t *testing.T) {
	for token, bodies := range map[string][]string{
		secret: {`{"choices":[{"index":0,"delta":{"content":"%s"}}]}`, `{"id":"r1","choices":[],"detail":"bad key %s"}`},
		"token": {`"proxy error, headers: Bearer %s"`, `[{"error":{"code":401,"message":"bad key %s"}}]`, `{"object":"error","message":"bad key %s","code":401}`,
			`{"detail":"bad key %s"}`, `{"success":false,"errors":[{"message":"bad key %s"}],"choices":null}`, `{"choices":"bad key %s"}`, `{"code":401,"data":"bad key %s"}`},
	} {
		for _, body := range bodies {
			body = fmt.Sprintf(body, token)
			for _, stream := range []bool{false, true} {
				h := answer(200, body)
				if stream {
					h = sse(chunk("a"), "data: "+body+"\n\n", chunk("b"), done)
				}
				l := loaded(nil, backend("a", serve(t, h).URL, 0))
				l.Tokens["a"] = token
				c := testPool(t, PoolOptions{}).Snapshot(l)
				call := chat()
				call.Stream = stream
				r, err := c.Do(context.Background(), call)
				if stream {
					if err != nil {
						t.Fatal(err)
					}
					_, _ = r.Stream.Next()
					data, err := r.Stream.Next()
					if err != nil || strings.Contains(string(data), token) || embeddedError(data) != 502 {
						t.Errorf("%s: %s %v", body, data, err)
					}
					if _, err = r.Stream.Next(); err != ErrBackend {
						t.Errorf("%s: %v after the error", body, err)
					}
				} else if wantErr(t, err, 502, "upstream_failed"); outcomes(r) != "a:invalid_response" {
					t.Errorf("%s: %s", body, outcomes(r))
				}
				// The credential may be that of a client, who must not be able to open the circuit for the others.
				if s := breakerOf(c, "a"); s.Failures != 0 {
					t.Errorf("%s: %+v", body, s)
				}
			}
		}
	}
}

func TestOrdinaryAnswersMayHoldADummyToken(t *testing.T) {
	for _, tc := range []struct {
		capability, body string
		stream           bool
	}{
		{config.CapChat, `{"choices":[{"index":0,"message":{"content":"a \"token\""},"finish_reason":"stop"}],"error":null}`, false},
		{config.CapChat, `{"choices":[{"index":0,"message":{"content":"a \"token\""},"finish_reason":"stop"}],"error":null}`, true},
		{config.CapChat, `{"choices":[{"index":0,"delta":{"content":"a token"},"error":{}}],"error":""}`, true},
		{config.CapChat, `{"choices":[],"usage":{"total_tokens":3}}`, true},
		{config.CapChat, `{"id":"x","usage":{"total_tokens":3}}`, true},
		{config.CapDecision, `{"answers":{"token":{"type":"noul","noul":0.9}},"error":{}}`, false},
		{config.CapDiffusion, `{"data":[{"revised_prompt":"a token"}]}`, false},
		{config.CapBatch, `{"id":"batch_1","status":"failed","error":null,"metadata":{"a":"token"}}`, false},
		{config.CapBatch, `{"object":"list","data":[{"id":"batch_1","metadata":{"a":"token"}}]}`, false},
	} {
		h := answer(200, tc.body)
		if tc.stream {
			h = sse("data: "+tc.body+"\n\n", done)
		}
		l := loaded(nil, backend("a", serve(t, h).URL, 0, func(b *config.Backend) { b.Capabilities = []string{tc.capability} }))
		l.Tokens["a"] = "token"
		r := must(t, testPool(t, PoolOptions{}).Snapshot(l), Call{Requirement: Requirement{Capability: tc.capability}, Stream: tc.stream})
		got := r.Body
		if tc.stream {
			got, _ = r.Stream.Next()
			if _, err := r.Stream.Next(); err != io.EOF {
				t.Errorf("%s: %v", tc.body, err)
			}
		}
		if string(got) != tc.body {
			t.Errorf("changed to %s", got)
		}
	}
}

// Aggregators answer 200 when the provider behind them fails.
func TestErrorInsteadOfAnAnswer(t *testing.T) {
	const dead = `"error":{"message":"engine died","code":502}`
	for _, tc := range []struct{ capability, bad, outcome string }{
		{config.CapChat, `{` + dead + `}`, "http_5xx"},
		{config.CapChat, `{"id":"x",` + dead + `,"choices":[]}`, "http_5xx"},
		{config.CapChat, `{"error":"model not found","status_code":404}`, "not_found"},
		{config.CapChat, `{"error":{"code":"rate_limit_exceeded"},"choices":null}`, "rate_limited"},
		{config.CapVision, `{"error":"engine died"}`, "http_5xx"},
		{config.CapDecision, `{"answers":{},` + dead + `}`, "http_5xx"},
		{config.CapDiffusion, `{"created":1,"data":[],` + dead + `}`, "http_5xx"},
		{config.CapBatch, `{` + dead + `}`, "http_5xx"},
		// An answer next to an error is worth more than the error.
		{config.CapChat, `{"choices":[{"index":0,"message":{"content":"half"}}],` + dead + `}`, ""},
		{config.CapDiffusion, `{"data":[{"url":"u"}],` + dead + `}`, ""},
		{config.CapBatch, `{"id":"batch_1","status":"failed",` + dead + `}`, ""},
	} {
		only := func(b *config.Backend) { b.Capabilities = []string{tc.capability} }
		bad, good := serve(t, answer(200, tc.bad)), serve(t, answer(200, okBody))
		c := client(t, PoolOptions{}, backend("bad", bad.URL, 0, only), backend("good", good.URL, 1, only))
		r := must(t, c, Call{Requirement: Requirement{Capability: tc.capability}})
		want := "bad:" + tc.outcome + " good:ok"
		if tc.outcome == "" {
			want = "bad:ok"
		}
		if outcomes(r) != want {
			t.Errorf("%s: %s, want %s", tc.bad, outcomes(r), want)
		}
	}
	const refused = `{"error":{"message":"too long","type":"invalid_request_error","code":"context_length_exceeded"}}`
	c := client(t, PoolOptions{}, backend("a", serve(t, answer(200, refused)).URL, 0))
	if r := must(t, c, chat()); r.Status != 400 || string(r.Body) != refused || breakerOf(c, "a").Failures != 0 {
		t.Errorf("%d %s", r.Status, r.Body)
	}
}
