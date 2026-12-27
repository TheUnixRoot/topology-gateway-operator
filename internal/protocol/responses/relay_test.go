package responses

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

const toolsBody = `{"model":"topology-auto","input":"hi","instructions":"Be brief.","temperature":0.2,"tools":[
	{"type":"function","name":"shell","parameters":{"type":"object"}},
	{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"start: x"}},
	{"type":"namespace","name":"mcp__db__","description":"d","tools":[{"type":"function","name":"query"}]}]}`

func chunk(delta string) string {
	return `{"id":"c1","created":7,"model":"m1","choices":[{"index":0,"delta":` + delta + `}]}`
}

func finished(reason string) string {
	return `{"choices":[{"index":0,"delta":{},"finish_reason":"` + reason + `"}]}`
}

func objects(t testing.TB, l ...string) []map[string]any {
	out := make([]map[string]any, len(l))
	for i, s := range l {
		out[i] = object(t, s)
	}
	return out
}

func TestFromChatEventOrder(t *testing.T) {
	r := Dialect.Adapter(object(t, toolsBody)).FromChat()
	c := run(t, r, objects(t,
		chunk(`{"role":"assistant","content":""}`),
		chunk(`{"reasoning_content":"think"}`),
		chunk(`{"content":"Hel"}`), chunk(`{"content":"lo"}`),
		chunk(`{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"shell","arguments":""}}]}`),
		chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"c\":1}"}}]}`),
		chunk(`{"tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"x\\ny\"}"}}]}`),
		finished("tool_calls"),
		`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":2}}}`,
	), r.End)
	c.finish(t, 0)
	want := `response.created response.in_progress
response.output_item.added response.reasoning_summary_part.added response.reasoning_summary_text.delta response.reasoning_summary_text.done response.reasoning_summary_part.done response.output_item.done
response.output_item.added response.content_part.added response.output_text.delta response.output_text.delta response.output_text.done response.content_part.done response.output_item.done
response.output_item.added response.function_call_arguments.delta
response.output_item.added response.custom_tool_call_input.delta
response.function_call_arguments.done response.output_item.done
response.custom_tool_call_input.done response.output_item.done
response.completed`
	if got := strings.Join(c.names, " "); got != strings.ReplaceAll(want, "\n", " ") {
		t.Errorf("events:\n%s", got)
	}
	if got := outline(c.final); got != "summary_text:think\noutput_text:Hello\nfunction_call:shell({\"c\":1})\ncustom_tool_call:apply_patch(x\ny)" {
		t.Errorf("output:\n%s", got)
	}
	if got := string(oai.Encode(c.final["usage"])); got != `{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":5,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":15}` {
		t.Errorf("usage: %s", got)
	}
	if n, _ := oai.Int(r.Usage()["prompt_tokens"]); n != 10 {
		t.Errorf("Usage() = %v", r.Usage())
	}
	for k, want := range map[string]string{"model": "m1", "status": "completed", "instructions": "Be brief.", "tool_choice": "auto", "store": "false", "temperature": "0.2", "created_at": "7"} {
		if got := fmt.Sprint(c.final[k]); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if len(c.final["tools"].([]any)) != 3 {
		t.Errorf("tools: %v", c.final["tools"])
	}
}

