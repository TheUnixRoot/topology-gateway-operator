package guard

import (
	"cmp"
	"maps"
	"slices"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// textFields of a delta, in the order in which Flush reports them.
var textFields = []string{"content", "reasoning_content", "reasoning", "refusal"}

// toolFields maps the object of a tool call to its streamed text. Function arguments are JSON, custom input is plain text.
var toolFields = map[string]string{"function": "arguments", "custom": "input"}

// channel is one text that arrives in pieces.
type channel struct {
	choice int64
	field  string // a text field, or the object of a tool call
	tool   int64  // -1 for text fields
}

// StreamRehydrator undoes the markers of a chat completion stream, also when they arrive split between events. It holds back
// at most one partial marker per channel. Use one per stream; it is not safe for concurrent use.
type StreamRehydrator struct {
	r    *Redactor
	held map[channel]string
	meta map[string]any // id, model... of the stream, for the events of Flush
}

// NewStreamRehydrator returns a rehydrator for one answer. r may be nil.
func NewStreamRehydrator(r *Redactor) *StreamRehydrator {
	return &StreamRehydrator{r: r, held: map[channel]string{}, meta: map[string]any{"object": "chat.completion.chunk"}}
}

// piece appends a delta to its channel and returns what is safe to emit.
func (s *StreamRehydrator) piece(c channel, delta string) string {
	t := s.held[c] + delta
	safe := len(t) - PartialMarker(t)
	if safe < len(t) {
		s.held[c] = t[safe:]
	} else {
		delete(s.held, c)
	}
	return s.r.expand(t[:safe], c.field == "function")
}

// Event rehydrates one decoded event in place and tells whether it changed.
func (s *StreamRehydrator) Event(chunk map[string]any) (changed bool) {
	if s.r == nil || len(s.r.Map) == 0 {
		return false
	}
	for _, k := range []string{"id", "object", "created", "model"} {
		if v, ok := chunk[k]; ok {
			s.meta[k] = v
		}
	}
	set := func(o map[string]any, field string, c channel) {
		if d, _ := o[field].(string); d != "" {
			if n := s.piece(c, d); n != d {
				o[field], changed = n, true
			}
		}
	}
	choices, _ := chunk["choices"].([]any)
	for i, e := range choices {
		ch, _ := e.(map[string]any)
		if ch == nil {
			continue
		}
		idx := index(ch, i)
		d, _ := ch["delta"].(map[string]any)
		for _, f := range textFields {
			if parts, ok := d[f].([]any); ok { // content sent as parts: only complete markers
				RehydrateJSON(s.r, parts)
				changed = true
				continue
			}
			set(d, f, channel{idx, f, -1})
		}
		calls, _ := d["tool_calls"].([]any)
		for j, e := range calls {
			tc, _ := e.(map[string]any)
			for obj, field := range toolFields {
				o, _ := tc[obj].(map[string]any)
				if o == nil {
					continue
				}
				if name, _ := o["name"].(string); name != "" {
					if n := s.r.Rehydrate(name); n != name {
						o["name"], changed = n, true
					}
				}
				set(o, field, channel{idx, obj, index(tc, j)})
			}
		}
		if fin := ch["finish_reason"]; fin != nil && fin != "" {
			if d == nil {
				d = map[string]any{}
			}
			if s.release(idx, d) {
				ch["delta"], changed = d, true
			}
		}
	}
	return changed
}

func index(o map[string]any, position int) int64 {
	if n, ok := oai.Int(o["index"]); ok {
		return n
	}
	return int64(position)
}

// release appends to a delta everything held back for a choice. What is left never was a complete marker.
func (s *StreamRehydrator) release(choice int64, d map[string]any) (released bool) {
	for _, c := range s.channels() {
		if c.choice != choice {
			continue
		}
		t := s.held[c]
		delete(s.held, c)
		released = true
		if c.tool < 0 {
			prev, _ := d[c.field].(string)
			d[c.field] = prev + t
			continue
		}
		appendTool(d, c, t)
	}
	return released
}

func appendTool(d map[string]any, c channel, t string) {
	calls, _ := d["tool_calls"].([]any)
	field := toolFields[c.field]
	for j, e := range calls {
		tc, _ := e.(map[string]any)
		if tc == nil || index(tc, j) != c.tool {
			continue
		}
		o, _ := tc[c.field].(map[string]any)
		if o == nil {
			o = map[string]any{}
			tc[c.field] = o
		}
		prev, _ := o[field].(string)
		o[field] = prev + t
		return
	}
	d["tool_calls"] = append(calls, map[string]any{"index": c.tool, c.field: map[string]any{field: t}})
}

// channels with held text, in a stable order.
func (s *StreamRehydrator) channels() []channel {
	return slices.SortedFunc(maps.Keys(s.held), func(a, b channel) int {
		return cmp.Or(cmp.Compare(a.choice, b.choice), cmp.Compare(a.tool, b.tool), cmp.Compare(slices.Index(textFields, a.field), slices.Index(textFields, b.field)), cmp.Compare(a.field, b.field))
	})
}

// Flush returns the events, one per choice, with the text still held back when the stream ends without a finish_reason.
func (s *StreamRehydrator) Flush() []map[string]any {
	var out []map[string]any
	for len(s.held) > 0 {
		choice, d := s.channels()[0].choice, map[string]any{}
		s.release(choice, d)
		e := maps.Clone(s.meta)
		e["choices"] = []any{map[string]any{"index": choice, "delta": d, "finish_reason": nil}}
		out = append(out, e)
	}
	return out
}
