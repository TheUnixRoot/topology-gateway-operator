package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func TestPassthroughCredentialStaysWithOneProvider(t *testing.T) {
	a, b := newMock(t, "a-provider"), newMock(t, "b-provider")
	ba, bb := backend(a, "chat", "batch"), backend(b, "chat", "batch")
	ba.Auth, bb.Auth, ba.Priority, bb.Priority = config.AuthPassthrough, config.AuthPassthrough, 1, 2
	r := start(t, func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, ba, bb)
	const cred = "Bearer key-issued-by-provider-a"
	r.get("/v1/batches", "Authorization", cred)
	a.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		oai.WriteJSON(w, 503, map[string]any{"error": "down"})
		return true
	})
	if res := r.post("/v1/chat/completions", chat("hello"), "Authorization", cred); res.status != 502 {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if n := len(a.seen("")); n != 2 {
		t.Errorf("the provider of the key got %d calls", n)
	}
	for _, c := range b.seen("") {
		t.Errorf("the other provider got %s with %q", c.path, c.header.Get("Authorization"))
	}
}

func TestEchoedTokenNeverReachesTheClient(t *testing.T) {
	const token = "tok/en+with/slashes+AbC="
	m := newMock(t, "p")
	r := start(t, nil, backend(m, "chat"))
	r.file("secrets/p", token)
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[int]int{200: 502, 400: 400} {
		m.on(func(w http.ResponseWriter, q *http.Request, _ map[string]any) bool {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":{"message":"headers: %s"}}`, strings.NewReplacer("/", `\/`, "+", `\u002B`).Replace(q.Header.Get("Authorization")))
			return true
		})
		if res := r.post("/v1/chat/completions", chat("hello")); res.status != want || strings.Contains(fmt.Sprint(res.json), token) {
			t.Errorf("%d %s", res.status, res.raw)
		}
	}
}

func TestErrorInsideAStream(t *testing.T) {
	bad, good := newMock(t, "first"), newMock(t, "second")
	b := backend(bad, "chat")
	b.Priority = 1
	r := start(t, nil, b, backend(good, "chat"))
	bad.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
		fmt.Fprintf(w, "data: {\"error\":{\"message\":\"engine died, key %s\",\"type\":\"InternalServerError\",\"code\":500}}\n\ndata: [DONE]\n\n", backendToken)
		return true
	})
	for i := range 6 {
		res := r.post("/v1/chat/completions", chat(fmt.Sprint("go ", i), "stream", true))
		contains(t, "stream", res.raw, secrets)
		if want := max(0, min(1, 3-i)); strings.Count(res.raw, `"error":`) != want || !strings.HasSuffix(res.raw, "data: [DONE]\n\n") {
			t.Errorf("stream %d, want %d error events:\n%s", i, want, res.raw)
		}
	}
	if n := len(bad.seen("/v1/chat")); n != 3 {
		t.Errorf("the backend that fails every stream got %d of 6 requests, want 3 (threshold of the breaker)", n)
	}
	if st := r.srv.metrics.Totals().Status; st["5xx"] != 3 || st["2xx"] != 3 {
		t.Errorf("status classes: %v", st)
	}
}

func streamOf(events ...string) func(http.ResponseWriter, *http.Request, map[string]any) bool {
	return func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
		return true
	}
}

func TestEchoedTokenInTheMiddleOfAStream(t *testing.T) {
	m := newMock(t, "p")
	r := start(t, nil, backend(m, "chat"))
	m.on(streamOf(`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`, fmt.Sprintf(`"proxy error, headers: Bearer %s"`, backendToken), "[DONE]"))
	res := r.post("/v1/chat/completions", chat("go", "stream", true))
	contains(t, "stream", res.raw, secrets)
	if strings.Count(res.raw, `"error":`) != 1 || !strings.HasSuffix(res.raw, "data: [DONE]\n\n") {
		t.Errorf("%s", res.raw)
	}
	if st := r.srv.metrics.Totals().Status; st["5xx"] != 1 {
		t.Errorf("status classes: %v", st)
	}
}

