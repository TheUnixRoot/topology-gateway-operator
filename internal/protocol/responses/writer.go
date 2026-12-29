package responses

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// kind of a text that is streamed.
type kind struct {
	event   string // its events are event+".delta" and event+".done"
	index   string // key of its position in the item, if it has one
	wrapper string // prefix of the ".added" and ".done" events around it, if it is a part
	part    string // type of the part
	field   string // key of the text in the ".done" event, and in the part or the item
	list    string // key of the parts in the item
	channel string // for the detector of repetitions; empty for what nobody reads
}

var (
	outputText    = &kind{"response.output_text", "content_index", "response.content_part", "output_text", "text", "content", "content"}
	refusal       = &kind{"response.refusal", "content_index", "response.content_part", "refusal", "refusal", "content", "content"}
	reasoningText = &kind{"response.reasoning_text", "content_index", "response.content_part", "reasoning_text", "text", "content", "reasoning"}
	summaryText   = &kind{"response.reasoning_summary_text", "summary_index", "response.reasoning_summary_part", "summary_text", "text", "summary", "reasoning"}
	arguments     = &kind{event: "response.function_call_arguments", field: "arguments"}
	customInput   = &kind{event: "response.custom_tool_call_input", field: "input"}

	kinds = []*kind{outputText, refusal, reasoningText, summaryText, arguments, customInput}
)

// value of a part with this text.
func (k *kind) value(text string) map[string]any {
	v := map[string]any{"type": k.part, k.field: text}
	if k == outputText {
		v["annotations"], v["logprobs"] = []any{}, []any{}
	}
	return v
}

// part is one text of an item.
type part struct {
	*kind
	at     int64
	key    string // of what guard.Pieces holds back
	place  guard.Place
	begun  bool // place is known
	text   strings.Builder
	tail   string         // the beginning of a character that is not complete
	said   bool           // the ".done" event of the text was sent
	closed bool           // and the one of the part
	final  map[string]any // the part as the backend finished it
}

// item of the output.
type item struct {
	index int64
	id    string
	head  map[string]any // as it was announced; nil for one that the backend never announced
	parts []*part
	input *inputText     // unpacks the input of a custom tool
	final map[string]any // set when it is finished
}

func (it *item) is(typ string) bool { return it.head["type"] == typ }

// part of an item, or nil.
func (it *item) part(k *kind, at int64) *part {
	for _, p := range it.parts {
		if p.event == k.event && p.at == at {
			return p
		}
	}
	return nil
}

// newPart registers a part without telling the client.
func (it *item) newPart(k *kind, at int64) *part {
	p := &part{kind: k, at: at, key: strconv.FormatInt(it.index, 10) + "/" + k.event + "/" + strconv.FormatInt(at, 10)}
	it.parts = append(it.parts, p)
	return p
}

// writer keeps the state of the answer as the client knows it and writes the events.
type writer struct {
	pieces  *guard.Pieces
	resp    map[string]any // the response object without its output
	items   []*item
	usage   map[string]any // as the client gets it
	seq     int64
	out     []protocol.Event
	texts   []protocol.Text
	errored bool           // an error event was sent
	over    bool           // the last event was sent
	last    map[string]any // its response object
}

// begin forgets the events of the last call.
func (w *writer) begin() { w.out, w.texts = nil, nil }

func (w *writer) emit(name string, data map[string]any) {
	data["type"], data["sequence_number"] = name, w.seq
	w.seq++
	w.out = append(w.out, protocol.Event{Name: name, Data: data})
}

// start sends the events that open every stream.
func (w *writer) start() {
	for _, status := range []string{"response.created", "response.in_progress"} {
		r := maps.Clone(w.resp)
		r["status"], r["output"] = "in_progress", []any{}
		w.emit(status, map[string]any{"response": r})
	}
}

func (w *writer) place(it *item, p *part) map[string]any {
	e := map[string]any{"output_index": it.index, "item_id": it.id}
	if p != nil && p.index != "" {
		e[p.index] = p.at
	}
	return e
}

