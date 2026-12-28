package guard

import (
	"encoding/base64"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const row = `{"type":"patient","id":"12345678Z","call_id":"12345678Z","tel":612345678,"card":4111111111111111}`

// What tools get and give is data, whatever its keys are called, and so is everything that the guard does not know.
func TestDataOfAgents(t *testing.T) {
	e := engine(t, nil)
	item := func(s string) string { return `{"input":[` + s + `]}` }
	block := func(s string) string { return `{"messages":[{"role":"user","content":[` + s + `]}]}` }
	for _, c := range []struct {
		name string
		ep   Endpoint
		body string
	}{
		{"output, object", EndpointResponses, item(`{"type":"function_call_output","call_id":"c","output":` + row + `}`)},
		{"output, list", EndpointResponses, item(`{"type":"function_call_output","call_id":"c","output":[` + row + `]}`)},
		{"output, number", EndpointResponses, item(`{"type":"function_call_output","call_id":"c","output":612345678}`)},
		{"output, fields of a part", EndpointResponses, item(`{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"x","id":"12345678Z","tel":612345678,"x":` + row + `,"tools":[` + row + `]}]}`)},
		{"output, type that looks known", EndpointResponses, item(`{"type":"function_call_output","call_id":"c","output":[{"type":"phone_call","id":"12345678Z"}]}`)},
		{"shell", EndpointResponses, item(`{"type":"local_shell_call","call_id":"c","action":{"type":"exec","command":["x"],"env":` + row + `}}`)},
		{"patch", EndpointResponses, item(`{"type":"apply_patch_call","call_id":"c","operation":` + row + `}`)},
		{"unknown item", EndpointResponses, item(row)},
		{"unknown field of an item", EndpointResponses, item(`{"type":"function_call","call_id":"c","name":"f","arguments":"{}","tel":612345678,"x":` + row + `}`)},
		{"unknown field of a request", EndpointResponses, `{"input":"x","y":612345678,"x":` + row + `}`},
		{"unknown part", EndpointResponses, item(`{"role":"user","content":[` + row + `]}`)},
		{"part without a type", EndpointResponses, item(`{"role":"user","content":[{"role":"user","id":"12345678Z"}]}`)},
		{"tool result", EndpointMessages, block(`{"type":"tool_result","tool_use_id":"c","content":[` + row + `]}`)},
		{"tool result, fields of a part", EndpointMessages, block(`{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"x","id":"12345678Z"}]}`)},
		{"result of a server tool", EndpointMessages, block(`{"type":"mcp_tool_result","tool_use_id":"c","content":` + row + `}`)},
		{"unknown block", EndpointMessages, block(row)},
		{"system", EndpointMessages, `{"system":[` + row + `],"messages":[]}`},
		{"examples of a tool", EndpointMessages, `{"tools":[{"name":"f","input_schema":{},"input_examples":[` + row + `]}],"messages":[]}`},
		{"chat, content of a tool", EndpointChat, `{"messages":[{"role":"tool","tool_call_id":"c","content":` + row + `}]}`},
		{"chat, unknown part", EndpointChat, `{"messages":[{"role":"tool","tool_call_id":"c","content":[` + row + `]}]}`},
		{"chat, fields of a part", EndpointChat, `{"messages":[{"role":"tool","tool_call_id":"c","content":[{"type":"text","text":"x","id":"12345678Z","x":` + row + `}]}]}`},
	} {
		in := e.Inspect(decode(t, c.body), c.ep)
		out := string(oai.Encode(in.Redacted))
		for _, s := range []string{"12345678Z", "612345678", "4111111111111111"} {
			if strings.Contains(out, s) {
				t.Errorf("%s: leaks %s in %s", c.name, s, out)
			}
		}
		if in.Redactor.Total() == 0 {
			t.Errorf("%s: nothing counted", c.name)
		}
	}
	if in := e.Inspect(decode(t, item(`{"type":"function_call_output","call_id":"c","output":{"patient":"ana.perez@example.com","detail":"VIH-positivo"}}`)), EndpointResponses); !in.Art9 {
		t.Errorf("special category in a structural key: %.2f", in.Art9Score)
	}
}

// Ids, limits and media of a request that follows the API stay as they are: the backend would refuse a marker there.
func TestEnvelopeOfAgents(t *testing.T) {
	e := engine(t, nil)
	pcm := b64(strings.Repeat("\x01\x02\xfe\xff\x00\x07", 100))
	for ep, bodies := range map[Endpoint][]string{
		EndpointResponses: {
			`{"model":"612345678","seed":612345678,"max_output_tokens":612345678,"store":false,"tool_choice":"auto","reasoning":{"effort":"low"},"text":{"format":{"type":"json_schema","schema":{"properties":{"content":{"type":"integer","enum":[612345678]}}}}},
				"tools":[{"type":"function","name":"f","parameters":{"properties":{"output":{"type":"integer","maximum":999999999,"enum":[612345678]}}}}],
				"input":[{"type":"function_call","id":"612345678","call_id":"612345678","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"612345678","output":[{"type":"input_text","text":"x"}]},
				{"type":"message","id":"612345678","role":"user","content":[{"type":"input_image","detail":"low","image_url":"https://example.org/a.png"},{"type":"input_audio","input_audio":{"data":"` + pcm + `","format":"pcm16"}}]},
				{"type":"additional_tools","tools":[{"type":"function","name":"g","parameters":{"properties":{"action":{"type":"integer","enum":[612345678]}}}}]}]}`},
		EndpointMessages: {
			`{"max_tokens":612345678,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"612345678","name":"f","input":{}},{"type":"redacted_thinking","data":"` + pcm + `"},{"type":"thinking","thinking":"x","signature":"` + pcm + `"}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"612345678","content":[{"type":"image","source":{"type":"base64","media_type":"image/heic","data":"` + pcm + `"}}]}]}]}`},
	} {
		for _, body := range bodies {
			m := decode(t, body)
			if in := e.Inspect(m, ep); len(in.Redactor.Map) != 0 || !reflect.DeepEqual(in.Redacted, m) || in.Uninspectable {
				t.Errorf("%s changed: %s", ep, oai.Encode(in.Redacted))
			}
		}
	}
}

// The data of a text document is text, also when its letters could be base64, and so is that of a tool.
func TestTextInMediaKeys(t *testing.T) {
	e := engine(t, nil)
	path := "customers/12345678Z/ES9121000418450200051332/paciente/con/vih" + strings.Repeat("/reports/for/the/year", 12)
	path += strings.Repeat("a", (4-len(path)%4)%4)
	png := b64("\x89PNG\r\n\x1a\n\x00\x00" + strings.Repeat("\x00\xff\x07", 200))
	for name, c := range map[string]struct {
		ep   Endpoint
		body string
	}{
		"document":  {EndpointMessages, `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"%s"}}]}]}`},
		"arguments": {EndpointMessages, `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{"data":"%s"}}]}]}`},
		"output":    {EndpointResponses, `{"input":[{"type":"function_call_output","call_id":"c","output":{"data":"%s"}}]}`},
	} {
		in := e.Inspect(decode(t, fmt.Sprintf(c.body, path)), c.ep)
		if out := string(oai.Encode(in.Redacted)); in.PII[TypeDNI] != 1 || in.PII[TypeIBAN] != 1 || !in.Art9 || strings.Contains(out, "12345678Z") {
			t.Errorf("%s: %v %.2f", name, in.PII, in.Art9Score)
		}
		if n := WorstCase(decode(t, fmt.Sprintf(c.body, strings.Repeat("abcd", 10_000))), c.ep).InputTokens; name == "document" && n < 10_000 {
			t.Errorf("%s: %d tokens", name, n)
		}
		if in := e.Inspect(decode(t, fmt.Sprintf(c.body, png+"hiv+")), c.ep); name != "document" && in.Art9 {
			t.Errorf("%s: an image was read as text", name)
		}
	}
}

// Decoders ignore blanks, padding and control characters that this package does not write.
func TestLooseBase64(t *testing.T) {
	e := engine(t, nil)
	text := "Customer 12345678Z, account ES9121000418450200051332. " + strings.Repeat("Nothing else in this report? ", 20)
	enc := b64(text)
	for name, data := range map[string]string{
		"strict": enc, "blanks": wrap(enc, " "), "blanks, short": "Q3VzdG9tZXIg MTIzNDU2Nzha", "padding": strings.TrimRight(enc, "=") + "====", "after the padding": strings.TrimRight(enc, "=") + "=!",
		"control byte": b64("\x00" + text), "both alphabets": b64("12345678Z ~~~???")[:16] + "fn5-Pz8_", "one letter more": strings.TrimRight(b64(text+"x"), "=") + "A",
	} {
		for _, c := range []struct {
			ep   Endpoint
			body string
		}{
			{EndpointMessages, `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"%s"}}]}]}`},
			{EndpointResponses, `{"input":[{"role":"user","content":[{"type":"input_file","file_data":"data:text/plain;base64,%s"}]}]}`},
			{EndpointChat, `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain;base64,%s"}}]}]}`},
		} {
			in := e.Inspect(decode(t, fmt.Sprintf(c.body, data)), c.ep)
			if in.PII[TypeDNI] != 1 || strings.Contains(string(oai.Encode(in.Redacted)), data[:16]) || in.Uninspectable {
				t.Errorf("%s, %s: %v, uninspectable %v", c.ep, name, in.PII, in.Uninspectable)
			}
		}
	}
	// What is labelled as text and cannot be read is reported.
	for body, want := range map[string]bool{
		`{"x":"data:text/plain;base64,YW!Jj"}`: true, `{"source":{"type":"base64","media_type":"text/plain","data":"YW!Jj"}}`: true,
		`{"x":"data:image/png;base64,YW!Jj"}`: false, `{"mime_type":"text/plain","data":"Hello, world!"}`: false,
	} {
		if in := e.Inspect(decode(t, body), EndpointChat); in.Uninspectable != want {
			t.Errorf("%s: %v", body, in.Uninspectable)
		}
	}
	// Words are no base64, and nothing of them gets lost.
	for _, s := range []string{"name=value", "hola que tal", "una frase larga sin signos " + strings.Repeat("de palabras ", 40)} {
		m := map[string]any{"data": s, "signature": s}
		if in := e.Inspect(m, EndpointChat); !reflect.DeepEqual(in.Redacted, m) {
			t.Errorf("%q became %v", s, in.Redacted)
		}
	}
	if in := e.Inspect(map[string]any{"data": "mi hijo tiene epilepsia desde pequeno y toma medicacion"}, EndpointChat); !in.Art9 {
		t.Error("words in a media key were not read")
	}
}

func TestLooseBase64OfRandomLengths(t *testing.T) {
	for n := range 40 {
		raw := strings.Repeat("\xfb\xff\x01", 20)[:n]
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
			p, e := looseBase64(" " + enc.EncodeToString([]byte(raw)) + "=")
			if e == nil {
				t.Fatalf("%d bytes: refused", n)
			}
			if got, err := e.DecodeString(p); err != nil || string(got) != raw {
				t.Fatalf("%d bytes: %q %v", n, got, err)
			}
		}
	}
}

