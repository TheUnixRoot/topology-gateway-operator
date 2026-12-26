package guard

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// quoted returns s inside a JSON document with the letters outside ASCII escaped, as many serialisers do by default.
func quoted(s string) string {
	var b strings.Builder
	for _, r := range string(oai.Encode(map[string]any{"note": s})) {
		if r < 0x80 {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, `\u%04x`, u)
		}
	}
	return b.String()
}

func TestDetectsBehindEscapes(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"line break", `Customer:\n12345678Z\tES9121000418450200051332\r\n4111111111111111`, `Customer:\n[PII:ES_DNI_1]\t[PII:IBAN_1]\r\n[PII:CREDIT_CARD_1]`},
		{"address after a line break", `Customer:\nana@example.com\nbye`, `Customer:\n[PII:EMAIL_1]\nbye`},
		{"escaped twice", `{\"note\": \"Customer:\\nana@example.com\\n12345678Z\"}`, `{\"note\": \"Customer:\\n[PII:EMAIL_1]\\n[PII:ES_DNI_1]\"}`},
		{"escaped four times", strings.Repeat(`\`, 8) + `n12345678Z`, strings.Repeat(`\`, 8) + `n[PII:ES_DNI_1]`},
		{"no-break space", `tel 612\u00a0345\u00A0678.`, `tel [PII:PHONE_1].`},
		{"every letter", `\u0061na\u0040example.co\u006d!`, `[PII:EMAIL_1]!`},
		{"surrogates", `\ud83d\ude00 12345678Z`, `\ud83d\ude00 [PII:ES_DNI_1]`},
		{"half a surrogate", `\ud83d 12345678Z \ud83d`, `\ud83d [PII:ES_DNI_1] \ud83d`},
		{"slash", `https:\/\/example.com\/12345678Z\/`, `https:\/\/example.com\/[PII:ES_DNI_1]\/`},
		{"URL", `https://example.com/?owner=ana.perez%40example.com&tel=%2B34612345678&x=1`, `https://example.com/?owner=[PII:EMAIL_1]&tel=[PII:PHONE_1]&x=1`},
		{"URL inside a URL", `?next=%2F%3Fowner%3Dana%2540example.com%26x`, `?next=%2F%3Fowner%3D[PII:EMAIL_1]%26x`},
		{"HTML", `<b>ana&#64;example.com</b>&nbsp;612&nbsp;345&nbsp;678`, `<b>[PII:EMAIL_1]</b>&nbsp;[PII:PHONE_1]`},
		// What only the text as written shows is never lost, and no escape is cut in two.
		{"Windows path", `C:\new\users\ana@example.com\12345678Z`, `C:\new\users\[PII:EMAIL_1]\[PII:ES_DNI_1]`},
		{"not an escape", `100%12345678Z \u12 \x %zz % \`, `100[PII:ES_DNI_1] \u12 \x %zz % \`},
		{"plus in an address", `ana%20perez@example.com`, `[PII:EMAIL_1]`},
	} {
		r := NewRedactor()
		got := r.Redact(c.text)
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
		if back := r.Rehydrate(got); back != c.text {
			t.Errorf("%s: rehydrated as %s", c.name, back)
		}
	}
	for _, s := range []string{`C:\new\reports\bin\table.txt`, `^\d{4}-\d{2}\.(\w+)\b\s*$`, `printf("%d%%\n", 100)`, `50 %de descuento`, `a && b & c;`, `\\server\files\n1`} {
		if got := NewRedactor().Redact(s); got != s {
			t.Errorf("%s became %s", s, got)
		}
	}
}

// A document must stay the same document around its markers, however deep it is nested, and come back byte by byte.
func TestEscapedDocumentsStayValid(t *testing.T) {
	const text = "Año «2026» \\ 😀:\nana@example.com\n12345678Z\t612\u00a0345\u00a0678/\"ES91 2100 0418 4502 0005 1332\"\r\nsk-proj-example-0123456789-not-a-real-key"
	want := text
	for _, p := range [][2]string{{"ana@example.com", "EMAIL"}, {"12345678Z", "ES_DNI"}, {"612\u00a0345\u00a0678", "PHONE"}, {"ES91 2100 0418 4502 0005 1332", "IBAN"}, {"sk-proj-example-0123456789-not-a-real-key", "SECRET_KEY"}} {
		want = strings.Replace(want, p[0], "[PII:"+p[1]+"_1]", 1)
	}
	open := func(doc string, depth int) string {
		for range depth {
			var v struct{ Note string }
			if err := json.Unmarshal([]byte(doc), &v); err != nil {
				t.Fatalf("%v in %s", err, doc)
			}
			doc = v.Note
		}
		return doc
	}
	e := engine(t, nil)
	doc := text
	for depth := range maxEscapes + 1 {
		for _, body := range []map[string]any{
			chatBody(doc),
			{"messages": []any{map[string]any{"tool_calls": []any{map[string]any{"function": map[string]any{"name": "f", "arguments": string(oai.Encode(map[string]any{"doc": doc}))}}}}}},
			{"messages": []any{map[string]any{"tool_calls": []any{map[string]any{"function": map[string]any{"name": "f", "arguments": "cut " + doc}}}}}}, // not JSON
			{"metadata": map[string]any{doc: "x"}},
		} {
			in := e.Inspect(body, EndpointChat)
			if in.Redactor.Total() != 5 {
				t.Errorf("depth %d: %v in %s", depth, in.PII, oai.Encode(in.Redacted))
			}
			if body["messages"] != nil && body["model"] != nil {
				if got := open(in.Redacted["messages"].([]any)[0].(map[string]any)["content"].(string), depth); got != want {
					t.Errorf("depth %d: %q", depth, got)
				}
			}
			if back := RehydrateJSON(in.Redactor, in.Redacted); !reflect.DeepEqual(back, any(in.Original)) {
				t.Errorf("depth %d, not reversible: %s", depth, oai.Encode(back))
			}
		}
		doc = quoted(doc)
	}
}

func TestArt9BehindEscapes(t *testing.T) {
	e := engine(t, nil)
	art9 := func(body map[string]any) bool { return e.Inspect(body, EndpointChat).Art9 }
	for _, s := range []string{"El paciente tiene cáncer de pulmón", "Soy musulmán", "Mi mujer está en diálisis", "Paciente:\nepilepsia"} {
		if !art9(chatBody(s)) || !art9(chatBody(quoted(s))) || !art9(chatBody(quoted(quoted(s)))) || !art9(chatBody("https://example.com/?q="+url.QueryEscape(s))) {
			t.Errorf("%q is not detected in every form", s)
		}
		if !art9(map[string]any{"metadata": map[string]any{quoted(s): 1}}) {
			t.Errorf("%q is not detected in a key", s)
		}
	}
	split := chatBody(quoted("DNI:\n12345678Z"))
	split["messages"] = append(split["messages"].([]any), map[string]any{"role": "tool", "content": quoted("diagnóstico: depresión")})
	if !art9(split) {
		t.Error("identity and diagnosis in different messages")
	}
	if art9(chatBody(`C:\new\users\raid\temp`)) {
		t.Error("a path is not about health")
	}
}

// A marker stands for a person: a text that was redacted before is as sensitive as it was.
func TestMarkersAreIdentities(t *testing.T) {
	e := engine(t, nil)
	for _, c := range []struct {
		body string
		art9 bool
	}{
		{`{"messages":[{"role":"user","content":"Ana, DNI [PII:ES_DNI_1]. Epilepsia, resumen."}]}`, true},
		{`{"messages":[{"role":"user","content":"[PII:EMAIL_12]"},{"role":"user","content":"epilepsia, resumen"}]}`, true},
		{`{"messages":[{"role":"user","content":"epilepsia, resumen"}],"x":{"[PII:PHONE_1]":1}}`, true},
		{`{"messages":[{"role":"user","content":"epilepsia, resumen"}],"metadata":{"[PII:IBAN_1]":1}}`, true},
		{`{"messages":[{"role":"system","content":"Contact: [PII:EMAIL_1]"},{"role":"user","content":"epilepsia, resumen"}]}`, false},
		{`{"messages":[{"role":"user","content":"Host [PII:IPV4_1], key [PII:SECRET_KEY_1]. Epilepsia, resumen."}]}`, false},
		{`{"messages":[{"role":"user","content":"Markers look like [PII:TYPE_N], [PII:] or [PII:1]. Epilepsia, resumen."}]}`, false},
	} {
		if in := e.Inspect(decode(t, c.body), EndpointChat); in.Art9 != c.art9 || len(in.PII) != 0 {
			t.Errorf("%s: %.2f %v", c.body, in.Art9Score, in.PII)
		}
	}
}

func TestBase64TextInEveryForm(t *testing.T) {
	e := engine(t, nil)
	wrap := func(s, eol string) string {
		var b strings.Builder
		for ; len(s) > 76; s = s[76:] {
			b.WriteString(s[:76] + eol)
		}
		return b.String() + s + eol
	}
	long := strings.Repeat("filler text ", 30) + "12345678Z"
	for name, file := range map[string]string{
		"wrapped":             "data:text/plain;base64," + wrap(b64(long), "\n"),
		"wrapped, CRLF":       "data:application/octet-stream;base64," + wrap(b64(long), "\r\n"),
		"wrapped, no prefix":  wrap(b64(long), "\n"),
		"short, no prefix":    b64("DNI 12345678Z, ana@example.com"),
		"padding as in a URL": "data:text/plain;base64," + strings.ReplaceAll(b64("DNI 12345678Z"), "=", "%3D"),
	} {
		in := e.Inspect(map[string]any{"file": map[string]any{"file_data": file}}, EndpointChat)
		out := in.Redacted["file"].(map[string]any)["file_data"].(string)
		raw, err := base64.StdEncoding.DecodeString(out[strings.IndexByte(out, ',')+1:])
		if err != nil || strings.Contains(string(raw), "12345678Z") || !strings.Contains(string(raw), "[PII:ES_DNI_1]") {
			t.Errorf("%s: %v %s", name, err, raw)
		}
	}
	// Words on lines of their own also look like wrapped base64.
	words := "data:image/png;base64," + strings.Repeat("abcd\n", 100) + "12345678Z\nabc"
	png := wrap(b64("\x89PNG\r\n\x1a\n\x00\x00"+strings.Repeat("\x00\xff\x07", 200)), "\n")
	in := e.Inspect(map[string]any{"a": words, "data": png, "image": "data:image/png;base64," + png}, EndpointChat)
	if strings.Contains(in.Redacted["a"].(string), "12345678Z") {
		t.Error("lines of words were taken as an image")
	}
	if in.Redacted["data"] != png || in.Redacted["image"] != "data:image/png;base64,"+png {
		t.Error("a wrapped image was changed")
	}
}

func TestEscapesInRedactOff(t *testing.T) {
	e := engine(t, func(p *config.Policy) { p.PII.Redact = false })
	body := chatBody(quoted("DNI:\n12345678Z"))
	if in := e.Inspect(body, EndpointChat); in.PII[TypeDNI] != 1 || !reflect.DeepEqual(in.Redacted, body) {
		t.Errorf("%v %s", in.PII, oai.Encode(in.Redacted))
	}
}

// Redaction is exact whatever the text holds, and a JSON string stays one.
func FuzzEscapes(f *testing.F) {
	for _, s := range []string{`\nana@example.com`, `\\n12345678Z`, `%0Aana%40example.com`, `%2541na@example.com`, `612\u00a0345&nbsp;678`, `\u0041na@example.com%`, `&fjlig;@example.com`, `%12345678Z\`, `\ud83d\u0031`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r := NewRedactor()
		red := r.Redact(s)
		if back := r.Rehydrate(red); back != s {
			t.Fatalf("%q -> %q -> %q", s, red, back)
		}
		for doc, out := s, red; json.Valid([]byte(`"` + doc + `"`)); {
			if json.Unmarshal([]byte(`"`+out+`"`), &out) != nil {
				t.Fatalf("%q -> %q breaks the document", s, red)
			}
			if _ = json.Unmarshal([]byte(`"`+doc+`"`), &doc); !strings.Contains(doc, `\`) {
				break
			}
		}
		last := 0
		fs, views := detect(s)
		for _, x := range fs {
			if x.Start < last || x.End <= x.Start || x.End > len(s) {
				t.Fatalf("bad offsets %+v in %q", x, s)
			}
			last = x.End
		}
		if views[0] != s || len(views) > maxEscapes+1 {
			t.Fatalf("%d views of %q", len(views), s)
		}
		covered := 0 // a match of the text as written may lose the letter of an escape, never more
		for _, x := range DetectPII(s) {
			for covered < len(fs) && fs[covered].End < x.End {
				covered++
			}
			if covered == len(fs) || fs[covered].Start >= x.End {
				t.Fatalf("%+v of %q is lost in %+v", x, s, fs)
			}
		}
	})
}
