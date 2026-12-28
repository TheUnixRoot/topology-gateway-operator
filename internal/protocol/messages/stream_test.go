package messages

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

const (
	email  = `a"n\a@example.com` // needs escapes in JSON
	email2 = "ana.garcia@example.com"
	iban   = "ES91 2100 0418 4502 0005 1332"
)

func redactor() *guard.Redactor {
	r := guard.NewRedactor()
	r.Map["[PII:EMAIL_1]"], r.Map["[PII:IBAN_1]"], r.Map["[PII:PHONE_1]"] = email, iban, "[PII:EMAIL_1]" // the last value looks like a marker
	return r
}

var original = strings.NewReplacer("[PII:EMAIL_1]", email, "[PII:IBAN_1]", iban, "[PII:PHONE_1]", "[PII:EMAIL_1]")

// client puts a message together like the SDKs, and fails on every violation of the protocol.
type client struct {
	t       testing.TB
	msg     map[string]any
	block   map[string]any
	input   strings.Builder
	delta   bool
	stopped bool
	err     map[string]any
	cut     bool // a tool may be open when an error arrives
}

func newClient(t testing.TB) *client { return &client{t: t} }

func (c *client) read(events []protocol.Event) {
	c.t.Helper()
	for _, e := range events {
		// Over the wire.
		d, err := oai.DecodeObject(oai.Encode(e.Data))
		if err != nil {
			c.t.Fatal(err)
		}
		if d["type"] != e.Name || e.Name == "" {
			c.t.Fatalf("event %q has the type %v", e.Name, d["type"])
		}
		c.event(d)
	}
}

func (c *client) event(e map[string]any) {
	c.t.Helper()
	bad := func(why string) { c.t.Helper(); c.t.Fatalf("%s: %s", why, oai.Encode(e)) }
	if c.stopped || c.err != nil {
		bad("event after the end")
	}
	kind := e["type"].(string)
	switch kind {
	case "message_start", "message_delta", "message_stop", "content_block_start", "content_block_delta", "content_block_stop", "error":
	default: // SDKs only yield the events they know
		return
	}
	if kind == "error" {
		c.err, _ = e["error"].(map[string]any)
		if c.err == nil || c.err["type"] == nil || c.err["message"] == nil {
			bad("no error")
		}
		if c.cut = c.block != nil; c.cut && c.block["type"] != "tool_use" {
			bad("open block before the error")
		}
		return
	}
	if kind == "message_start" {
		if c.msg != nil {
			bad("second message_start")
		}
		c.msg = e["message"].(map[string]any)
		if len(c.msg["content"].([]any)) != 0 || c.msg["usage"] == nil {
			bad("odd message")
		}
		return
	}
	if c.msg == nil {
		bad("no message_start")
	}
	content := c.msg["content"].([]any)
	if strings.HasPrefix(kind, "content_block_") {
		if n, ok := oai.Int(e["index"]); !ok || int(n) != len(content) {
			bad("wrong index")
		}
	}
	switch kind {
	case "content_block_start":
		if c.block != nil {
			bad("two open blocks")
		}
		c.block = e["content_block"].(map[string]any)
		c.input.Reset()
		if c.block["type"] == "tool_use" && (str(c.block, "id") == "" || str(c.block, "name") == "" || !reflect.DeepEqual(c.block["input"], map[string]any{})) {
			bad("odd tool_use")
		}
	case "content_block_delta":
		if c.block == nil {
			bad("delta without a block")
		}
		d := e["delta"].(map[string]any)
		add := func(want, field string) {
			if c.block["type"] != want {
				bad("delta of another type")
			}
			c.block[field] = c.block[field].(string) + d[field].(string)
		}
		switch d["type"] {
		case "text_delta":
			add("text", "text")
		case "thinking_delta":
			add("thinking", "thinking")
		case "signature_delta":
			c.block["signature"] = d["signature"]
		case "compaction_delta":
			add("compaction", "content")
		case "citations_delta":
			l, _ := c.block["citations"].([]any)
			c.block["citations"] = append(l, d["citation"])
		case "input_json_delta":
			if !strings.HasSuffix(c.block["type"].(string), "tool_use") {
				bad("input without a tool")
			}
			c.input.WriteString(d["partial_json"].(string))
		}
	case "content_block_stop":
		if c.block == nil {
			bad("stop without a block")
		}
		if s := c.input.String(); s != "" {
			if v, err := oai.DecodeObject([]byte(s)); err == nil {
				c.block["input"] = v
			} else {
				c.block["input"] = s // the message must end with max_tokens then
			}
		}
		c.msg["content"], c.block = append(content, c.block), nil
	case "message_delta":
		if c.block != nil {
			bad("open block")
		}
		c.delta = true
		for k, v := range e["delta"].(map[string]any) {
			c.msg[k] = v
		}
		u := e["usage"].(map[string]any)
		if _, ok := oai.Int(u["output_tokens"]); !ok {
			bad("no output_tokens")
		}
		for k, v := range u {
			c.msg["usage"].(map[string]any)[k] = v
		}
	case "message_stop":
		if !c.delta || c.block != nil {
			bad("message_stop too early")
		}
		c.stopped = true
	}
}

// message returns the complete message.
func (c *client) message() map[string]any {
	c.t.Helper()
	if !c.stopped {
		c.t.Fatal("no message_stop")
	}
	for _, v := range c.msg["content"].([]any) {
		b := v.(map[string]any)
		if _, ok := b["input"].(string); ok && c.msg["stop_reason"] == "tool_use" {
			c.t.Fatalf("invalid input of a tool: %v", b)
		}
	}
	return c.msg
}