// history builds the calls of an agent in the form of each API. Every call has a result.
var histories = map[string]func(i int, args, result string) string{
	"chat": func(i int, args, result string) string {
		return fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"c%d","type":"function","function":{"name":"bash","arguments":%q}}]},{"role":"tool","tool_call_id":"c%d","content":%q}`, i, args, i, result)
	},
	"messages": func(i int, args, result string) string {
		return fmt.Sprintf(`{"role":"assistant","content":[{"type":"tool_use","id":"c%d","name":"bash","input":%s}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c%d","content":%q},{"type":"text","text":"<system-reminder>go on</system-reminder>"}]}`, i, args, i, result)
	},
	"function_call": func(i int, args, result string) string {
		return fmt.Sprintf(`{"type":"function_call","call_id":"c%d","name":"bash","arguments":%q},{"type":"function_call_output","call_id":"c%d","output":%q}`, i, args, i, result)
	},
	"local_shell_call": func(i int, args, result string) string {
		return fmt.Sprintf(`{"type":"local_shell_call","call_id":"c%d","action":%s},{"type":"local_shell_call_output","id":"c%d","output":%q}`, i, args, i, result)
	},
	"shell_call": func(i int, args, result string) string {
		return fmt.Sprintf(`{"type":"shell_call","call_id":"c%d","action":%s},{"type":"shell_call_output","call_id":"c%d","output":[{"stdout":%q}]}`, i, args, i, result)
	},
	"apply_patch_call": func(i int, args, result string) string {
		return fmt.Sprintf(`{"type":"apply_patch_call","call_id":"c%d","operation":%s},{"type":"apply_patch_call_output","call_id":"c%d","output":%q}`, i, args, i, result)
	},
	"mcp_call": func(i int, args, result string) string {
		return fmt.Sprintf(`{"type":"mcp_call","id":"c%d","server_label":"s","name":"bash","arguments":%q,"output":%q}`, i, args, result)
	},
	"mcp_tool_use": func(i int, args, result string) string {
		return fmt.Sprintf(`{"role":"assistant","content":[{"type":"mcp_tool_use","id":"c%d","server_name":"s","name":"bash","input":%s},{"type":"mcp_tool_result","tool_use_id":"c%d","content":[{"type":"text","text":%q}]}]}`, i, args, i, result)
	},
}

