package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

type obj = map[string]any

// newAgentMock is a provider that speaks the APIs of coding agents too. It echoes the last text of the user, as text and as the
// arguments of a tool call, in pieces of one letter when it streams.
func newAgentMock(t *testing.T, name string) *mock {
	m := newMock(t, name)
	m.on(agentEcho)
	return m
}

func lastInput(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		for i := len(x) - 1; i >= 0; i-- {
			if s := lastInput(x[i]); s != "" {
				return s
			}
		}
	case obj:
		if s, ok := x["text"].(string); ok {
			return s
		}
		if x["role"] == nil || x["role"] == "user" {
			return lastInput(x["content"])
		}
	}
	return ""
}

func agentEcho(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
	var events []obj
	add := func(typ string, e obj) { e["type"] = typ; events = append(events, e) }
	pieces := func(s string, f func(string)) {
		for _, c := range s {
			f(string(c))
		}
	}
	switch r.URL.Path {
	case "/v1/responses":
		text := lastInput(body["input"])
		args := string(oai.Encode(obj{"note": text}))
		msg := obj{"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": []any{obj{"type": "output_text", "text": text, "annotations": []any{}}}}
		call := obj{"type": "function_call", "id": "f1", "call_id": "c1", "name": "save", "arguments": args, "status": "completed"}
		full := obj{"id": "r1", "object": "response", "created_at": 1, "status": "completed", "model": "m", "output": []any{msg, call}, "usage": obj{"input_tokens": 100, "output_tokens": 50, "total_tokens": 150}}
		if body["stream"] != true {
			oai.WriteJSON(w, 200, full)
			return true
		}
		add("response.created", obj{"response": obj{"id": "r1", "object": "response", "status": "in_progress", "output": []any{}}})
		add("response.output_item.added", obj{"output_index": 0, "item": obj{"type": "message", "id": "m1", "role": "assistant", "status": "in_progress", "content": []any{}}})
		add("response.content_part.added", obj{"output_index": 0, "item_id": "m1", "content_index": 0, "part": obj{"type": "output_text", "text": "", "annotations": []any{}}})
		pieces(text, func(s string) {
			add("response.output_text.delta", obj{"output_index": 0, "item_id": "m1", "content_index": 0, "delta": s})
		})
		add("response.output_text.done", obj{"output_index": 0, "item_id": "m1", "content_index": 0, "text": text})
		add("response.content_part.done", obj{"output_index": 0, "item_id": "m1", "content_index": 0, "part": msg["content"].([]any)[0]})
		add("response.output_item.done", obj{"output_index": 0, "item": msg})
		add("response.output_item.added", obj{"output_index": 1, "item": obj{"type": "function_call", "id": "f1", "call_id": "c1", "name": "save", "arguments": ""}})
		pieces(args, func(s string) {
			add("response.function_call_arguments.delta", obj{"output_index": 1, "item_id": "f1", "delta": s})
		})
		add("response.function_call_arguments.done", obj{"output_index": 1, "item_id": "f1", "arguments": args})
		add("response.output_item.done", obj{"output_index": 1, "item": call})
		add("response.completed", obj{"response": full})
	case "/v1/messages":
		text := lastInput(body["messages"])
		if body["stream"] != true {
			oai.WriteJSON(w, 200, obj{"id": "m1", "type": "message", "role": "assistant", "model": "m", "stop_reason": "tool_use", "stop_sequence": nil,
				"content": []any{obj{"type": "text", "text": text}, obj{"type": "tool_use", "id": "t1", "name": "save", "input": obj{"note": text}}}, "usage": obj{"input_tokens": 100, "output_tokens": 50}})
			return true
		}
		add("message_start", obj{"message": obj{"id": "m1", "type": "message", "role": "assistant", "model": "m", "content": []any{}, "stop_reason": nil, "usage": obj{"input_tokens": 100, "output_tokens": 1}}})
		add("content_block_start", obj{"index": 0, "content_block": obj{"type": "text", "text": ""}})
		pieces(text, func(s string) {
			add("content_block_delta", obj{"index": 0, "delta": obj{"type": "text_delta", "text": s}})
		})
		add("content_block_stop", obj{"index": 0})
		add("content_block_start", obj{"index": 1, "content_block": obj{"type": "tool_use", "id": "t1", "name": "save", "input": obj{}}})
		pieces(string(oai.Encode(obj{"note": text})), func(s string) {
			add("content_block_delta", obj{"index": 1, "delta": obj{"type": "input_json_delta", "partial_json": s}})
		})
		add("content_block_stop", obj{"index": 1})
		add("message_delta", obj{"delta": obj{"stop_reason": "tool_use"}, "usage": obj{"output_tokens": 50}})
		add("message_stop", obj{})
	default:
		return false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], oai.Encode(e))
	}
	return true
}