func chunk(delta string) string { return `{"id":"c","choices":[{"index":0,"delta":` + delta + `}]}` }

func finish(reason string) string {
	return `{"choices":[{"index":0,"delta":{},"finish_reason":"` + reason + `"}]}`
}

func piece(index int, id, name, args string) string {
	return chunk(fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":%q,"function":{"name":%q,"arguments":%s}}]}`, index, id, name, oai.Encode(args)))
}

func TestFromChat(t *testing.T) {
	usage := `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
	for _, c := range []struct {
		name, body    string
		in            []string
		want          string // the content; ids that start with toolu_ are compared as "new"
		reason, texts string
	}{
		{"text", `{}`, []string{chunk(`{"role":"assistant","content":""}`), chunk(`{"content":"Hel"}`), chunk(`{"content":"lo"}`), finish("stop"), usage},
			`[{"type":"text","text":"Hello"}]`, "end_turn", "text:Hello"},
		{"content parts", `{}`, []string{chunk(`{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"},3]}`), finish("length")}, `[{"type":"text","text":"ab"}]`, "max_tokens", "text:ab"},
		{"thinking once, though it has two names", `{}`, []string{chunk(`{"reasoning":"hm","reasoning_content":"hm"}`), chunk(`{"reasoning":"!"}`), chunk(`{"content":"x"}`), finish("stop")},
			`[{"type":"thinking","thinking":"hm!","signature":""},{"type":"text","text":"x"}]`, "end_turn", "thinking:hm!text:x"},
		{"thinking that nobody wants", `{"thinking":{"type":"adaptive","display":"omitted"}}`, []string{chunk(`{"reasoning":"hm"}`), chunk(`{"content":"x"}`), finish("stop")},
			`[{"type":"text","text":"x"}]`, "end_turn", "thinking:hmtext:x"},
		{"interleaved calls", `{}`, []string{chunk(`{"content":"on it"}`), piece(0, "a", "f", `{"x"`), piece(1, "b", "g", `{"y":`), piece(0, "", "", `:1}`), piece(1, "b", "g", `2}`), chunk(`{"content":"."}`), finish("tool_calls"), usage},
			`[{"type":"text","text":"on it."},{"type":"tool_use","id":"a","name":"f","input":{"x":1}},{"type":"tool_use","id":"b","name":"g","input":{"y":2}}]`, "tool_use", "text:on it."},
		{"calls without ids, all with index 0", `{}`, []string{piece(0, "a", "f", `{}`), piece(0, "b", "f", `{"x":1}`), piece(3, "", "f", ``), finish("stop")},
			`[{"type":"tool_use","id":"a","name":"f","input":{}},{"type":"tool_use","id":"b","name":"f","input":{"x":1}},{"type":"tool_use","id":"new","name":"f","input":{}}]`, "tool_use", ""},
		{"ids that Anthropic refuses", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_0"}]}]}`, []string{piece(0, "functions.f:0", "f", `{}`), piece(1, "call_0", "f", `{}`), piece(2, "functions_f_0", "f", `{}`), piece(4, strings.Repeat("x", 200), "f", `{}`)},
			`[{"type":"tool_use","id":"functions_f_0","name":"f","input":{}},{"type":"tool_use","id":"new","name":"f","input":{}},{"type":"tool_use","id":"new","name":"f","input":{}},{"type":"tool_use","id":"new","name":"f","input":{}}]`, "tool_use", ""},
		{"arguments that are no object", `{}`, []string{piece(0, "a", "f", `{"x": tru`), piece(1, "b", "f", `[1]`), piece(2, "c", "", `null`), chunk(`{"tool_calls":[{"index":5,"id":"d","function":{"name":"f","arguments":{"x":1}}}]}`)},
			`[{"type":"tool_use","id":"a","name":"f","input":{"INVALID_JSON":"{\"x\": tru"}},{"type":"tool_use","id":"b","name":"f","input":{"INVALID_JSON":"[1]"}},{"type":"tool_use","id":"c","name":"unknown","input":{}},{"type":"tool_use","id":"d","name":"f","input":{"x":1}}]`, "tool_use", ""},
		{"arguments cut by the limit", `{}`, []string{piece(0, "a", "f", `{"x":"rm -rf /`), finish("length")}, `[{"type":"tool_use","id":"a","name":"f","input":{"INVALID_JSON":"{\"x\":\"rm -rf /"}}]`, "max_tokens", ""},
		{"function_call", `{}`, []string{chunk(`{"function_call":{"name":"f","arguments":"{\"x\""}}`), chunk(`{"function_call":{"arguments":":1}"}}`), finish("function_call")},
			`[{"type":"tool_use","id":"new","name":"f","input":{"x":1}}]`, "tool_use", ""},
		{"no finish_reason", `{}`, []string{chunk(`{"content":"x"}`)}, `[{"type":"text","text":"x"}]`, "end_turn", "text:x"},
		{"nothing at all", `{}`, nil, `[]`, "end_turn", ""},
		{"only usage", `{}`, []string{usage}, `[]`, "end_turn", ""},
		{"junk", `{}`, []string{`{}`, `{"choices":null}`, `{"choices":[null,"x",{"index":1,"delta":{"content":"other"}},{"delta":null},{"delta":{"content":7,"tool_calls":[null,{"function":"x"}]}}]}`, chunk(`{"content":"ok"}`)},
			`[{"type":"text","text":"ok"},{"type":"tool_use","id":"new","name":"unknown","input":{}},{"type":"tool_use","id":"new","name":"unknown","input":{}}]`, "tool_use", "text:ok"},
		{"filtered", `{}`, []string{chunk(`{"content":"x"}`), finish("content_filter")}, `[{"type":"text","text":"x"}]`, "refusal", "text:x"},
		{"refused", `{}`, []string{chunk(`{"refusal":"I can"}`), chunk(`{"refusal":"not"}`), finish("stop")}, `[{"type":"text","text":"I cannot"}]`, "refusal", ""},
		{"stop sequence", `{"stop_sequences":["END",3]}`, []string{chunk(`{"content":"x"}`), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop","stop_reason":"END"}]}`}, `[{"type":"text","text":"x"}]`, "stop_sequence", "text:x"},
		{"stop token", `{"stop_sequences":["END"]}`, []string{chunk(`{"content":"x"}`), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop","stop_reason":128001}]}`}, `[{"type":"text","text":"x"}]`, "end_turn", "text:x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			relay, cl, texts := Dialect.Adapter(object(t, c.body)).FromChat(), newClient(t), ""
			last := ""
			for _, s := range c.in {
				ev := relay.Push(object(t, s))
				if len(ev) == 0 {
					t.Error("silence: clients give up a stream without bytes")
				}
				cl.read(ev)
				for _, x := range relay.Texts() {
					if x.Channel != last {
						texts += x.Channel + ":"
						last = x.Channel
					}
					texts += x.Text
				}
			}
			cl.read(relay.End())
			if relay.End() != nil || relay.Cut() != nil || relay.Fail(&oai.Error{}) != nil || relay.Push(object(t, chunk(`{"content":"late"}`))) != nil {
				t.Error("events after the end")
			}
			m := cl.message()
			same(t, named(m)["content"], c.want)
			if m["stop_reason"] != c.reason || texts != c.texts || m["role"] != "assistant" || m["id"] == "" {
				t.Errorf("%v, texts %q", m, texts)
			}
			if (m["stop_sequence"] != nil) != (c.reason == "stop_sequence") || (m["stop_details"] != nil) != (c.reason == "refusal") {
				t.Error(m)
			}
			if len(c.in) > 0 && c.in[len(c.in)-1] == usage {
				same(t, m["usage"], `{"input_tokens":7,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":3}`)
				same(t, relay.Usage(), `{"prompt_tokens":7,"completion_tokens":3}`)
			}
		})
	}
}

func TestLongToolNames(t *testing.T) {
	name := "mcp__" + strings.Repeat("n", 100)
	body := object(t, `{"tools":[{"name":"`+name+`"},{"name":"short"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"`+name+`","input":{}}]}]}`)
	chat, _ := Dialect.ChatRequest(body)
	if s := string(oai.Encode(chat)); strings.Contains(s, name) || strings.Count(s, chatName(name)) != 2 {
		t.Error(s)
	}
	a := Dialect.Adapter(body)
	relay, c := a.FromChat(), newClient(t)
	c.read(relay.Push(object(t, piece(0, "a", chatName(name), "{}"))))
	c.read(relay.End())
	if n := c.message()["content"].([]any)[0].(map[string]any)["name"]; n != name {
		t.Error(n)
	}
}

func TestAnswer(t *testing.T) {
	for _, c := range []struct{ name, body, in, want string }{
		{"everything", `{"stop_sequences":["END"]}`, `{"id":"c","model":"m","choices":[{"finish_reason":"tool_calls","message":{"reasoning_content":"hm","content":"text","tool_calls":[{"id":"a","function":{"name":"f","arguments":"{\"n\":12345678901234567890}"}},{"id":"a","function":{"name":"g","arguments":"{oops"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}`,
			`{"id":"c","type":"message","role":"assistant","model":"m","stop_reason":"tool_use","stop_sequence":null,"content":[{"type":"thinking","thinking":"hm","signature":""},{"type":"text","text":"text"},{"type":"tool_use","id":"a","name":"f","input":{"n":12345678901234567890}},{"type":"tool_use","id":"new","name":"g","input":{"INVALID_JSON":"{oops"}}],"usage":{"input_tokens":6,"cache_creation_input_tokens":0,"cache_read_input_tokens":4,"output_tokens":2}}`},
		{"stop sequence, no thinking wanted", `{"model":"asked","thinking":{"type":"disabled"},"stop_sequences":["END"]}`, `{"id":"c","choices":[{"finish_reason":"stop","stop_reason":"END","message":{"reasoning":"hm","content":"text"}}]}`,
			`{"id":"c","type":"message","role":"assistant","model":"asked","stop_reason":"stop_sequence","stop_sequence":"END","content":[{"type":"text","text":"text"}],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}`},
		{"refusal", `{}`, `{"id":"c","model":"m","choices":[{"finish_reason":"stop","message":{"content":null,"refusal":"no"}}]}`,
			`{"id":"c","type":"message","role":"assistant","model":"m","stop_reason":"refusal","stop_sequence":null,"stop_details":{"type":"refusal","category":null,"explanation":null},"content":[{"type":"text","text":"no"}],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}`},
		{"empty", `{}`, `{"id":"c","model":"m","choices":[]}`,
			`{"id":"c","type":"message","role":"assistant","model":"m","stop_reason":"end_turn","stop_sequence":null,"content":[],"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := Dialect.Adapter(object(t, c.body)).Answer(object(t, c.in))
			same(t, named(m), c.want)
		})
	}
}

// named replaces the ids that the gateway makes up.
func named(m map[string]any) map[string]any {
	for _, v := range m["content"].([]any) {
		if b := v.(map[string]any); strings.HasPrefix(fmt.Sprint(b["id"]), "toolu_") {
			b["id"] = "new"
		}
	}
	return m
}

// A client gets the same message with and without a stream. The adapter serves all of them at once.
func TestAnswerEqualsStream(t *testing.T) {
	a := Dialect.Adapter(object(t, `{"model":"asked","stop_sequences":["END"],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"used"}]}]}`))
	var wg sync.WaitGroup
	defer wg.Wait()
	for seed := range uint64(300) {
		wg.Go(func() {
			rnd := rand.New(rand.NewPCG(seed, 5))
			pick := func(l ...string) string { return l[rnd.IntN(len(l))] }
			msg, last := map[string]any{}, map[string]any{"index": json.Number("0"), "delta": map[string]any{}, "finish_reason": pick("stop", "length", "tool_calls", "content_filter", ""), "stop_reason": pick("", "END", "other")}
			if last["finish_reason"] == "" {
				delete(last, "stop_reason") // one only comes with the other
			}
			var chunks []any
			add := func(delta map[string]any) {
				chunks = append(chunks, map[string]any{"id": "c", "model": "m", "choices": []any{map[string]any{"index": json.Number("0"), "delta": delta}}})
			}
			for _, k := range []string{pick("reasoning", "reasoning_content"), "content", "refusal"} {
				if s := pick("", "some text", " ñ\n"); s != "" {
					msg[k] = s
					for _, r := range s {
						add(map[string]any{k: string(r)})
					}
				}
			}
			if msg["refusal"] != nil { // both texts share a block, in the order of the stream
				delete(msg, "content")
				chunks = slices.DeleteFunc(chunks, func(c any) bool {
					return c.(map[string]any)["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["content"] != nil
				})
			}
			var tools []any
			for i := range rnd.IntN(4) {
				args := pick(``, `{}`, `{"x":"ñ","n":1.50}`, `{"x":`, `[]`, `null`)
				c := map[string]any{"id": pick("", "a", "used", "b:1"), "function": map[string]any{"name": pick("f", "g", ""), "arguments": args}}
				tools = append(tools, c)
				first := oai.Clone(c).(map[string]any)
				first["index"], first["function"].(map[string]any)["arguments"] = json.Number(fmt.Sprint(i)), ""
				add(map[string]any{"tool_calls": []any{first}})
				for _, r := range args {
					add(map[string]any{"tool_calls": []any{map[string]any{"index": first["index"], "function": map[string]any{"arguments": string(r)}}}})
				}
			}
			usage := map[string]any{"prompt_tokens": json.Number("9"), "completion_tokens": json.Number("4"), "prompt_tokens_details": map[string]any{"cached_tokens": json.Number("3")}}
			chunks = append(chunks, map[string]any{"choices": []any{last}}, map[string]any{"choices": []any{}, "usage": usage})
			msg["tool_calls"] = tools
			whole := map[string]any{"id": "c", "model": "m", "usage": usage, "choices": []any{map[string]any{"message": msg, "finish_reason": last["finish_reason"], "stop_reason": last["stop_reason"]}}}

			relay, c := a.FromChat(), &client{t: t}
			for _, e := range chunks {
				c.read(relay.Push(e.(map[string]any)))
			}
			c.read(relay.End())
			if !c.stopped {
				t.Errorf("seed %d: no end", seed)
				return
			}
			got, want := string(oai.Encode(named(c.msg))), string(oai.Encode(named(a.Answer(whole))))
			if got != want {
				t.Errorf("seed %d\nstream %s\nanswer %s", seed, got, want)
			}
		})
	}
}

func TestChatCutAndFail(t *testing.T) {
	relay, c := Dialect.Adapter(nil).FromChat(), newClient(t)
	c.read(relay.Push(object(t, piece(0, "a", "f", `{"x":1}`))))
	c.read(relay.Push(object(t, piece(1, "b", "f", `{"x":`))))
	c.read(relay.Push(object(t, chunk(`{"content":"again and again"}`))))
	c.read(relay.Cut())
	same(t, c.message()["content"], `[{"type":"text","text":"again and again"},{"type":"tool_use","id":"a","name":"f","input":{"x":1}}]`)
	if c.msg["stop_reason"] != "tool_use" {
		t.Error(c.msg)
	}

	relay, c = Dialect.Adapter(nil).FromChat(), newClient(t)
	c.read(relay.Push(object(t, chunk(`{"content":"again"}`))))
	c.read(relay.Cut())
	if c.message()["stop_reason"] != "end_turn" {
		t.Error(c.msg)
	}

	relay, c = Dialect.Adapter(nil).FromChat(), newClient(t)
	c.read(relay.Push(object(t, chunk(`{"content":"half"}`))))
	c.read(relay.Push(object(t, piece(0, "a", "f", `{}`))))
	c.read(relay.Fail(&oai.Error{Status: 502, Code: "stream_interrupted", Message: "m"}))
	same(t, c.err, `{"type":"api_error","code":"stream_interrupted","message":"m"}`)
	same(t, c.msg["content"], `[{"type":"text","text":"half"}]`)

	for in, want := range map[string]string{
		`{"error":{"message":"m","code":429}}`:          `{"type":"rate_limit_error","message":"m"}`,
		`{"error":{"message":"m","code":"overloaded"}}`: `{"type":"api_error","message":"m","code":"overloaded"}`,
		`{"error":"text"}`:                              `{"type":"api_error","message":"text"}`,
		`{"error":{"code":7}}`:                          `{"type":"api_error","message":"The upstream reported an error."}`,
	} {
		relay, c := Dialect.Adapter(nil).FromChat(), newClient(t)
		c.read(relay.Push(object(t, in)))
		c.read(relay.Fail(&oai.Error{Message: "second"})) // the pipeline may report it again
		same(t, c.err, want)
	}
}

// nativeStream is a well-formed stream of a Messages backend. split cuts the texts.
func nativeStream(t testing.TB, content []any, reason string, split func(string) []string) (out []map[string]any) {
	t.Helper()
	add := func(s string) { out = append(out, object(t, s)) }
	add(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"cache_read_input_tokens":20,"output_tokens":1}}}`)
	add(`{"type":"ping"}`)
	for i, v := range content {
		b := oai.Clone(v).(map[string]any)
		field, kind, whole := "", "", ""
		switch b["type"] {
		case "text":
			field, kind, whole = "text", "text_delta", b["text"].(string)
			b["text"] = ""
		case "thinking":
			field, kind, whole = "thinking", "thinking_delta", b["thinking"].(string)
			b["thinking"] = ""
		default:
			field, kind, whole = "partial_json", "input_json_delta", string(oai.Encode(b["input"]))
			b["input"] = map[string]any{}
		}
		signature, signed := b["signature"]
		if signed {
			b["signature"] = ""
		}
		event := func(typ string, more map[string]any) {
			e := map[string]any{"type": typ, "index": json.Number(fmt.Sprint(i))}
			for k, v := range more {
				e[k] = v
			}
			out = append(out, e)
		}
		event("content_block_start", map[string]any{"content_block": b})
		event("content_block_delta", map[string]any{"delta": map[string]any{"type": kind, field: ""}})
		for _, s := range split(whole) {
			event("content_block_delta", map[string]any{"delta": map[string]any{"type": kind, field: s}})
		}
		if signed {
			event("content_block_delta", map[string]any{"delta": map[string]any{"type": "signature_delta", "signature": signature}})
		}
		event("content_block_stop", nil)
	}
	add(`{"type":"message_delta","delta":{"stop_reason":"` + reason + `","stop_sequence":null},"usage":{"output_tokens":9}}`)
	add(`{"type":"message_stop"}`)
	return out
}

// Markers of every kind, cut at every place, come back whole, for native and for translated streams.
func TestRandomSplits(t *testing.T) {
	words := []string{"[PII:EMAIL_1]", "[PII:IBAN_1]", "[PII:PHONE_1]", "[PII:UNKNOWN_9]", "[PII:", "[", "]", " ñ€😀 ", `"quoted" \ back`, "\n", "word ", "[[PII:EMAIL_1]]", "[PII:EMAIL_1"}
	rnd := rand.New(rand.NewPCG(1, 2))
	for round := range 400 {
		text := func() (s string) {
			for range 1 + rnd.IntN(8) {
				s += words[rnd.IntN(len(words))]
			}
			return s
		}
		split := func(s string) (out []string) {
			for s != "" {
				n := 1
				if round%2 == 1 {
					n += rnd.IntN(12)
				}
				n = min(n, len(s))
				for n < len(s) && s[n]&0xc0 == 0x80 { // JSON cannot carry half a character
					n++
				}
				out, s = append(out, s[:n]), s[n:]
			}
			return out
		}
		content := []any{map[string]any{"type": "thinking", "thinking": text(), "signature": "c2ln"}, map[string]any{"type": "text", "text": text()},
			map[string]any{"type": "tool_use", "id": "a", "name": "f", "input": map[string]any{"x": text(), "y": []any{text()}}},
			map[string]any{"type": "tool_use", "id": "b", "name": "g", "input": map[string]any{"z": text()}}}
		want := oai.Clone(content).([]any)
		for _, v := range want {
			b := v.(map[string]any)
			for k, s := range b {
				if s, ok := s.(string); ok {
					b[k] = original.Replace(s)
				}
			}
			if in, ok := b["input"].(map[string]any); ok {
				b["input"] = guard.RehydrateJSON(redactor(), in)
			}
		}

		native, c := Dialect.Adapter(nil).Native(redactor()), newClient(t)
		seen := map[string]string{}
		note := func(r protocol.Relay) {
			for _, x := range r.Texts() {
				seen[x.Channel] += x.Text
			}
		}
		for _, e := range nativeStream(t, content, "tool_use", split) {
			c.read(native.Push(e))
			note(native)
		}
		if got := c.message()["content"]; !reflect.DeepEqual(got, any(want)) {
			t.Fatalf("native\ngot  %s\nwant %s", oai.Encode(got), oai.Encode(want))
		}
		wantTexts := map[string]string{"thinking": want[0].(map[string]any)["thinking"].(string), "text": want[1].(map[string]any)["text"].(string)}
		if !reflect.DeepEqual(seen, wantTexts) {
			t.Fatalf("texts %q, want %q", seen, wantTexts)
		}
		same(t, native.Usage(), `{"prompt_tokens":25,"completion_tokens":9,"total_tokens":34,"prompt_tokens_details":{"cached_tokens":20}}`)

		chat, c := Dialect.Adapter(nil).FromChat(), newClient(t)
		reh := guard.NewStreamRehydrator(redactor())
		push := func(delta map[string]any, finish any) {
			e := map[string]any{"choices": []any{map[string]any{"index": json.Number("0"), "delta": delta, "finish_reason": finish}}}
			reh.Event(e)
			c.read(chat.Push(e))
		}
		for _, s := range split(content[0].(map[string]any)["thinking"].(string)) {
			push(map[string]any{"reasoning_content": s}, nil)
		}
		for _, s := range split(content[1].(map[string]any)["text"].(string)) {
			push(map[string]any{"content": s}, nil)
		}
		args := [][]string{split(string(oai.Encode(content[2].(map[string]any)["input"]))), split(string(oai.Encode(content[3].(map[string]any)["input"])))}
		for i, b := range content[2:] {
			b := b.(map[string]any)
			push(map[string]any{"tool_calls": []any{map[string]any{"index": json.Number(fmt.Sprint(i)), "id": b["id"], "function": map[string]any{"name": b["name"], "arguments": ""}}}}, nil)
		}
		for len(args[0])+len(args[1]) > 0 {
			i := rnd.IntN(2)
			if len(args[i]) == 0 {
				i = 1 - i
			}
			push(map[string]any{"tool_calls": []any{map[string]any{"index": json.Number(fmt.Sprint(i)), "function": map[string]any{"arguments": args[i][0]}}}}, nil)
			args[i] = args[i][1:]
		}
		push(map[string]any{}, "tool_calls")
		c.read(chat.End())
		got := c.message()["content"].([]any)
		// What is held back at the end of the reasoning arrives with the finish_reason, in a block of its own.
		joined := map[string]string{}
		var tools []any
		for _, v := range got {
			if b := v.(map[string]any); b["type"] == "tool_use" {
				tools = append(tools, b)
			} else {
				joined[b["type"].(string)] += b[b["type"].(string)].(string)
			}
		}
		if !reflect.DeepEqual(tools, want[2:]) || !reflect.DeepEqual(joined, wantTexts) {
			t.Fatalf("chat\ngot  %s\nwant %s", oai.Encode(got), oai.Encode(want))
		}
	}
}

func TestNativeOddities(t *testing.T) {
	start := `{"type":"message_start","message":{"id":"m","role":"assistant","content":null,"usage":{"input_tokens":1,"output_tokens":1}}}`
	block := func(i int, b string) string {
		return fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, b)
	}
	delta := func(i int, d string) string {
		return fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, i, d)
	}
	stop := func(i int) string { return fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i) }
	text := `{"type":"text","text":""}`
	for _, c := range []struct {
		name         string
		in           []string
		want, reason string
	}{
		{"nothing", nil, `[]`, "end_turn"},
		{"text in the start of a block", []string{start, block(0, `{"type":"text","text":"to [PII:EM"}`), delta(0, `{"type":"text_delta","text":"AIL_1]"}`), stop(0)}, `[{"type":"text","text":"to a\"n\\a@example.com"}]`, "end_turn"},
		{"no start of the message", []string{block(0, text), delta(0, `{"type":"text_delta","text":"x"}`), stop(0), `{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`}, `[{"type":"text","text":"x"}]`, "max_tokens"},
		{"blocks that are never closed, with odd numbers", []string{start, start, block(4, text), delta(4, `{"type":"text_delta","text":"a [PII"}`), block(9, `{"type":"thinking","thinking":"","signature":""}`), delta(9, `{"type":"thinking_delta","thinking":"b [PII:"}`), `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`, `{"type":"message_stop"}`},
			`[{"type":"text","text":"a [PII"},{"type":"thinking","thinking":"b [PII:","signature":""}]`, "end_turn"},
		{"deltas without a block", []string{start, delta(0, `{"type":"text_delta","text":"x"}`), stop(0), stop(0), delta(0, `{"type":"text_delta","text":"y"}`), delta(1, `{"type":"thinking_delta","thinking":"z"}`), stop(7), delta(3, `{"type":"input_json_delta","partial_json":"{"}`)},
			`[{"type":"text","text":"x"},{"type":"text","text":"y"},{"type":"thinking","thinking":"z","signature":""}]`, "end_turn"},
		{"a tool without its end", []string{start, block(0, `{"type":"tool_use","id":"a","name":"f","input":{}}`), stop(0), block(1, `{"type":"tool_use","id":"b","name":"f","input":{}}`), delta(1, `{"type":"input_json_delta","partial_json":"{\"x\":\"[PII"}`)},
			`[{"type":"tool_use","id":"a","name":"f","input":{}},{"type":"tool_use","id":"b","name":"f","input":"{\"x\":\"[PII"}]`, "max_tokens"},
		{"a tool without the end of the message", []string{start, block(0, `{"type":"tool_use","id":"a","name":"f","input":{}}`), delta(0, `{"type":"input_json_delta","partial_json":"{\"x\":\"[PII:EMAIL_1]\"}"}`), stop(0)}, `[{"type":"tool_use","id":"a","name":"f","input":{"x":"a\"n\\a@example.com"}}]`, "tool_use"},
		{"a message without its fields, and with content", []string{`{"type":"message_start","message":{"id":7,"usage":null,"content":[{"type":"text","text":"to [PII:EMAIL_1]"},3,{"type":"tool_use","name":"f","input":{"x":"[PII:EMAIL_1]"}}]}}`, block(0, text), delta(0, `{"type":"text_delta","text":"x"}`)},
			`[{"type":"text","text":"to a\"n\\a@example.com"},{"type":"tool_use","id":"new","name":"f","input":{"x":"a\"n\\a@example.com"}},{"type":"text","text":"x"}]`, "tool_use"},
		{"the whole input at the start of the tool", []string{start, block(0, `{"type":"tool_use","id":"a","name":"f","input":{"x":"[PII:EMAIL_1]"}}`), stop(0), block(1, `{"type":"tool_use","input":{"x":1}}`), delta(1, `{"type":"input_json_delta","partial_json":""}`), delta(1, `{"type":"input_json_delta","partial_json":"["}`), stop(1), `{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{}}`},
			`[{"type":"tool_use","id":"a","name":"f","input":{"x":"a\"n\\a@example.com"}},{"type":"tool_use","id":"new","name":"unknown","input":"["}]`, "max_tokens"},
		{"deltas of another type than their block", []string{start, block(0, text), delta(0, `{"type":"text_delta","text":"a ["}`), delta(0, `{"type":"thinking_delta","thinking":"b"}`), delta(0, `{"type":"input_json_delta","partial_json":"{"}`), delta(0, `{"type":"text_delta","text":"c"}`), delta(0, `{"type":"signature_delta","signature":"s"}`), delta(0, `null`), delta(0, `{"text":"d"}`), delta(0, `{"type":"text_delta","text":7}`), stop(0)},
			`[{"type":"text","text":"a ["},{"type":"thinking","thinking":"b","signature":""},{"type":"text","text":"c"}]`, "end_turn"},
		{"blocks and events from the future", []string{start, `{"type":"new_event","x":"[PII:EMAIL_1]"}`, `{"no":"type"}`, block(0, `{"type":"new_block","x":["[PII:EMAIL_1]"]}`), delta(0, `{"type":"new_delta","x":"[PII:EMAIL_1]"}`), stop(0),
			block(1, `{"type":"compaction","content":""}`), delta(1, `{"type":"compaction_delta","content":"s [PII:EMAIL_1] ["}`), stop(1),
			block(2, text), delta(2, `{"type":"citations_delta","citation":{"cited_text":"[PII:EMAIL_1]"}}`), stop(2), block(3, `null`), `{"type":"message_delta","delta":null,"usage":{"output_tokens":4}}`},
			`[{"type":"new_block","x":["a\"n\\a@example.com"]},{"type":"compaction","content":"s a\"n\\a@example.com ["},{"type":"text","text":"","citations":[{"cited_text":"a\"n\\a@example.com"}]}]`, "end_turn"},
	} {
		t.Run(c.name, func(t *testing.T) {
			relay, cl := Dialect.Adapter(nil).Native(redactor()), newClient(t)
			for _, s := range c.in {
				cl.read(relay.Push(object(t, s)))
			}
			cl.read(relay.End())
			m := cl.message()
			same(t, named(m)["content"], c.want)
			if m["role"] != "assistant" || str(m, "id") == "" {
				t.Error(m)
			}
			if m["stop_reason"] != c.reason {
				t.Error(m)
			}
			if relay.Push(object(t, start)) != nil || relay.Cut() != nil || relay.Fail(&oai.Error{}) != nil {
				t.Error("events after the end")
			}
		})
	}

	t.Run("unknown event", func(t *testing.T) {
		ev := Dialect.Adapter(nil).Native(redactor()).Push(object(t, `{"type":"new_event","x":"[PII:EMAIL_1]"}`))
		if len(ev) != 1 || ev[0].Name != "new_event" || ev[0].Data["x"] != email {
			t.Error(ev)
		}
	})
	t.Run("nothing to put back", func(t *testing.T) {
		in := nativeStream(t, []any{textBlock("[PII:EMAIL_1] [")}, "end_turn", func(s string) []string { return strings.Split(s, "") })
		relay := Dialect.Adapter(nil).Native(nil)
		for _, e := range in {
			want := string(oai.Encode(e))
			ev := relay.Push(e)
			if len(ev) != 1 || string(oai.Encode(ev[0].Data)) != want {
				t.Fatalf("%v, want %s", ev, want)
			}
		}
	})
	t.Run("signature after held text", func(t *testing.T) {
		relay, c := Dialect.Adapter(nil).Native(redactor()), newClient(t)
		for _, s := range []string{start, block(0, `{"type":"thinking","thinking":"","signature":""}`), delta(0, `{"type":"thinking_delta","thinking":"x [PII:"}`), delta(0, `{"type":"thinking_delta","thinking":"","estimated_tokens":5}`)} {
			c.read(relay.Push(object(t, s)))
		}
		ev := relay.Push(object(t, delta(0, `{"type":"signature_delta","signature":"s"}`)))
		c.read(ev)
		if len(ev) != 2 || c.block["thinking"] != "x [PII:" || c.block["signature"] != "s" {
			t.Error(ev)
		}
		c.read(relay.Cut())
		if c.message()["stop_reason"] != "end_turn" {
			t.Error(c.msg)
		}
	})
}