// A loop repeats a call and learns nothing from it. An agent that runs its tests after every edit does not.
func TestToolRepeatsOfAgents(t *testing.T) {
	const same, user = `{"cmd":"go test"}`, `{"role":"user","content":"next"}`
	for name, call := range histories {
		repeats := func(step func(i int) string) int {
			l := []string{user}
			for i := range 6 {
				l = append(l, step(i))
			}
			key := "input"
			if name == "chat" || strings.HasPrefix(name, "m") {
				key = "messages"
			}
			n, _ := maxRepeats(decode(t, `{"`+key+`":[`+strings.Join(l, ",")+`]}`))
			return n
		}
		for what, c := range map[string]struct {
			want int
			step func(i int) string
		}{
			"the same result":  {6, func(i int) string { return call(i, same, "failed") }},
			"in a cycle":       {6, func(i int) string { return call(2*i, same, "failed") + "," + call(2*i+1, `{"cmd":"ls"}`, "a") }},
			"other arguments":  {1, func(i int) string { return call(i, fmt.Sprintf(`{"cmd":"cat %d"}`, i), "failed") }},
			"other results":    {6, func(i int) string { return call(i, same, fmt.Sprint(9-i, " tests fail")) }},
			"between messages": {6, func(i int) string { return call(i, same, "ok") + "," + user }},
			"after an edit": {1, func(i int) string {
				return call(2*i, fmt.Sprintf(`{"cmd":"edit %d"}`, i), "ok") + "," + call(2*i+1, same, "failed")
			}},
		} {
			if n := repeats(c.step); n != c.want {
				t.Errorf("%s, %s: %d repeats, want %d", name, what, n, c.want)
			}
		}
	}
	servers := make([]string, 6)
	for i := range servers {
		servers[i] = fmt.Sprintf(`{"type":"function_call","call_id":"c%d","namespace":"mcp__%d","name":"list","arguments":"{}"}`, i, i)
	}
	if h := NewLoopState().Check(config.LoopGuard{MaxToolRepeats: 1}, "s", decode(t, `{"input":[`+strings.Join(servers, ",")+`]}`)); h != nil {
		t.Errorf("the same name on six servers: %+v", h)
	}
	twice := decode(t, `{"input":[`+strings.Join(slices.Concat(servers[:1], servers[:1]), ",")+`]}`)
	if h := NewLoopState().Check(config.LoopGuard{MaxToolRepeats: 1}, "s", twice); h == nil || h.Tool != "mcp__0.list" {
		t.Errorf("twice on one server: %+v", h)
	}
}
