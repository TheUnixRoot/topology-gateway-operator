package guard

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func streamRedactor() *Redactor {
	r := NewRedactor()
	r.Map["[PII:EMAIL_1]"], r.Map["[PII:IBAN_1]"] = `a"n\a@example.com`, "ES91 2100 0418 4502 0005 1332"
	r.Map["[PII:PHONE_1]"] = "[PII:EMAIL_1]" // a value that looks like a marker
	return r
}

// client rebuilds the texts the way an SDK does.
type client struct {
	t     *testing.T
	texts map[string]string
}

func (c *client) read(e map[string]any) {
	c.t.Helper()
	var v struct {
		Choices []struct {
			Index int
			Delta struct {
				Content, Refusal string
				Reasoning        string `json:"reasoning"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Index    int
					Function struct{ Name, Arguments string }
					Custom   struct{ Input string }
				} `json:"tool_calls"`
				FunctionCall struct{ Name, Arguments string } `json:"function_call"`
			}
		}
	}
	if err := json.Unmarshal(oai.Encode(e), &v); err != nil {
		c.t.Fatal(err)
	}
	for _, ch := range v.Choices {
		add := func(k, s string) {
			if s != "" {
				c.texts[fmt.Sprintf("%d.%s", ch.Index, k)] += s
			}
		}
		add("content", ch.Delta.Content)
		add("refusal", ch.Delta.Refusal)
		add("reasoning", ch.Delta.Reasoning)
		add("reasoning_content", ch.Delta.ReasoningContent)
		add("legacy name", ch.Delta.FunctionCall.Name)
		add("legacy args", ch.Delta.FunctionCall.Arguments)
		for _, tc := range ch.Delta.ToolCalls {
			add(fmt.Sprint("name", tc.Index), tc.Function.Name)
			add(fmt.Sprint("args", tc.Index), tc.Function.Arguments)
			add(fmt.Sprint("input", tc.Index), tc.Custom.Input)
		}
	}
}

func replay(t *testing.T, r *Redactor, events ...string) (map[string]string, []map[string]any) {
	t.Helper()
	s, c := NewStreamRehydrator(r), &client{t, map[string]string{}}
	for _, e := range events {
		m := decode(t, e)
		if s.Event(m); strings.Contains(string(oai.Encode(m)), "[PII:IBAN_1]") {
			t.Fatalf("marker left in %s", oai.Encode(m))
		}
		c.read(m)
	}
	rest := s.Flush()
	for _, e := range rest {
		c.read(e)
	}
	if again := s.Flush(); len(again) != 0 {
		t.Fatal("Flush is not idempotent")
	}
	return c.texts, rest
}

func delta(choice int, field, text string, finish bool) string {
	d, fin := map[string]any{field: text}, any(nil)
	if strings.HasPrefix(field, "args") {
		d = map[string]any{"tool_calls": []any{map[string]any{"index": int(field[4] - '0'), "function": map[string]any{"arguments": text}}}}
	}
	if finish {
		fin = "stop"
	}
	return string(oai.Encode(map[string]any{"id": "c1", "model": "m", "choices": []any{map[string]any{"index": choice, "delta": d, "finish_reason": fin}}}))
}

const (
	streamText = "é [PII:EMAIL_1], [PII:IBAN_1] y [PII:PHONE_1] [PII:EMAIL_9] [no] ["
	streamArgs = `{"to":"[PII:EMAIL_1]","iban":"[PII:IBAN_1]","m":"[PII:PHONE_1]","l":["x"]}`
)

func want(field string) string {
	if strings.HasPrefix(field, "args") {
		return `{"to":"a\"n\\a@example.com","iban":"ES91 2100 0418 4502 0005 1332","m":"[PII:EMAIL_1]","l":["x"]}`
	}
	return `é a"n\a@example.com, ES91 2100 0418 4502 0005 1332 y [PII:EMAIL_1] [PII:EMAIL_9] [no] [`
}

// Every split of the text in two or three events, and one byte per event, with the finish_reason in the last delta, in an
// event of its own, or missing.
func TestStreamSplitAtEveryByte(t *testing.T) {
	for _, field := range []string{"content", "reasoning_content", "reasoning", "refusal", "args0", "args3"} {
		text := streamText
		if strings.HasPrefix(field, "args") {
			text = streamArgs
		}
		splits := [][]string{strings.Split(text, "")}
		for i := range len(text) + 1 {
			if i == 1 && text[0] >= 0x80 {
				continue // JSON cannot carry half a rune
			}
			splits = append(splits, []string{text[:i], text[i:]})
			if j := min(i+4, len(text)); i > 1 {
				splits = append(splits, []string{text[:i], text[i:j], text[j:]})
			}
		}
		for _, parts := range splits {
			for _, end := range []string{"with the last delta", "alone", "null delta", "missing"} {
				var events []string
				for i, p := range parts {
					events = append(events, delta(0, field, p, end == "with the last delta" && i == len(parts)-1))
				}
				switch end {
				case "alone":
					events = append(events, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
				case "null delta":
					events = append(events, `{"choices":[{"index":0,"delta":null,"finish_reason":"stop"}]}`, `{"choices":[],"usage":{"total_tokens":3}}`)
				}
				got, rest := replay(t, streamRedactor(), events...)
				if len(got) != 1 || got["0."+field] != want(field) {
					t.Fatalf("%s, finish %s, %q:\n got %q\nwant %q", field, end, parts, got, want(field))
				}
				if end != "missing" && len(rest) != 0 {
					t.Fatalf("%s, finish %s: text left for Flush: %v", field, end, rest)
				}
				if strings.HasPrefix(field, "args") && !json.Valid([]byte(got["0."+field])) {
					t.Fatalf("invalid arguments %s", got["0."+field])
				}
			}
		}
	}
}

func TestStreamInterleaved(t *testing.T) {
	texts := map[string]string{"0.content": streamText, "1.content": "b" + streamText, "0.reasoning": "r" + streamText, "0.args0": streamArgs, "0.args1": " " + streamArgs, "1.args0": "  " + streamArgs}
	keys := []string{"0.content", "1.content", "0.reasoning", "0.args0", "0.args1", "1.args0"}
	for step := 1; step < 9; step++ {
		var events []string
		for i := 0; ; i += step {
			more := false
			var choices []any
			for _, k := range keys {
				r := []rune(texts[k])
				if i >= len(r) {
					continue
				}
				more = true
				e := decode(t, delta(int(k[0]-'0'), k[2:], string(r[i:min(i+step, len(r))]), false))
				choices = append(choices, e["choices"].([]any)...)
			}
			if !more {
				break
			}
			events = append(events, string(oai.Encode(map[string]any{"choices": choices})))
		}
		events = append(events, `{"choices":[{"index":1,"delta":{},"finish_reason":"tool_calls"}]}`, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		got, rest := replay(t, streamRedactor(), events...)
		for k, src := range texts {
			prefix := src[:strings.IndexAny(src, "é{")]
			if got[k] != prefix+want(k[2:]) {
				t.Fatalf("step %d, %s: %q", step, k, got[k])
			}
		}
		if len(got) != len(texts) || len(rest) != 0 {
			t.Fatalf("%v %v", got, rest)
		}
	}
}

func TestStreamFinishReleasesInTheSameEvent(t *testing.T) {
	s := NewStreamRehydrator(streamRedactor())
	s.Event(decode(t, `{"choices":[{"index":0,"delta":{"content":"x [PII:EM","tool_calls":[{"index":0,"function":{"name":"f","arguments":"a[PI"}},{"index":2,"function":{"arguments":"b[PII:"}},{"index":3,"custom":{"input":"c["}}]}}]}`))
	s.Event(decode(t, `{"choices":[{"index":1,"delta":{"content":"other ["},"finish_reason":""}]}`))
	m := decode(t, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"function":{"arguments":"I"}}]},"finish_reason":"length"}]}`)
	if !s.Event(m) {
		t.Fatal("not reported as changed")
	}
	if got, want := string(oai.Encode(m)), `{"choices":[{"delta":{"content":"[PII:EM","tool_calls":[{"function":{"arguments":"[PII:I"},"index":2},{"function":{"arguments":"[PI"},"index":0},{"custom":{"input":"["},"index":3}]},"finish_reason":"length","index":0}]}`; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	rest := s.Flush()
	if len(rest) != 1 || string(oai.Encode(rest[0]["choices"])) != `[{"delta":{"content":"["},"finish_reason":null,"index":1}]` {
		t.Fatalf("%v", rest)
	}
}

// Older clients send "functions" and get delta.function_call.
func TestStreamLegacyFunctionCall(t *testing.T) {
	r := streamRedactor()
	r.Map["[PII:SECRET_KEY_1]"] = "mail"
	events := []string{
		`{"choices":[{"index":0,"delta":{"function_call":{"name":"[PII:SECRET_KEY_1]","arguments":""}}}]}`,
		`{"choices":[{"index":0,"delta":{"function_call":{"arguments":"{\"to\":\"[PII:EM"}}}]}`,
		`{"choices":[{"index":0,"delta":{"function_call":{"arguments":"AIL_1]\"}"},"content":"[PII:"}}]}`,
		`{"choices":[{"index":0,"delta":{"function_call":{"arguments":" [PII:"},"tool_calls":[{"index":0,"function":{"arguments":"[PI"}}]}}]}`,
	}
	want := map[string]string{"0.legacy name": "mail", "0.legacy args": `{"to":"a\"n\\a@example.com"} [PII:`, "0.content": "[PII:", "0.args0": "[PI"}
	if got, _ := replay(t, r, events...); !reflect.DeepEqual(got, want) { // released by Flush
		t.Errorf("%q", got)
	}
	for _, last := range []string{`{"choices":[{"index":0,"finish_reason":"function_call"}]}`, `{"choices":[{"index":0,"delta":{"function_call":{"arguments":""}},"finish_reason":"function_call"}]}`} {
		if got, flushed := replay(t, r, append(events[:4:4], last)...); !reflect.DeepEqual(got, want) || len(flushed) != 0 {
			t.Errorf("%q, flushed %v", got, flushed)
		}
	}
}

func TestStreamFlush(t *testing.T) {
	s := NewStreamRehydrator(streamRedactor())
	for _, e := range []string{delta(1, "args1", "[PII:X", false), delta(1, "content", "[", false), delta(0, "reasoning", "[P", false)} {
		s.Event(decode(t, e))
	}
	got := string(oai.Encode(s.Flush()))
	want := `[{"choices":[{"delta":{"reasoning":"[P"},"finish_reason":null,"index":0}],"id":"c1","model":"m","object":"chat.completion.chunk"},` +
		`{"choices":[{"delta":{"content":"[","tool_calls":[{"function":{"arguments":"[PII:X"},"index":1}]},"finish_reason":null,"index":1}],"id":"c1","model":"m","object":"chat.completion.chunk"}]`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestStreamUntouched(t *testing.T) {
	events := []string{`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`, `{"choices":[{"index":0,"delta":{"content":"hola"}}]}`, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{}}`, `{"error":{"message":"x"}}`, `{"choices":[null,3,{"delta":4}]}`, `{"choices":[{"delta":{"tool_calls":[null,{"index":0},{"function":null}],"content":null}}]}`}
	s := NewStreamRehydrator(streamRedactor())
	for _, e := range events {
		m := decode(t, e)
		if s.Event(m) || !reflect.DeepEqual(m, decode(t, e)) {
			t.Errorf("changed: %s", e)
		}
	}
	for _, r := range []*Redactor{nil, NewRedactor()} {
		s, m := NewStreamRehydrator(r), decode(t, delta(0, "content", "[PII:", false))
		if s.Event(m) || s.Flush() != nil {
			t.Error("a stream without redactions must pass as it is")
		}
	}
	m := decode(t, `{"choices":[{"delta":{"content":[{"type":"text","text":"[PII:IBAN_1]"}]}}]}`)
	if s := NewStreamRehydrator(streamRedactor()); !s.Event(m) || strings.Contains(string(oai.Encode(m)), "[PII:") {
		t.Errorf("content parts: %s", oai.Encode(m))
	}
}