// agents are the ways a request can take: the API of the client and the one of the backend.
var agents = []struct{ name, path, upstream string }{
	{"responses native", "/v1/responses", "/v1/responses"},
	{"responses over chat", "/v1/responses", "/v1/chat/completions"},
	{"messages native", "/v1/messages", "/v1/messages"},
	{"messages over chat", "/v1/messages", "/v1/chat/completions"},
}

func agentBackend(m *mock, upstream string) config.Backend {
	b := backend(m, "chat", "vision", "embeddings", "decision")
	switch upstream {
	case "/v1/responses":
		b.Capabilities = append(b.Capabilities, config.CapResponses)
		b.Models.Responses = "agent-model"
	case "/v1/messages":
		b.Capabilities, b.Protocol, b.Models.Messages = []string{config.CapMessages}, config.ProtocolAnthropic, "agent-model"
	}
	return b
}

func withAgents(edits ...func(*config.GatewayConfig)) func(*config.GatewayConfig) {
	return func(c *config.GatewayConfig) {
		c.Endpoints.Responses, c.Endpoints.Messages = true, true
		for _, f := range edits {
			f(c)
		}
	}
}

func agentBody(path, text string, more ...any) map[string]any {
	b := obj{"model": "topology-auto"}
	if path == "/v1/responses" {
		b["input"] = []any{obj{"type": "message", "role": "user", "content": []any{obj{"type": "input_text", "text": text}}}}
		b["tools"] = []any{obj{"type": "function", "name": "save", "parameters": obj{"type": "object"}}}
	} else {
		b["max_tokens"], b["messages"] = 1000, []any{obj{"role": "user", "content": []any{obj{"type": "text", "text": text}}}}
		b["tools"] = []any{obj{"name": "save", "input_schema": obj{"type": "object"}}}
	}
	for i := 0; i+1 < len(more); i += 2 {
		b[more[i].(string)] = more[i+1]
	}
	return b
}

// agentStream reads a stream like an SDK: it joins the deltas and fails when names and types differ.
func agentStream(t *testing.T, raw string) (text, args string, events []obj) {
	t.Helper()
	for _, block := range strings.Split(strings.TrimSpace(raw), "\n\n") {
		name, data, ok := strings.Cut(block, "\ndata: ")
		var e obj
		if name, isEvent := strings.CutPrefix(name, "event: "); !ok || !isEvent || json.Unmarshal([]byte(data), &e) != nil || e["type"] != name {
			t.Fatalf("bad event %q", block)
		}
		events = append(events, e)
		switch e["type"] {
		case "response.output_text.delta":
			text += e["delta"].(string)
		case "response.function_call_arguments.delta":
			args += e["delta"].(string)
		case "content_block_delta":
			d := e["delta"].(obj)
			s, _ := d["text"].(string)
			text += s
			s, _ = d["partial_json"].(string)
			args += s
		}
	}
	return
}

func note(t *testing.T, args string) string {
	t.Helper()
	var v struct{ Note string }
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		t.Errorf("arguments %q: %v", args, err)
	}
	return v.Note
}

