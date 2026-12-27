package responses

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// chatRelay translates chat completion chunks. Only the first choice exists in this API.
type chatRelay struct {
	a       *adapter
	w       writer
	started bool
	usage   map[string]any  // as the backend sent it
	block   *item           // the message or the reasoning that is being written
	calls   map[int64]*call // by index
	ids     map[string]bool // of calls
	finish  string
	cut     bool // a tool call was cut short
}

// call is a tool call. It is announced when its name is known.
type call struct {
	id   string
	it   *item
	args strings.Builder // before that
}

// legacyCall is the index of delta.function_call, from before tool_calls.
const legacyCall = -1

func (a *adapter) newChatRelay() *chatRelay {
	return &chatRelay{a: a, calls: map[int64]*call{}, ids: map[string]bool{}, w: writer{pieces: guard.NewPieces(nil), resp: a.newResponse()}}
}

func (c *chatRelay) Texts() []protocol.Text { return c.w.texts }
func (c *chatRelay) Usage() map[string]any  { return c.usage }

func (c *chatRelay) start(chunk map[string]any) {
	if c.started {
		return
	}
	c.started = true
	if m, _ := chunk["model"].(string); m != "" {
		c.w.resp["model"] = m
	}
	if n, ok := oai.Int(chunk["created"]); ok && n > 0 {
		c.w.resp["created_at"] = n
	}
	c.w.start()
}

func (c *chatRelay) Push(chunk map[string]any) []protocol.Event {
	c.w.begin()
	if c.w.over {
		return nil
	}
	c.start(chunk)
	if u, ok := chunk["usage"].(map[string]any); ok {
		c.usage, c.w.usage = u, fromChatUsage(u)
	}
	if t, ok := chunk["service_tier"].(string); ok {
		c.w.resp["service_tier"] = t
	}
	if e := chunk["error"]; e != nil {
		c.w.fail(backendError(e))
		return c.w.out
	}
	choices, _ := chunk["choices"].([]any)
	for _, e := range choices {
		ch, _ := e.(map[string]any)
		if n, _ := oai.Int(ch["index"]); ch == nil || n != 0 {
			continue
		}
		d, _ := ch["delta"].(map[string]any)
		if d == nil {
			d, _ = ch["message"].(map[string]any) // a whole answer
		}
		c.delta(d)
		if f, _ := ch["finish_reason"].(string); f != "" {
			c.finish = f
			ok := f != "length" && f != "content_filter"
			c.close(ok)
		}
	}
	return c.w.out
}

func (c *chatRelay) delta(d map[string]any) {
	reasoning := content(d["reasoning_content"])
	if reasoning == "" {
		reasoning = content(d["reasoning"]) // some servers send both, with the same text
	}
	c.write("reasoning", summaryText, reasoning)
	c.write("message", outputText, content(d["content"]))
	c.write("message", refusal, content(d["refusal"]))
	list, _ := d["tool_calls"].([]any)
	for i, e := range list {
		tc, _ := e.(map[string]any)
		f, _ := tc["function"].(map[string]any)
		if f == nil {
			continue
		}
		n, ok := oai.Int(tc["index"])
		if !ok {
			n = int64(i)
		}
		id, _ := tc["id"].(string)
		c.call(n, id, f)
	}
	if f, _ := d["function_call"].(map[string]any); f != nil {
		c.call(legacyCall, "", f)
	}
}

// content is a string, or a list of parts from some servers.
func content(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	list, _ := v.([]any)
	var b strings.Builder
	for _, e := range list {
		p, _ := e.(map[string]any)
		s, _ := p["text"].(string)
		b.WriteString(s)
	}
	return b.String()
}

// write continues the open block, or opens another one when the backend changes from its reasoning to its answer or back.
func (c *chatRelay) write(typ string, k *kind, s string) {
	if s == "" {
		return
	}
	if c.block == nil || !c.block.is(typ) {
		c.endBlock("completed")
		if typ == "reasoning" {
			c.block = c.open("rs_", map[string]any{"type": typ, "summary": []any{}})
		} else {
			c.block = c.open("msg_", map[string]any{"type": typ, "role": "assistant", "content": []any{}, "status": "in_progress"})
		}
	}
	var p *part
	if n := len(c.block.parts); n > 0 {
		if p = c.block.parts[n-1]; p.kind != k {
			c.w.closePart(c.block, p)
			p = nil
		}
	}
	if p == nil {
		p = c.w.openPart(c.block, k, int64(len(c.block.parts)))
	}
	c.w.add(c.block, p, s, nil)
}

