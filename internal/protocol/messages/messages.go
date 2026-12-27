// Package messages is the Anthropic Messages API, the one Claude Code speaks: validation, the translation to and from chat
// completions, and the relay of native answers.
package messages

import (
	"maps"
	"net/http"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// Dialect is the Messages API.
var Dialect protocol.Dialect = dialect{}

type dialect struct{}

func (dialect) Name() string             { return config.DialectMessages }
func (dialect) Endpoint() guard.Endpoint { return guard.EndpointMessages }

// attribution opens the block with which Claude Code names itself. Anthropic takes it out of the prompt, but only when it is the
// first block and alone in it.
const attribution = "x-anthropic-billing-header:"

func isAttribution(block any) bool {
	b, _ := block.(map[string]any)
	t, _ := b["text"].(string)
	t = strings.TrimSpace(t)
	return strings.HasPrefix(t, attribution) && !strings.Contains(t, "\n")
}

// blocks returns content as a list: a string is short for one text block.
func blocks(content any) []any {
	switch c := content.(type) {
	case string:
		if c != "" {
			return []any{textBlock(c)}
		}
	case []any:
		return c
	}
	return nil
}

func textBlock(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func str(m map[string]any, key string) string { s, _ := m[key].(string); return s }

func isThinking(b map[string]any) bool {
	return b["type"] == "thinking" || b["type"] == "redacted_thinking"
}

// filterAnswers returns messages without the blocks of earlier answers that keep refuses, and without the answers that have none
// left, which the API rejects. Lists and messages that change are copies.
func filterAnswers(msgs []any, keep func(block map[string]any) bool) []any {
	out := make([]any, 0, len(msgs))
	for _, e := range msgs {
		m, _ := e.(map[string]any)
		l, _ := m["content"].([]any)
		if oai.Role(m) != "assistant" || len(l) == 0 {
			out = append(out, e)
			continue
		}
		kept := make([]any, 0, len(l))
		for _, b := range l {
			if o, ok := b.(map[string]any); !ok || keep(o) {
				kept = append(kept, b)
			}
		}
		switch len(kept) {
		case len(l):
			out = append(out, e)
		case 0:
		default:
			m = maps.Clone(m)
			m["content"] = kept
			out = append(out, m)
		}
	}
	return out
}

// Usage counts the tokens written to the cache as normal input: there is no price for them.
func (dialect) Usage(answer map[string]any) map[string]any {
	u, _ := answer["usage"].(map[string]any)
	return chatUsage(u)
}

func chatUsage(u map[string]any) map[string]any {
	in, a := oai.Int(u["input_tokens"])
	out, b := oai.Int(u["output_tokens"])
	if !a && !b {
		return nil
	}
	read, _ := oai.Int(u["cache_read_input_tokens"])
	written, _ := oai.Int(u["cache_creation_input_tokens"])
	in, out, read = max(in, 0)+max(read, 0)+max(written, 0), max(out, 0), max(read, 0)
	return map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out, "prompt_tokens_details": map[string]any{"cached_tokens": read}}
}

// messageUsage is the opposite of chatUsage.
func messageUsage(u map[string]any) map[string]any {
	in, _ := oai.Int(u["prompt_tokens"])
	out, _ := oai.Int(u["completion_tokens"])
	d, _ := u["prompt_tokens_details"].(map[string]any)
	cached, ok := oai.Int(d["cached_tokens"])
	if !ok {
		cached, _ = oai.Int(u["prompt_cache_hit_tokens"])
	}
	in = max(in, 0)
	cached = min(max(cached, 0), in)
	return map[string]any{"input_tokens": in - cached, "cache_creation_input_tokens": int64(0), "cache_read_input_tokens": cached, "output_tokens": max(out, 0)}
}

// Rehydrate also reaches signatures and ids, which is harmless: none can hold a marker, because none has brackets.
func (dialect) Rehydrate(r *guard.Redactor, answer map[string]any) { guard.RehydrateJSON(r, answer) }

func (dialect) ErrorBody(e *oai.Error) map[string]any {
	m := map[string]any{}
	maps.Copy(m, e.Extra)
	m["type"], m["message"] = errorType(e.Status), e.Message
	if e.Code != "" {
		m["code"] = e.Code
	}
	return map[string]any{"type": "error", "error": m}
}

// errorType names an error as Anthropic does. Clients decide by it, and by the status, whether to try again.
func errorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusConflict:
		return "conflict_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusGatewayTimeout:
		return "timeout_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	}
	if status >= 400 && status < 500 {
		return "invalid_request_error"
	}
	return "api_error"
}

// CountTokens estimates the input tokens of a request, for POST /v1/messages/count_tokens. It is the estimate of the cost guard,
// without what no model reads: settings, and the encrypted part of thinking.
func CountTokens(body map[string]any) int {
	b := map[string]any{}
	for _, k := range []string{"system", "tools", "tool_choice", "messages"} {
		if v, ok := body[k]; ok {
			b[k] = v
		}
	}
	if l, ok := b["messages"].([]any); ok {
		out := make([]any, len(l))
		for i, e := range l {
			out[i] = withoutSecrets(e)
		}
		b["messages"] = out
	}
	return max(int(guard.WorstCase(b, guard.EndpointMessages).InputTokens), 1)
}

func withoutSecrets(message any) any {
	m, _ := message.(map[string]any)
	l, _ := m["content"].([]any)
	if oai.Role(m) != "assistant" || l == nil {
		return message
	}
	out := make([]any, len(l))
	for i, e := range l {
		if b, _ := e.(map[string]any); isThinking(b) {
			e = str(b, "thinking")
		}
		out[i] = e
	}
	return map[string]any{"role": m["role"], "content": out}
}
