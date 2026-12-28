package responses

import (
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

func TestIdentity(t *testing.T) {
	if Dialect.Name() != config.DialectResponses || Dialect.Endpoint() != guard.EndpointResponses {
		t.Errorf("%s %s", Dialect.Name(), Dialect.Endpoint())
	}
	e := &oai.Error{Status: 429, Type: "t", Code: "c", Message: "m", Extra: map[string]any{"x": 1}}
	if got := string(oai.Encode(Dialect.ErrorBody(e))); got != `{"error":{"code":"c","message":"m","param":null,"type":"t","x":1}}` {
		t.Errorf("error body: %s", got)
	}
}

func TestValidate(t *testing.T) {
	msg := func(part string) string {
		return `{"input":[{"role":"user","content":[` + part + `]}]}`
	}
	for _, tc := range []struct{ body, code string }{
		{`{"input":"hi"}`, ""},
		{`{"input":"hi","model":null,"instructions":null,"previous_response_id":null,"conversation":null,"prompt":null,"background":false,"store":true,"stream":true,"temperature":0.1,"max_output_tokens":5,"tools":[],"tool_choice":"auto"}`, ""},
		{`{"input":[{"role":"developer","content":"a"},{"type":"message","role":"user","content":[{"type":"input_text","text":"a"}]},{"type":"reasoning","id":"r","summary":[]},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"x"},{"type":"something_new"}]}`, ""},
		{msg(`{"type":"input_image","image_url":"https://example.org/a.png"},{"type":"input_file","filename":"a","file_data":"data:text/plain;base64,YQ=="},{"type":"input_audio","audio_url":"DATA:audio/wav;base64,YQ=="}`), ""},
		{`{"input":"hi","tools":[{"type":"web_search"},{"type":"namespace","name":"n","tools":[{"type":"custom","name":"c"}]}]}`, ""},

		{`{}`, "invalid_input"},
		{`{"input":[]}`, "invalid_input"},
		{`{"input":{"role":"user"}}`, "invalid_input"},
		{`{"input":["hi"]}`, "invalid_input"},
		{`{"input":[[1,2]]}`, "invalid_input"},
		{`{"input":[{"type":7}]}`, "invalid_input"},
		{`{"input":[{"role":"tool","content":"x"}]}`, "invalid_input"},
		{`{"input":[{"role":"user"}]}`, "invalid_input"},
		{msg(`"text"`), "invalid_input"},
		{`{"input":"x","model":5}`, "invalid_model"},
		{`{"input":"x","instructions":["a"]}`, "invalid_instructions"},
		{`{"input":"x","stream":"true"}`, "invalid_stream"},
		{`{"input":"x","max_output_tokens":"100000"}`, "invalid_max_output_tokens"},
		{`{"input":"x","max_output_tokens":-1}`, "invalid_max_output_tokens"},
		{`{"input":"x","max_output_tokens":0}`, "invalid_max_output_tokens"},
		{`{"input":"x","max_output_tokens":1.5}`, "invalid_max_output_tokens"},
		{`{"input":"x","text":"json"}`, "invalid_text"},
		{`{"input":"x","tool_choice":[]}`, "invalid_tool_choice"},
		{`{"input":"x","tools":{}}`, "invalid_tools"},
		{`{"input":"x","tools":["a"]}`, "invalid_tools"},
		{`{"input":"x","tools":[{"type":"function"}]}`, "invalid_tools"},
		{`{"input":"x","tools":[{"type":"namespace","name":"n","tools":[{"type":"custom"}]}]}`, "invalid_tools"},
		{`{"input":[{"type":"additional_tools","tools":[1]}]}`, "invalid_tools"},

		{`{"input":"x","previous_response_id":"resp_1"}`, "unsupported_previous_response_id"},
		{`{"input":"x","conversation":{"id":"c"}}`, "unsupported_conversation"},
		{`{"input":"x","prompt":{"id":"p"}}`, "unsupported_prompt_template"},
		{`{"input":"x","background":true}`, "unsupported_background"},
		{`{"input":"x","background":"true"}`, "unsupported_background"},
		{`{"input":[{"type":"item_reference","id":"i"}]}`, "unsupported_item_reference"},
		{`{"input":[{"id":"i"}]}`, "unsupported_item_reference"},
		{msg(`{"type":"input_file","file_data":"data:text/plain;base64,YW Jj===="}`), ""},
		{msg(`{"type":"input_file","file_data":"data:application/pdf;base64,!"}`), ""},
		{msg(`{"type":"input_file","file_data":"data:text/plain;base64,YW!Jj"}`), "invalid_input"},
		{`{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","file_data":"data:text/csv;base64,YW!Jj"}]}]}`, "invalid_input"},

		{msg(`{"type":"input_file","file_id":"f"}`), "unsupported_file_reference"},
		{msg(`{"type":"input_file","file_url":"https://example.org/a.pdf"}`), "unsupported_file_reference"},
		{msg(`{"type":"input_file","filename":"f"}`), "unsupported_file_reference"},
		{msg(`{"type":"input_image","file_id":"f"}`), "unsupported_file_reference"},
		{msg(`{"type":"input_audio","audio_url":"https://example.org/a.wav"}`), "unsupported_file_reference"},
		{msg(`{"type":"input_audio","audio_url":7}`), "unsupported_file_reference"},
		{`{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","file_url":"https://example.org"}]}]}`, "unsupported_file_reference"},
		{`{"input":[{"type":"computer_call_output","call_id":"c","output":{"type":"computer_screenshot","file_id":"f"}}]}`, "unsupported_file_reference"},
	} {
		e := Dialect.Validate(object(t, tc.body))
		if e == nil && tc.code == "" {
			continue
		}
		if e == nil || e.Code != tc.code || e.Status != 400 || e.Message == "" || e.Body()["error"].(map[string]any)["param"] == nil {
			t.Errorf("%s: %+v, want %q", tc.body, e, tc.code)
		}
	}
}

// The provider gives out the tools of an MCP server as an item, and they have no type. The client has to send the item back.
func TestToolListsOfMCPAreAccepted(t *testing.T) {
	for kind, code := range map[string]string{"mcp_list_tools": "", "additional_tools": "invalid_tools", "tool_search_output": "invalid_tools"} {
		e := Dialect.Validate(object(t, `{"input":[{"type":"`+kind+`","id":"i","server_label":"wiki","tools":[{"name":"ask","description":"Ask","annotations":null,"input_schema":{"type":"object"}}]},{"role":"user","content":"go"}]}`))
		if (e != nil) != (code != "") || e != nil && e.Code != code {
			t.Errorf("%s: %+v, want %q", kind, e, code)
		}
	}
}

func TestChatRequest(t *testing.T) {
	for _, tc := range []struct{ name, body, chat, dropped string }{
		{"text", `{"model":"m","input":"hi","stream":true,"max_output_tokens":7,"temperature":0.5,"top_p":1,"reasoning":{"effort":"low","summary":"auto"},"text":{"verbosity":"low","format":{"type":"text"}},"user":"u","metadata":{"a":"b"},"service_tier":"flex","store":true,"include":["x"],"tool_choice":"auto","parallel_tool_calls":true,"prompt_cache_key":"k"}`,
			`{"max_completion_tokens":7,"messages":[{"content":"hi","role":"user"}],"metadata":{"a":"b"},"model":"m","prompt_cache_key":"k","reasoning_effort":"low","service_tier":"flex","stream":true,"stream_options":{"include_usage":true},"temperature":0.5,"top_p":1,"user":"u","verbosity":"low"}`, ""},
		{"formats", `{"input":"hi","stream":false,"text":{"format":{"type":"json_schema","name":"n","strict":true,"schema":{"type":"object"}}},"top_logprobs":3}`,
			`{"messages":[{"content":"hi","role":"user"}],"response_format":{"json_schema":{"name":"n","schema":{"type":"object"},"strict":true},"type":"json_schema"},"stream":false}`, "top_logprobs"},
		{"json", `{"input":[],"text":{"format":{"type":"json_object"}}}`, `{"messages":[],"response_format":{"type":"json_object"}}`, ""},
		{"messages", `{"instructions":"sys","input":[
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"dev"}]},
			{"role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_image","image_url":"https://e.org/i.png","detail":"original"},{"type":"input_file","filename":"f","file_data":"YQ=="}]},
			{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"secret"}]},
			{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"b"},{"type":"output_text","text":"c"},{"type":"refusal","refusal":"d"}]},
			{"role":"developer","content":"later"},{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/mpeg;base64,YQ=="},{"type":"input_audio","input_audio":{"data":"YQ==","format":"wav"}}]},
			{"role":"user","content":[{"type":"input_image"},{"type":"hologram"}]},{"role":"assistant","content":""},{"content":"x"}]}`,
			`{"messages":[{"content":"sys\n\ndev","role":"system"},{"content":[{"text":"a","type":"text"},{"image_url":{"detail":"high","url":"https://e.org/i.png"},"type":"image_url"},{"file":{"file_data":"YQ==","filename":"f"},"type":"file"}],"role":"user"},{"content":"b\n\nc\n\nd","role":"assistant"},{"content":"later","role":"system"},{"content":[{"input_audio":{"data":"YQ==","format":"mp3"},"type":"input_audio"},{"input_audio":{"data":"YQ==","format":"wav"},"type":"input_audio"}],"role":"user"}]}`,
			"input_image hologram"},
		{"calls", `{"input":[{"role":"user","content":"go"},
			{"type":"message","role":"assistant","content":"I look."},
			{"type":"function_call","call_id":"1","name":"shell","arguments":"{}"},{"type":"reasoning","summary":[]},{"type":"custom_tool_call","call_id":"2","name":"apply_patch","input":"a\"b"},
			{"type":"message","role":"assistant","content":" Then."},
			{"type":"function_call_output","call_id":"1","output":[{"type":"input_text","text":"x"},{"type":"input_image","image_url":"data:image/png;base64,YQ=="},{"type":"input_text","text":"y"}]},
			{"type":"custom_tool_call_output","call_id":"2","output":"ok"},
			{"type":"function_call","call_id":"3","name":"q","namespace":"mcp__db__","arguments":{"a":1}},{"type":"function_call_output","call_id":"3","output":{"b":2}},
			{"type":"local_shell_call","call_id":"4","action":{"command":["ls"]}},{"type":"local_shell_call_output","id":"4","output":"f"},
			{"type":"shell_call","call_id":"5","action":{"commands":["ls"]}},{"type":"shell_call_output","call_id":"5","output":[{"stdout":"o","stderr":""}]},
			{"type":"function_call","name":"n"},{"type":"function_call"},{"type":"web_search_call","id":"w"},{"type":"compaction","encrypted_content":"x"},{"type":"web_search_call","id":"w"}]}`,
			`{"messages":[{"content":"go","role":"user"},
			{"content":"I look.\n\n Then.","role":"assistant","tool_calls":[{"function":{"arguments":"{}","name":"shell"},"id":"1","type":"function"},{"function":{"arguments":"{\"input\":\"a\\\"b\"}","name":"apply_patch"},"id":"2","type":"function"}]},
			{"content":"x\n[attachment 1 of the next message]\ny","role":"tool","tool_call_id":"1"},{"content":"ok","role":"tool","tool_call_id":"2"},
			{"content":[{"image_url":{"url":"data:image/png;base64,YQ=="},"type":"image_url"}],"role":"user"},
			{"content":null,"role":"assistant","tool_calls":[{"function":{"arguments":"{\"a\":1}","name":"mcp__db__q"},"id":"3","type":"function"}]},{"content":"{\"b\":2}","role":"tool","tool_call_id":"3"},
			{"content":null,"role":"assistant","tool_calls":[{"function":{"arguments":"{\"command\":[\"ls\"]}","name":"local_shell"},"id":"4","type":"function"}]},{"content":"f","role":"tool","tool_call_id":"4"},
			{"content":null,"role":"assistant","tool_calls":[{"function":{"arguments":"{\"commands\":[\"ls\"]}","name":"shell"},"id":"5","type":"function"}]},{"content":"{\"stderr\":\"\",\"stdout\":\"o\"}","role":"tool","tool_call_id":"5"},
			{"content":null,"role":"assistant","tool_calls":[{"function":{"arguments":"","name":"n"},"id":"call_14","type":"function"}]}]}`, "web_search_call compaction"},
		{"tools", `{"input":"x","parallel_tool_calls":false,"tool_choice":{"type":"function","name":"q","namespace":"db"},"tools":[
			{"type":"web_search"},{"type":"function","name":"f","description":"d","strict":true,"parameters":{"type":"object","properties":{"a":{}}}},{"type":"mcp","server_label":"s","authorization":"x"},
			{"type":"custom","name":"p","description":"Patch.","format":{"type":"grammar","syntax":"lark","definition":"start: x"}},
			{"type":"namespace","name":"db","tools":[{"type":"function","name":"q"},{"type":"namespace","name":"no","tools":[]}]},{"type":"function","name":"f"},{"type":"web_search"}]}`,
			`{"messages":[{"content":"x","role":"user"}],"parallel_tool_calls":false,"tool_choice":{"function":{"name":"db__q"},"type":"function"},"tools":[
			{"function":{"description":"d","name":"f","parameters":{"properties":{"a":{}},"type":"object"},"strict":true},"type":"function"},
			{"function":{"description":"Patch.\n\nThe input must match this lark grammar:\nstart: x","name":"p","parameters":{"additionalProperties":false,"properties":{"input":{"description":"The whole input of the tool, as plain text.","type":"string"}},"required":["input"],"type":"object"}},"type":"function"},
			{"function":{"name":"db__q","parameters":{"properties":{},"type":"object"}},"type":"function"}]}`, "web_search mcp"},
		{"allowed tools", `{"input":[{"role":"user","content":"x"},{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"c"}]}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"b"},{"type":"namespace","name":"n"},{"type":"mcp"}]},"tools":[{"type":"function","name":"a"},{"type":"function","name":"b"},{"type":"namespace","name":"n","tools":[{"type":"function","name":"z"}]}]}`,
			`{"messages":[{"content":"x","role":"user"}],"tool_choice":"required","tools":[{"function":{"name":"b","parameters":{"properties":{},"type":"object"}},"type":"function"},{"function":{"name":"n__z","parameters":{"properties":{},"type":"object"}},"type":"function"}]}`, ""},
		{"only tools of the provider", `{"input":"x","tool_choice":{"type":"web_search"},"parallel_tool_calls":true,"tools":[{"type":"web_search"}]}`, `{"messages":[{"content":"x","role":"user"}]}`, "web_search tool_choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := object(t, tc.body)
			before := string(oai.Encode(body))
			chat, dropped := Dialect.ChatRequest(body)
			got := string(oai.Encode(chat))
			if want := string(oai.Encode(object(t, tc.chat))); got != want {
				t.Errorf("chat:\n%s\nwant:\n%s", got, want)
			}
			if strings.Join(dropped, " ") != tc.dropped {
				t.Errorf("dropped: %q", dropped)
			}
			scramble(chat)
			if string(oai.Encode(body)) != before {
				t.Error("the chat shares maps or lists with the body")
			}
		})
	}
}