func TestNativeErrors(t *testing.T) {
	open := func(b string) (protocol.Relay, *client) {
		relay, c := Dialect.Adapter(nil).Native(redactor()), newClient(t)
		c.read(relay.Push(object(t, `{"type":"content_block_start","index":0,"content_block":`+b+`}`)))
		return relay, c
	}
	upstream := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"},"request_id":"r"}`
	relay, c := open(`{"type":"text","text":"x ["}`)
	c.read(relay.Push(object(t, upstream)))
	c.read(relay.Fail(&oai.Error{Message: "second"}))
	same(t, c.err, `{"type":"overloaded_error","message":"Overloaded"}`)
	same(t, c.msg["content"], `[{"type":"text","text":"x ["}]`)

	for in, want := range map[string]string{
		`{"type":"error"}`:                         `{"type":"api_error","message":"The upstream reported an error."}`,
		`{"type":"error","error":"text"}`:          `{"type":"api_error","message":"text"}`,
		`{"type":"error","error":{"message":"m"}}`: `{"type":"api_error","message":"m"}`,
	} {
		relay, c := open(`{"type":"text","text":""}`)
		c.read(relay.Push(object(t, in)))
		if same(t, c.err, want); relay.End() != nil {
			t.Error("events after the error")
		}
	}

	relay, c = open(`{"type":"tool_use","id":"a","name":"f","input":{}}`)
	c.read(relay.Fail(&oai.Error{Status: 504, Code: "stream_stalled", Message: "m"}))
	same(t, c.err, `{"type":"timeout_error","code":"stream_stalled","message":"m"}`)
	if !c.cut {
		t.Error("the end of a tool makes clients run it")
	}
}

