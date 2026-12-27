package gateway

// Regression tests for the findings of the adversarial reviews of v0.2 about costs and errors.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// priced makes one token cost 1 USD.
func priced(b config.Backend) config.Backend {
	b.Pricing = config.Pricing{InputPer1M: 1e6, OutputPer1M: 1e6}
	return b
}

// spent is the cost of a team at a backend, or -1 without a series.
func (r *rig) spent(team, backend string) float64 {
	for _, l := range strings.Split(grep(r.metrics(), "cost_usd_total{"), "\n") {
		if strings.Contains(l, `team="`+team+`"`) && strings.Contains(l, `backend="`+backend+`"`) {
			v, _ := strconv.ParseFloat(l[strings.LastIndex(l, " ")+1:], 64)
			return v
		}
	}
	return -1
}

// leave sends a request and gives up as soon as seen is closed, or at the first event of the answer without it.
func (r *rig) leave(path string, body map[string]any, seen <-chan struct{}, h ...string) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q, _ := http.NewRequestWithContext(ctx, "POST", r.data.URL+path, strings.NewReader(string(oai.Encode(body))))
	q.Header.Set(h[0], h[1])
	q.Header.Set("Content-Type", "application/json")
	if seen != nil {
		go func() { <-seen; time.Sleep(20 * time.Millisecond); cancel() }()
	}
	res, err := http.DefaultClient.Do(q)
	if err != nil {
		return
	}
	_, _ = io.ReadAtLeast(res.Body, make([]byte, 1000), 1)
	cancel()
	_ = res.Body.Close()
}

