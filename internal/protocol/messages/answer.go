package messages

import (
	"crypto/rand"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// adapter is what an answer needs from its request. It does not change, so it may serve several answers.
type adapter struct {
	model string
	quiet bool              // the client does not want to see the thinking
	stops []string          // stop_sequences
	names map[string]string // names of tools that were shortened for the chat
	ids   map[string]bool   // of the tool calls in the conversation
}

func (dialect) Adapter(body map[string]any) protocol.Adapter {
	a := &adapter{model: str(body, "model"), names: map[string]string{}, ids: map[string]bool{}}
	th, _ := body["thinking"].(map[string]any)
	d := str(th, "display")
	a.quiet = th["type"] == "disabled" || d != "" && d != "summarized"
	l, _ := body["stop_sequences"].([]any)
	for _, s := range l {
		if s, _ := s.(string); s != "" {
			a.stops = append(a.stops, s)
		}
	}
	l, _ = body["tools"].([]any)
	for _, v := range l {
		t, _ := v.(map[string]any)
		if n := str(t, "name"); chatName(n) != n {
			a.names[chatName(n)] = n
		}
	}
	for _, m := range oai.Messages(body) {
		l, _ := m["content"].([]any)
		for _, v := range l {
			if b, _ := v.(map[string]any); b["type"] == "tool_use" {
				a.ids[str(b, "id")] = true
			}
		}
	}
	return a
}

func (a *adapter) FromChat() protocol.Relay {
	return &chatRelay{writer: writer{model: a.model}, a: a, taken: map[string]bool{}}
}

func (a *adapter) Native(r *guard.Redactor) protocol.Relay {
	return &nativeRelay{writer: writer{model: a.model}, red: r, pieces: guard.NewPieces(r), usage: map[string]any{}}
}

func (a *adapter) Answer(chat map[string]any) map[string]any {
	l, _ := chat["choices"].([]any)
	var choice map[string]any
	if len(l) > 0 {
		choice, _ = l[0].(map[string]any)
	}
	msg, _ := choice["message"].(map[string]any)
	content := []any{}
	if s := reasoning(msg); s != "" && !a.quiet {
		content = append(content, map[string]any{"type": "thinking", "thinking": s, "signature": ""})
	}
	refusal := str(msg, "refusal")
	if s := plain(msg["content"]) + refusal; s != "" {
		content = append(content, textBlock(s))
	}
	var calls calls
	calls.add(msg)
	taken := map[string]bool{}
	for _, c := range calls {
		input, _ := c.input()
		content = append(content, a.toolUse(c, input, taken))
	}
	reason, seq := a.stop(str(choice, "finish_reason"), choice["stop_reason"], len(calls) > 0, refusal != "")
	u, _ := chat["usage"].(map[string]any)
	m := message(str(chat, "id"), or(str(chat, "model"), a.model), content)
	m["usage"] = messageUsage(u)
	maps.Copy(m, stopFields(reason, seq))
	return m
}

func message(id, model string, content []any) map[string]any {
	return map[string]any{
		"id": or(id, newID("msg_")), "type": "message", "role": "assistant", "model": model, "content": content,
		"stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func newID(prefix string) string { return prefix + rand.Text()[:24] }

// reasoning has two names, and some servers send both with the same text.
func reasoning(m map[string]any) string {
	return or(plain(m["reasoning_content"]), plain(m["reasoning"]))
}

// plain text of a content that may come in parts.
func plain(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	var b strings.Builder
	l, _ := content.([]any)
	for _, p := range l {
		m, _ := p.(map[string]any)
		b.WriteString(str(m, "text"))
	}
	return b.String()
}

// stop translates a finish_reason. matched is the stop string that vLLM reports next to it.
func (a *adapter) stop(finish string, matched any, tools, refused bool) (reason string, sequence any) {
	s, _ := matched.(string)
	switch {
	case finish == "length":
		return "max_tokens", nil
	case finish == "content_filter", refused && !tools:
		return "refusal", nil
	case tools: // "stop" is common, too
		return "tool_use", nil
	case slices.Contains(a.stops, s):
		return "stop_sequence", s
	}
	return "end_turn", nil
}

func stopFields(reason string, sequence any) map[string]any {
	m := map[string]any{"stop_reason": reason, "stop_sequence": sequence}
	if reason == "refusal" {
		m["stop_details"] = map[string]any{"type": "refusal", "category": nil, "explanation": nil}
	}
	return m
}

// call is a tool call that is put together from its pieces.
type call struct {
	index    int64
	id, name string
	args     strings.Builder
}

type calls []*call

const legacyCall = -1 // function_call, from before tool_calls

// add reads the tool calls of a message or of a delta, and tells whether there were any.
func (l *calls) add(m map[string]any) bool {
	list, _ := m["tool_calls"].([]any)
	for i, v := range list {
		o, _ := v.(map[string]any)
		index, ok := oai.Int(o["index"])
		if !ok {
			index = int64(i)
		}
		f, _ := o["function"].(map[string]any)
		l.piece(index, str(o, "id"), f)
	}
	f, _ := m["function_call"].(map[string]any)
	if f != nil {
		l.piece(legacyCall, "", f)
	}
	return len(list) > 0 || f != nil
}

func (l *calls) piece(index int64, id string, f map[string]any) {
	var c *call
	for _, o := range slices.Backward(*l) {
		if o.index == index {
			c = o
			break
		}
	}
	name := str(f, "name")
	if c == nil || id != "" && c.id != "" && id != c.id && name != "" { // some servers give every call the index 0
		c = &call{index: index}
		*l = append(*l, c)
	}
	c.id, c.name = or(c.id, id), or(c.name, name)
	switch args := f["arguments"].(type) {
	case string:
		c.args.WriteString(args)
	case map[string]any:
		c.args.Write(oai.Encode(args))
	}
}

// input of a tool must be an object. Arguments that are none are wrapped, as Anthropic advises: the check of the client fails, and
// the model sees in the error what it wrote.
func (c *call) input() (input map[string]any, valid bool) {
	s := strings.TrimSpace(c.args.String())
	if s == "" || s == "null" {
		return map[string]any{}, true
	}
	if m, err := oai.DecodeObject([]byte(s)); err == nil {
		return m, true
	}
	return map[string]any{"INVALID_JSON": s}, false
}

func (a *adapter) toolUse(c *call, input map[string]any, taken map[string]bool) map[string]any {
	name := or(a.names[c.name], or(c.name, "unknown"))
	return map[string]any{"type": "tool_use", "id": a.toolID(c.id, taken), "name": name, "input": input}
}

// toolID keeps the id of the backend when it is one that Anthropic accepts, and that no other call of the conversation has: some
// servers count from 0 in every answer.
func (a *adapter) toolID(id string, taken map[string]bool) string {
	id = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, id)
	if id == "" || len(id) > 128 || taken[id] || a.ids[id] {
		id = newID("toolu_")
	}
	taken[id] = true
	return id
}

// upstreamError reads the error event of a chat stream.
func upstreamError(v any) *oai.Error {
	e := &oai.Error{Status: http.StatusBadGateway, Message: "The upstream reported an error."}
	m, _ := v.(map[string]any)
	if s, ok := v.(string); ok && s != "" {
		e.Message = s
	} else if s := str(m, "message"); s != "" {
		e.Message = s
	}
	switch c := m["code"].(type) {
	case string:
		e.Code = c
	case json.Number:
		if n, err := c.Int64(); err == nil && n >= 400 && n < 600 {
			e.Status = int(n)
		}
	}
	return e
}
