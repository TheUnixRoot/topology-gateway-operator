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
	tool   int64  // index of the tool call, or one of the constants below
}

const (
	noTool     = -1 // a text field
	legacyCall = -2 // delta.function_call, from before tool_calls
)

// StreamRehydrator undoes the markers of a chat completion stream, also when they arrive split between events. It holds back
// at most one partial marker per channel. Use one per stream; it is not safe for concurrent use.
type StreamRehydrator struct {
	r    *Redactor
	held map[channel]string
	open map[channel]*restorer
	meta map[string]any // id, model... of the stream, for the events of Flush
}

// NewStreamRehydrator returns a rehydrator for one answer. r may be nil.
func NewStreamRehydrator(r *Redactor) *StreamRehydrator {
	return &StreamRehydrator{r: r, held: map[channel]string{}, open: map[channel]*restorer{}, meta: map[string]any{"object": "chat.completion.chunk"}}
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
	x := s.open[c]
	if x == nil {
		to := Text
		switch c.field {
		case "function":
			to = Document
		case "custom":
			to = Argument
		}
		x = s.r.restorer(to)
		s.open[c] = x
	}
	return x.expand(t[:safe])
}

// Pieces undoes the markers of texts that arrive in pieces, one channel per key, for the streams that StreamRehydrator does not
// know. It holds back at most one partial marker per channel. It is not safe for concurrent use.
type Pieces struct {
	r    *Redactor
	held map[string]string
	open map[string]*restorer
}

// NewPieces returns the state of one answer. With a nil redactor every piece comes back as it is.
func NewPieces(r *Redactor) *Pieces {
	return &Pieces{r: r, held: map[string]string{}, open: map[string]*restorer{}}
}

// Add returns what can be sent of a channel after its next piece. to says what the text is.
func (p *Pieces) Add(key, piece string, to Place) string {
	if p.r == nil || len(p.r.Map) == 0 {
		return piece
	}
	t := p.held[key] + piece
	safe := len(t) - PartialMarker(t)
	if p.held[key] = t[safe:]; safe == len(t) {
		delete(p.held, key)
	}
	x := p.open[key]
	if x == nil {
		x = p.r.restorer(to)
		p.open[key] = x
	}
	return x.expand(t[:safe])
}

// Rest returns what is still held back when the channel ends. It never was a complete marker.
func (p *Pieces) Rest(key string) string {
	t := p.held[key]
	delete(p.held, key)
	delete(p.open, key)
	return t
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
			set(d, f, channel{idx, f, noTool})
		}
		call := func(v any, c channel) {
			o, _ := v.(map[string]any)
			if o == nil {
				return
			}
			if name, _ := o["name"].(string); name != "" {
				if n := s.r.Rehydrate(name); n != name {
					o["name"], changed = n, true
				}
			}
			set(o, toolFields[c.field], c)
		}
		calls, _ := d["tool_calls"].([]any)
		for j, e := range calls {
			tc, _ := e.(map[string]any)
			for obj := range toolFields {
				call(tc[obj], channel{idx, obj, index(tc, j)})
			}
		}
		call(d["function_call"], channel{idx, "function", legacyCall})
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
		switch c.tool {
		case noTool:
			appendText(d, c.field, t)
		case legacyCall:
			appendCall(d, "function_call", toolFields[c.field], t)
		default:
			appendTool(d, c, t)
		}
	}
	return released
}

func appendText(o map[string]any, field, t string) {
	prev, _ := o[field].(string)
	o[field] = prev + t
}

func appendCall(parent map[string]any, obj, field, t string) {
	o, _ := parent[obj].(map[string]any)
	if o == nil {
		o = map[string]any{}
		parent[obj] = o
	}
	appendText(o, field, t)
}

func appendTool(d map[string]any, c channel, t string) {
	calls, _ := d["tool_calls"].([]any)
	field := toolFields[c.field]
	for j, e := range calls {
		tc, _ := e.(map[string]any)
		if tc == nil || index(tc, j) != c.tool {
			continue
		}
		appendCall(tc, c.field, field, t)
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
