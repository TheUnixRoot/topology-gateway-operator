package messages

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func TestChatMessages(t *testing.T) {
	for _, c := range []struct{ name, in, want, dropped string }{
		{"strings", `{"system":"be brief","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"bye"}]}`,
			`[{"role":"system","content":"be brief"},{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"bye"}]`, ""},
		{"system blocks without the attribution", `{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2; cch=1;"},{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"text","text":"there"}]}]}`,
			`[{"role":"system","content":"a\n\nb"},{"role":"user","content":"hi\n\nthere"}]`, ""},
		{"a prompt after the attribution in the same block survives", `{"system":"x-anthropic-billing-header: 1\nprompt","messages":[]}`,
			`[{"role":"system","content":"x-anthropic-billing-header: 1\nprompt"}]`, ""},
		{"images", `{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}},{"type":"image","source":{"type":"url","url":"https://x/y.png"}},{"type":"image","source":{"type":"base64"}}]}]}`,
			`[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}},{"type":"image_url","image_url":{"url":"https://x/y.png"}}]}]`, "image"},
		{"documents", `{"messages":[{"role":"user","content":[{"type":"document","title":"T","context":"C","source":{"type":"text","data":"body"}},{"type":"document","source":{"type":"content","content":[{"type":"text","text":"part"}]}},{"type":"document","title":"P","source":{"type":"base64","media_type":"application/pdf","data":"aGk="}}]}]}`,
			`[{"role":"user","content":"T\n\nC\n\nbody\n\npart\n\nP\n\n(This document has a format that cannot be read here.)"}]`, "document"},
		{"search results, references and summaries", `{"messages":[{"role":"user","content":[{"type":"compaction","content":"so far"},{"type":"search_result","title":"T","source":"S","content":[{"type":"text","text":"found"}]},{"type":"tool_reference","tool_name":"f"}]}]}`,
			`[{"role":"user","content":"so far\n\nT\n\nS\n\nfound\n\nThe tool f is available."}]`, ""},
		{"tool results come first", `{"messages":[{"role":"user","content":"go"},{"role":"assistant","content":[{"type":"thinking","thinking":"hm","signature":"s"},{"type":"text","text":"calling"},{"type":"tool_use","id":"a","name":"f","input":{"x":1}},{"type":"tool_use","id":"b","name":"g","input":{}}]},{"role":"user","content":[{"type":"text","text":"also this"},{"type":"tool_result","tool_use_id":"a","content":"ok"},{"type":"tool_result","tool_use_id":"b","is_error":true,"content":[{"type":"text","text":"no"},{"type":"text","text":"way"}]}]}]}`,
			`[{"role":"user","content":"go"},{"role":"assistant","content":"calling","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{\"x\":1}"}},{"id":"b","type":"function","function":{"name":"g","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"ok"},{"role":"tool","tool_call_id":"b","content":"The tool failed. no\n\nway"},{"role":"user","content":"also this"}]`, ""},
		{"results of one turn in two messages", `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}},{"type":"tool_use","id":"b","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a"},{"type":"text","text":"one"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","status":"failed"},{"type":"text","text":"two"}]}]}`,
			`[{"role":"assistant","content":"","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":""},{"role":"tool","tool_call_id":"b","content":"The tool failed."},{"role":"user","content":"one\n\ntwo"}]`, ""},
		{"image in a tool result", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"image","source":{"type":"url","url":"u"}}]},{"type":"text","text":"see"}]}]}`,
			`[{"role":"tool","tool_call_id":"a","content":"The images of this result are in the next message of the user."},{"role":"user","content":[{"type":"text","text":"Images of the tool result a:"},{"type":"image_url","image_url":{"url":"u"}},{"type":"text","text":"see"}]}]`, ""},
		{"only thinking leaves nothing", `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"redacted_thinking","data":"x"}]},{"role":"user","content":"b"}]}`,
			`[{"role":"user","content":"a\n\nb"}]`, ""},
		{"answers in two messages", `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"assistant","content":[{"type":"tool_use","id":"i","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"i","content":"r"}]}]}`,
			`[{"role":"user","content":"a"},{"role":"assistant","content":"b","tool_calls":[{"id":"i","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"i","content":"r"}]`, ""},
		{"system messages", `{"system":"s","messages":[{"role":"system","content":"first"},{"role":"user","content":"a"},{"role":"system","content":"old","clear_at":"next_user_message"},{"role":"assistant","content":"b"},{"role":"user","content":"c"},{"role":"system","content":[{"type":"text","text":"new"}],"clear_at":"next_user_message"},{"role":"system","content":[]}]}`,
			`[{"role":"system","content":"s\n\nfirst"},{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c\n\n<system-reminder>\nnew\n</system-reminder>"}]`, ""},
		{"server tools of an earlier turn stay readable", `{"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{"query":"weather"}},{"type":"web_search_tool_result","tool_use_id":"s","content":[{"type":"web_search_result","title":"T","url":"U","encrypted_content":"zzz"}]},{"type":"text","text":"sunny"}]},{"role":"user","content":"thanks"}]}`,
			`[{"role":"assistant","content":"weather\n\nT\n\nU\n\nsunny"},{"role":"user","content":"thanks"}]`, "content_block"},
		{"a fetched page", `{"messages":[{"role":"user","content":[{"type":"web_fetch_tool_result","content":{"type":"web_fetch_result","url":"U","content":{"type":"document","source":{"type":"text","data":"page"}}}},{"type":"x","content":"plain"}]}]}`,
			`[{"role":"user","content":"U\n\npage\n\nplain"}]`, "content_block"},
		{"prefill", `{"messages":[{"role":"user","content":"a"},{"role":"assistant","content":"The answer is ("}]}`,
			`[{"role":"user","content":"a"},{"role":"assistant","content":"The answer is ("}]`, "prefill"},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := object(t, c.in)
			before := oai.Clone(body)
			chat, dropped := Dialect.ChatRequest(body)
			same(t, chat["messages"], c.want)
			if strings.Join(dropped, ",") != c.dropped {
				t.Errorf("dropped %v, want %s", dropped, c.dropped)
			}
			if !reflect.DeepEqual(any(body), before) {
				t.Error("the body was changed")
			}
		})
	}
}

