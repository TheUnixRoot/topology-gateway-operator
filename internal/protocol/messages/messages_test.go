package messages

import (
	"reflect"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func object(t testing.TB, s string) map[string]any {
	t.Helper()
	m, err := oai.DecodeObject([]byte(s))
	if err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return m
}

func same(t testing.TB, got any, want string) {
	t.Helper()
	w, err := oai.Decode([]byte(want))
	if err != nil {
		t.Fatalf("%v in %s", err, want)
	}
	if g, w := string(oai.Encode(got)), string(oai.Encode(w)); g != w {
		t.Errorf("got  %s\nwant %s", g, w)
	}
}

func TestIdentity(t *testing.T) {
	if Dialect.Name() != config.DialectMessages || Dialect.Endpoint() != guard.EndpointMessages {
		t.Error(Dialect.Name(), Dialect.Endpoint())
	}
}

func TestValidate(t *testing.T) {
	in := func(content string) string {
		return `{"max_tokens":10,"messages":[{"role":"user","content":` + content + `}]}`
	}
	hi := `"messages":[{"role":"user","content":"hi"}]`
	for _, c := range []struct{ name, body, code, message string }{
		{"string content", in(`"hi"`), "", ""},
		{"text blocks", in(`[{"type":"text","text":"hi"}]`), "", ""},
		{"image by URL", in(`[{"type":"image","source":{"type":"url","url":"https://x/y.png"}}]`), "", ""},
		{"inline image", in(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]`), "", ""},
		{"inline documents", in(`[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}},{"type":"document","source":{"type":"content","content":[{"type":"text","text":"x"}]}},{"type":"document","source":{"type":"content","content":"x"}},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"aGk="}}]`), "", ""},
		{"text as base64", in(`[{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"YW Jj===="}}]`), "", ""},
		{"unknown block", in(`[{"type":"something_new","x":1}]`), "", ""},
		{"tools and results", `{"max_tokens":10,"stream":true,"system":[{"type":"text","text":"s"}],"tools":[{"name":"f","input_schema":{}},{"type":"web_search_20260318","name":"web_search"}],"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"a"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{"source":{"type":"file"}}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t"}]}]}`, "", ""},
		{"system in the middle", `{"max_tokens":10,"messages":[{"role":"user","content":"a"},{"role":"system","content":"b"},{"role":"system","content":[],"output_config":{"effort":"low"}},{"role":"system","output_config":{"effort":"low"}}]}`, "", ""},
		{"search results have blocks without a type", in(`[{"type":"web_search_tool_result","tool_use_id":"x","content":[{"url":"u"}]},{"type":"web_search_tool_result","content":{"error_code":"x"}}]`), "", ""},
		{"empty mcp_servers", `{"max_tokens":10,"mcp_servers":[],"container":null,` + hi + `}`, "", ""},

		{"no max_tokens", `{` + hi + `}`, "invalid_max_tokens", "max_tokens: Field required"},
		{"zero max_tokens", `{"max_tokens":0,` + hi + `}`, "invalid_max_tokens", "greater than 0"},
		{"negative max_tokens", `{"max_tokens":-1,` + hi + `}`, "invalid_max_tokens", ""},
		{"fractional max_tokens", `{"max_tokens":1.5,` + hi + `}`, "invalid_max_tokens", ""},
		{"max_tokens as text", `{"max_tokens":"9",` + hi + `}`, "invalid_max_tokens", ""},
		{"huge max_tokens", `{"max_tokens":1e99,` + hi + `}`, "invalid_max_tokens", ""},
		{"stream as text", `{"max_tokens":1,"stream":"true",` + hi + `}`, "invalid_stream", ""},
		{"no messages", `{"max_tokens":1}`, "invalid_messages", ""},
		{"empty messages", `{"max_tokens":1,"messages":[]}`, "invalid_messages", ""},
		{"messages as object", `{"max_tokens":1,"messages":{}}`, "invalid_messages", ""},
		{"message as text", `{"max_tokens":1,"messages":["x"]}`, "invalid_messages", "messages.0"},
		{"unknown role", `{"max_tokens":1,"messages":[{"role":"tool","content":"x"}]}`, "invalid_messages", "messages.0.role"},
		{"no content", `{"max_tokens":1,"messages":[{"role":"user"}]}`, "invalid_messages", "messages.0.content"},
		{"numeric content", in(`7`), "invalid_messages", "messages.0.content"},
		{"content as object", in(`{"type":"text","text":"x"}`), "invalid_messages", ""},
		{"block as text", in(`["x"]`), "invalid_messages", "messages.0.content.0"},
		{"block without a type", in(`[{"text":"x"}]`), "invalid_messages", ""},
		{"text without text", in(`[{"type":"text"}]`), "invalid_messages", "messages.0.content.0.text"},
		{"tool_use without id", in(`[{"type":"tool_use","name":"f","input":{}}]`), "invalid_messages", ".id"},
		{"tool_use without name", in(`[{"type":"tool_use","id":"f","input":{}}]`), "invalid_messages", ".name"},
		{"tool_use with text input", in(`[{"type":"tool_use","id":"f","name":"f","input":"{}"}]`), "invalid_messages", ".input"},
		{"tool_result without id", in(`[{"type":"tool_result","content":"x"}]`), "invalid_messages", ".tool_use_id"},
		{"tool_result with a number", in(`[{"type":"tool_result","tool_use_id":"x","content":1}]`), "invalid_messages", "messages.0.content.0.content"},
		{"image without source", in(`[{"type":"image"}]`), "invalid_messages", ".source.type"},
		{"image without data", in(`[{"type":"image","source":{"type":"base64"}}]`), "invalid_messages", ".source.data"},
		{"numeric system", `{"max_tokens":1,"system":1,` + hi + `}`, "invalid_messages", "system"},
		{"tools as object", `{"max_tokens":1,"tools":{},` + hi + `}`, "invalid_tools", "tools"},
		{"tool as text", `{"max_tokens":1,"tools":["x"],` + hi + `}`, "invalid_tools", "tools.0"},
		{"tool without name", `{"max_tokens":1,"tools":[{"type":"custom"}],` + hi + `}`, "invalid_tools", "tools.0.name"},
		{"tool_choice as text", `{"max_tokens":1,"tool_choice":"auto",` + hi + `}`, "invalid_tools", "tool_choice"},

		{"container", `{"max_tokens":1,"container":"c",` + hi + `}`, "unsupported_field", "container"},
		{"container with skills", `{"max_tokens":1,"container":{"skills":[]},` + hi + `}`, "unsupported_field", "container"},
		{"mcp_servers", `{"max_tokens":1,"mcp_servers":[{"url":"u"}],` + hi + `}`, "unsupported_field", "mcp_servers"},
		{"thread", `{"max_tokens":1,"thread":{"type":"create"},` + hi + `}`, "unsupported_field", "thread"},
		{"image file", in(`[{"type":"image","source":{"type":"file","file_id":"f"}}]`), "unsupported_file", ""},
		{"text that no one can decode", in(`[{"type":"document","source":{"type":"base64","media_type":"Text/Plain","data":"YW!Jj"}}]`), "invalid_messages", ".source.data"},
		{"the same in a result", in(`[{"type":"tool_result","tool_use_id":"x","content":[{"type":"document","source":{"type":"base64","media_type":"text/csv","data":"a,b"}}]}]`), "invalid_messages", ".source.data"},
		{"document file", in(`[{"type":"document","source":{"type":"file","file_id":"f"}}]`), "unsupported_file", ""},
		{"document by URL", in(`[{"type":"document","source":{"type":"url","url":"https://x"}}]`), "unsupported_file", ""},
		{"upload", in(`[{"type":"container_upload","file_id":"f"}]`), "unsupported_file", ""},
		{"file in a result", in(`[{"type":"tool_result","tool_use_id":"x","content":[{"type":"document","source":{"type":"file","file_id":"f"}}]}]`), "unsupported_file", "messages.0.content.0.content.0"},
		{"file in a document", in(`[{"type":"document","source":{"type":"content","content":[{"type":"image","source":{"type":"file","file_id":"f"}}]}}]`), "unsupported_file", ""},
		{"file in a fetched page", in(`[{"type":"web_fetch_tool_result","content":{"type":"web_fetch_result","content":{"type":"document","source":{"type":"url","url":"u"}}}}]`), "unsupported_file", ""},
		{"nested without end", in(strings.Repeat(`[{"type":"tool_result","tool_use_id":"x","content":`, 2000) + `"x"` + strings.Repeat(`}]`, 2000)), "invalid_messages", "nested too deeply"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := Dialect.Validate(object(t, c.body))
			if c.code == "" {
				if e != nil {
					t.Fatal(e)
				}
				return
			}
			if e == nil {
				t.Fatal("accepted")
			}
			if e.Status != 400 || e.Code != c.code || !strings.Contains(e.Message, c.message) || len(e.Message) > 400 {
				t.Errorf("%+v", e)
			}
		})
	}
}

// A request to count tokens has no max_tokens, and is refused for everything else.
func TestValidateCount(t *testing.T) {
	for in, code := range map[string]string{
		`{"messages":[{"role":"user","content":"hi"}]}`: "", `{}`: "invalid_messages", `{"messages":"x"}`: "invalid_messages", `{"messages":[]}`: "invalid_messages",
		`{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"f"}}]}]}`: "unsupported_file",
	} {
		e := ValidateCount(object(t, in))
		if e == nil && code != "" || e != nil && e.Code != code {
			t.Errorf("%s: %v, want %q", in, e, code)
		}
	}
}

func TestErrorBody(t *testing.T) {
	for status, want := range map[int]string{
		400: "invalid_request_error", 401: "authentication_error", 402: "billing_error", 403: "permission_error", 404: "not_found_error", 409: "conflict_error",
		413: "request_too_large", 422: "invalid_request_error", 429: "rate_limit_error", 451: "invalid_request_error", 500: "api_error", 502: "api_error",
		503: "overloaded_error", 504: "timeout_error", 529: "overloaded_error", 0: "api_error",
	} {
		same(t, Dialect.ErrorBody(&oai.Error{Status: status, Type: "server_error", Message: "m"}), `{"type":"error","error":{"type":"`+want+`","message":"m"}}`)
	}
	extra := map[string]any{"retry_after": 5, "type": "x", "message": "y"}
	got := Dialect.ErrorBody(&oai.Error{Status: 429, Type: "budget", Code: "budget_exceeded", Message: "m", Extra: extra})
	same(t, got, `{"type":"error","error":{"type":"rate_limit_error","message":"m","code":"budget_exceeded","retry_after":5}}`)
	if extra["type"] != "x" {
		t.Error("the error was changed")
	}
}

func TestUsage(t *testing.T) {
	same(t, Dialect.Usage(object(t, `{"usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":20,"output_tokens":5}}`)),
		`{"prompt_tokens":130,"completion_tokens":5,"total_tokens":135,"prompt_tokens_details":{"cached_tokens":100}}`)
	same(t, Dialect.Usage(object(t, `{"usage":{"input_tokens":10,"cache_read_input_tokens":null,"output_tokens":-5}}`)),
		`{"prompt_tokens":10,"completion_tokens":0,"total_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}`)
	for _, s := range []string{`{}`, `{"usage":null}`, `{"usage":{}}`, `{"usage":"x"}`} {
		if u := Dialect.Usage(object(t, s)); u != nil {
			t.Errorf("%s: %v", s, u)
		}
	}
	same(t, messageUsage(object(t, `{"prompt_tokens":130,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":100}}`)),
		`{"input_tokens":30,"cache_read_input_tokens":100,"cache_creation_input_tokens":0,"output_tokens":5}`)
	same(t, messageUsage(object(t, `{"prompt_tokens":10,"completion_tokens":5,"prompt_cache_hit_tokens":99}`)),
		`{"input_tokens":0,"cache_read_input_tokens":10,"cache_creation_input_tokens":0,"output_tokens":5}`)
}