func (r *rig) settled(status string) {
	r.t.Helper()
	for i := 0; !strings.Contains(grep(r.metrics(), "requests_total{"), `code="`+status+`"`); i++ {
		if i > 500 {
			r.t.Fatalf("no request ended with %s", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var bigPrompt = strings.Repeat("some words ", 400) // 1100 tokens

func TestAnswersWithoutUsageAreCharged(t *testing.T) {
	for _, a := range agents {
		m := newMock(t, "cloud")
		text := strings.Repeat("abcd", 500)
		m.on(func(w writer, q *request, _ map[string]any) bool {
			switch q.URL.Path {
			case "/v1/responses":
				oai.WriteJSON(w, 200, obj{"id": "r", "object": "response", "status": "completed", "output": []any{obj{"type": "message", "role": "assistant", "content": []any{obj{"type": "output_text", "text": text}}}}})
			case "/v1/messages":
				oai.WriteJSON(w, 200, obj{"id": "m", "type": "message", "role": "assistant", "content": []any{obj{"type": "text", "text": text}}})
			case "/v1/chat/completions":
				oai.WriteJSON(w, 200, obj{"id": "c", "choices": []any{obj{"index": 0, "message": obj{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
			default:
				return false
			}
			return true
		})
		r, p := sso(t, teams(), nil, priced(agentBackend(m, a.upstream)))
		for i, path := range []string{a.path, "/v1/chat/completions"} {
			if path != a.path && a.upstream != path {
				continue
			}
			body := agentBody(path, bigPrompt)
			if path == "/v1/chat/completions" {
				body = chat(bigPrompt)
			}
			before := r.spent("platform-eng", "cloud")
			if res := r.post(path, body, bearer(p, "ana", "eng")...); res.status != 200 {
				t.Fatalf("%s: %d %s", a.name, res.status, res.raw)
			}
			if got := r.spent("platform-eng", "cloud") - before; got < 1100+500 || got > 1100+500+200 {
				t.Errorf("%s, %d: %v USD", a.name, i, got)
			}
		}
		if r.post(a.path, agentBody(a.path, bigPrompt)); r.spent("", "cloud") != -1 {
			t.Errorf("%s: somebody without a team was charged", a.name)
		}
	}
	// Without a team there is no estimate, as in V1.
	m := newMock(t, "cloud")
	m.on(func(w writer, q *request, _ map[string]any) bool {
		if q.URL.Path != "/v1/chat/completions" {
			return false
		}
		oai.WriteJSON(w, 200, obj{"choices": []any{obj{"index": 0, "message": obj{"content": "hi"}}}})
		return true
	})
	r := start(t, nil, priced(backend(m)))
	if r.post("/v1/chat/completions", chat("hi")); strings.Contains(r.metrics(), "cost_usd_total{") || strings.Contains(r.metrics(), "tokens_total{") {
		t.Errorf("%s", grep(r.metrics(), "_total{"))
	}
}

// A client that leaves before the first token has already spent its prompt. One that keeps doing so would never reach its budget.
func TestAbandonedCallsAreCharged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		events string // before the silence
	}{{"JSON", false, ""}, {"silent stream", true, ""}, {"role only", true, `data: {"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}` + "\n\n"}} {
		m, seen := newMock(t, "cloud"), make(chan struct{})
		m.on(func(w writer, q *request, _ map[string]any) bool {
			if q.URL.Path != "/v1/chat/completions" {
				return false
			}
			if tc.events != "" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.events)
				_ = http.NewResponseController(w).Flush()
			}
			close(seen)
			<-q.Context().Done()
			return true
		})
		r, p := sso(t, teams(), nil, priced(backend(m)))
		wait := seen
		if tc.events != "" {
			wait = nil
		}
		r.leave("/v1/chat/completions", chat(bigPrompt, "stream", tc.stream), wait, bearer(p, "ana", "eng")...)
		r.settled("499")
		if got := r.spent("platform-eng", "cloud"); got < 1100 || got > 1200 {
			t.Errorf("%s: %v USD", tc.name, got)
		}
	}
}

// Every backend that worked on the request is paid, once. One that refused it, or never got it, is not.
func TestOnlyBackendsThatWorkedAreCharged(t *testing.T) {
	failed := func(events ...string) func(writer, *request, map[string]any) bool {
		return func(w writer, _ *request, _ map[string]any) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+strings.Join(events, "\n\ndata: ")+"\n\n")
			return true
		}
	}
	const opening, text = `{"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`, `{"id":"x","choices":[{"index":0,"delta":{"content":"four"}}]}`
	for _, tc := range []struct {
		name     string
		first    func(writer, *request, map[string]any) bool
		stream   bool
		min, max float64 // at the first backend
		second   float64
	}{
		{"timeout", func(_ writer, q *request, _ map[string]any) bool { <-q.Context().Done(); return true }, false, 1100, 1200, 150},
		{"5xx", func(w writer, _ *request, _ map[string]any) bool { http.Error(w, "x", 503); return true }, false, 0, 0, 150},
		{"429", func(w writer, _ *request, _ map[string]any) bool { http.Error(w, "x", 429); return true }, false, 0, 0, 150},
		{"400", func(w writer, _ *request, _ map[string]any) bool {
			oai.WriteJSON(w, 400, obj{"error": obj{"message": "x"}})
			return true
		}, false, 0, 0, 0},
		{"refused in a stream", failed(opening, `{"error":{"code":"context_length_exceeded","message":"x"}}`), true, 0, 0, 0},
		{"broken stream", failed(opening, text, `{"error":{"code":500,"message":"x"}}`), true, 1101, 1200, 0},
		{"interrupted stream", failed(opening), true, 1100, 1200, 0},
	} {
		a, b := newMock(t, "a"), newMock(t, "b")
		a.on(tc.first)
		first, second := priced(backend(a, "chat")), priced(backend(b, "chat"))
		first.Priority, first.TimeoutSeconds = 1, 1
		r, p := sso(t, teams(), nil, first, second)
		r.post("/v1/chat/completions", chat(bigPrompt, "stream", tc.stream), bearer(p, "ana", "eng")...)
		if x, y := r.spent("platform-eng", "a"), r.spent("platform-eng", "b"); x < tc.min || x > tc.max || y != tc.second {
			t.Errorf("%s: %v and %v USD", tc.name, x, y)
		}
	}
	gone := newMock(t, "gone")
	r, p := sso(t, teams(), nil, priced(backend(gone, "chat")))
	gone.Close()
	if res := r.post("/v1/chat/completions", chat(bigPrompt), bearer(p, "ana", "eng")...); res.status != 502 || r.spent("platform-eng", "gone") != 0 {
		t.Errorf("nobody there: %d, %v USD", res.status, r.spent("platform-eng", "gone"))
	}
}

// Anthropic says how long an answer was in its last event, and a placeholder in the first. A stream that is cut has only that one.
func TestACutStreamIsCharged(t *testing.T) {
	m := newMock(t, "claude")
	m.on(func(w writer, _ *request, _ map[string]any) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":1}}}`+"\n\n",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`+"\n\n")
		for range 2000 {
			fmt.Fprint(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"I will now check the cluster state once more. "}}`+"\n\n")
		}
		return true
	})
	r, p := sso(t, teams(), nil, priced(agentBackend(m, "/v1/messages")))
	res := r.post("/v1/messages", agentBody("/v1/messages", "go", "stream", true), bearer(p, "ana", "eng")...)
	n := strings.Count(res.raw, "text_delta")
	if got := r.spent("platform-eng", "claude"); n == 0 || n > 300 || got < 5+float64(n*11) || got > 5+float64(n*12) {
		t.Errorf("%v USD for %d pieces of 46 characters", got, n)
	}
}

func TestTheFirstCostOfAUserCounts(t *testing.T) {
	r, p := sso(t, teams(), func(c *config.GatewayConfig) { c.Metrics.IncludeUserLabel = true }, priced(backend(newMock(t, "cloud"))))
	r.post("/v1/chat/completions", chat("x"), bearer(p, "ana", "eng")...)
	for _, want := range []string{"0", "150"} {
		if l := grep(r.metrics(), "ana@corp.example"); !strings.HasSuffix(l, "} "+want) {
			t.Errorf("%q, want %s", l, want)
		}
	}
}

// An SDK repeats a 429 unless it is told that the same request can never pass.
func TestPermanentRefusalsAreNotRetried(t *testing.T) {
	low := 0.0001
	r, p := sso(t, teams(func(e, _ *config.Team) { e.MaxReqCostUSD = &low }), func(c *config.GatewayConfig) { c.Policy.LoopGuard.MaxIdenticalRequests = 1 }, agentBackend(newAgentMock(t, "cloud"), ""))
	eng, con := bearer(p, "ana", "eng"), bearer(p, "bo", "contractors")
	var calls []any
	for i := range 8 {
		id := fmt.Sprint("c", i)
		calls = append(calls, obj{"role": "assistant", "tool_calls": []any{obj{"id": id, "type": "function", "function": obj{"name": "ls", "arguments": "{}"}}}}, obj{"role": "tool", "tool_call_id": id, "content": "same"})
	}
	loop := obj{"messages": append([]any{obj{"role": "user", "content": "x"}}, calls...)}
	r.post("/v1/chat/completions", chat("again"), con...)
	for _, tc := range []struct {
		body  map[string]any
		h     []string
		code  string
		again bool
	}{{chat("x", "max_tokens", 100000), eng, "request_cost_exceeded", false}, {loop, con, "tool_loop_detected", false}, {chat("again"), con, "identical_request_loop", true}} {
		res := r.post("/v1/chat/completions", tc.body, tc.h...)
		if res.status != 429 || res.code() != tc.code || (res.header.Get("X-Should-Retry") == "false") == tc.again || tc.again && res.header.Get("Retry-After") == "" {
			t.Errorf("%s: %d %s %v", tc.code, res.status, res.raw, res.header)
		}
	}
}

// A Responses backend reports a failure with the whole response object, which repeats the prompts of the gateway.
func TestFailedAnswersKeepThePromptsInside(t *testing.T) {
	m := newMock(t, "cloud")
	m.on(func(w writer, q *request, body map[string]any) bool {
		if q.URL.Path != "/v1/responses" {
			return false
		}
		failed := obj{"id": "r", "object": "response", "status": "failed", "output": []any{}, "instructions": body["instructions"], "error": obj{"code": "context_length_exceeded", "message": "Too long."}}
		if body["stream"] != true {
			oai.WriteJSON(w, 200, failed)
			return true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", oai.Encode(obj{"type": "response.failed", "response": failed}))
		return true
	})
	r := start(t, withAgents(), agentBackend(m, "/v1/responses"))
	for _, stream := range []bool{false, true} {
		res := r.post("/v1/responses", agentBody("/v1/responses", "the kubernetes cluster is down", "stream", stream))
		if !strings.Contains(m.seen("/v1/responses")[0].body, "Drain the node") {
			t.Fatal("no card was sent")
		}
		e, _ := res.json["error"].(obj)
		if res.status != 400 || len(res.json) != 1 || e["code"] != "context_length_exceeded" || e["message"] != "Too long." || strings.Contains(res.raw, "Drain the node") || strings.Contains(res.raw, "You are an SRE") {
			t.Errorf("stream %v: %d %s", stream, res.status, res.raw)
		}
	}
}

// Agents decide by the code, or by the type in the Anthropic API, whether they shorten the conversation, wait or stop.
func TestAgentsGetTheCodeOfAnError(t *testing.T) {
	const (
		created = `{"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`
		opening = `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`
		hello   = `{"id":"c","choices":[{"index":0,"delta":{"content":"Hel"}}]}`
	)
	for _, tc := range []struct{ path, upstream, first, failure, want string }{
		{"/v1/responses", "/v1/responses", created, `{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded","message":"m"}}}`, `"code":"context_length_exceeded"`},
		{"/v1/responses", "/v1/responses", created, `{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"m"}}}`, `"code":"rate_limit_exceeded"`},
		{"/v1/responses", "/v1/chat/completions", hello, `{"error":{"code":"context_length_exceeded","message":"m"}}`, `"code":"context_length_exceeded"`},
		{"/v1/messages", "/v1/messages", opening, `{"type":"error","error":{"type":"overloaded_error","message":"m"}}`, `"type":"overloaded_error"`},
		{"/v1/messages", "/v1/chat/completions", hello, `{"error":{"code":429,"message":"m"}}`, `"type":"rate_limit_error"`},
	} {
		m := newMock(t, "cloud")
		m.on(func(w writer, q *request, body map[string]any) bool {
			if q.URL.Path != tc.upstream {
				return false
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", tc.first, tc.failure)
			return true
		})
		res := start(t, withAgents(), agentBackend(m, tc.upstream)).post(tc.path, agentBody(tc.path, "x", "stream", true))
		if _, _, events := agentStream(t, res.raw); !strings.Contains(string(oai.Encode(events[len(events)-1])), tc.want) {
			t.Errorf("%s over %s: no %s in %v", tc.path, tc.upstream, tc.want, events[len(events)-1])
		}
	}
	for upstream, body := range map[string]obj{
		"/v1/chat/completions": {"error": obj{"code": "context_length_exceeded", "type": "invalid_request_error", "message": "m"}},
		"/v1/responses":        {"error": obj{"code": "context_length_exceeded", "type": "invalid_request_error", "message": "m", "param": "input"}},
	} {
		m := newMock(t, "cloud")
		m.on(func(w writer, q *request, _ map[string]any) bool {
			if q.URL.Path == upstream {
				oai.WriteJSON(w, 400, body)
			}
			return q.URL.Path == upstream
		})
		res := start(t, withAgents(), agentBackend(m, upstream)).post("/v1/responses", agentBody("/v1/responses", "x"))
		if res.status != 400 || res.code() != "context_length_exceeded" || upstream == "/v1/responses" && !strings.Contains(res.raw, `"param":"input"`) {
			t.Errorf("%s: %d %s", upstream, res.status, res.raw)
		}
	}
}

// A count for a body that /v1/messages would refuse hides the mistake of the client.
func TestCountTokensRefusesWhatMessagesRefuses(t *testing.T) {
	r := start(t, withAgents(), agentBackend(newAgentMock(t, "cloud"), "/v1/messages"))
	for name, body := range map[string]obj{
		"empty":       {},
		"text":        {"messages": "x"},
		"no messages": {"messages": []any{}},
		"file":        {"messages": []any{obj{"role": "user", "content": []any{obj{"type": "document", "source": obj{"type": "file", "file_id": "f1"}}}}}},
	} {
		if res := r.post("/v1/messages/count_tokens", body); res.status != 400 || res.json["type"] != "error" || res.json["input_tokens"] != nil {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	if res := r.post("/v1/messages/count_tokens", obj{"messages": []any{obj{"role": "user", "content": "hello"}}}); res.status != 200 || res.json["input_tokens"] == nil {
		t.Errorf("without max_tokens: %d %s", res.status, res.raw)
	}
}
