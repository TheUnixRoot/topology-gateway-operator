package guard

import (
	"encoding/base64"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func decode(t testing.TB, s string) map[string]any {
	t.Helper()
	m, err := oai.DecodeObject([]byte(s))
	if err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return m
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// Fields nobody thinks about must not be a way around the guard.
func TestRedactsEveryField(t *testing.T) {
	e := engine(t, nil)
	longText := "lista de clientes: 12345678Z, ana@example.com\n" + strings.Repeat("fila de relleno\n", 30)
	for _, c := range []struct {
		name string
		ep   Endpoint
		body string
		want string // "" = only check that nothing leaks
	}{
		{"parts", EndpointChat, `{"messages":[{"role":"user","content":[{"type":"text","text":"12345678Z"}]}]}`, ""},
		{"system", EndpointChat, `{"messages":[{"role":"system","content":"12345678Z"}]}`, ""},
		{"arguments", EndpointChat, `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{\"dni\":\"12345678Z\",\"tel\":612345678}"}}]}]}`,
			`{"messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"dni\":\"[PII:ES_DNI_1]\",\"tel\":\"[PII:PHONE_1]\"}","name":"f"},"id":"a","type":"function"}]}]}`},
		{"arguments, structural key", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{\"id\":\"12345678Z\"}"}}]}]}`, ""},
		{"arguments, escaped", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{\"a\":\"ana\\u0040example.com\"}"}}]}]}`, ""},
		{"arguments, repeated key", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{\"a\":\"ana\\u0040example.com\",\"a\":\"x\"}"}}]}]}`,
			`{"messages":[{"tool_calls":[{"function":{"arguments":"{\"a\":\"x\"}","name":"f"}}]}]}`},
		{"arguments, list", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"[612345678]"}}]}]}`, ""},
		{"arguments, broken JSON", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{\"a\":\"12345678Z\""}}]}]}`, ""},
		{"arguments, object", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":{"id":"12345678Z","n":612345678}}}]}]}`, ""},
		{"arguments, nested", EndpointChat, `{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{\"arguments\":\"{\\\"n\\\":612345678}\"}"}}]}]}`, ""},
		{"tool_use", EndpointChat, `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{"type":"12345678Z","n":612345678}}]}]}`, ""},
		{"tool result", EndpointChat, `{"messages":[{"role":"tool","tool_call_id":"a","content":"12345678Z"}]}`, ""},
		{"input", EndpointChat, `{"input":"12345678Z","instructions":"ana@example.com"}`, ""},
		{"embeddings", EndpointChat, `{"input":["hola","12345678Z"]}`, ""},
		{"text next to token ids", EndpointChat, `{"input":["12345678Z",[1,2]]}`, ""},
		{"metadata", EndpointChat, `{"messages":[],"user":"ana@example.com","metadata":{"id":"12345678Z","tel":612345678}}`, `{"messages":[],"metadata":{"id":"[PII:ES_DNI_1]","tel":"[PII:PHONE_1]"},"user":"[PII:EMAIL_1]"}`},
		{"name", EndpointChat, `{"messages":[{"role":"user","name":"12345678Z","content":"x"}]}`, ""},
		{"unknown field", EndpointChat, `{"x":{"y":[["12345678Z"]]}}`, ""},
		{"structural key with an e-mail", EndpointChat, `{"model":"ana@example.com"}`, ""},
		{"structural key with a sentence", EndpointChat, `{"messages":[{"role":"user","id":"dni 12345678Z"}]}`, ""},
		{"structural key with a list", EndpointChat, `{"id":["12345678Z"]}`, ""},
		{"structural key, long", EndpointChat, `{"id":"` + strings.Repeat("a.", 130) + `12345678Z"}`, ""},
		{"object keys", EndpointChat, `{"x":{"ana@example.com":1,"b":2}}`, `{"x":{"[PII:EMAIL_1]":1,"b":2}}`},
		{"tool schema", EndpointChat, `{"tools":[{"type":"function","function":{"name":"f","description":"ask ana@example.com"}}]}`, ""},
		{"fake data URI", EndpointChat, `{"input":"data:image/png;base64,DNI 12345678Z"}`, ""},
		{"short data URI", EndpointChat, `{"input":"data:image/png;base64,DNI/12345678Z"}`, ""},
		{"data URI without base64", EndpointChat, `{"input":"data:text/plain,12345678Z"}`, ""},
		{"text data URI", EndpointChat, `{"input":"data:text/csv;charset=utf-8;base64,` + b64("dni,12345678Z") + `"}`, `{"input":"data:text/csv;charset=utf-8;base64,` + b64("dni,[PII:ES_DNI_1]") + `"}`},
		{"text with a media label", EndpointChat, `{"x":{"file_data":"data:application/pdf;base64,` + b64(longText) + `"}}`, ""},
		{"raw base64 text", EndpointChat, `{"x":{"data":"` + b64(longText) + `"}}`, ""},
		{"state", EndpointSystemOne, `{"state":{"id":"12345678Z","tel":612345678,"f":6.12345678e8,"ana@example.com":true},"questions":{}}`,
			`{"questions":{},"state":{"[PII:EMAIL_1]":true,"f":"[PII:PHONE_1]","id":"[PII:ES_DNI_1]","tel":"[PII:PHONE_1]"}}`},
		{"questions", EndpointSystemOne, `{"state":"x","questions":{"ana@example.com":{"type":"choice","instructions":"12345678Z?","criteria":{"model":"12345678Z","612345678":null}}}}`, ""},
		{"batch", EndpointBatches, `{"requests":[{"custom_id":"ana@example.com","body":{"seed":612345678,"messages":[{"role":"user","content":"12345678Z","ref":612345678}]}}]}`,
			`{"requests":[{"body":{"messages":[{"content":"[PII:ES_DNI_1]","ref":"[PII:PHONE_1]","role":"user"}],"seed":612345678},"custom_id":"[PII:EMAIL_1]"}]}`},
		{"batch state", EndpointBatches, `{"requests":[{"body":{"questions":{},"state":{"id":"12345678Z"}}}]}`, ""},
	} {
		orig := decode(t, c.body)
		in := e.Inspect(orig, c.ep)
		out := string(oai.Encode(in.Redacted))
		plain := out
		for _, w := range strings.FieldsFunc(out, func(r rune) bool { return r == '"' || r == ',' }) {
			if d, err := base64.StdEncoding.DecodeString(w); err == nil {
				plain += string(d)
			}
		}
		for _, s := range []string{"12345678Z", "ana@", `ana\\u0040`, `ref":612345678`, `tel":612345678`, `n":612345678`} {
			if strings.Contains(plain, s) {
				t.Errorf("%s: leaks %s in %.400s", c.name, s, out)
			}
		}
		if c.want != "" && out != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, out, c.want)
		}
		if c.name != "arguments, repeated key" && in.Redactor.Total() == 0 {
			t.Errorf("%s: nothing counted", c.name)
		}
		if !reflect.DeepEqual(orig, decode(t, c.body)) || !reflect.DeepEqual(in.Original, orig) {
			t.Errorf("%s: the original was modified", c.name)
		}
		if in.Redactor.Total() != total(in.PII) {
			t.Errorf("%s: counts %v and %v", c.name, in.Redactor.Counts, in.PII)
		}
	}
}

