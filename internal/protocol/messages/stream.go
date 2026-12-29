package messages

import (
	"maps"
	"reflect"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// Channels of the visible text.
const (
	answerChannel   = "text"
	thinkingChannel = "thinking"
)

// writer keeps the order that this API guarantees: message_start, one block after the other with consecutive numbers,
// message_delta, message_stop. Nothing follows an error or the end.
type writer struct {
	model string
	out   []protocol.Event
	texts []protocol.Text

	started, done bool
	open          string // type of the open block
	index         int    // of the open block, or of the next one
}

func (w *writer) emit(data map[string]any) {
	w.out = append(w.out, protocol.Event{Name: str(data, "type"), Data: data})
}

// take returns the events since the last call.
func (w *writer) take() []protocol.Event {
	out := w.out
	w.out = nil
	return out
}

func (w *writer) Texts() []protocol.Text { return w.texts }

func (w *writer) text(channel, s string) {
	if s != "" {
		w.texts = append(w.texts, protocol.Text{Channel: channel, Text: s})
	}
}

func (w *writer) start(id, model string) {
	if !w.started {
		w.started = true
		w.emit(map[string]any{"type": "message_start", "message": message(id, or(model, w.model), []any{})})
	}
}

func (w *writer) startBlock(block map[string]any) {
	w.open = str(block, "type")
	w.emit(map[string]any{"type": "content_block_start", "index": w.index, "content_block": block})
}

func (w *writer) delta(d map[string]any) {
	w.emit(map[string]any{"type": "content_block_delta", "index": w.index, "delta": d})
}

func (w *writer) stopBlock() {
	if w.open != "" {
		w.emit(map[string]any{"type": "content_block_stop", "index": w.index})
		w.open = ""
		w.index++
	}
}

func (w *writer) stop(delta, usage map[string]any) {
	w.emit(map[string]any{"type": "message_delta", "delta": delta, "usage": usage})
	w.finish()
}

func (w *writer) finish() {
	w.emit(map[string]any{"type": "message_stop"})
	w.done = true
}

func (w *writer) fail(e *oai.Error) []protocol.Event {
	w.emit(Dialect.ErrorBody(e))
	w.done = true
	return w.take()
}

// chatRelay translates a stream of chat completion chunks. Texts pass at once. Tool calls wait for the end of the stream: their
// pieces may be interleaved, which this API cannot express, and only complete arguments can be checked. Anthropic also holds the
// input of tools back. Meanwhile the client gets a ping per chunk, or it would take the stream for dead.
type chatRelay struct {
	writer
	a       *adapter
	taken   map[string]bool // ids of the calls in this answer
	calls   calls
	finish  string
	matched any
	refused bool
	usage   map[string]any
}

func (r *chatRelay) Push(e map[string]any) []protocol.Event {
	r.texts = nil
	if r.done {
		return nil
	}
	if v := e["error"]; v != nil {
		return r.Fail(upstreamError(v))
	}
	r.start(str(e, "id"), str(e, "model"))
	if u, ok := e["usage"].(map[string]any); ok {
		r.usage = u
	}
	l, _ := e["choices"].([]any)
	for _, v := range l {
		c, _ := v.(map[string]any)
		if i, _ := oai.Int(c["index"]); i != 0 { // only one was asked for
			continue
		}
		d, _ := c["delta"].(map[string]any)
		if s := reasoning(d); s != "" {
			r.text(thinkingChannel, s)
			if !r.a.quiet {
				r.write("thinking", "thinking_delta", s)
			}
		}
		if s := str(d, "refusal"); s != "" {
			r.refused = true
			r.write("text", "text_delta", s)
		}
		if s := plain(d["content"]); s != "" {
			r.text(answerChannel, s)
			r.write("text", "text_delta", s)
		}
		r.calls.add(d)
		if s := str(c, "finish_reason"); s != "" {
			r.finish, r.matched = s, c["stop_reason"]
		}
	}
	if len(r.out) == 0 {
		r.emit(map[string]any{"type": "ping"})
	}
	return r.take()
}

func (r *chatRelay) write(kind, delta, s string) {
	if r.open != kind {
		r.stopBlock()
		b := map[string]any{"type": kind, kind: ""}
		if kind == "thinking" {
			b["signature"] = "" // Prepare knows the block by it when the conversation moves to Anthropic
		}
		r.startBlock(b)
	}
	r.delta(map[string]any{"type": delta, kind: s})
}

func (r *chatRelay) End() []protocol.Event {
	if r.done {
		return nil
	}
	return r.close(r.calls, r.finish)
}

// Cut keeps the tool calls that are complete.
func (r *chatRelay) Cut() []protocol.Event {
	if r.done {
		return nil
	}
	var whole calls
	for _, c := range r.calls {
		if _, ok := c.input(); ok && c.args.Len() > 0 && c.name != "" {
			whole = append(whole, c)
		}
	}
	return r.close(whole, "stop")
}

func (r *chatRelay) close(l calls, finish string) []protocol.Event {
	r.start("", "")
	r.stopBlock()
	for _, c := range l {
		input, _ := c.input()
		r.startBlock(r.a.toolUse(c, map[string]any{}, r.taken))
		r.delta(map[string]any{"type": "input_json_delta", "partial_json": string(oai.Encode(input))})
		r.stopBlock()
	}
	r.stop(stopFields(r.a.stop(finish, r.matched, len(l) > 0, r.refused)), messageUsage(r.usage))
	return r.take()
}

// Fail gives up the tool calls: the client must not run half of one.
func (r *chatRelay) Fail(e *oai.Error) []protocol.Event {
	if r.done {
		return nil
	}
	r.stopBlock()
	return r.fail(e)
}

func (r *chatRelay) Usage() map[string]any { return r.usage }

// nativeRelay passes the events of a Messages backend with the original values in place.
type nativeRelay struct {
	writer
	red    *guard.Redactor
	pieces *guard.Pieces
	from   int64          // number of the open block at the backend
	tools  bool           // a complete tool_use block was sent
	input  map[string]any // of the open tool block, when it came whole at the start: clients only read it from deltas
	ended  bool           // message_delta was sent
	usage  map[string]any // message_start and message_delta have parts of it
}

// deltaFields has the text of the deltas that arrive in pieces.
var deltaFields = map[string]string{"text_delta": "text", "thinking_delta": "thinking", "input_json_delta": "partial_json", "compaction_delta": "content"}

const held = "" // the only channel of pieces, because only one block is open at a time

func (r *nativeRelay) Push(e map[string]any) []protocol.Event {
	r.texts = nil
	if r.done {
		return nil
	}
	switch kind := str(e, "type"); kind {
	case "message_start":
		m, _ := e["message"].(map[string]any)
		r.count(m["usage"])
		switch {
		case r.started:
		case m == nil:
			r.start("", "")
		default:
			guard.RehydrateJSON(r.red, m)
			first, _ := m["content"].([]any)
			m["content"] = []any{}
			for k, v := range message("", r.model, []any{}) { // SDKs add to the usage and to the content without a check
				if v != nil && reflect.TypeOf(m[k]) != reflect.TypeOf(v) {
					m[k] = v
				}
			}
			r.started = true
			r.emit(e)
			for _, v := range first { // empty in practice, but nothing says so
				if b, _ := v.(map[string]any); str(b, "type") != "" {
					r.begin(b)
					r.tools = r.tools || r.open == "tool_use"
					r.stopBlock()
				}
			}
		}
	case "content_block_start":
		b, _ := e["content_block"].(map[string]any)
		if str(b, "type") == "" {
			break
		}
		r.start("", "")
		r.stopBlock()
		r.from, _ = oai.Int(e["index"])
		r.begin(b)
	case "content_block_delta":
		d, _ := e["delta"].(map[string]any)
		if str(d, "type") == "" {
			break
		}
		if n, _ := oai.Int(e["index"]); r.open == "" || n != r.from || !fits(r.open, str(d, "type")) {
			if !r.resume(n, str(d, "type")) {
				break
			}
		}
		r.piece(d)
	case "content_block_stop":
		if n, _ := oai.Int(e["index"]); n == r.from {
			r.tools = r.tools || r.open == "tool_use"
			r.stopBlock()
		}
	case "message_delta":
		r.start("", "")
		r.stopBlock()
		r.count(e["usage"])
		if _, ok := e["delta"].(map[string]any); !ok {
			break
		}
		u, _ := e["usage"].(map[string]any)
		if _, ok := oai.Int(u["output_tokens"]); !ok {
			e["usage"] = r.output()
		}
		guard.RehydrateJSON(r.red, e)
		r.ended = true
		r.emit(e)
	case "message_stop":
		return r.End()
	case "error":
		r.abandon()
		if m, _ := e["error"].(map[string]any); str(m, "type") == "" || str(m, "message") == "" {
			return r.fail(upstreamError(e["error"]))
		}
		r.emit(e)
		r.done = true
	case "":
	default: // ping, and events from the future
		guard.RehydrateJSON(r.red, e)
		r.emit(e)
	}
	return r.take()
}

func (r *nativeRelay) begin(b map[string]any) {
	kind := str(b, "type")
	initial, isText := "", kind == "text" || kind == "thinking"
	if isText { // empty in practice, but nothing says so
		initial = str(b, kind)
		b[kind] = ""
	}
	guard.RehydrateJSON(r.red, b)
	r.input = nil
	if isTool(kind) {
		b["id"], b["name"] = or(str(b, "id"), newID("toolu_")), or(str(b, "name"), "unknown")
		if m, _ := b["input"].(map[string]any); len(m) > 0 {
			r.input = m
		}
		b["input"] = map[string]any{}
	}
	r.startBlock(b)
	if initial != "" {
		r.piece(map[string]any{"type": kind + "_delta", kind: initial})
	}
}

func isTool(block string) bool { return strings.HasSuffix(block, "tool_use") }

// fits tells whether a block takes a delta. Clients stop at one of another type. What is not known passes.
func fits(block, delta string) bool {
	if block != "text" && block != "thinking" && !isTool(block) {
		return true
	}
	switch delta {
	case "text_delta":
		return block == "text"
	case "thinking_delta", "signature_delta":
		return block == "thinking"
	case "input_json_delta":
		return isTool(block)
	}
	return true
}

// resume opens a block for a delta whose own block is not open, or is of another type. The input of a tool is lost without its name.
func (r *nativeRelay) resume(index int64, delta string) bool {
	var b map[string]any
	switch delta {
	case "text_delta":
		b = textBlock("")
	case "thinking_delta":
		b = map[string]any{"type": "thinking", "thinking": "", "signature": ""}
	default:
		return false
	}
	r.start("", "")
	r.stopBlock()
	r.from = index
	r.startBlock(b)
	return true
}

func (r *nativeRelay) piece(d map[string]any) {
	kind := str(d, "type")
	field := deltaFields[kind]
	s, ok := d[field].(string)
	if !ok && field != "" && kind != "compaction_delta" { // clients append it unseen. A compaction that failed has null
		d[field], ok = "", true
	}
	switch {
	case ok:
		if s != "" {
			r.input = nil
		}
		place := guard.Text
		if kind == "input_json_delta" {
			place = guard.Document
		}
		out := r.pieces.Add(held, s, place)
		if out == "" && s != "" && len(d) == 2 {
			return // held back
		}
		d[field] = out
		r.visible(out)
	case kind == "signature_delta": // the last one of its block
		r.release()
	default:
		guard.RehydrateJSON(r.red, d)
	}
	r.delta(d)
}

func (r *nativeRelay) visible(s string) {
	switch r.open {
	case "text":
		r.text(answerChannel, s)
	case "thinking":
		r.text(thinkingChannel, s)
	}
}

// release sends what looked like the beginning of a marker and was none.
func (r *nativeRelay) release() {
	s := r.pieces.Rest(held)
	if s == "" {
		return
	}
	kind, field := "input_json_delta", "partial_json"
	switch r.open {
	case "text", "thinking":
		kind, field = r.open+"_delta", r.open
		r.visible(s)
	case "compaction":
		kind, field = "compaction_delta", "content"
	}
	r.delta(map[string]any{"type": kind, field: s})
}

func (r *nativeRelay) stopBlock() {
	r.release()
	if r.input != nil {
		r.delta(map[string]any{"type": "input_json_delta", "partial_json": string(oai.Encode(r.input))})
		r.input = nil
	}
	r.writer.stopBlock()
}

// End adds what the backend left out.
func (r *nativeRelay) End() []protocol.Event {
	if r.done {
		return nil
	}
	r.start("", "")
	reason := "end_turn"
	if r.open == "tool_use" {
		reason = "max_tokens" // the input is incomplete, and the client must not run it
	} else if r.tools {
		reason = "tool_use"
	}
	r.stopBlock()
	if r.ended {
		r.finish()
	} else {
		r.stop(stopFields(reason, nil), r.output())
	}
	return r.take()
}

func (r *nativeRelay) Cut() []protocol.Event { return r.End() }

func (r *nativeRelay) Fail(e *oai.Error) []protocol.Event {
	if r.done {
		return nil
	}
	r.abandon()
	return r.fail(e)
}

// abandon closes the open block before an error, unless it is a tool: its input is incomplete, and some clients run a tool as soon
// as its block ends. The API itself closes nothing here.
func (r *nativeRelay) abandon() {
	if r.open == "tool_use" {
		r.release()
	} else {
		r.stopBlock()
	}
}

func (r *nativeRelay) count(usage any) {
	u, _ := usage.(map[string]any)
	for k, v := range u {
		if v != nil {
			r.usage[k] = v
		}
	}
}

// output is the usage of a message_delta that the backend did not send.
func (r *nativeRelay) output() map[string]any {
	u := maps.Clone(r.usage)
	if n, ok := oai.Int(u["output_tokens"]); !ok || n < 0 {
		u["output_tokens"] = 0
	}
	return u
}

func (r *nativeRelay) Usage() map[string]any { return chatUsage(r.usage) }