func TestFromChatOddStreams(t *testing.T) {
	for _, tc := range []struct {
		name    string
		chunks  []string
		end     string // End, Cut or Fail
		status  string
		output  string
		open    int
		reason  string
		noFault bool
	}{
		{name: "nothing at all", status: "completed"},
		{name: "no finish_reason", chunks: []string{chunk(`{"content":"a"}`)}, status: "completed", output: "output_text:a"},
		{name: "length", chunks: []string{chunk(`{"content":"a"}`), finished("length")}, status: "incomplete", reason: "max_output_tokens", output: "output_text:a"},
		{name: "content filter", chunks: []string{chunk(`{"content":"a"}`), finished("content_filter")}, status: "incomplete", reason: "content_filter", output: "output_text:a"},
		{name: "failed finish", chunks: []string{chunk(`{"content":"a"}`), finished("error")}, status: "failed", output: "output_text:a"},
		{name: "refusal", chunks: []string{chunk(`{"content":"a"}`), chunk(`{"refusal":"no"}`), chunk(`{"refusal":" way"}`)}, status: "completed", output: "output_text:a\nrefusal:no way"},
		{name: "reasoning under two names", chunks: []string{chunk(`{"reasoning":"r","reasoning_content":"r"}`), chunk(`{"reasoning":"s"}`), chunk(`{"content":"a"}`), chunk(`{"reasoning":"t"}`)},
			status: "completed", output: "summary_text:rs\noutput_text:a\nsummary_text:t"},
		{name: "content as parts", chunks: []string{chunk(`{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"},3]}`)}, status: "completed", output: "output_text:ab"},
		{name: "other choices", chunks: []string{chunk(`{"content":"a"}`), `{"choices":[{"index":1,"delta":{"content":"zzz"}},7,null]}`}, status: "completed", output: "output_text:a"},
		{name: "interleaved tools", chunks: []string{
			chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"shell","arguments":"{\"a\""}},{"index":1,"id":"b","function":{"name":"mcp__db__query","arguments":"{\"b\""}}]}`),
			chunk(`{"tool_calls":[{"index":1,"function":{"arguments":":2}"}},{"index":0,"function":{"arguments":":1}"}}]}`), finished("tool_calls")},
			status: "completed", output: "function_call:shell({\"a\":1})\nfunction_call:mcp__db__query({\"b\":2})"},
		{name: "no id, one index for all, text afterwards", chunks: []string{
			chunk(`{"tool_calls":[{"function":{"name":"shell","arguments":"{}"}}]}`), chunk(`{"tool_calls":[{"index":0,"id":"x","function":{"name":"","arguments":""}}]}`),
			chunk(`{"tool_calls":[{"index":0,"id":"y","function":{"name":"shell","arguments":"[1]"}}]}`), chunk(`{"content":"b"}`), finished("tool_calls")},
			status: "completed", output: "function_call:shell({})\nfunction_call:shell([1])\noutput_text:b"},
		{name: "late name and arguments as an object", chunks: []string{
			chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"arguments":"{\"a\":"}}]}`), chunk(`{"tool_calls":[{"index":0,"function":{"name":"shell","arguments":"1}"}}]}`),
			chunk(`{"tool_calls":[{"index":1,"id":"b","function":{"name":"shell","arguments":{"k":"v"}}}]}`), finished("stop")},
			status: "completed", output: "function_call:shell({\"a\":1})\nfunction_call:shell({\"k\":\"v\"})"},
		{name: "no name ever", chunks: []string{chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{}"}},5,{"type":"x"}]}`), finished("stop")}, status: "completed"},
		{name: "no arguments", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"shell"}}]}`), finished("tool_calls")}, status: "completed", output: "function_call:shell({})"},
		{name: "old function_call", chunks: []string{chunk(`{"function_call":{"name":"shell","arguments":"{"}}`), chunk(`{"function_call":{"arguments":"}"}}`), finished("function_call")}, status: "completed", output: "function_call:shell({})"},
		{name: "arguments cut by the limit", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"shell","arguments":"{\"a"}}]}`), finished("length")},
			status: "incomplete", reason: "max_output_tokens", output: "function_call:shell({\"a)"},
		{name: "arguments cut without a reason", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"shell","arguments":"{\"a"}}]}`)},
			status: "incomplete", reason: "max_output_tokens", output: "function_call:shell({\"a)"},
		{name: "a script that was cut is never done", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"apply_patch","arguments":"{\"input\":\"rm -r /tmp/"}}]}`), finished("length")},
			status: "incomplete", reason: "max_output_tokens", output: "custom_tool_call:apply_patch(rm -r /tmp/)", open: 1},
		{name: "a script that was cut, says the backend, normally", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"apply_patch","arguments":"{\"input\":\"rm"}}]}`), finished("tool_calls")},
			status: "incomplete", reason: "max_output_tokens", output: "custom_tool_call:apply_patch(rm)", open: 1},
		{name: "a script without its last brace", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"apply_patch","arguments":"{\"input\":\"x\""}}]}`), finished("length")},
			status: "incomplete", reason: "max_output_tokens", output: "custom_tool_call:apply_patch(x)"},
		{name: "a script without its envelope", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"apply_patch","arguments":"*** Begin"}}]}`), chunk(`{"tool_calls":[{"index":0,"function":{"arguments":" Patch"}}]}`), finished("tool_calls")},
			status: "completed", output: "custom_tool_call:apply_patch(*** Begin Patch)"},
		{name: "a script in another envelope", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"apply_patch","arguments":"{\"why\":1,\"input\":\"x\"}"}},{"index":1,"id":"b","function":{"name":"apply_patch","arguments":"{\"patch\":\"y\"}"}},{"index":2,"id":"c","function":{"name":"apply_patch","arguments":"\"z\""}},{"index":3,"id":"d","function":{"name":"apply_patch","arguments":"{\"input\":[1]}"}}]}`), finished("tool_calls")},
			status: "completed", output: "custom_tool_call:apply_patch(x)\ncustom_tool_call:apply_patch(y)\ncustom_tool_call:apply_patch(z)\ncustom_tool_call:apply_patch({\"input\":[1]})"},
		{name: "cut", end: "Cut", chunks: []string{chunk(`{"reasoning":"r"}`), chunk(`{"content":"a a a"}`)}, status: "completed", output: "summary_text:r\noutput_text:a a a"},
		{name: "cut in a call", end: "Cut", chunks: []string{chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"shell","arguments":"{"}}]}`), chunk(`{"content":"a a"}`)},
			status: "incomplete", reason: "max_output_tokens", output: "function_call:shell({)\noutput_text:a a"},
		{name: "broken before it began", end: "Fail", status: "failed"},
		{name: "broken", end: "Fail", chunks: []string{chunk(`{"content":"a"}`)}, status: "failed", output: "output_text:a"},
		{name: "error of the backend", chunks: []string{chunk(`{"content":"a"}`), `{"error":{"message":"m","code":"c","type":"t"}}`}, status: "failed", output: "output_text:a"},
		{name: "types from another world", chunks: []string{`{"choices":{"a":1},"usage":[],"model":4,"created":"x","service_tier":2}`, `{"choices":[{"index":"0","delta":[1],"finish_reason":7}]}`, `{"choices":[{"delta":{"content":5,"tool_calls":{"a":1},"refusal":{},"function_call":"x"}}]}`}, status: "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Dialect.Adapter(object(t, toolsBody)).FromChat()
			end := r.End
			switch tc.end {
			case "Cut":
				end = r.Cut
			case "Fail":
				end = func() []protocol.Event { return r.Fail(&oai.Error{Type: "t", Code: "stream_stalled", Message: "m"}) }
			}
			c := run(t, r, objects(t, tc.chunks...), end)
			c.finish(t, tc.open)
			if c.final["status"] != tc.status || c.names[len(c.names)-1] != "response."+tc.status {
				t.Errorf("status %v, last event %s, want %s", c.final["status"], c.names[len(c.names)-1], tc.status)
			}
			d, _ := c.final["incomplete_details"].(map[string]any)
			if got, _ := d["reason"].(string); got != tc.reason {
				t.Errorf("reason %q, want %q", got, tc.reason)
			}
			if got := outline(c.final); got != tc.output {
				t.Errorf("output:\n%s\nwant:\n%s", got, tc.output)
			}
			if (tc.status == "failed") != (c.err != nil) || c.err != nil && (c.err["message"] == "" || c.err["error"] == nil || c.final["error"].(map[string]any)["code"] != c.err["code"]) {
				t.Errorf("error event: %v", c.err)
			}
		})
	}
}

func TestCallsKeepTheirNamesAndIDs(t *testing.T) {
	r := Dialect.Adapter(object(t, toolsBody)).FromChat()
	c := run(t, r, objects(t, chunk(`{"tool_calls":[{"index":0,"id":"same","function":{"name":"mcp__db__query","arguments":"{}"}},{"index":1,"id":"same","function":{"name":"unknown","arguments":"{}"}},{"index":2,"function":{"name":"shell","arguments":"{}"}}]}`)), r.End)
	c.finish(t, 0)
	out := c.final["output"].([]any)
	first := out[0].(map[string]any)
	if first["name"] != "query" || first["namespace"] != "mcp__db__" || first["call_id"] != "same" {
		t.Errorf("first call: %v", first)
	}
	seen := map[any]bool{}
	for _, e := range out {
		it := e.(map[string]any)
		if id, _ := it["call_id"].(string); id == "" || seen[id] || seen[it["id"]] || len(it["id"].(string)) > 64 {
			t.Errorf("bad ids: %v", it)
		}
		seen[it["call_id"]], seen[it["id"]] = true, true
	}
}

// redactor knows values that are hard to put inside JSON.
func redactor() *guard.Redactor {
	r := guard.NewRedactor()
	for m, v := range map[string]string{"EMAIL_1": "ana@example.org", "ES_DNI_1": `12"34\56`, "PHONE_12": "ñ\n☎", "IBAN_1": "[PII:EMAIL_1]", "CREDIT_CARD_1": "4"} {
		r.Map["[PII:"+m+"]"] = v
	}
	return r
}