func (w *writer) open(it *item) {
	w.items = append(w.items, it)
	w.emit("response.output_item.added", map[string]any{"output_index": it.index, "item": maps.Clone(it.head)})
}

func (w *writer) openPart(it *item, k *kind, at int64) *part {
	p := it.newPart(k, at)
	if k.wrapper != "" {
		e := w.place(it, p)
		e["part"] = k.value("")
		w.emit(k.wrapper+".added", e)
	}
	return p
}

// add sends the next piece of a text, without what could be the beginning of a marker or of a character. event is the one of the
// backend, whose other fields are kept, or nil.
func (w *writer) add(it *item, p *part, piece string, event map[string]any) {
	if s := strings.TrimLeft(piece, " \t\r\n"); s != "" && !p.begun {
		p.begun = true
		switch {
		case strings.Contains(p.event, "arguments") && strings.IndexByte(`{["`, s[0]) >= 0:
			p.place = guard.Document
		case strings.Contains(p.event, "arguments") || strings.Contains(p.event, "input") || strings.Contains(p.event, "command"):
			p.place = guard.Argument
		}
	}
	w.say(it, p, w.pieces.Add(p.key, piece, p.place), event, piece == "")
}

func (w *writer) say(it *item, p *part, s string, event map[string]any, always bool) {
	s = p.tail + s
	whole := len(s) - partialRune(s)
	p.tail, s = strings.Clone(s[whole:]), s[:whole]
	probs, _ := event["logprobs"].([]any)
	if s == "" && len(probs) == 0 && (event == nil || !always) {
		return
	}
	p.text.WriteString(s)
	if event == nil {
		event = w.place(it, p)
	}
	event["delta"] = s
	if p.kind == outputText && event["logprobs"] == nil {
		event["logprobs"] = []any{}
	}
	w.emit(p.event+".delta", event)
	if p.channel != "" && s != "" {
		w.texts = append(w.texts, protocol.Text{Channel: p.channel + "/" + strconv.FormatInt(it.index, 10) + "/" + strconv.FormatInt(p.at, 10), Text: s})
	}
}

// partialRune returns how many bytes at the end of s are the beginning of a character.
func partialRune(s string) int {
	for n := 1; n < utf8.UTFMax && n <= len(s); n++ {
		if c := s[len(s)-n]; utf8.RuneStart(c) {
			if c >= utf8.RuneSelf && !utf8.FullRuneInString(s[len(s)-n:]) {
				return n
			}
			return 0
		}
	}
	return 0
}

// release sends what was held back. It was no marker and no character after all.
func (w *writer) release(it *item, p *part) {
	w.say(it, p, w.pieces.Rest(p.key), nil, false)
	if t := p.tail; t != "" {
		p.tail = ""
		w.say(it, p, strings.ToValidUTF8(t, "\uFFFD"), nil, false)
	}
}

func (w *writer) closePart(it *item, p *part) {
	if !p.said {
		p.said = true
		w.release(it, p)
		if p.field != "" { // the backend has its own events for the others
			e := w.place(it, p)
			e[p.field] = p.text.String()
			switch p.kind {
			case outputText:
				e["logprobs"] = []any{}
			case arguments:
				e["name"] = it.head["name"]
			}
			w.emit(p.event+".done", e)
		}
	}
	if !p.closed {
		p.closed = true
		if p.wrapper != "" {
			p.final = p.value(p.text.String())
			e := w.place(it, p)
			e["part"] = maps.Clone(p.final)
			w.emit(p.wrapper+".done", e)
		}
	}
}