func total(m map[string]int) (n int) {
	for _, c := range m {
		n += c
	}
	return n
}

func TestLeavesTheRestAlone(t *testing.T) {
	e := engine(t, nil)
	png := base64.StdEncoding.EncodeToString(append([]byte("\x89PNG\r\n\x1a\n\x00\x00"), []byte(strings.Repeat("\x00\xff 12345678Z ", 40))...))
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"hola <b>&"}],"seed":12345678901234567890,"n":612345678}`,
		`{"model":"org/model-1:free","id":"612345678","tool_call_id":"12345678Z","service_tier":"auto"}`,
		`{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + png + `","detail":"low"}}]}]}`,
		`{"x":{"data":"` + png + `","b64_json":"` + strings.TrimRight(png, "=") + `","image":["` + png + `"]}}`,
		`{"messages":[{"tool_calls":[{"function":{"name":"f","arguments":"{ \"b\": 1,  \"a\": [40.712345678, -3.612345678] }"}}]}]}`,
		`{"metadata":{"lat":40.712345678,"p":0.612345678},"tools":[{"function":{"parameters":{"maximum":999999999}}}]}`,
	} {
		m := decode(t, body)
		in := e.Inspect(m, EndpointChat)
		if len(in.Redactor.Map) != 0 || !reflect.DeepEqual(in.Redacted, m) {
			t.Errorf("changed: %.300s", oai.Encode(in.Redacted))
		}
	}
	if in := e.Inspect(decode(t, `{"requests":[{"body":{"tools":[{"function":{"parameters":{"maximum":999999999}}}],"max_tokens":612345678}}]}`), EndpointBatches); in.Redactor.Total() != 0 {
		t.Errorf("batch settings changed: %s", oai.Encode(in.Redacted))
	}
	in := e.Inspect(decode(t, `{"a":{"b":[{"c":"x"}]}}`), EndpointChat)
	in.Redacted["a"].(map[string]any)["b"].([]any)[0].(map[string]any)["c"] = "y"
	if string(oai.Encode(in.Original)) != `{"a":{"b":[{"c":"x"}]}}` {
		t.Error("Redacted shares memory with Original")
	}
	if in := e.Inspect(nil, EndpointChat); in.Redacted == nil || in.Redactor == nil || in.Art9 {
		t.Error("nil body")
	}
}

