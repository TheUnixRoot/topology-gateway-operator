package mock

import (
	"hash/fnv"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
)

type object = map[string]any

const id = "bench-1"

type chat struct{}

func (chat) usage(a *answer) object {
	return object{"prompt_tokens": a.in, "completion_tokens": a.out, "total_tokens": a.in + a.out}
}

func (c chat) json(a *answer) object {
	m, finish := object{"role": "assistant", "content": a.text()}, "stop"
	if a.tool != "" {
		m["tool_calls"], finish = []any{object{"id": "call_1", "type": "function", "function": object{"name": a.tool, "arguments": a.arguments()}}}, "tool_calls"
	}
	return object{"id": id, "object": "chat.completion", "created": 0, "model": a.model, "usage": c.usage(a),
		"choices": []any{object{"index": 0, "message": m, "finish_reason": finish}}}
}

func (c chat) events(a *answer, send func(string, object, bool) bool) bool {
	chunk := func(delta object, finish any, token bool) bool {
		return send("", object{"id": id, "object": "chat.completion.chunk", "created": 0, "model": a.model,
			"choices": []any{object{"index": 0, "delta": delta, "finish_reason": finish}}}, token)
	}
	if !chunk(object{"role": "assistant", "content": ""}, nil, false) {
		return false
	}
	for _, p := range a.pieces {
		if !chunk(object{"content": p}, nil, true) {
			return false
		}
	}
	finish := "stop"
	if a.tool != "" {
		finish = "tool_calls"
		if !chunk(object{"tool_calls": []any{object{"index": 0, "id": "call_1", "type": "function", "function": object{"name": a.tool, "arguments": ""}}}}, nil, false) {
			return false
		}
		for _, p := range a.args {
			if !chunk(object{"tool_calls": []any{object{"index": 0, "function": object{"arguments": p}}}}, nil, true) {
				return false
			}
		}
	}
	if !chunk(object{}, finish, false) {
		return false
	}
	return !a.usage || send("", object{"id": id, "object": "chat.completion.chunk", "created": 0, "model": a.model, "choices": []any{}, "usage": c.usage(a)}, false)
}

func (chat) end() string { return "data: [DONE]\n\n" }

type responses struct{}

func (responses) text(s, status string) object {
	return object{"type": "message", "id": "msg_1", "role": "assistant", "status": status, "content": []any{object{"type": "output_text", "text": s, "annotations": []any{}}}}
}