func TestChatParameters(t *testing.T) {
	long := strings.Repeat("mcp__server__", 7)
	body := object(t, `{"model":"m","max_tokens":100,"temperature":0.5,"top_p":0.9,"top_k":5,"stream":true,"stop_sequences":["X",1],"metadata":{"user_id":"u"},"service_tier":"auto",
		"thinking":{"type":"adaptive"},"output_config":{"effort":"high","format":{"type":"json_schema","schema":{"type":"object"}}},"unknown":1,
		"tools":[{"name":"f","description":"d","input_schema":{"type":"object","properties":{"a":{"type":"string"}}},"cache_control":{"type":"ephemeral"},"defer_loading":true},{"type":"custom","name":"`+long+`"},
			{"type":"bash_20250124","name":"bash"},{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"},{"type":"memory_20250818","name":"memory"},
			{"type":"web_search_20260318","name":"web_search"},{"type":"code_execution_20260521","name":"code_execution"},{"type":"computer_toolset_20260801"},{"type":"[secret text]"},{"name":""}],
		"tool_choice":{"type":"tool","name":"`+long+`","disable_parallel_tool_use":true},"messages":[{"role":"user","content":"hi"}]}`)
	chat, dropped := Dialect.ChatRequest(body)
	if want := []string{"code_execution", "computer", "effort", "metadata", "service_tier", "thinking", "tool", "top_k", "web_search"}; !slices.Equal(dropped, want) {
		t.Errorf("dropped %v", dropped)
	}
	tools := chat["tools"].([]any)
	delete(chat, "tools")
	short := chatName(long)
	if len(short) > maxName || short == chatName(long+"x") {
		t.Error(short)
	}
	same(t, chat, `{"model":"m","max_tokens":100,"temperature":0.5,"top_p":0.9,"stream":true,"stream_options":{"include_usage":true},"stop":["X"],
		"tool_choice":{"type":"function","function":{"name":"`+short+`"}},"parallel_tool_calls":false,
		"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{"type":"object"}}},"messages":[{"role":"user","content":"hi"}]}`)
	same(t, tools[:2], `[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}},
		{"type":"function","function":{"name":"`+short+`","parameters":{"type":"object","properties":{}}}}]`)
	var names []string
	for _, v := range tools[2:] {
		f := v.(map[string]any)["function"].(map[string]any)
		p := f["parameters"].(map[string]any)
		if f["description"] == "" || p["type"] != "object" || p["properties"].(map[string]any)["command"] == nil {
			t.Error(f)
		}
		names = append(names, f["name"].(string))
	}
	if !slices.Equal(names, []string{"bash", "str_replace_based_edit_tool", "memory"}) {
		t.Error(names)
	}

	// The result may not share lists or maps.
	tools[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)["a"].(map[string]any)["type"] = "changed"
	if strings.Contains(string(oai.Encode(body)), "changed") {
		t.Error("the schema is shared")
	}

	for in, want := range map[string]string{`{"type":"any"}`: `"required"`, `{"type":"auto"}`: `"auto"`, `{"type":"none"}`: `"none"`, `{"type":"tool","name":"web_search"}`: `null`, `{"type":1}`: `null`} {
		chat, _ := Dialect.ChatRequest(object(t, `{"tools":[{"name":"f"}],"tool_choice":`+in+`}`))
		same(t, chat["tool_choice"], want)
	}
	chat, _ = Dialect.ChatRequest(object(t, `{"tools":[{"type":"web_search_20260318","name":"web_search"}],"tool_choice":{"type":"any"},"stream":false,"output_format":{"type":"json_schema","schema":{}}}`))
	same(t, chat, `{"stream":false,"messages":[],"response_format":{"type":"json_schema","json_schema":{"name":"answer","schema":{}}}}`)
}