func TestRedactOffStillCounts(t *testing.T) {
	e := engine(t, func(p *config.Policy) { p.PII.Redact = false })
	m := decode(t, `{"messages":[{"role":"user","content":"12345678Z","tool_calls":[{"function":{"name":"f","arguments":"{\"t\":612345678}"}}]}],"x":{"ana@example.com":1}}`)
	in := e.Inspect(m, EndpointChat)
	if !reflect.DeepEqual(in.Redacted, m) || len(in.Redactor.Map) != 0 || in.PII[TypeDNI] != 1 || in.PII[TypePhone] != 1 || in.PII[TypeEmail] != 1 {
		t.Fatalf("%v %s", in.PII, oai.Encode(in.Redacted))
	}
}

func TestMarkersAreDeterministicAndReversible(t *testing.T) {
	e := engine(t, nil)
	body := `{"z":"z@example.com","a":"a@example.com","m":{"y":"y@example.com","b":"b@example.com"},"lit":"[PII:EMAIL_1]","k":{"q@example.com":1,"[PII:EMAIL_2]":2}}`
	first := string(oai.Encode(e.Inspect(decode(t, body), EndpointChat).Redacted))
	for range 20 {
		in := e.Inspect(decode(t, body), EndpointChat)
		if got := string(oai.Encode(in.Redacted)); got != first {
			t.Fatalf("%s\n%s", got, first)
		}
		if back := RehydrateJSON(in.Redactor, in.Redacted); !reflect.DeepEqual(back, any(decode(t, body))) {
			t.Fatalf("not reversible: %s", oai.Encode(back))
		}
	}
	// Without the reservation of literals two keys can collide: none may be lost.
	off := engine(t, func(p *config.Policy) { p.PII.Rehydrate = false })
	if in := off.Inspect(decode(t, `{"k":{"q@example.com":1,"[PII:EMAIL_1]":2}}`), EndpointChat); len(in.Redacted["k"].(map[string]any)) != 2 {
		t.Fatalf("%s", oai.Encode(in.Redacted))
	}
}