// The oracle of the milestone. private has quotes and line breaks to need JSON escapes in the arguments.
func TestAgentAPIsProtectPersonalData(t *testing.T) {
	private := private + "\n\"quoted\" \\ José <&> 日本 end"
	for _, a := range agents {
		t.Run(a.name, func(t *testing.T) {
			m := newAgentMock(t, "cloud")
			r := start(t, withAgents(), agentBackend(m, a.upstream))
			for _, stream := range []bool{false, true} {
				m.forget()
				res := r.post(a.path, agentBody(a.path, private, "stream", stream), "X-Tenant-Id", fmt.Sprint(stream))
				if res.status != 200 || len(m.seen(a.upstream)) != 1 {
					t.Fatalf("%d %s, calls %+v", res.status, res.raw, m.seen(""))
				}
				m.clean(t)
				up := m.seen(a.upstream)[0]
				if !strings.Contains(up.body, "[PII:") {
					t.Errorf("no marker in %s", up.body)
				}
				if want := map[bool]string{true: "agent-model", false: "chat-model"}[a.path == a.upstream]; !strings.Contains(up.body, `"model":"`+want+`"`) {
					t.Errorf("model: %s", up.body)
				}
				if strings.Contains(res.raw, "PII:") || res.header.Get("X-Topology-Guard-Action") != "REDACT" || res.header.Get("X-Topology-Domain") != "infra" || res.header.Get("X-Topology-Cards") != "runbook" {
					t.Errorf("%v\n%s", res.header, res.raw)
				}
				if !strings.Contains(up.body, "Drain the node first.") || !strings.Contains(up.body, "You are an SRE.") {
					t.Errorf("prompt or card missing in %s", up.body)
				}
				if stream {
					text, args, events := agentStream(t, res.raw)
					if text != private || note(t, args) != private {
						t.Errorf("text %q\nargs %q", text, args)
					}
					if last := events[len(events)-1]["type"]; last != "response.completed" && last != "message_stop" {
						t.Errorf("last event %v", last)
					}
				} else if !strings.Contains(res.raw, string(oai.Encode(private))[1:len(oai.Encode(private))-1]) {
					t.Errorf("not rehydrated: %s", res.raw)
				}
			}
			contains(t, "log", r.logs.String()+r.metrics(), append(personal, secrets...))
		})
	}
}

// Every place of a request where an agent puts text.
func TestAgentHistoryIsInspected(t *testing.T) {
	esc := `{"mail":"` + strings.ReplaceAll(email, "@", `\u0040`) + `","dni":"` + dni + `"}`
	history := map[string]map[string]any{
		"/v1/responses": agentBody("/v1/responses", "go", "instructions", "The user is "+email, "input", []any{
			obj{"type": "message", "role": "user", "content": "I am " + dni},
			obj{"type": "function_call", "call_id": "c", "name": "save", "arguments": esc},
			obj{"type": "function_call_output", "call_id": "c", "output": iban},
			obj{"type": "message", "role": "user", "content": []any{obj{"type": "input_text", "text": "key " + apiKey}}},
		}, "metadata", obj{"mail": email}, "user", email),
		"/v1/messages": agentBody("/v1/messages", "go", "system", []any{obj{"type": "text", "text": "The user is " + email, "cache_control": obj{"type": "ephemeral"}}}, "messages", []any{
			obj{"role": "user", "content": "I am " + dni},
			obj{"role": "assistant", "content": []any{obj{"type": "tool_use", "id": "c", "name": "save", "input": obj{"mail": email, "dni": dni}}}},
			obj{"role": "user", "content": []any{obj{"type": "tool_result", "tool_use_id": "c", "content": []any{obj{"type": "text", "text": iban}}}, obj{"type": "text", "text": "key " + apiKey}}},
		}, "metadata", obj{"user_id": email}),
	}
	for _, a := range agents {
		m := newAgentMock(t, "cloud")
		r := start(t, withAgents(), agentBackend(m, a.upstream))
		if res := r.post(a.path, history[a.path]); res.status != 200 {
			t.Errorf("%s: %d %s", a.name, res.status, res.raw)
		}
		m.clean(t)
		if c := m.seen(a.upstream); len(c) != 1 || strings.Contains(c[0].body, "0040") || strings.Contains(c[0].body, "perez") {
			t.Errorf("%s: %+v", a.name, c)
		}
	}
}