func picked(slotText ...string) cards.Selection {
	var s cards.Selection
	for i := 0; i < len(slotText); i += 2 {
		s.Cards = append(s.Cards, cards.Selected{Name: slotText[i+1], Slot: slotText[i], Text: slotText[i+1]})
	}
	return s
}

func TestCompose(t *testing.T) {
	p := cards.Prompt{Identity: "ID", Domain: "DOM"}
	all := picked(config.SlotSystemPrefix, "P", config.SlotSystemSuffix, "S", config.SlotUserContext, "U")
	context := picked(config.SlotUserContext, "U")
	for _, c := range []struct {
		name, in string
		p        cards.Prompt
		s        cards.Selection
		want     string
	}{
		{"nothing to add", `{"system":"s","messages":[{"role":"user","content":"hi"}]}`, cards.Prompt{}, cards.Selection{}, `{"system":"s","messages":[{"role":"user","content":"hi"}]}`},
		{"text prompt", `{"system":"s","messages":[{"role":"user","content":"hi"}]}`, p, all,
			`{"system":[{"type":"text","text":"ID\n\nDOM\n\nP\n\n"},{"type":"text","text":"s"},{"type":"text","text":"\n\nS"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"text","text":"\n\nU"}]}]}`},
		{"no prompt", `{"messages":[{"role":"user","content":"hi"}]}`, p, picked(config.SlotSystemSuffix, "S"),
			`{"system":[{"type":"text","text":"ID\n\nDOM\n\nS"}],"messages":[{"role":"user","content":"hi"}]}`},
		{"blocks keep their marks, and the attribution its place", `{"system":[{"type":"text","text":"x-anthropic-billing-header: 1;"},{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`, p, picked(config.SlotSystemSuffix, "S"),
			`{"system":[{"type":"text","text":"x-anthropic-billing-header: 1;"},{"type":"text","text":"ID\n\nDOM\n\n"},{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}},{"type":"text","text":"\n\nS"}],"messages":[{"role":"user","content":"hi"}]}`},
		{"context stays with the question while tools run", `{"messages":[{"role":"user","content":"old"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"stale"}]},{"role":"assistant","content":[{"type":"redacted_thinking","data":"stale"},{"type":"text","text":"x"}]},{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"valid"},{"type":"tool_use","id":"a","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"r"}]}]}`, cards.Prompt{}, context,
			`{"messages":[{"role":"user","content":"old"},{"role":"assistant","content":[{"type":"text","text":"x"}]},{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}},{"type":"text","text":"\n\nU"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"valid"},{"type":"tool_use","id":"a","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"r"}]}]}`},
		{"only results: after them", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a"}]}]}`, cards.Prompt{}, context,
			`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a"},{"type":"text","text":"\n\nU"}]}]}`},
		{"no user message", `{"messages":[{"role":"assistant","content":"a"}]}`, cards.Prompt{}, context, `{"system":[{"type":"text","text":"U"}],"messages":[{"role":"assistant","content":"a"}]}`},
		{"empty contents", `{"system":[],"messages":[{"role":"user","content":[]}]}`, p, context, `{"system":[{"type":"text","text":"ID\n\nDOM"}],"messages":[{"role":"user","content":[{"type":"text","text":"U"}]}]}`},
		{"not a request", `{"messages":"x"}`, p, all, `{"messages":"x"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := object(t, c.in)
			shared := map[string]any{"system": body["system"], "messages": body["messages"]}
			before := oai.Clone(shared)
			Dialect.Compose(body, c.p, c.s)
			same(t, body, c.want)
			if !reflect.DeepEqual(any(shared), before) {
				t.Error("a shared value was changed")
			}
		})
	}
}

// What Anthropic caches must not change from one turn to the next, and a backend of either API reads the same prompt.
func TestComposedPrompt(t *testing.T) {
	turns := []string{
		`{"role":"user","content":[{"type":"text","text":"one","cache_control":{"type":"ephemeral"}}]}`,
		`{"role":"assistant","content":[{"type":"text","text":"calling"},{"type":"tool_use","id":"a","name":"f","input":{}}]}`,
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"r"}]}`,
		`{"role":"assistant","content":"done"}`,
		`{"role":"user","content":"two"}`,
	}
	request := func(n int) map[string]any {
		return object(t, `{"system":[{"type":"text","text":"x-anthropic-billing-header: 1;"},{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}],"messages":[`+strings.Join(turns[:n], ",")+`]}`)
	}
	p := cards.Prompt{Identity: "ID", Domain: "DOM"}
	cached := func(system any) string {
		l := system.([]any)
		for i, b := range slices.Backward(l) {
			if b.(map[string]any)["cache_control"] != nil {
				return string(oai.Encode(l[:i+1]))
			}
		}
		return ""
	}
	first, third := request(1), request(3)
	Dialect.Compose(first, p, picked(config.SlotSystemSuffix, "S1", config.SlotUserContext, "U"))
	Dialect.Compose(third, p, picked(config.SlotSystemSuffix, "S2", config.SlotUserContext, "U"))
	if a, b := cached(first["system"]), cached(third["system"]); a == "" || a != b {
		t.Errorf("system\n%s\n%s", a, b)
	}
	if a, b := oai.Encode(first["messages"].([]any)[0]), oai.Encode(third["messages"].([]any)[0]); string(a) != string(b) {
		t.Errorf("a step of the agent changes the question\n%s\n%s", a, b)
	}
	if n := strings.Count(string(oai.Encode(third)), "cache_control"); n != 2 {
		t.Errorf("%d marks", n)
	}

	flat := func(body map[string]any) (out []string) {
		for _, m := range oai.Messages(body) {
			out = append(out, oai.Role(m)+": "+strings.Join(strings.Fields(plain(m["content"])), " "))
		}
		return out
	}
	s := picked(config.SlotSystemPrefix, "P", config.SlotSystemSuffix, "S", config.SlotUserContext, "U")
	for _, n := range []int{1, 5} {
		native := request(n)
		chat, _ := Dialect.ChatRequest(native)
		cards.Compose(chat, p, s)
		Dialect.Compose(native, p, s)
		translated, _ := Dialect.ChatRequest(native)
		if a, b := flat(translated), flat(chat); !slices.Equal(a, b) || !strings.Contains(a[0], "ID DOM P a b S") {
			t.Errorf("%d turns\nnative %q\nchat   %q", n, a, b)
		}
	}
}

func TestPrepare(t *testing.T) {
	body := object(t, `{"fallbacks":"default","speed":"fast","context_management":{"edits":[]},"thinking":{"type":"adaptive"},"messages":[
		{"role":"user","content":[{"type":"text","text":" "}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"ours","signature":""},{"type":"text","text":"\n\n"},{"type":"tool_use","id":"a","name":"f","input":{}}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"ours"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"theirs"},{"type":"redacted_thinking","data":"x"},"odd"]},
		{"role":"assistant","content":"text"},7]}`)
	msgs := body["messages"]
	before := oai.Clone(msgs)
	Dialect.Prepare(body)
	same(t, body, `{"context_management":{"edits":[]},"thinking":{"type":"adaptive"},"messages":[
		{"role":"user","content":[{"type":"text","text":" "}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"theirs"},{"type":"redacted_thinking","data":"x"},"odd"]},
		{"role":"assistant","content":"text"},7]}`)
	if !reflect.DeepEqual(msgs, before) {
		t.Error("shared messages were changed")
	}
	odd := map[string]any{"messages": "x"}
	Dialect.Prepare(odd)
	same(t, odd, `{"messages":"x"}`)
}

func engine(t testing.TB) *guard.Engine {
	t.Helper()
	e, err := guard.NewEngine(config.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A conversation of a coding agent through the guard, a chat backend that answers with markers, and back into the next request.
func TestConversation(t *testing.T) {
	e := engine(t)
	body := object(t, `{"model":"claude-opus-4-8","max_tokens":32000,"stream":true,"thinking":{"type":"adaptive"},"metadata":{"user_id":"{\"device_id\":\"d\"}"},
		"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1; cch=0a1b2;"},{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral"}}],
		"tools":[{"name":"Bash","description":"Run","input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>context</system-reminder>"},{"type":"text","text":"Write to `+email2+` please","cache_control":{"type":"ephemeral"}}]}]}`)
	if err := Dialect.Validate(body); err != nil {
		t.Fatal(err)
	}
	in := e.Inspect(body, Dialect.Endpoint())
	if len(in.Redactor.Map) != 1 {
		t.Fatal(in.Redactor.Map)
	}
	chat, _ := Dialect.ChatRequest(in.Redacted)
	if s := string(oai.Encode(chat)); strings.Contains(s, email2) || !strings.Contains(s, "[PII:EMAIL_1]") || strings.Contains(s, "billing") {
		t.Fatal(s)
	}
	reh := guard.NewStreamRehydrator(in.Redactor)
	c := newClient(t)
	relay := Dialect.Adapter(in.Redacted).FromChat()
	for _, s := range []string{
		`{"id":"c1","model":"qwen","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"mail [PII:EM"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"AIL_1]"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"Sending"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call:0","function":{"name":"Bash","arguments":"{\"command\":\"mail [PII"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":":EMAIL_1]\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":40}}}`,
	} {
		chunk := object(t, s)
		reh.Event(chunk)
		c.read(relay.Push(chunk))
	}
	c.read(relay.End())
	m := c.message()
	same(t, m["content"], `[{"type":"thinking","thinking":"mail `+email2+`","signature":""},{"type":"text","text":"Sending"},{"type":"tool_use","id":"call_0","name":"Bash","input":{"command":"mail `+email2+`"}}]`)
	same(t, m["usage"], `{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":40,"output_tokens":9}`)
	if m["stop_reason"] != "tool_use" || m["model"] != "qwen" || m["id"] != "c1" {
		t.Error(m)
	}

	body["messages"] = append(body["messages"].([]any), map[string]any{"role": "assistant", "content": m["content"]},
		object(t, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_0","content":"sent to `+email2+`"},{"type":"text","text":"<system-reminder>go on</system-reminder>"}]}`))
	if err := Dialect.Validate(body); err != nil {
		t.Fatal(err)
	}
	in = e.Inspect(body, Dialect.Endpoint())
	chat, _ = Dialect.ChatRequest(in.Redacted)
	same(t, chat["messages"].([]any)[2:], `[{"role":"assistant","content":"Sending","tool_calls":[{"id":"call_0","type":"function","function":{"name":"Bash","arguments":"{\"command\":\"mail [PII:EMAIL_1]\"}"}}]},
		{"role":"tool","tool_call_id":"call_0","content":"sent to [PII:EMAIL_1]"},{"role":"user","content":"<system-reminder>go on</system-reminder>"}]`)

	// The same conversation moves to Anthropic: no thinking of ours, and the prompt starts with the attribution.
	Dialect.Compose(in.Redacted, cards.Prompt{Identity: "ID"}, cards.Selection{})
	Dialect.Prepare(in.Redacted)
	s := string(oai.Encode(in.Redacted))
	if strings.Contains(s, email2) || strings.Contains(s, `"type":"thinking"`) || !isAttribution(in.Redacted["system"].([]any)[0]) || strings.Count(s, "cache_control") != 2 {
		t.Error(s)
	}
}

// A thinking block is only valid with the text it was sent with. The client has it with the original values, so the guard must
// produce the same markers again.
func TestThinkingSurvivesTheClient(t *testing.T) {
	e := engine(t)
	body := object(t, `{"max_tokens":9,"messages":[{"role":"user","content":"I am `+email2+` and she is other@example.com"}]}`)
	in := e.Inspect(body, Dialect.Endpoint())
	const thinking = "First [PII:EMAIL_2], then [PII:EMAIL_1]."
	c := newClient(t)
	relay := Dialect.Adapter(in.Redacted).Native(in.Redactor)
	for _, ev := range nativeStream(t, []any{map[string]any{"type": "thinking", "thinking": thinking, "signature": "c2ln"}, textBlock("ok")}, "end_turn", func(s string) []string { return strings.Split(s, "") }) {
		c.read(relay.Push(ev))
	}
	m := c.message()
	if got := m["content"].([]any)[0].(map[string]any)["thinking"]; got != "First other@example.com, then "+email2+"." {
		t.Fatal(got)
	}
	body["messages"] = append(body["messages"].([]any), map[string]any{"role": "assistant", "content": m["content"]}, map[string]any{"role": "user", "content": "and third@example.com"})
	b := e.Inspect(body, Dialect.Endpoint()).Redacted["messages"].([]any)[1].(map[string]any)["content"].([]any)[0]
	same(t, b, `{"type":"thinking","thinking":"`+thinking+`","signature":"c2ln"}`)
}

// The prompt comes first for the model and for the markers: what a later turn adds must not renumber those that the provider has
// signed and cached.
func TestMarkersKeepTheirNumbers(t *testing.T) {
	e := engine(t)
	body := object(t, `{"max_tokens":9,"system":"Reports go to boss@corp.example. Incidents go to oncall@corp.example.","tools":[{"name":"mail","description":"From bot@corp.example","input_schema":{}}],
		"metadata":{"user_id":"first@corp.example"},"messages":[{"role":"user","content":"hi"}]}`)
	one := e.Inspect(body, Dialect.Endpoint()).Redacted
	body["metadata"] = object(t, `{"user_id":"second@corp.example"}`)
	body["messages"] = append(body["messages"].([]any), object(t, `{"role":"assistant","content":[{"type":"thinking","thinking":"I tell oncall@corp.example","signature":"c2ln"}]}`), object(t, `{"role":"user","content":"and new@corp.example"}`))
	two := e.Inspect(body, Dialect.Endpoint()).Redacted
	for _, k := range []string{"system", "tools"} {
		if a, b := string(oai.Encode(one[k])), string(oai.Encode(two[k])); a != b {
			t.Errorf("%s changed from %s to %s", k, a, b)
		}
	}
	same(t, two["system"], `"Reports go to [PII:EMAIL_2]. Incidents go to [PII:EMAIL_3]."`)
	same(t, two["messages"].([]any)[1], `{"role":"assistant","content":[{"type":"thinking","thinking":"I tell [PII:EMAIL_3]","signature":"c2ln"}]}`)
	same(t, two["messages"].([]any)[2], `{"role":"user","content":"and [PII:EMAIL_4]"}`)
}