// Whatever a backend sends, there is no panic and the client gets a valid sequence.
func TestRandomEvents(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 4))
	pick := func(l ...string) string { return l[rnd.IntN(len(l))] }
	odd := func(l ...string) string {
		return pick(append(l, `null`, `7`, `"x"`, `[]`, `{}`, `[null]`)...)
	}
	for range 3000 {
		native, chat := Dialect.Adapter(nil).Native(redactor()), Dialect.Adapter(nil).FromChat()
		a, b := newClient(t), newClient(t)
		for range rnd.IntN(12) {
			i := pick("0", "1", "2", `"x"`)
			a.read(native.Push(object(t, pick(
				`{"type":"message_start","message":`+odd(`{"content":[{},{"type":"text"},{"type":"tool_use","input":7}]}`)+`}`,
				`{"type":"content_block_start","index":`+i+`,"content_block":`+odd(`{"type":"text","text":"[PII:"}`, `{"type":"thinking"}`, `{"type":"tool_use","id":"a","name":"f","input":{}}`)+`}`,
				`{"type":"content_block_delta","index":`+i+`,"delta":`+odd(`{"type":"signature_delta","signature":"s"}`, `{"type":"text_delta","text":"["}`, `{"type":"thinking_delta","thinking":"a"}`, `{"type":"input_json_delta","partial_json":"{"}`)+`}`,
				`{"type":"content_block_stop","index":`+i+`}`,
				`{"type":"message_delta","delta":`+odd(`{"stop_reason":"end_turn"}`)+`,"usage":`+odd(`{"output_tokens":1}`)+`}`,
				`{"type":`+odd()+`}`, `{"type":"message_stop"}`, `{"type":"error","error":`+odd()+`}`))))
			b.read(chat.Push(object(t, pick(
				`{"id":`+odd()+`,"model":`+odd()+`,"choices":`+odd()+`,"usage":`+odd()+`}`,
				chunk(odd(`{"content":"a"}`, `{"reasoning":"b"}`)),
				chunk(`{"content":`+odd()+`,"reasoning":`+odd()+`,"refusal":`+odd()+`,"function_call":`+odd()+`}`),
				chunk(`{"tool_calls":[{"index":`+i+`,"id":`+odd()+`,"function":{"name":`+odd()+`,"arguments":`+odd(`"{"`, `"}"`)+`}}]}`),
				`{"choices":[{"delta":`+odd()+`,"finish_reason":`+odd(`"stop"`, `"length"`, `"tool_calls"`)+`}]}`))))
		}
		end := func(r protocol.Relay, c *client) {
			switch rnd.IntN(3) {
			case 0:
				c.read(r.End())
			case 1:
				c.read(r.Cut())
			default:
				c.read(r.Fail(&oai.Error{Message: "m"}))
				if c.err == nil && !c.stopped {
					t.Fatal("no error")
				}
				return
			}
			if c.err == nil {
				c.message()
			}
		}
		end(native, a)
		end(chat, b)
	}
}

