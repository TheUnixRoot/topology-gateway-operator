package gateway

// Requests of real agents that the gateway refused in the second review of v0.2.

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// The Responses API gives out the tools of an MCP server as an item. A gateway that stores nothing gets it back in the next turn.
func TestToolListsOfMCPComeBack(t *testing.T) {
	for _, upstream := range []string{"/v1/responses", "/v1/chat/completions"} {
		m := newAgentMock(t, "cloud")
		r := start(t, withAgents(), agentBackend(m, upstream))
		item := obj{"type": "mcp_list_tools", "id": "mcpl_1", "server_label": "deepwiki", "tools": []any{
			obj{"name": "ask", "description": "Ask", "annotations": nil, "input_schema": obj{"type": "object", "properties": obj{}}}}}
		res := r.post("/v1/responses", obj{"model": "topology-auto", "input": []any{item, obj{"role": "user", "content": "go"}}})
		if res.status != 200 || len(m.seen(upstream)) != 1 {
			t.Errorf("%s: %d %s", upstream, res.status, res.raw)
			continue
		}
		if upstream == "/v1/responses" {
			body, err := oai.DecodeObject([]byte(m.seen(upstream)[0].body))
			if l, _ := body["input"].([]any); err != nil || len(l) == 0 || !reflect.DeepEqual(l[0], any(item)) {
				t.Errorf("the item changed: %s", m.seen(upstream)[0].body)
			}
		}
		// The tools of a request and of the items that define some still need a type.
		for _, body := range []obj{
			{"model": "topology-auto", "input": "go", "tools": []any{obj{"name": "ask"}}},
			{"model": "topology-auto", "input": []any{obj{"type": "additional_tools", "tools": []any{obj{"name": "ask"}}}, obj{"role": "user", "content": "go"}}},
		} {
			if res := r.post("/v1/responses", body); res.status != 400 || res.code() != "invalid_tools" {
				t.Errorf("%s: %d %s", upstream, res.status, res.raw)
			}
		}
	}
}

// Codex waits for a running command with write_stdin and no characters: every poll is the same call, and none of them is a loop.
func TestPollingACommandIsNoLoop(t *testing.T) {
	session := func(polls int, args string) obj {
		in := []any{obj{"type": "message", "role": "user", "content": "run the tests"},
			obj{"type": "function_call", "call_id": "c", "name": "exec_command", "arguments": `{"cmd":"make test"}`},
			obj{"type": "function_call_output", "call_id": "c", "output": "Process running with session ID 7"}}
		for i := range polls {
			id := fmt.Sprint("p", i)
			in = append(in, obj{"type": "function_call", "call_id": id, "name": "write_stdin", "arguments": args},
				obj{"type": "function_call_output", "call_id": id, "output": fmt.Sprintf("test %d ok", i)})
		}
		return obj{"model": "topology-auto", "input": in}
	}
	for _, a := range agents[:2] {
		r := start(t, withAgents(), agentBackend(newAgentMock(t, "cloud"), a.upstream))
		for _, args := range []string{`{"session_id":7,"chars":"","yield_time_ms":5000}`, `{"session_id":7}`} {
			if res := r.post("/v1/responses", session(8, args)); res.status != 200 {
				t.Errorf("%s: polls with %s: %d %s", a.name, args, res.status, res.raw)
			}
		}
		if res := r.post("/v1/responses", session(8, `{"session_id":7,"chars":"y\n"}`)); res.code() != "tool_loop_detected" {
			t.Errorf("%s: repeated input: %d %s", a.name, res.status, res.raw)
		}
	}
}