const (
	markedText = `é [PII:EMAIL_1]€[PII:ES_DNI_1][PII:PHONE_12] 😀 [PII:IBAN_1] a[0] [PII:NO_9] [PII:CREDIT_CARD_1][PII:`
	markedArgs = `{"to":"[PII:EMAIL_1]","n\n":["[PII:ES_DNI_1]\u00e9\\[PII:PHONE_12]"],"é":"\"[PII:IBAN_1]\ud83d\ude00[PII:"}`
)

func split(rnd *rand.Rand, s string) (out []string) {
	for len(s) > 0 {
		n := 1
		if rnd != nil {
			n = 1 + rnd.IntN(min(len(s), 12))
		}
		out, s = append(out, s[:n]), s[n:]
	}
	return out
}

func seeds(t *testing.T, f func(t *testing.T, rnd *rand.Rand)) {
	t.Run("one byte", func(t *testing.T) { f(t, nil) })
	for seed := range uint64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { f(t, rand.New(rand.NewPCG(seed, 1))) })
	}
}

func TestFromChatPieces(t *testing.T) {
	red := redactor()
	// The rehydrator of chats gives back a "[" that ends a text only with the finish_reason, after the calls. It is not lost, but it
	// becomes a message of its own.
	const complete = markedText + "."
	wantArgs := oai.Encode(guard.RehydrateJSON(red, object(t, markedArgs)))
	envelope := string(oai.Encode(map[string]any{"input": complete}))
	seeds(t, func(t *testing.T, rnd *rand.Rand) {
		calls := func(i int, name string) func(string) map[string]any {
			first := true
			return func(s string) map[string]any {
				f := map[string]any{"arguments": s}
				tc := map[string]any{"index": i, "function": f}
				if first {
					f["name"], tc["id"], first = name, fmt.Sprintf("call_%d", i), false
				}
				return map[string]any{"tool_calls": []any{tc}}
			}
		}
		text := func(k string) func(string) map[string]any {
			return func(s string) map[string]any { return map[string]any{k: s} }
		}
		var deltas []map[string]any
		for _, s := range split(rnd, complete) {
			deltas = append(deltas, text("reasoning")(s))
		}
		for _, s := range split(rnd, complete) {
			deltas = append(deltas, text("content")(s))
		}
		a, b := calls(0, "shell"), calls(1, "apply_patch") // two calls at the same time
		x, y := split(rnd, markedArgs), split(rnd, envelope)
		for i := range max(len(x), len(y)) {
			if i < len(x) {
				deltas = append(deltas, a(x[i]))
			}
			if i < len(y) {
				deltas = append(deltas, b(y[i]))
			}
		}
		reh := guard.NewStreamRehydrator(red)
		var events []map[string]any
		for _, d := range deltas {
			e := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": d}}}
			reh.Event(e)
			events = append(events, e)
		}
		last := object(t, finished("tool_calls"))
		reh.Event(last)
		r := Dialect.Adapter(object(t, toolsBody)).FromChat()
		read := map[string]string{}
		c := &client{}
		for _, e := range append(events, last) {
			c.read(r.Push(e))
			for _, x := range r.Texts() {
				read[x.Channel] += x.Text
			}
		}
		c.read(r.End())
		c.finish(t, 0)
		want := red.Rehydrate(complete)
		if got := outline(c.final); !strings.HasPrefix(got, "summary_text:"+want+"\noutput_text:"+want+"\nfunction_call:shell(") || !strings.HasSuffix(got, ")\ncustom_tool_call:apply_patch("+want+")") {
			t.Errorf("output:\n%s\nwant %q", got, want)
		}
		args := c.final["output"].([]any)[2].(map[string]any)["arguments"].(string)
		if got := string(oai.Encode(object(t, args))); got != string(wantArgs) {
			t.Errorf("arguments %s, want %s", got, wantArgs)
		}
		if len(read) != 2 || read["reasoning/0/0"] != want || read["content/1/0"] != want {
			t.Errorf("texts: %q", read)
		}
	})
}