func TestAgentAPIsBlockArt9(t *testing.T) {
	for _, a := range agents {
		cloud := newAgentMock(t, "cloud")
		r := start(t, withAgents(), agentBackend(cloud, a.upstream))
		if err := r.srv.snap.Load().router.Warm(context.Background()); err != nil {
			t.Fatal(err)
		}
		cloud.forget()
		for _, stream := range []bool{false, true} {
			for _, text := range []string{health, healthS} {
				res := r.post(a.path, agentBody(a.path, text, "stream", stream))
				if res.status != 451 || !strings.Contains(res.raw, "gdpr_art9_blocked") || strings.Contains(res.raw, "VIH") || res.header.Get("X-Topology-Guard-Action") != "BLOCK_ART9" {
					t.Errorf("%s: %d %s", a.name, res.status, res.raw)
				}
			}
		}
		if n := len(cloud.seen("")); n != 0 {
			t.Errorf("%s: %d external calls", a.name, n)
		}
		// With a local backend and the permission of the policy it stays inside.
		own := newAgentMock(t, "own")
		lb := agentBackend(own, "/v1/chat/completions")
		lb.Local, lb.Priority = true, 500
		r = start(t, withAgents(allowLocal), agentBackend(cloud, a.upstream), lb)
		cloud.forget()
		if res := r.post(a.path, agentBody(a.path, health)); res.status != 200 || res.header.Get("X-Topology-Backend") != "own" {
			t.Errorf("%s, local: %d %s", a.name, res.status, res.raw)
		}
		if n := len(cloud.seen(a.upstream)); n != 0 {
			t.Errorf("%s: special-category data left the premises", a.name)
		}
	}
}

func TestAgentGuards(t *testing.T) {
	for _, a := range agents {
		m := newAgentMock(t, "cloud")
		b := agentBackend(m, a.upstream)
		b.Pricing.OutputPer1M = 100
		r := start(t, withAgents(func(c *config.GatewayConfig) {
			c.Policy.LoopGuard.MaxIdenticalRequests, c.Policy.FinOps.MaxReqCostUSD = 3, 0.5
		}), b)
		for range 3 {
			if res := r.post(a.path, agentBody(a.path, "same")); res.status != 200 {
				t.Fatalf("%s: %d %s", a.name, res.status, res.raw)
			}
		}
		if res := r.post(a.path, agentBody(a.path, "same")); res.status != 429 || !strings.Contains(res.raw, "identical_request_loop") {
			t.Errorf("%s: %d %s", a.name, res.status, res.raw)
		}
		limit := map[string]string{"/v1/responses": "max_output_tokens", "/v1/messages": "max_tokens"}[a.path]
		if res := r.post(a.path, agentBody(a.path, "big", limit, 100000)); res.status != 429 || !strings.Contains(res.raw, "request_cost_exceeded") {
			t.Errorf("%s: %d %s", a.name, res.status, res.raw)
		}
		var hist []any
		for i := range 8 {
			id := fmt.Sprint("c", i)
			if a.path == "/v1/responses" {
				hist = append(hist, obj{"type": "function_call", "call_id": id, "name": "ls", "arguments": `{"p":1}`}, obj{"type": "function_call_output", "call_id": id, "output": "same"})
			} else {
				hist = append(hist, obj{"role": "assistant", "content": []any{obj{"type": "tool_use", "id": id, "name": "ls", "input": obj{"p": 1}}}},
					obj{"role": "user", "content": []any{obj{"type": "tool_result", "tool_use_id": id, "content": "same"}}})
			}
		}
		body := agentBody(a.path, "x")
		if a.path == "/v1/responses" {
			body["input"] = append(body["input"].([]any), hist...)
		} else {
			body["messages"] = append(body["messages"].([]any), hist...)
		}
		if res := r.post(a.path, body); res.status != 429 || !strings.Contains(res.raw, "tool_loop_detected") {
			t.Errorf("%s: %d %s", a.name, res.status, res.raw)
		}
	}
}