func (c *chatRelay) open(prefix string, head map[string]any) *item {
	n := len(c.w.items)
	it := &item{index: int64(n), id: prefix + strings.TrimPrefix(c.w.resp["id"].(string), "resp_") + "_" + strconv.Itoa(n), head: head}
	head["id"] = it.id
	c.w.open(it)
	return it
}

func (c *chatRelay) endBlock(status string) {
	if c.block != nil {
		c.w.close(c.block, true, status)
		c.block = nil
	}
}

func (c *chatRelay) call(index int64, id string, f map[string]any) {
	name, _ := f["name"].(string)
	args := text(f["arguments"])
	cl := c.calls[index]
	if cl == nil || id != "" && cl.id != "" && id != cl.id && name != "" { // some servers give every call the same index
		cl = &call{}
		c.calls[index] = cl
	}
	if cl.id == "" {
		cl.id = id
	}
	if cl.it == nil {
		cl.args.WriteString(args)
		if name == "" {
			return
		}
		c.announce(cl, name)
		args = cl.args.String()
		cl.args = strings.Builder{}
	}
	if cl.it.input != nil {
		args = cl.it.input.push(args)
	}
	if args != "" && cl.it.final == nil {
		c.w.add(cl.it, cl.it.parts[0], args, nil)
	}
}

func (c *chatRelay) announce(cl *call, name string) {
	c.endBlock("completed")
	if cl.id == "" || c.ids[cl.id] { // outputs could not be told apart
		cl.id = "call_" + newID()
	}
	c.ids[cl.id] = true
	t, known := c.a.tools[name]
	if !known {
		t.name = name
	}
	head := map[string]any{"type": "function_call", "status": "in_progress", "call_id": cl.id, "name": t.name, "arguments": ""}
	prefix, k := "fc_", arguments
	if t.custom {
		delete(head, "arguments")
		head["type"], head["input"] = "custom_tool_call", ""
		prefix, k = "ctc_", customInput
	}
	if t.namespace != "" {
		head["namespace"] = t.namespace
	}
	cl.it = c.open(prefix, head)
	if t.custom {
		cl.it.input = &inputText{}
	}
	c.w.openPart(cl.it, k, 0)
}

// close finishes what is open. ok says that the backend finished its answer.
func (c *chatRelay) close(ok bool) {
	status := "incomplete"
	if ok {
		status = "completed"
	}
	if c.w.closeAll(ok, status) {
		c.cut = true
	}
	c.block = nil
	clear(c.calls)
}

func (c *chatRelay) End() []protocol.Event {
	c.w.begin()
	if c.w.over {
		return nil
	}
	c.start(nil)
	reason := ""
	switch c.finish {
	case "length":
		reason = reasonLength
	case "content_filter":
		reason = reasonFilter
	case "error":
		c.w.fail(backendError(nil))
		return c.w.out
	}
	c.settle(reason)
	return c.w.out
}

func (c *chatRelay) Cut() []protocol.Event {
	c.w.begin()
	if c.w.over {
		return nil
	}
	c.start(nil)
	c.settle("")
	return c.w.out
}

// settle ends an answer whose texts are good as they are. Nobody knows whether an open tool call has all its arguments.
func (c *chatRelay) settle(reason string) {
	if c.cut = c.w.closeAll(false, "completed") || c.cut; c.cut && reason == "" {
		reason = reasonLength
	}
	c.w.end(reason)
}

func (c *chatRelay) Fail(e *oai.Error) []protocol.Event {
	c.w.begin()
	if c.w.over {
		return nil
	}
	c.start(nil)
	c.w.fail(e)
	return c.w.out
}