func FuzzDialect(f *testing.F) {
	for _, s := range []string{
		`{"system":[{"type":"text","text":"s"}],"tools":[{"name":"f","input_schema":{}}],"tool_choice":{"type":"any"},"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","source":{"data":"x"}}]}]},{"role":"assistant","content":[{"type":"tool_use","input":[]}]},{"role":"system","content":"x"}]}`,
		`{"messages":[null,{"role":1},{"role":"user","content":[null,[],{"type":[]},{"type":"document","source":[]}]}],"system":[null],"tools":[null,{"type":1}],"tool_choice":[],"stop_sequences":[null],"output_config":[],"thinking":1}`,
		`{"choices":[{"message":{"content":[null],"tool_calls":[null,{"function":{"arguments":"["}}]}}],"usage":{"prompt_tokens":-1}}`,
		`{"type":"message_start","message":{"content":[{"type":"tool_use","input":{"x":"[PII:EMAIL_1]"}}],"usage":null}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"[PII"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":"x"}}`,
		`{"type":"error","error":{"type":"api_error"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"},"usage":{"input_tokens":1e300}}`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		body, err := oai.DecodeObject([]byte(s))
		if err != nil {
			return
		}
		before := oai.Clone(body)
		valid := Dialect.Validate(body) == nil
		chat, dropped := Dialect.ChatRequest(body)
		a := Dialect.Adapter(body)
		_ = CountTokens(body)
		_ = Dialect.Usage(body)
		if !reflect.DeepEqual(any(body), before) {
			t.Error("the body was changed")
		}
		if !slices.IsSorted(dropped) {
			t.Error(dropped)
		}
		_ = oai.Encode(chat)
		all := picked(config.SlotSystemPrefix, "P", config.SlotSystemSuffix, "S", config.SlotUserContext, "U")
		composed := oai.Clone(body).(map[string]any)
		Dialect.Compose(composed, cards.Prompt{Identity: "ID"}, all)
		Dialect.Prepare(composed)
		if valid {
			for i, m := range oai.Messages(chat) {
				if r := oai.Role(m); r == "system" && i > 0 || !slices.Contains([]string{"system", "user", "assistant", "tool"}, r) {
					t.Errorf("message %d: %v", i, m)
				}
			}
			if e := Dialect.Validate(composed); e != nil && len(composed["messages"].([]any)) > 0 {
				t.Errorf("%v after Compose and Prepare of %s", e, s)
			}
		}
		answer := a.Answer(oai.Clone(body).(map[string]any))
		if answer["type"] != "message" {
			t.Error(answer)
		}
		for _, relay := range []protocol.Relay{a.FromChat(), a.Native(redactor())} {
			c := newClient(t)
			c.read(relay.Push(oai.Clone(body).(map[string]any)))
			c.read(relay.End())
			if c.err == nil {
				c.message()
			}
		}
		Dialect.Rehydrate(redactor(), body)
	})
}