// Claude Code only understands errors in the format of the Anthropic API, also those from before the handler runs.
func TestAgentErrorFormats(t *testing.T) {
	m := newAgentMock(t, "cloud")
	r, p := sso(t, teams(), nil, agentBackend(m, "/v1/chat/completions"))
	eng := bearer(p, "ana", "eng")
	for name, tc := range map[string]struct {
		body   any
		header []string
		status int
		typ    string
		code   string
	}{
		"no token": {agentBody("/v1/messages", "x"), nil, 401, "authentication_error", "unauthorized"},
		"team":     {agentBody("/v1/messages", "x"), bearer(p, "bo", "contractors"), 403, "permission_error", "endpoint_not_allowed"},
		"json":     {"{", eng, 400, "invalid_request_error", "invalid_json"},
		"field":    {obj{"messages": []any{}}, eng, 400, "invalid_request_error", "invalid_max_tokens"},
	} {
		res := r.post("/v1/messages", tc.body, tc.header...)
		e, _ := res.json["error"].(obj)
		if res.status != tc.status || res.json["type"] != "error" || e["type"] != tc.typ || e["code"] != tc.code {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	if res := r.post("/v1/responses", obj{"input": "x", "previous_response_id": "resp_1"}, eng...); res.status != 400 || res.json["type"] != nil || res.code() == "" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	off := start(t, func(c *config.GatewayConfig) { c.Endpoints.Messages, c.Endpoints.Responses = false, false }, agentBackend(m, "/v1/chat/completions"))
	if res := off.post("/v1/messages", agentBody("/v1/messages", "x")); res.status != 404 || res.json["type"] != "error" {
		t.Errorf("disabled: %d %s", res.status, res.raw)
	}
	if res := off.post("/v1/responses", obj{"input": "x"}); res.status != 404 || res.code() != "endpoint_disabled" {
		t.Errorf("disabled: %d %s", res.status, res.raw)
	}
	if n := len(m.seen("/v1/chat")); n != 0 {
		t.Errorf("%d calls", n)
	}
}

func TestAnthropicKeyHeader(t *testing.T) {
	m := newAgentMock(t, "claude")
	r, p := sso(t, teams(), nil, agentBackend(m, "/v1/messages"))
	tok := strings.TrimPrefix(bearer(p, "ana", "eng")[1], "Bearer ")
	res := r.post("/v1/messages", agentBody("/v1/messages", "hello"), "X-Api-Key", tok, "Anthropic-Version", "2023-06-01", "Anthropic-Beta", "tools-2025-01-01,"+email+", bad value", "X-Custom", "secret")
	if res.status != 200 || res.header.Get("X-Topology-Team") != "platform-eng" {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	h := m.seen("/v1/messages")[0].header
	if h.Get("X-Api-Key") != backendToken || h.Get("Authorization") != "" || h.Get("Anthropic-Beta") != "tools-2025-01-01" || h.Get("Anthropic-Version") != "2023-06-01" || h.Get("X-Custom") != "" {
		t.Errorf("%v", h)
	}
	if res := r.get("/v1/models", "X-Api-Key", tok); res.status != 200 || !strings.Contains(res.raw, "messages") {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if res := r.post("/v1/chat/completions", chat("x"), "X-Api-Key", tok); res.status != 401 {
		t.Errorf("x-api-key opens chat completions: %d", res.status)
	}
	if res := r.post("/v1/messages/count_tokens", agentBody("/v1/messages", strings.Repeat("hello ", 100)), "X-Api-Key", tok); res.status != 200 || fmt.Sprint(res.json["input_tokens"]) < "100" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if n := len(m.seen("")); n != 1 {
		t.Errorf("%d calls, count_tokens is local", n)
	}
}

// Whatever breaks behind the gateway, the client gets a stream that ends in the way of its API.
func TestAgentStreamFailures(t *testing.T) {
	for _, a := range agents {
		one := map[string]string{
			"/v1/responses":        `{"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`,
			"/v1/messages":         `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			"/v1/chat/completions": `{"id":"c","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		}[a.upstream]
		for name, tail := range map[string]string{"cut": "", "error": "data: " + `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded now"}}` + "\n\n"} {
			m := newMock(t, "cloud")
			m.on(func(w writer, q *request, _ map[string]any) bool {
				if q.URL.Path == "/v1/embeddings" {
					return false
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\n\n%s", one, tail)
				return true
			})
			r := start(t, withAgents(), agentBackend(m, a.upstream))
			res := r.post(a.path, agentBody(a.path, "x", "stream", true))
			_, _, events := agentStream(t, res.raw)
			last := events[len(events)-1]
			if typ := last["type"]; res.status != 200 || typ != "error" && typ != "response.failed" {
				t.Errorf("%s, %s: %d, last event %v", a.name, name, res.status, last)
			}
			if name == "error" && !strings.Contains(res.raw, "Overloaded now") {
				t.Errorf("%s: the reason is lost: %s", a.name, res.raw)
			}
		}
		// an error before the first event is an HTTP status
		m := newMock(t, "cloud")
		m.on(func(w writer, q *request, _ map[string]any) bool {
			if q.URL.Path == "/v1/embeddings" {
				return false
			}
			oai.WriteJSON(w, 400, obj{"type": "error", "error": obj{"type": "invalid_request_error", "message": "no such tool"}})
			return true
		})
		r := start(t, withAgents(), agentBackend(m, a.upstream))
		if res := r.post(a.path, agentBody(a.path, "x", "stream", true)); res.status != 400 || !strings.Contains(res.raw, "no such tool") || (a.path == "/v1/messages") != (res.json["type"] == "error") && a.path != a.upstream {
			t.Errorf("%s: %d %s", a.name, res.status, res.raw)
		}
	}
}

func TestAgentTextLoopIsCut(t *testing.T) {
	for _, a := range agents {
		m := newMock(t, "cloud")
		m.on(func(w writer, q *request, _ map[string]any) bool {
			line := "I will now check the cluster state once more. "
			var head []string
			var e any
			switch q.URL.Path {
			case "/v1/responses":
				head = []string{`{"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`, `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"m","role":"assistant","content":[]}}`,
					`{"type":"response.content_part.added","output_index":0,"item_id":"m","content_index":0,"part":{"type":"output_text","text":""}}`}
				e = obj{"type": "response.output_text.delta", "output_index": 0, "item_id": "m", "content_index": 0, "delta": line}
			case "/v1/messages":
				head = []string{`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1}}}`, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`}
				e = obj{"type": "content_block_delta", "index": 0, "delta": obj{"type": "text_delta", "text": line}}
			case "/v1/chat/completions":
				e = obj{"id": "x", "choices": []any{obj{"index": 0, "delta": obj{"content": line}}}}
			default:
				return false
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, h := range head {
				fmt.Fprintf(w, "data: %s\n\n", h)
			}
			for range 2000 {
				fmt.Fprintf(w, "data: %s\n\n", oai.Encode(e))
			}
			return true
		})
		r := start(t, withAgents(), agentBackend(m, a.upstream))
		res := r.post(a.path, agentBody(a.path, "go", "stream", true))
		_, _, events := agentStream(t, res.raw)
		last := events[len(events)-1]["type"]
		if len(events) > 300 || !slices.Contains([]any{"response.completed", "response.incomplete", "message_stop"}, last) || !strings.Contains(r.metrics(), "stream_loops_total{") {
			t.Errorf("%s: %d events, last %v", a.name, len(events), last)
		}
	}
}

// Failing over may change the format in the middle of a request, never the one the client sees.
func TestAgentFailoverBetweenFormats(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		bad, good := newMock(t, "bad"), newAgentMock(t, "good")
		bad.on(func(w writer, _ *request, _ map[string]any) bool { http.Error(w, "x", 503); return true })
		a, b := agentBackend(bad, path), agentBackend(good, "/v1/chat/completions")
		a.Priority, b.Priority = 1, 2
		r := start(t, withAgents(), a, b)
		for _, stream := range []bool{false, true} {
			res := r.post(path, agentBody(path, private, "stream", stream))
			if res.status != 200 || res.header.Get("X-Topology-Backend") != "good" || strings.Contains(res.raw, "PII:") || !strings.Contains(res.raw, "echo: ") && !stream {
				t.Errorf("%s: %d %v %s", path, res.status, res.header, res.raw)
			}
		}
		bad.clean(t)
		good.clean(t)
	}
}

func TestAgentCosts(t *testing.T) {
	for _, a := range agents {
		m := newAgentMock(t, "cloud")
		b := agentBackend(m, a.upstream)
		b.Pricing = config.Pricing{InputPer1M: 1e4, OutputPer1M: 1e4}
		r, p := sso(t, teams(), nil, b)
		h := bearer(p, "ana", "eng")
		total := func() string {
			return strings.TrimPrefix(grep(r.metrics(), `cost_usd_total{backend="cloud",gateway="test",namespace="",team="platform-eng"`), `topology_gateway_cost_usd_total{backend="cloud",gateway="test",namespace="",team="platform-eng",tier="base"} `)
		}
		r.post(a.path, agentBody(a.path, "x"), h...)
		if got := total(); got != "1.5" { // 100 + 50 tokens
			t.Errorf("%s: %s USD", a.name, got)
		}
		r.post(a.path, agentBody(a.path, "x", "stream", true), h...)
		if got := total(); got != "3" && a.path == a.upstream || got == "1.5" { // the chat mock reports no usage: estimated
			t.Errorf("%s, stream: %s USD", a.name, got)
		}
	}
}

// The client that leaves early pays for what was sent.
func TestAbandonedStreamIsCharged(t *testing.T) {
	m := newMock(t, "cloud")
	m.on(func(w writer, q *request, body map[string]any) bool {
		if body["stream"] != true {
			return false
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for q.Context().Err() == nil {
			fmt.Fprintf(w, "data: %s\n\n", oai.Encode(obj{"id": "x", "choices": []any{obj{"index": 0, "delta": obj{"content": fmt.Sprint("word ", time.Now().UnixNano(), " ")}}}}))
			_ = http.NewResponseController(w).Flush()
			time.Sleep(time.Millisecond)
		}
		return true
	})
	b := backend(m)
	b.Pricing = config.Pricing{InputPer1M: 1e6, OutputPer1M: 1e6}
	r, p := sso(t, teams(), nil, b)
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		body := chat("x", "stream", true)
		if path != "/v1/chat/completions" {
			body = agentBody(path, "x", "stream", true)
		}
		cost := func() string {
			return grep(r.metrics(), `cost_usd_total{backend="cloud",gateway="test",namespace="",team="platform-eng"`)
		}
		before := cost()
		ctx, cancel := context.WithCancel(context.Background())
		q, _ := http.NewRequestWithContext(ctx, "POST", r.data.URL+path, strings.NewReader(string(oai.Encode(body))))
		q.Header.Set("Authorization", bearer(p, "ana", "eng")[1])
		q.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = res.Body.Read(make([]byte, 2000))
		cancel()
		_ = res.Body.Close()
		for i := 0; cost() == before; i++ {
			if i > 500 {
				t.Fatalf("%s: the stream was free", path)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// Claude Code sends one session id with ever-changing prompts: the conversation keeps its domain.
func TestClaudeCodeSession(t *testing.T) {
	m := newAgentMock(t, "cloud")
	r := start(t, withAgents(), agentBackend(m, "/v1/chat/completions"))
	ask := func(system, text, session string) string {
		return r.post("/v1/messages", agentBody("/v1/messages", text, "system", system, "metadata", obj{"user_id": "user_1_session_" + session})).header.Get("X-Topology-Domain")
	}
	if d := ask("a", "the kubernetes cluster is down", "1"); d != "infra" {
		t.Fatal(d)
	}
	if d := ask("b", "and now?", "1"); d != "infra" {
		t.Errorf("the session moved to %q", d)
	}
}

// The Responses API repeats the request in its answer. The client must see its own instructions there, not the prompts of the gateway.
func TestPromptsOfTheGatewayStayInside(t *testing.T) {
	m := newMock(t, "cloud")
	m.on(func(w writer, q *request, body map[string]any) bool {
		if q.URL.Path != "/v1/responses" {
			return false
		}
		full := obj{"id": "r", "object": "response", "status": "completed", "instructions": body["instructions"], "input": body["input"], "output": []any{}, "usage": nil}
		if body["stream"] != true {
			oai.WriteJSON(w, 200, full)
			return true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, typ := range []string{"response.created", "response.completed"} {
			fmt.Fprintf(w, "data: %s\n\n", oai.Encode(obj{"type": typ, "response": full}))
		}
		return true
	})
	r := start(t, withAgents(), agentBackend(m, "/v1/responses"))
	for _, stream := range []bool{false, true} {
		for _, instructions := range []any{nil, "Write to " + email} {
			body := agentBody("/v1/responses", "the kubernetes cluster is down", "stream", stream)
			if instructions != nil {
				body["instructions"] = instructions
			}
			res := r.post("/v1/responses", body)
			if !strings.Contains(m.seen("/v1/responses")[0].body, "Drain the node") {
				t.Fatal("no card was sent")
			}
			if res.status != 200 || strings.Contains(res.raw, "Drain the node") || strings.Contains(res.raw, "You are an SRE") || instructions != nil && !strings.Contains(res.raw, email) {
				t.Errorf("stream %v, %v: %d %s", stream, instructions, res.status, res.raw)
			}
		}
	}
	m.clean(t)
}