// Some servers send an empty error with every event.
func TestEmptyErrorFieldIsNotAFailure(t *testing.T) {
	for _, empty := range []string{"null", `""`, "{}", "[]", "false"} {
		m := newMock(t, "p")
		r := start(t, nil, backend(m, "chat"))
		half := `{"error":` + empty + `,"choices":[{"index":0,"delta":{"content":"half"},"finish_reason":null}]}`
		m.on(streamOf(half, `{"error":`+empty+`,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, `{"error":`+empty+`,"choices":[],"usage":{}}`, "[DONE]"))
		r.post("/v1/chat/completions", chat("go", "stream", true))
		if st := r.srv.metrics.Totals().Status; st["2xx"] != 1 {
			t.Errorf("error=%s: a complete stream is counted as %v", empty, st)
		}
		m.on(streamOf(half)) // the backend dies
		if res := r.post("/v1/chat/completions", chat("go on", "stream", true)); !strings.Contains(res.raw, "stream_interrupted") {
			t.Errorf("error=%s: a truncated answer ends like a complete one:\n%s", empty, res.raw)
		}
	}
}

// Like a 400, an error that the request caused says nothing about the health of the backend.
func TestRequestErrorsInsideAStreamDoNotOpenTheCircuit(t *testing.T) {
	const refused = `{"error":{"message":"Failed to call a function.","type":"invalid_request_error","code":"tool_use_failed","status_code":400}}`
	m := newMock(t, "p")
	r := start(t, nil, backend(m, "chat"))
	m.on(streamOf(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`, refused))
	for range 3 {
		r.post("/v1/chat/completions", chat("a request the model cannot serve", "stream", true))
	}
	m.on(nil)
	if res := r.post("/v1/chat/completions", chat("hello")); res.status != 200 {
		t.Errorf("one client took the backend down for everybody: %d %s", res.status, res.raw)
	}
	m.on(streamOf(refused))
	if res := r.post("/v1/chat/completions", chat("again", "stream", true)); res.status != 400 {
		t.Errorf("as the first event: %d %s", res.status, res.raw)
	}
}

func TestErrorInA200Answer(t *testing.T) {
	bad, good := newMock(t, "bad"), newMock(t, "good")
	b := backend(bad)
	b.Priority = 1
	r := start(t, nil, b, backend(good))
	bad.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		oai.WriteJSON(w, 200, map[string]any{"error": map[string]any{"message": "engine died", "code": 502}})
		return true
	})
	for i := range 4 {
		if res := r.post("/v1/chat/completions", chat(fmt.Sprint("go ", i))); res.json["choices"] == nil {
			t.Errorf("%d from %s: %s", res.status, res.header.Get("X-Topology-Backend"), res.raw)
		}
	}
	if n := len(bad.seen("/v1/chat")); n != 3 {
		t.Errorf("the dead backend got %d of 4 requests, want 3", n)
	}
	// Alone, it must not turn a stored task into a completed one that holds nothing but the error.
	r = start(t, nil, b)
	if o := execute(t, NewExecutor(r.srv), stored("chat", chat("work that can wait"), false)); o.Status < 400 || !o.Retry {
		t.Errorf("task: status %d, retry %v, result %s", o.Status, o.Retry, o.Body)
	}
}

// The background loop asks for the centroids again and again while they are missing.
func TestBrokenEmbeddingsKeepChatAlive(t *testing.T) {
	m := newMock(t, "cloud")
	m.on(func(w http.ResponseWriter, r *http.Request, _ map[string]any) bool {
		if r.URL.Path != "/v1/embeddings" {
			return false
		}
		http.Error(w, "embedding model crashed", http.StatusInternalServerError)
		return true
	})
	r := start(t, nil, backend(m, "chat", "embeddings"))
	for range 3 {
		_ = r.srv.snap.Load().router.Warm(context.Background())
	}
	if n := len(m.seen("/v1/embeddings")); n != 3 {
		t.Fatalf("%d calls to the embeddings endpoint", n)
	}
	if res := r.post("/v1/chat/completions", chat("The kubernetes cluster is down")); res.status != 200 {
		t.Errorf("chat is down because /embeddings fails: %d %s", res.status, res.raw)
	}
}

func TestHeadOnTheEventStreamReturns(t *testing.T) {
	r := start(t, nil, backend(newMock(t, "cloud"), "chat"))
	t.Cleanup(r.srv.bus.Close) // a handler that did not return would block the end of the test
	c := &http.Client{Timeout: 5 * time.Second}
	for _, p := range []string{"/api/v1/events/stream", "/healthz"} { // the second request reuses the connection
		res, err := c.Head(r.admin.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
}