func TestInputTextEscapes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"input":"\"\\\/\b\f\n\r\t"}`, "\"\\/\b\f\n\r\t"},
		{` { "input" : "a" , "input":"b"}`, "a"},
		{`{"input":"\ud83d\ude00\ud83d\u0041\ud83dx\ude00"}`, "😀\uFFFDA\uFFFDx\uFFFD"},
		{`{"input":"\x\uzz11"}`, `\x\uzz11`},
		{`{"input":""}`, ""},
		{`{"in`, `{"in`},
		{strings.Repeat(" ", 400) + `{"input":"late"}`, "late"},
	} {
		for _, n := range []int{1, 2, 3, 1000} {
			var u inputText
			got := ""
			for p := range slices.Chunk([]byte(tc.in), n) {
				got += u.push(string(p))
			}
			rest, whole := u.end(true)
			if got += rest; got != tc.want || !whole {
				t.Errorf("%s in pieces of %d = %q %t, want %q", tc.in, n, got, whole, tc.want)
			}
		}
	}
}

func TestAnswer(t *testing.T) {
	body := object(t, toolsBody)
	body["user"], body["metadata"] = "[PII:EMAIL_1]", map[string]any{"[PII:EMAIL_1]": []any{"x"}}
	a := Dialect.Adapter(body)
	chat := object(t, `{"id":"c","created":9,"model":"m","service_tier":"flex","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","reasoning_content":"why","content":"text",
		"tool_calls":[{"id":"1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"p\"}"}}]}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"prompt_cache_hit_tokens":2}}`)
	before := string(oai.Encode(chat))
	got := a.Answer(chat)
	if string(oai.Encode(chat)) != before {
		t.Error("the chat was changed")
	}
	if outline(got) != "summary_text:why\noutput_text:text\ncustom_tool_call:apply_patch(p)" || got["status"] != "completed" || got["service_tier"] != "flex" || got["object"] != "response" {
		t.Errorf("answer: %s", oai.Encode(got))
	}
	if strings.Contains(string(oai.Encode(got)), "PII") {
		t.Errorf("the answer shows markers: %s", oai.Encode(got))
	}
	if u := string(oai.Encode(Dialect.Usage(got))); u != `{"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":0},"prompt_tokens":3,"prompt_tokens_details":{"cached_tokens":2},"total_tokens":4}` {
		t.Errorf("usage: %s", u)
	}
	if got := a.Answer(object(t, `{"error":{"message":"m"}}`)); got["status"] != "failed" || got["error"] == nil {
		t.Errorf("error: %s", oai.Encode(got))
	}
	if got := a.Answer(map[string]any{}); got["status"] != "completed" || Dialect.Usage(got) != nil {
		t.Errorf("empty: %s", oai.Encode(got))
	}
}

// nativeStream is what a backend sends for a list of items, with their texts in pieces.
func nativeStream(t testing.TB, rnd *rand.Rand) []map[string]any {
	var l []map[string]any
	add := func(typ string, kv ...any) {
		e := map[string]any{"type": typ, "sequence_number": len(l)}
		for i := 0; i < len(kv); i += 2 {
			e[kv[i].(string)] = kv[i+1]
		}
		l = append(l, e)
	}
	resp := func(status string, output ...any) map[string]any {
		return map[string]any{"id": "resp_1", "object": "response", "status": status, "model": "m", "instructions": "Prompt of the gateway. Be brief.", "output": append([]any{}, output...), "usage": nil}
	}
	add("response.created", "response", resp("in_progress"))
	add("response.in_progress", "response", resp("in_progress"))
	reasoning := func(text string) map[string]any {
		return map[string]any{"id": "rs_1", "type": "reasoning", "encrypted_content": "gAAA[x]", "summary": []any{map[string]any{"type": "summary_text", "text": text}}}
	}
	empty := reasoning("")
	empty["summary"] = []any{}
	add("response.output_item.added", "output_index", 0, "item", empty)
	add("response.reasoning_summary_part.added", "output_index", 0, "item_id", "rs_1", "summary_index", 0, "part", summaryText.value(""))
	for _, p := range split(rnd, markedText) {
		add("response.reasoning_summary_text.delta", "output_index", 0, "item_id", "rs_1", "summary_index", 0, "delta", p)
	}
	add("response.reasoning_summary_text.done", "output_index", 0, "item_id", "rs_1", "summary_index", 0, "text", markedText)
	add("response.reasoning_summary_part.done", "output_index", 0, "item_id", "rs_1", "summary_index", 0, "part", summaryText.value(markedText))
	add("response.output_item.done", "output_index", 0, "item", reasoning(markedText))
	msg := func(status string, parts ...any) map[string]any {
		return map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": status, "content": append([]any{}, parts...)}
	}
	add("response.output_item.added", "output_index", 1, "item", msg("in_progress"))
	for i := range 2 {
		at := []any{"output_index", 1, "item_id", "msg_1", "content_index", i}
		add("response.content_part.added", append(at, "part", outputText.value(""))...)
		for _, p := range split(rnd, markedText) {
			add("response.output_text.delta", append(at, "delta", p, "logprobs", []any{}, "obfuscation", "xyz")...)
		}
		add("response.output_text.done", append(at, "text", markedText, "logprobs", []any{})...)
		add("response.content_part.done", append(at, "part", outputText.value(markedText))...)
	}
	add("response.output_item.done", "output_index", 1, "item", msg("completed", outputText.value(markedText), outputText.value(markedText)))
	call := func(args string) map[string]any {
		return map[string]any{"id": "fc_1", "type": "function_call", "call_id": "c1", "name": "shell", "arguments": args}
	}
	custom := func(in string) map[string]any {
		return map[string]any{"id": "ctc_1", "type": "custom_tool_call", "call_id": "c2", "name": "apply_patch", "input": in}
	}
	add("response.output_item.added", "output_index", 2, "item", call(""))
	add("response.output_item.added", "output_index", 3, "item", custom(""))
	x, y := split(rnd, markedArgs), split(rnd, markedText)
	for i := range max(len(x), len(y)) {
		if i < len(x) {
			add("response.function_call_arguments.delta", "output_index", 2, "item_id", "fc_1", "delta", x[i])
		}
		if i < len(y) {
			add("response.custom_tool_call_input.delta", "output_index", 3, "item_id", "ctc_1", "delta", y[i])
		}
	}
	add("response.function_call_arguments.done", "output_index", 2, "item_id", "fc_1", "arguments", markedArgs)
	add("response.output_item.done", "output_index", 2, "item", call(markedArgs))
	add("response.custom_tool_call_input.done", "output_index", 3, "item_id", "ctc_1", "input", markedText)
	add("response.output_item.done", "output_index", 3, "item", custom(markedText))
	final := resp("completed", reasoning(markedText), msg("completed", outputText.value(markedText), outputText.value(markedText)), call(markedArgs), custom(markedText))
	final["usage"] = object(t, `{"input_tokens":9,"input_tokens_details":{"cached_tokens":3},"output_tokens":4,"output_tokens_details":{"reasoning_tokens":1},"total_tokens":13}`)
	add("response.completed", "response", final)
	return l
}

func TestNativePieces(t *testing.T) {
	red := redactor()
	want := red.Rehydrate(markedText)
	seeds(t, func(t *testing.T, rnd *rand.Rand) {
		body := object(t, toolsBody)
		body["instructions"] = "Be brief, [PII:EMAIL_1]."
		r := Dialect.Adapter(body).Native(red)
		c := run(t, r, nativeStream(t, rnd), r.End)
		c.finish(t, 0)
		args := c.final["output"].([]any)[2].(map[string]any)["arguments"].(string)
		text := "summary_text:" + want + "\noutput_text:" + want + "\noutput_text:" + want
		if got := outline(c.final); got != text+"\nfunction_call:shell("+args+")\ncustom_tool_call:apply_patch("+want+")" {
			t.Errorf("output:\n%s", got)
		}
		if got, want := string(oai.Encode(object(t, args))), string(oai.Encode(guard.RehydrateJSON(red, object(t, markedArgs)))); got != want {
			t.Errorf("arguments %s, want %s", got, want)
		}
		if c.final["instructions"] != "Be brief, ana@example.org." {
			t.Errorf("instructions: %v", c.final["instructions"])
		}
		if n, _ := oai.Int(r.Usage()["prompt_tokens"]); n != 9 {
			t.Errorf("usage: %v", r.Usage())
		}
		if c.final["output"].([]any)[0].(map[string]any)["encrypted_content"] != "gAAA[x]" {
			t.Error("encrypted_content was changed")
		}
	})
}

// However a stream ends, and wherever, the client gets a complete sequence and no marker of a value it knows.
func TestNativeEndsAnywhere(t *testing.T) {
	red := redactor()
	all := nativeStream(t, rand.New(rand.NewPCG(5, 5)))
	for n := range all {
		for _, how := range []string{"End", "Cut", "Fail"} {
			events := nativeStream(t, rand.New(rand.NewPCG(5, 5)))[:n]
			r := Dialect.Adapter(object(t, toolsBody)).Native(red)
			end := map[string]func() []protocol.Event{"End": r.End, "Cut": r.Cut, "Fail": func() []protocol.Event { return r.Fail(&oai.Error{Code: "x", Message: "m"}) }}[how]
			c := run(t, r, events, end)
			if c.fault != nil {
				t.Fatalf("%s after %d: %v", how, n, c.fault)
			}
			open := 0
			if it := c.items[3]; it != nil && !it.done {
				open = 1 // the script
			}
			c.finish(t, open)
			status := c.final["status"]
			callOpen := c.items[2] != nil && (open == 1 || c.items[2].item["status"] == "incomplete")
			if how == "Fail" && status != "failed" || how != "Fail" && status != map[bool]string{true: "incomplete", false: "completed"}[callOpen] {
				t.Fatalf("%s after %d: status %v", how, n, status)
			}
			for _, m := range []string{"[PII:EMAIL_1]€", "[PII:ES_DNI_1]", "[PII:PHONE_12]"} {
				if strings.Contains(outline(c.final), m) {
					t.Fatalf("%s after %d: %s in %s", how, n, m, outline(c.final))
				}
			}
		}
	}
}

func TestNativeOddStreams(t *testing.T) {
	red := redactor()
	added := `{"type":"response.output_item.added","output_index":0,"item":{"id":"i","type":"message","role":"assistant","status":"in_progress","content":[]}}`
	part := `{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"i","part":{"type":"output_text","text":"","annotations":[]}}`
	created := `{"type":"response.created","response":{"id":"r","object":"response","output":[]}}`
	for _, tc := range []struct {
		name, status, output string
		events               []string
		has                  string // in the events
	}{
		{"nothing", "completed", "", nil, ""},
		{"no created", "completed", "output_text:ana@example.org", []string{added, part, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"i","delta":"[PII:EMAIL_1]"}`}, "response.created response.in_progress response.output_item.added"},
		{"the last event closes what is open and has no output", "completed", "output_text:a[PII:", []string{created, added, part, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"i","delta":"a[PII:"}`, `{"type":"response.completed","response":{"id":"r","object":"response","output":[],"status":"completed"}}`},
			"response.output_text.delta response.output_text.delta response.output_text.done response.content_part.done response.output_item.done response.completed"},
		{"a last event without response", "incomplete", "", []string{created, `{"type":"response.incomplete"}`}, "response.created response.incomplete"},
		{"created without response", "completed", "", []string{`{"type":"response.created"}`}, "response.created response.completed"},
		{"a call at once", "completed", "function_call:f({\"a\":1})", []string{created, `{"type":"response.output_item.added","output_index":0,"item":{"id":"i","type":"function_call","call_id":"c","name":"f","arguments":"{\"a\":1}"}}`}, ""},
		{"nested error", "failed", "output_text:", []string{created, added, part, `{"error":{"message":"m","code":"c"}}`}, "response.output_item.done error response.failed"},
		{"error and failed", "failed", "", []string{created, `{"type":"error","message":"m","code":"c"}`, `{"type":"response.failed","response":{"id":"r","object":"response","output":[],"status":"failed","error":{"code":"c","message":"m"}}}`}, "response.created error response.failed"},
		{"events without type or with other types", "completed", "", []string{created, `{"a":1}`, `{"type":5}`, `{"type":"response.output_item.added","item":5}`, `{"type":"response.output_item.done"}`, `{"type":"response.output_text.done"}`, `{"type":"response.content_part.added","part":{"type":"x"}}`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Dialect.Adapter(object(t, toolsBody)).Native(red)
			var c client
			var names []string
			read := func(events []protocol.Event) {
				for _, e := range events {
					names = append(names, e.Name)
					if resp, ok := e.Data["response"].(map[string]any); ok {
						c.final = resp
					}
				}
			}
			for _, e := range objects(t, tc.events...) {
				read(r.Push(e))
			}
			read(r.End())
			if got := strings.Join(names, " "); !strings.Contains(got, tc.has) {
				t.Errorf("events: %s", got)
			}
			if c.final["status"] != tc.status || outline(c.final) != tc.output {
				t.Errorf("last response: %s", oai.Encode(c.final))
			}
		})
	}
}

func TestNativeUnknownEvents(t *testing.T) {
	r := Dialect.Adapter(object(t, toolsBody)).Native(redactor())
	var got []string
	for _, e := range objects(t,
		`{"type":"response.created","response":{"id":"r"}}`,
		`{"type":"response.new_thing","deep":[{"x":"[PII:EMAIL_1]"}],"n":12345678901234567890}`,
		`{"type":"response.mcp_call_arguments.delta","output_index":4,"item_id":"m","delta":"{\"q\":\"[PII:ES_"}`,
		`{"type":"response.mcp_call_arguments.delta","output_index":4,"item_id":"m2","delta":"DNI_1]\"}[P"}`,
		`{"type":"response.mcp_call_arguments.done","output_index":4,"item_id":"m2","arguments":"{\"q\":\"[PII:ES_DNI_1]\"}[P"}`,
		`{"type":"response.shell_call_command.delta","output_index":5,"command_index":1,"delta":"[PII"}`,
		`{"type":"response.output_text.delta","output_index":6,"item_id":"x","delta":"[PII","logprobs":[{"token":"[PII"}]}`,
		`{"type":"response.output_text.delta","output_index":6,"item_id":"x","delta":""}`) {
		for _, o := range r.Push(e) {
			delete(o.Data, "sequence_number")
			delete(o.Data, "response")
			got = append(got, string(oai.Encode(o.Data)))
		}
	}
	for _, o := range r.End() {
		if strings.HasSuffix(o.Name, ".delta") {
			got = append(got, o.Name+" "+o.Data["delta"].(string))
		}
	}
	want := []string{
		`{"type":"response.created"}`,
		`{"deep":[{"x":"ana@example.org"}],"n":12345678901234567890,"type":"response.new_thing"}`,
		`{"delta":"{\"q\":\"","item_id":"m","output_index":4,"type":"response.mcp_call_arguments.delta"}`,
		`{"delta":"12\\\"34\\\\56\"}","item_id":"m2","output_index":4,"type":"response.mcp_call_arguments.delta"}`,
		`{"delta":"[P","item_id":"m2","output_index":4,"type":"response.mcp_call_arguments.delta"}`,
		`{"arguments":"{\"q\":\"12\\\"34\\\\56\"}[P","item_id":"m2","output_index":4,"type":"response.mcp_call_arguments.done"}`,
		`{"delta":"","item_id":"x","logprobs":[{"token":"[PII"}],"output_index":6,"type":"response.output_text.delta"}`,
		`{"delta":"","item_id":"x","logprobs":[],"output_index":6,"type":"response.output_text.delta"}`,
		`response.shell_call_command.delta [PII`,
		`response.output_text.delta [PII`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestNativeWithoutRedactor(t *testing.T) {
	r := Dialect.Adapter(object(t, toolsBody)).Native(nil)
	c := run(t, r, nativeStream(t, rand.New(rand.NewPCG(1, 1))), r.End)
	c.finish(t, 0)
	if !strings.Contains(outline(c.final), "output_text:"+markedText) || c.final["instructions"] != "Be brief." {
		t.Errorf("last response: %s", oai.Encode(c.final))
	}
}

func TestBrokenCharacters(t *testing.T) {
	r := Dialect.Adapter(object(t, toolsBody)).FromChat()
	delta := func(s string) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": s}}}}
	}
	c := run(t, r, []map[string]any{delta("a\xc3"), delta("\xa9\xff"), delta("b\xf0\x9f")}, r.End)
	c.finish(t, 0)
	if got := outline(c.final); got != "output_text:aé\uFFFDb\uFFFD" {
		t.Errorf("got %q", got)
	}
}

// Every kind of value that the guard replaces: none is in the request for the backend, and all of them come back from an echo that
// arrives byte by byte, inside JSON and outside, from both kinds of backends.
func TestEveryMarkerOneByte(t *testing.T) {
	values := []string{"ana@example.org", "12345678Z", "ES9121000418450200051332", "4111 1111 1111 1111", "+34 612 345 678", "192.168.7.21", "sk-" + strings.Repeat("a1", 14)}
	said := strings.Join(values, " | ") + "."
	args := string(oai.Encode(map[string]any{"q": "\"" + said + "\""}))
	body := object(t, toolsBody)
	body["input"] = []any{
		map[string]any{"role": "user", "content": said},
		map[string]any{"type": "function_call", "call_id": "1", "name": "shell", "arguments": args},
		map[string]any{"type": "function_call_output", "call_id": "1", "output": []any{map[string]any{"type": "input_text", "text": args}}},
		map[string]any{"type": "custom_tool_call", "call_id": "2", "name": "apply_patch", "input": said},
		map[string]any{"type": "custom_tool_call_output", "call_id": "2", "output": said},
	}
	e, err := guard.NewEngine(config.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	in := e.Inspect(body, Dialect.Endpoint())
	if len(in.Redactor.Map) != len(values) {
		t.Fatalf("markers: %v", in.Redactor.Map)
	}
	chat, _ := Dialect.ChatRequest(in.Redacted)
	native := oai.Clone(in.Redacted).(map[string]any)
	Dialect.Prepare(native)
	for _, b := range []map[string]any{chat, native} {
		for _, v := range values {
			if strings.Contains(string(oai.Encode(b)), v) {
				t.Errorf("%q goes to the backend", v)
			}
		}
	}
	msgs := oai.Messages(chat)
	markedSaid, _ := msgs[len(msgs)-1]["content"].(string)
	markedArgs := in.Redacted["input"].([]any)[1].(map[string]any)["arguments"].(string)
	envelope := string(oai.Encode(map[string]any{"input": markedSaid}))

	var chunks []map[string]any
	push := func(delta map[string]any) {
		chunks = append(chunks, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
	}
	call := func(i int, name, args string) {
		push(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": name, "function": map[string]any{"name": name}}}})
		for _, s := range split(nil, args) {
			push(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": s}}}})
		}
	}
	for _, s := range split(nil, markedSaid) {
		push(map[string]any{"content": s})
	}
	call(0, "shell", markedArgs)
	call(1, "apply_patch", envelope)
	chunks = append(chunks, object(t, finished("tool_calls")))
	reh := guard.NewStreamRehydrator(in.Redactor)
	for _, c := range chunks {
		reh.Event(c)
	}

	var events []map[string]any
	item := func(i int, head map[string]any, event, text string) {
		events = append(events, map[string]any{"type": "response.output_item.added", "output_index": i, "item": head})
		if event == outputText.event {
			events = append(events, map[string]any{"type": "response.content_part.added", "output_index": i, "item_id": head["id"], "content_index": 0, "part": outputText.value("")})
		}
		for _, s := range split(nil, text) {
			events = append(events, map[string]any{"type": event + ".delta", "output_index": i, "item_id": head["id"], "content_index": 0, "delta": s})
		}
	}
	item(0, map[string]any{"id": "m", "type": "message", "role": "assistant", "content": []any{}}, outputText.event, markedSaid)
	item(1, map[string]any{"id": "f", "type": "function_call", "call_id": "1", "name": "shell", "arguments": ""}, arguments.event, markedArgs)
	item(2, map[string]any{"id": "c", "type": "custom_tool_call", "call_id": "2", "name": "apply_patch", "input": ""}, customInput.event, markedSaid)
	events = append(events, map[string]any{"type": "response.completed"}) // so the relay writes the ends itself

	a := Dialect.Adapter(in.Redacted)
	want := "output_text:" + said + "\nfunction_call:shell(" + args + ")\ncustom_tool_call:apply_patch(" + said + ")"
	for name, s := range map[string]struct {
		relay  protocol.Relay
		events []map[string]any
	}{"chat": {a.FromChat(), chunks}, "native": {a.Native(in.Redactor), events}} {
		c := &client{}
		read := ""
		for _, e := range s.events {
			c.read(s.relay.Push(e))
			for _, x := range s.relay.Texts() {
				read += x.Text
			}
		}
		c.read(s.relay.End())
		c.finish(t, 0)
		if got := outline(c.final); got != want || read != said {
			t.Errorf("%s:\n%s\nwant:\n%s\nread: %s", name, got, want, read)
		}
	}
}

// The same as TestNativeEndsAnywhere for a backend that only knows chat completions.
func TestFromChatEndsAnywhere(t *testing.T) {
	args, script := `{"a":["b",{"c":1}]}`, `{"input":"one\ntwo \u00e9"}`
	var deltas []string
	add := func(before, s, after string) {
		for _, p := range split(nil, s) {
			deltas = append(deltas, chunk(before+string(oai.Encode(p))+after))
		}
	}
	add(`{"reasoning":`, "why", `}`)
	add(`{"content":`, "text", `}`)
	deltas = append(deltas, chunk(`{"tool_calls":[{"index":0,"id":"a","function":{"name":"shell"}},{"index":1,"id":"b","function":{"name":"apply_patch","arguments":""}}]}`))
	add(`{"tool_calls":[{"index":0,"function":{"arguments":`, args, `}}]}`)
	add(`{"tool_calls":[{"index":1,"function":{"arguments":`, script, `}}]}`)
	for n := range len(deltas) + 1 {
		for _, how := range []string{"End", "Cut", "Fail", "length", "tool_calls"} {
			events := deltas[:n:n]
			r := Dialect.Adapter(object(t, toolsBody)).FromChat()
			end := r.End
			switch how {
			case "Cut":
				end = r.Cut
			case "Fail":
				end = func() []protocol.Event { return r.Fail(&oai.Error{Code: "x", Message: "m"}) }
			case "length", "tool_calls":
				events = append(events, finished(how))
			}
			c := run(t, r, objects(t, events...), end)
			if c.fault != nil {
				t.Fatalf("%s after %d: %v", how, n, c.fault)
			}
			open := 0
			for _, it := range c.items {
				if it.done && it.typ == "custom_tool_call" {
					if in := it.item["input"]; how != "tool_calls" && in != "one\ntwo é" {
						t.Fatalf("%s after %d: a part of the script is done: %q", how, n, in)
					}
				} else if !it.done && it.typ == "custom_tool_call" {
					open++
				}
			}
			c.finish(t, open)
			last := map[bool]string{true: "failed", false: "completed"}[how == "Fail"]
			for _, e := range c.final["output"].([]any) {
				if e.(map[string]any)["status"] == "incomplete" && how != "Fail" {
					last = "incomplete"
				}
			}
			if how == "length" {
				last = "incomplete"
			}
			if c.final["status"] != last {
				t.Fatalf("%s after %d: status %v, want %s", how, n, c.final["status"], last)
			}
		}
	}
}

func BenchmarkFromChat(b *testing.B) {
	a := Dialect.Adapter(object(b, toolsBody))
	b.ReportAllocs()
	r := a.FromChat()
	for b.Loop() { // the time per event must not depend on the length of the answer
		r.Push(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "word "}}}})
	}
}