func TestJointScoring(t *testing.T) {
	e := engine(t, nil)
	for _, c := range []struct {
		name string
		ep   Endpoint
		body string
		art9 bool
	}{
		{"split over messages", EndpointChat, `{"messages":[{"role":"user","content":"Soy Ana, DNI 12345678Z"},{"role":"assistant","content":"hola"},{"role":"user","content":"epilepsia, resumen"}]}`, true},
		{"split phrase", EndpointChat, `{"messages":[{"role":"user","content":"me gustan"},{"role":"user","content":"los hombres"}]}`, true},
		{"system identity", EndpointChat, `{"messages":[{"role":"system","content":"Contact: ana@example.com"},{"role":"user","content":"epilepsia, resumen"}]}`, false},
		{"developer identity", EndpointChat, `{"messages":[{"role":"developer","content":"Contact: ana@example.com"},{"role":"user","content":"epilepsia, resumen"}]}`, false},
		{"tools identity", EndpointChat, `{"tools":[{"function":{"description":"mail ana@example.com"}}],"messages":[{"role":"user","content":"epilepsia, resumen"}]}`, false},
		{"system on its own", EndpointChat, `{"messages":[{"role":"system","content":"Mi hijo tiene epilepsia"}]}`, true},
		{"role outside a conversation", EndpointChat, `{"messages":[{"role":"user","content":"epilepsia"}],"x":{"role":"system","content":"ana@example.com"}}`, true},
		{"identity in a number", EndpointChat, `{"messages":[{"role":"user","content":"epilepsia"}],"metadata":{"tel":612345678}}`, true},
		{"identity in a key", EndpointChat, `{"messages":[{"role":"user","content":"epilepsia"}],"x":{"ana@example.com":1}}`, true},
		{"keys give context", EndpointSystemOne, `{"state":{"patient":"epilepsy"},"questions":{}}`, true},
		{"key is the term", EndpointSystemOne, `{"state":{"12345678Z":{"epilepsy":true}},"questions":{}}`, true},
		{"state and questions", EndpointSystemOne, `{"state":"DNI 12345678Z","questions":{"q":{"type":"noul","instructions":"epilepsia?"}}}`, true},
		{"system role in state", EndpointSystemOne, `{"state":{"messages":[{"role":"system","content":"ana@example.com"}],"t":"epilepsia"},"questions":{}}`, true},
		{"batch, same request", EndpointBatches, `{"requests":[{"body":{"messages":[{"role":"user","content":"ana@example.com"},{"role":"user","content":"epilepsia"}]}}]}`, true},
		{"batch, different requests", EndpointBatches, `{"requests":[{"body":{"input":"ana@example.com"}},{"body":{"input":"epilepsia"}}]}`, false},
		{"text file", EndpointChat, `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:text/plain;base64,` + b64("Mi hijo tiene epilepsia") + `"}}]}]}`, true},
	} {
		if in := e.Inspect(decode(t, c.body), c.ep); in.Art9 != c.art9 {
			t.Errorf("%s: %.2f %v", c.name, in.Art9Score, in.Art9Categories)
		} else if c.art9 && !slices.IsSorted(in.Art9Categories) {
			t.Errorf("%s: unsorted", c.name)
		}
	}
}

func TestUninspectable(t *testing.T) {
	e := engine(t, nil)
	for body, want := range map[string]bool{
		`{"input":[1,2,3]}`: true, `{"input":[[1,2],[3]]}`: true, `{"input":["a",[3]]}`: true, `{"prompt":[1]}`: true, `{"input":["1"]}`: false, `{"input":[]}`: false,
		`{"input":[{"role":"user","content":"x"}]}`: false, `{"messages":[],"n":1}`: false,
	} {
		if in := e.Inspect(decode(t, body), EndpointChat); in.Uninspectable != want {
			t.Errorf("%s: %v", body, in.Uninspectable)
		}
	}
	if !e.Inspect(decode(t, `{"requests":[{"body":{"input":[1]}}]}`), EndpointBatches).Uninspectable {
		t.Error("batch of token ids")
	}
}