// close finishes an item and tells whether it is a tool call that was cut short. ok says that the backend finished its answer.
func (w *writer) close(it *item, ok bool, status string) (cut bool) {
	if it.final != nil {
		return false
	}
	if it.head == nil { // the client does not know it either
		for _, p := range it.parts {
			w.release(it, p)
		}
		return false
	}
	withhold := false
	switch {
	case it.is("function_call"):
		p := it.part(arguments, 0)
		if p == nil {
			p = it.newPart(arguments, 0)
		}
		if ok && !p.said && !p.begun && strings.TrimSpace(p.text.String()) == "" {
			w.add(it, p, "{}", nil) // some servers send nothing for a tool without parameters
		}
		if status = "completed"; !ok && !p.said {
			w.release(it, p)
			if cut = !json.Valid([]byte(p.text.String())); cut {
				status = "incomplete"
			}
		}
	case it.is("custom_tool_call"):
		p := it.part(customInput, 0)
		if p == nil {
			p = it.newPart(customInput, 0)
		}
		whole := ok || p.said
		if it.input != nil {
			var rest string
			rest, whole = it.input.end(ok)
			w.add(it, p, rest, nil)
		}
		if status = "completed"; !whole {
			// Agents run a call as soon as it is done, whatever its status. Half of a JSON document does no harm, but half of a
			// script or of a command may. So the client never gets the last events of this call.
			w.release(it, p)
			cut, withhold, status = true, true, "incomplete"
		}
	case !ok && !it.is("message") && !it.is("reasoning"): // a tool of the provider
		status = "incomplete"
	}
	if !withhold {
		for _, p := range it.parts {
			w.closePart(it, p)
		}
	}
	it.finish(status)
	if !withhold {
		w.emit("response.output_item.done", map[string]any{"output_index": it.index, "item": maps.Clone(it.final)})
	}
	return cut
}

// finish builds the item from its parts and frees them.
func (it *item) finish(status string) {
	f := maps.Clone(it.head)
	f["status"] = status
	lists := map[string][]any{}
	for _, p := range it.parts {
		switch {
		case p.list != "":
			v := p.final
			if v == nil {
				v = p.value(p.text.String())
			}
			lists[p.list] = append(lists[p.list], v)
		case p.field != "":
			f[p.field] = p.text.String()
		}
	}
	for k, l := range lists {
		f[k] = l
	}
	it.final, it.parts, it.input = f, nil, nil
}

// closeAll finishes every item and tells whether a tool call was cut short.
func (w *writer) closeAll(ok bool, status string) (cut bool) {
	for _, it := range w.items {
		cut = w.close(it, ok, status) || cut
	}
	return cut
}

func (w *writer) output() []any {
	out := []any{}
	for _, it := range slices.SortedStableFunc(slices.Values(w.items), func(a, b *item) int { return cmp.Compare(a.index, b.index) }) {
		if it.final != nil {
			out = append(out, it.final)
		}
	}
	return out
}

// Reasons of an incomplete answer.
const (
	reasonLength = "max_output_tokens"
	reasonFilter = "content_filter"
)

// end sends the last event. reason is empty for a complete answer.
func (w *writer) end(reason string) {
	r := maps.Clone(w.resp)
	r["output"], r["usage"], r["status"] = w.output(), nil, "completed"
	if w.usage != nil {
		r["usage"] = w.usage
	}
	if reason != "" {
		r["status"], r["incomplete_details"] = "incomplete", map[string]any{"reason": reason}
	} else {
		r["completed_at"] = time.Now().Unix()
	}
	w.over, w.last = true, r
	w.emit("response."+r["status"].(string), map[string]any{"response": r})
}

// fail closes the answer after an error. The event has the fields of the API and, in error, the form that official clients raise.
func (w *writer) fail(e *oai.Error) {
	w.closeAll(false, "incomplete")
	if !w.errored {
		w.errored = true
		w.emit("error", map[string]any{"code": e.Code, "message": e.Message, "param": nil, "error": e.Body()["error"]})
	}
	r := maps.Clone(w.resp)
	r["status"], r["output"], r["usage"] = "failed", w.output(), nil
	if w.usage != nil {
		r["usage"] = w.usage
	}
	r["error"] = map[string]any{"code": e.Code, "message": e.Message}
	w.over, w.last = true, r
	w.emit("response.failed", map[string]any{"response": r})
}