// The guard reads every part on its own. The translation must not make an identifier of the pieces.
func TestTranslationJoinsNoIdentifiers(t *testing.T) {
	e, err := guard.NewEngine(config.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	in := e.Inspect(object(t, `{"input":[
		{"role":"assistant","content":[{"type":"output_text","text":"The id is 12345"},{"type":"output_text","text":"678Z and the card is 41111111"},{"type":"output_text","text":"11111111"}]},
		{"type":"function_call","call_id":"1","name":"f","arguments":"{}"},{"role":"assistant","content":"ES91 2100 0418"},{"role":"assistant","content":" 4502 0005 1332"},{"type":"function_call_output","call_id":"1","output":"x"}]}`), Dialect.Endpoint())
	chat, _ := Dialect.ChatRequest(in.Redacted)
	for _, m := range oai.Messages(chat) {
		if fs := guard.DetectPII(oai.Text(m["content"])); len(fs) != 0 {
			t.Errorf("%+v in %q", fs, m["content"])
		}
	}
}

// scramble writes to every map and list.
func scramble(v any) {
	switch x := v.(type) {
	case map[string]any:
		for _, e := range x {
			scramble(e)
		}
		x["scrambled"] = true
	case []any:
		for i := range x {
			scramble(x[i])
			x[i] = nil
		}
	}
}

func TestToolNames(t *testing.T) {
	long := strings.Repeat("n", 60)
	body := object(t, `{"input":"x","tools":[{"type":"function","name":"a__b"},{"type":"namespace","name":"a","tools":[{"type":"function","name":"b"}]},
		{"type":"namespace","name":"`+long+`","tools":[{"type":"function","name":"one"},{"type":"custom","name":"two"}]},{"type":"namespace","name":"a.b c","tools":[{"type":"function","name":"ñ"}]}]}`)
	ts := newToolset(body)
	if len(ts.names) != 5 || ts.names[0] != "a__b" || ts.names[4] != "a_b_c___" {
		t.Errorf("names: %q", ts.names)
	}
	seen := map[string]bool{}
	for _, n := range ts.names {
		if len(n) > 64 || seen[n] || ts.name(ts.tools[n].namespace, ts.tools[n].name) != n {
			t.Errorf("bad name %q", n)
		}
		seen[n] = true
	}
	a, _ := Dialect.ChatRequest(body)
	if b, _ := Dialect.ChatRequest(body); string(oai.Encode(a)) != string(oai.Encode(b)) {
		t.Error("the names change between requests")
	}
	r := Dialect.Adapter(body).FromChat()
	c := run(t, r, objects(t, chunk(`{"tool_calls":[{"index":0,"function":{"name":"`+ts.names[3]+`","arguments":"{\"input\":\"i\"}"}},{"index":1,"function":{"name":"`+ts.names[1]+`","arguments":"{}"}}]}`)), r.End)
	c.finish(t, 0)
	if c.items[0].item["name"] != "two" || c.items[0].item["namespace"] != long || c.items[1].item["name"] != "b" || c.items[1].item["namespace"] != "a" {
		t.Errorf("items: %v %v", c.items[0].item, c.items[1].item)
	}
}

func selection() cards.Selection {
	card := func(slot, text string) cards.Selected {
		var c cards.Selected
		c.Slot, c.Text = slot, text
		return c
	}
	return cards.Selection{Cards: []cards.Selected{card(config.SlotSystemPrefix, "PREFIX"), card(config.SlotSystemSuffix, "SUFFIX"), card(config.SlotUserContext, "CONTEXT")}}
}

func TestCompose(t *testing.T) {
	prompt := cards.Prompt{Identity: "IDENTITY", Domain: "DOMAIN"}
	const before, sep = `IDENTITY\n\nDOMAIN\n\nPREFIX`, `\n\n`
	for _, tc := range []struct{ name, body, want string }{
		{"text", `{"input":"hi"}`, `{"input":"hi\n\nCONTEXT","instructions":"` + before + sep + `SUFFIX"}`},
		{"instructions", `{"input":"hi","instructions":"own"}`, `{"input":"hi\n\nCONTEXT","instructions":"` + before + sep + `own` + sep + `SUFFIX"}`},
		{"developer messages", `{"instructions":"own","input":[{"role":"developer","content":"a"},{"role":"system","content":[{"type":"input_text","text":"b"}]},{"role":"user","content":[{"type":"input_text","text":"hi","mark":1}]},{"type":"function_call","call_id":"1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":"x"}]}`,
			`{"input":[{"content":"a","role":"developer"},{"content":[{"text":"b","type":"input_text"},{"text":"\n\nSUFFIX","type":"input_text"}],"role":"system"},{"content":[{"mark":1,"text":"hi","type":"input_text"},{"text":"\n\nCONTEXT","type":"input_text"}],"role":"user"},{"arguments":"{}","call_id":"1","name":"f","type":"function_call"},{"call_id":"1","output":"x","type":"function_call_output"}],"instructions":"` + before + sep + `own"}`},
		{"no user", `{"input":[{"type":"function_call_output","call_id":"1","output":"x"}]}`, `{"input":[{"call_id":"1","output":"x","type":"function_call_output"}],"instructions":"` + before + sep + `SUFFIX\n\nCONTEXT"}`},
		{"not a request", `{"input":7,"instructions":"a"}`, `{"input":7,"instructions":"a"}`},
		{"other instructions", `{"input":"x","instructions":[1]}`, `{"input":"x","instructions":[1]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := object(t, tc.body)
			shared := map[string]any{}
			for k, v := range body {
				shared[k] = v
			}
			Dialect.Compose(body, prompt, selection())
			if got := string(oai.Encode(body)); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
			if string(oai.Encode(shared)) != string(oai.Encode(object(t, tc.body))) {
				t.Error("a shared value was written to")
			}
			// Both ways to a chat backend give the model the same words in the same order.
			chat, _ := Dialect.ChatRequest(object(t, tc.body))
			cards.Compose(chat, prompt, selection())
			native, _ := Dialect.ChatRequest(body)
			if tc.want != tc.body && words(chat) != words(native) {
				t.Errorf("chat %s\nnative %s", words(chat), words(native))
			}
		})
	}
	body := object(t, `{"input":[{"role":"user","content":"x"}],"instructions":" "}`)
	Dialect.Compose(body, cards.Prompt{}, cards.Selection{})
	if got := string(oai.Encode(body)); got != `{"input":[{"content":"x","role":"user"}],"instructions":" "}` {
		t.Errorf("nothing to add: %s", got)
	}
}

func words(chat map[string]any) string {
	var l []string
	for _, m := range oai.Messages(chat) {
		l = append(l, "<"+oai.Role(m)+">")
		l = append(l, strings.Fields(oai.Text(m["content"]))...)
	}
	return strings.Join(l, " ")
}

func TestPrepare(t *testing.T) {
	body := object(t, `{"store":true,"input":[{"type":"reasoning","id":"a","summary":[{"type":"summary_text","text":"x"}]},{"type":"reasoning","id":"b","encrypted_content":"e"},{"type":"reasoning","id":"c","content":[{"type":"reasoning_text","text":"t"}]},{"role":"user","content":"x"},7]}`)
	list := body["input"].([]any)
	kept := slices.Clone(list)
	Dialect.Prepare(body)
	if body["store"] != false || len(body["input"].([]any)) != 4 {
		t.Errorf("body: %s", oai.Encode(body))
	}
	if string(oai.Encode(list)) != string(oai.Encode(kept)) {
		t.Error("a shared list was written to")
	}
	body = map[string]any{"input": "x"}
	if Dialect.Prepare(body); body["store"] != false || body["input"] != "x" {
		t.Errorf("body: %v", body)
	}
}

func TestRehydrateAnswer(t *testing.T) {
	red := redactor()
	answer := object(t, `{"output":[{"id":"i","type":"function_call","arguments":"{\"a\":\"[PII:ES_DNI_1]\"}"},{"type":"message","content":[{"type":"output_text","text":"[PII:ES_DNI_1]"}]}],"usage":{"input_tokens":2}}`)
	Dialect.Rehydrate(red, answer)
	if got := string(oai.Encode(answer["output"])); got != `[{"arguments":"{\"a\":\"12\\\"34\\\\56\"}","id":"i","type":"function_call"},{"content":[{"text":"12\"34\\56","type":"output_text"}],"type":"message"}]` {
		t.Errorf("output: %s", got)
	}
}

// FuzzRequest feeds any JSON object: nothing may panic, and only the parts that the contract names may change.
func FuzzRequest(f *testing.F) {
	for _, s := range []string{
		toolsBody, `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"x"},null,[]]},null,3,{"type":"function_call","arguments":[]}]}`,
		`{"input":[{"role":"system","content":null},{"role":"user","content":{}}],"instructions":"x","tools":[null,{"type":"namespace","name":"a","tools":[{"type":"custom","name":"b","format":[]}]}],"tool_choice":{"type":"allowed_tools","tools":[1]}}`,
		`{"input":[{"type":"function_call_output","output":[{"type":"input_image","image_url":{"url":"u"}},1]}],"text":{"format":[]},"reasoning":{"effort":{}},"stream":1}`,
		`{"input":[{"type":"custom_tool_call","name":"x","input":{"a":1}},{"role":"assistant","content":[{"refusal":"r"}]},{"role":"user","content":""}],"metadata":[1]}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		body, err := oai.DecodeObject(raw)
		if err != nil {
			t.Skip()
		}
		before := string(oai.Encode(body))
		_ = Dialect.Validate(body)
		chat, dropped := Dialect.ChatRequest(body)
		if again, more := Dialect.ChatRequest(body); string(oai.Encode(chat)) != string(oai.Encode(again)) || !slices.Equal(dropped, more) {
			t.Error("the translation is not stable")
		}
		if _, ok := chat["messages"].([]any); !ok {
			t.Error("no messages")
		}
		scramble(chat)
		shared := map[string]any{}
		for k, v := range body {
			shared[k] = v
		}
		a := Dialect.Adapter(body)
		Dialect.Compose(body, cards.Prompt{Identity: "I", Domain: "D"}, selection())
		Dialect.Prepare(body)
		if string(oai.Encode(shared)) != before {
			t.Error("the body was changed")
		}
		// The same object as an answer and as events.
		_ = Dialect.Usage(body)
		_ = a.Answer(shared)
		for _, r := range []protocol.Relay{a.FromChat(), a.Native(redactor())} {
			var c client
			c.read(r.Push(oai.Clone(shared).(map[string]any)))
			c.read(r.End())
			if c.final == nil && c.fault == nil {
				t.Error("no last event")
			}
		}
	})
}

// A whole native answer repeats the prompts of the gateway. Restore comes before Rehydrate.
func TestRestore(t *testing.T) {
	for own, want := range map[any]any{"Mail [PII:EMAIL_1].": "Mail ana@example.org.", nil: nil} {
		a := Dialect.Adapter(map[string]any{"input": "x", "instructions": own}).(interface{ Restore(map[string]any) })
		answer := map[string]any{"instructions": "Prompt of the gateway.", "output": []any{}}
		a.Restore(answer)
		Dialect.Rehydrate(redactor(), answer)
		if answer["instructions"] != want {
			t.Errorf("instructions %v, want %v", answer["instructions"], want)
		}
	}
	answer := map[string]any{"output": []any{}}
	if (&adapter{instructions: "x"}).Restore(answer); len(answer) != 1 {
		t.Errorf("answer: %v", answer)
	}
}