// backendError reads the error that a backend sends in the middle of a stream.
func backendError(v any) *oai.Error {
	e := &oai.Error{Type: "upstream_error", Code: "upstream_failed", Message: "The backend reported an error."}
	o, _ := v.(map[string]any)
	if s, _ := o["message"].(string); s != "" {
		e.Message = s
	}
	if s, _ := o["type"].(string); s != "" {
		e.Type = s
	}
	if s, _ := o["code"].(string); s != "" {
		e.Code = s
	}
	return e
}

// inputText unpacks {"input": "..."} while it arrives. Whatever else a model writes is kept until the end.
type inputText struct {
	state int
	raw   strings.Builder // before the text begins
	held  string          // an escape sequence that is not complete
}

const (
	inputBegins = iota
	inputInside
	inputDone
	inputOther
)

const maxHeader = 256 // of raw, where the text has to begin

func (t *inputText) push(s string) string {
	switch t.state {
	case inputBegins:
		t.raw.WriteString(s)
		n, possible := inputStart(t.raw.String())
		switch {
		case n > 0:
			t.state = inputInside
			s = t.raw.String()[n:]
			t.raw = strings.Builder{}
			return t.unescape(s)
		case !possible || t.raw.Len() > maxHeader:
			t.state = inputOther
		}
	case inputInside:
		return t.unescape(s)
	case inputOther:
		t.raw.WriteString(s)
	}
	return ""
}

// inputStart returns the offset of the text, or whether it can still come.
func inputStart(s string) (n int, possible bool) {
	for _, want := range []string{"{", `"input"`, ":", `"`} {
		for n < len(s) && strings.IndexByte(" \t\r\n", s[n]) >= 0 {
			n++
		}
		if rest := s[n:]; len(rest) < len(want) {
			return 0, strings.HasPrefix(want, rest)
		} else if !strings.HasPrefix(rest, want) {
			return 0, false
		}
		n += len(want)
	}
	return n, true
}

func (t *inputText) unescape(s string) string {
	s = t.held + s
	t.held = ""
	var b strings.Builder
	for i := 0; i < len(s); {
		j := strings.IndexAny(s[i:], `"\`)
		if j < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+j])
		if i += j; s[i] == '"' {
			t.state = inputDone
			break
		}
		text, n := escape(s[i:])
		if n == 0 {
			t.held = strings.Clone(s[i:])
			break
		}
		b.WriteString(text)
		i += n
	}
	return b.String()
}

// escape decodes the sequence at the beginning of s and returns its length, 0 when more is needed.
func escape(s string) (string, int) {
	if len(s) < 2 {
		return "", 0
	}
	if i := strings.IndexByte(`"\/bfnrt`, s[1]); i >= 0 {
		return "\"\\/\b\f\n\r\t"[i : i+1], 2
	}
	if s[1] != 'u' {
		return s[:1], 1 // not JSON, but the intention is clear
	}
	if len(s) < 6 {
		return "", 0
	}
	hex := func(s string) rune {
		if n, err := strconv.ParseUint(s, 16, 16); err == nil {
			return rune(n)
		}
		return -1
	}
	a := hex(s[2:6])
	switch {
	case a < 0:
		return s[:1], 1
	case !utf16.IsSurrogate(a):
		return string(a), 6
	case len(s) < 12 && strings.HasPrefix(`\u`, s[6:min(len(s), 8)]):
		return "", 0
	case strings.HasPrefix(s[6:], `\u`):
		if r := utf16.DecodeRune(a, hex(s[8:12])); r != '\uFFFD' {
			return string(r), 12
		}
	}
	return "\uFFFD", 6
}

// end returns what was not sent yet and whether the input is complete. ok says that the backend finished its answer.
func (t *inputText) end(ok bool) (rest string, whole bool) {
	switch t.state {
	case inputDone:
		return "", true
	case inputInside:
		return "", false
	}
	raw := t.raw.String()
	v, err := oai.Decode([]byte(raw))
	if err != nil {
		return raw, ok // text without its envelope; the tool will tell what it makes of it
	}
	switch x := v.(type) {
	case string:
		return x, true
	case map[string]any:
		if s, isText := x["input"].(string); isText {
			return s, true
		}
		for _, e := range x {
			if s, isText := e.(string); isText && len(x) == 1 { // under another name
				return s, true
			}
		}
	}
	return raw, true
}