func TestCountTokens(t *testing.T) {
	small := object(t, `{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`)
	n := CountTokens(small)
	if n < 1 || n > 20 {
		t.Error(n)
	}
	small["metadata"] = map[string]any{"user_id": strings.Repeat("x", 4000)}
	if m := CountTokens(small); m != n {
		t.Errorf("metadata counts: %d, %d", n, m)
	}
	signed := func(signature string) map[string]any {
		return map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": strings.Repeat("word", 100), "signature": signature}, map[string]any{"type": "redacted_thinking", "data": signature}}}}}
	}
	a, b := CountTokens(signed("x")), CountTokens(signed(strings.Repeat("x", 9000)))
	if a != b || a < 100 {
		t.Errorf("signatures count, or thinking does not: %d, %d", a, b)
	}
	// Everything that a model reads counts, about as much as in the same request for a chat. Images are no text.
	long := strings.Repeat("word", 1000)
	for name, in := range map[string]string{
		"system":      `{"system":[{"type":"text","text":"` + long + `"}],"messages":[]}`,
		"tools":       `{"tools":[{"name":"f","description":"` + long + `"}],"messages":[]}`,
		"tool_use":    `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{"x":"` + long + `"}}]}]}`,
		"tool_result": `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"` + long + `"}]}]}]}`,
	} {
		body := object(t, in)
		before := oai.Clone(body)
		n := CountTokens(body)
		chat, _ := Dialect.ChatRequest(body)
		c := int(guard.WorstCase(chat, guard.EndpointChat).InputTokens)
		if n < 1000 || n > 1100 || n < c-50 || n > c+50 {
			t.Errorf("%s: %d tokens, %d as a chat", name, n, c)
		}
		if !reflect.DeepEqual(any(body), before) {
			t.Errorf("%s: the body was changed", name)
		}
	}
	image := func(size int) int {
		return CountTokens(object(t, `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+strings.Repeat("QUJD", size)+`"}}]}]}`))
	}
	if a, b := image(1000), image(100000); a != b {
		t.Errorf("the bytes of an image count as text: %d, %d", a, b)
	}
	// The text of a document counts like any other, also when its letters could be base64 or are.
	for name, source := range map[string]string{"text": `"type":"text","media_type":"text/plain"`, "base64": `"type":"base64","media_type":"text/plain"`} {
		n := CountTokens(object(t, `{"messages":[{"role":"user","content":[{"type":"document","source":{`+source+`,"data":"`+strings.Repeat("abcd", 100_000)+`"}}]}]}`))
		if n < 100_000 {
			t.Errorf("a document of type %s: %d tokens", name, n)
		}
	}
	if CountTokens(map[string]any{}) != 1 || CountTokens(map[string]any{"messages": "x"}) < 1 {
		t.Error("odd bodies")
	}
}

func TestRehydrate(t *testing.T) {
	r := redactor()
	a := object(t, `{"id":"msg_1","content":[{"type":"thinking","thinking":"[PII:EMAIL_1]","signature":"c2ln"},{"type":"text","text":"to [PII:EMAIL_1]"},{"type":"tool_use","id":"t","name":"f","input":{"[PII:IBAN_1]":["[PII:EMAIL_1]"]}}]}`)
	Dialect.Rehydrate(r, a)
	l := a["content"].([]any)
	if l[0].(map[string]any)["thinking"] != email || l[1].(map[string]any)["text"] != "to "+email || !reflect.DeepEqual(l[2].(map[string]any)["input"], map[string]any{iban: []any{email}}) {
		t.Error(a)
	}
}