func (responses) call(a *answer, args, status string) object {
	return object{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": a.tool, "arguments": args, "status": status}
}

func (r responses) json(a *answer) object {
	out := []any{r.text(a.text(), "completed")}
	if a.tool != "" {
		out = append(out, r.call(a, a.arguments(), "completed"))
	}
	return object{"id": "resp_1", "object": "response", "created_at": 0, "status": "completed", "model": a.model, "output": out,
		"usage": object{"input_tokens": a.in, "output_tokens": a.out, "total_tokens": a.in + a.out}}
}

func (r responses) events(a *answer, send func(string, object, bool) bool) bool {
	seq := 0
	ev := func(name string, token bool, data object) bool {
		data["type"], data["sequence_number"] = name, seq
		seq++
		return send(name, data, token)
	}
	open := object{"id": "resp_1", "object": "response", "created_at": 0, "status": "in_progress", "model": a.model, "output": []any{}}
	begin := r.text("", "in_progress")
	begin["content"] = []any{}
	part := func(s string) object { return object{"type": "output_text", "text": s, "annotations": []any{}} }
	at := func(i int, item string, more object) object {
		more["output_index"], more["item_id"] = i, item
		return more
	}
	if !ev("response.created", false, object{"response": open}) || !ev("response.output_item.added", false, object{"output_index": 0, "item": begin}) ||
		!ev("response.content_part.added", false, at(0, "msg_1", object{"content_index": 0, "part": part("")})) {
		return false
	}
	for _, p := range a.pieces {
		if !ev("response.output_text.delta", true, at(0, "msg_1", object{"content_index": 0, "delta": p})) {
			return false
		}
	}
	if !ev("response.output_text.done", false, at(0, "msg_1", object{"content_index": 0, "text": a.text()})) ||
		!ev("response.content_part.done", false, at(0, "msg_1", object{"content_index": 0, "part": part(a.text())})) ||
		!ev("response.output_item.done", false, object{"output_index": 0, "item": r.text(a.text(), "completed")}) {
		return false
	}
	if a.tool != "" {
		if !ev("response.output_item.added", false, object{"output_index": 1, "item": r.call(a, "", "in_progress")}) {
			return false
		}
		for _, p := range a.args {
			if !ev("response.function_call_arguments.delta", true, at(1, "fc_1", object{"delta": p})) {
				return false
			}
		}
		if !ev("response.function_call_arguments.done", false, at(1, "fc_1", object{"arguments": a.arguments()})) ||
			!ev("response.output_item.done", false, object{"output_index": 1, "item": r.call(a, a.arguments(), "completed")}) {
			return false
		}
	}
	return ev("response.completed", false, object{"response": r.json(a)})
}

func (responses) end() string { return "" }

type messages struct{}

func (messages) reason(a *answer) string {
	if a.tool != "" {
		return "tool_use"
	}
	return "end_turn"
}

func (m messages) json(a *answer) object {
	content := []any{object{"type": "text", "text": a.text()}}
	if a.tool != "" {
		content = append(content, object{"type": "tool_use", "id": "toolu_1", "name": a.tool, "input": object{"text": a.text()}})
	}
	return object{"id": "msg_1", "type": "message", "role": "assistant", "model": a.model, "content": content, "stop_reason": m.reason(a), "stop_sequence": nil,
		"usage": object{"input_tokens": a.in, "output_tokens": a.out}}
}

func (m messages) events(a *answer, send func(string, object, bool) bool) bool {
	ev := func(name string, token bool, data object) bool {
		data["type"] = name
		return send(name, data, token)
	}
	start := object{"id": "msg_1", "type": "message", "role": "assistant", "model": a.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": object{"input_tokens": a.in, "output_tokens": 1}}
	block := func(i int, open object, kind, field string, pieces []string) bool {
		if !ev("content_block_start", false, object{"index": i, "content_block": open}) {
			return false
		}
		for _, p := range pieces {
			if !ev("content_block_delta", true, object{"index": i, "delta": object{"type": kind, field: p}}) {
				return false
			}
		}
		return ev("content_block_stop", false, object{"index": i})
	}
	return ev("message_start", false, object{"message": start}) &&
		block(0, object{"type": "text", "text": ""}, "text_delta", "text", a.pieces) &&
		(a.tool == "" || block(1, object{"type": "tool_use", "id": "toolu_1", "name": a.tool, "input": object{}}, "input_json_delta", "partial_json", a.args)) &&
		ev("message_delta", false, object{"delta": object{"stop_reason": m.reason(a), "stop_sequence": nil}, "usage": object{"output_tokens": a.out}}) &&
		ev("message_stop", false, object{})
}

func (messages) end() string { return "" }

// embeddings hashes words into a small vector: texts with common words are close.
func embeddings(body map[string]any) (map[string]any, string) {
	in, _ := body["input"].([]any)
	if s, ok := body["input"].(string); ok {
		in = []any{s}
	}
	if len(in) == 0 {
		return nil, "input is required"
	}
	data, tokens := make([]any, len(in)), 0
	for i, e := range in {
		s, ok := e.(string)
		if !ok {
			return nil, "input must hold strings"
		}
		v := make([]float64, 64)
		v[0] = 1e-3
		sum := 0.0
		for w := range strings.FieldsSeq(strings.ToLower(s)) {
			h := fnv.New32a()
			_, _ = io.WriteString(h, w)
			v[h.Sum32()%64]++
			tokens++
		}
		for _, x := range v {
			sum += x * x
		}
		for k := range v {
			v[k] /= math.Sqrt(sum)
		}
		data[i] = object{"object": "embedding", "index": i, "embedding": v}
	}
	return object{"object": "list", "model": body["model"], "data": data, "usage": object{"prompt_tokens": tokens, "total_tokens": tokens}}, ""
}

// decide answers System 1 questions with the first option of each.
func decide(body map[string]any) (map[string]any, string) {
	questions, _ := body["questions"].(map[string]any)
	if body["state"] == nil || len(questions) == 0 {
		return nil, "state and questions are required"
	}
	answers := object{}
	for name, e := range questions {
		q, _ := e.(map[string]any)
		switch q["type"] {
		case "noul":
			answers[name] = object{"type": "noul", "noul": 0.9}
		case "score":
			answers[name] = object{"type": "score", "score": 1.5}
		case "box":
			answers[name] = object{"type": "box", "box": []float64{0.1, 0.1, 0.9, 0.9}}
		case "choice":
			criteria, _ := q["criteria"].(map[string]any)
			options := slices.Sorted(maps.Keys(criteria))
			if len(options) < 2 {
				return nil, "a choice needs at least two criteria"
			}
			p := object{}
			for _, o := range options {
				p[o] = 0.1 / float64(len(options)-1)
			}
			p[options[0]] = 0.9
			answers[name] = object{"type": "choice", "choice": options[0], "confidence": 0.9, "probabilities": p}
		default:
			return nil, "unknown type of question"
		}
	}
	return object{"answers": answers, "model": body["model"], "usage": object{"prompt_tokens": len(questions), "total_tokens": len(questions)}}, ""
}
