package responses

import (
	"crypto/rand"
	"maps"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// adapter holds the tools of a request and the settings that an answer repeats.
type adapter struct {
	tools        map[string]tool
	echo         map[string]any
	instructions any
}

// Adapter wants the body as the client sent it, before Compose: an answer repeats the instructions, and those of the gateway are
// not for the client.
func (dialect) Adapter(body map[string]any) protocol.Adapter {
	a := &adapter{tools: newToolset(body).tools, instructions: body["instructions"]}
	a.echo = map[string]any{
		"object": "response", "error": nil, "incomplete_details": nil, "instructions": nil, "max_output_tokens": nil, "model": "",
		"parallel_tool_calls": true, "previous_response_id": nil, "reasoning": map[string]any{"effort": nil, "summary": nil}, "background": false,
		"temperature": nil, "text": map[string]any{"format": map[string]any{"type": "text"}}, "tool_choice": "auto", "tools": []any{},
		"top_p": nil, "truncation": "disabled", "usage": nil, "user": nil, "metadata": map[string]any{},
	}
	for _, k := range []string{"instructions", "max_output_tokens", "model", "parallel_tool_calls", "reasoning", "temperature", "text", "tool_choice", "tools", "top_p", "truncation", "user", "metadata"} {
		// Nobody can put the original values back here. A setting that has some is better left out than shown with markers.
		if v := body[k]; v != nil && !marked(v) {
			a.echo[k] = oai.Clone(v)
		}
	}
	a.echo["store"] = false
	return a
}

func marked(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, "[PII:")
	case []any:
		for _, e := range x {
			if marked(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			if marked(k) || marked(e) {
				return true
			}
		}
	}
	return false
}

var _ protocol.Restorer = (*adapter)(nil)

// Restore replaces the instructions that a native answer repeats by those of the client, which are still redacted.
func (a *adapter) Restore(answer map[string]any) {
	if _, ok := answer["instructions"]; ok {
		answer["instructions"] = a.instructions
	}
}

func (a *adapter) Answer(chat map[string]any) map[string]any {
	r := a.newChatRelay()
	r.Push(chat)
	r.End()
	return r.w.last
}

func (a *adapter) FromChat() protocol.Relay { return a.newChatRelay() }

func (a *adapter) Native(r *guard.Redactor) protocol.Relay {
	return &nativeRelay{a: a, r: r, w: writer{pieces: guard.NewPieces(r), resp: a.newResponse()}}
}

func (a *adapter) newResponse() map[string]any {
	r := maps.Clone(a.echo) // events only read what is below
	r["id"], r["created_at"] = "resp_"+newID(), time.Now().Unix()
	return r
}

func newID() string { return strings.ToLower(rand.Text()) }

func (dialect) Rehydrate(r *guard.Redactor, answer map[string]any) { guard.RehydrateJSON(r, answer) }

func (dialect) ErrorBody(e *oai.Error) map[string]any { return e.Body() }

// Usage of a response object, in the names of chat completions.
func (dialect) Usage(answer map[string]any) map[string]any {
	u, _ := answer["usage"].(map[string]any)
	return rename(u, [][2]string{{"input_tokens", "prompt_tokens"}, {"output_tokens", "completion_tokens"}},
		[2]string{"input_tokens_details", "prompt_tokens_details"}, [2]string{"output_tokens_details", "completion_tokens_details"})
}

// fromChatUsage is the opposite. The two details are always there: clients read them without asking.
func fromChatUsage(u map[string]any) map[string]any {
	out := rename(u, [][2]string{{"prompt_tokens", "input_tokens"}, {"completion_tokens", "output_tokens"}},
		[2]string{"prompt_tokens_details", "input_tokens_details"}, [2]string{"completion_tokens_details", "output_tokens_details"})
	if out == nil {
		return nil
	}
	in := out["input_tokens_details"].(map[string]any)
	for _, k := range []string{"prompt_cache_hit_tokens", "cache_read_input_tokens"} { // other servers count them there
		if n, ok := oai.Int(u[k]); ok && in["cached_tokens"] == int64(0) {
			in["cached_tokens"] = max(n, 0)
		}
	}
	return out
}

func rename(u map[string]any, totals [][2]string, in, out [2]string) map[string]any {
	n := func(m map[string]any, k string) int64 { v, _ := oai.Int(m[k]); return max(v, 0) }
	if _, a := oai.Int(u[totals[0][0]]); !a {
		if _, b := oai.Int(u[totals[1][0]]); !b {
			return nil
		}
	}
	r, sum := map[string]any{}, int64(0)
	for _, t := range totals {
		v := n(u, t[0])
		r[t[1]], sum = v, sum+v
	}
	if t := n(u, "total_tokens"); t > 0 {
		sum = t
	}
	r["total_tokens"] = sum
	d, _ := u[in[0]].(map[string]any)
	r[in[1]] = map[string]any{"cached_tokens": n(d, "cached_tokens")}
	d, _ = u[out[0]].(map[string]any)
	r[out[1]] = map[string]any{"reasoning_tokens": n(d, "reasoning_tokens")}
	return r
}
