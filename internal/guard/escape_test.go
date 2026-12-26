package guard

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"reflect"
	"runtime"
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
		{"plus in an address in a URL", `https://example.com/?q=a+b&owner=ana+news@example.com`, `https://example.com/?q=a+b&owner=[PII:EMAIL_1]`},
		{"blanks in a form", `card=4111+1111+1111+1111&dni=12.345.678+Z`, `card=[PII:CREDIT_CARD_1]&dni=[PII:ES_DNI_1]`},
		{"blanks in a URL in JSON", `{\"url\": \"https:\/\/example.com\/?a=x+y\u0026iban=ES91+2100+0418+4502+0005+1332\"}`, `{\"url\": \"https:\/\/example.com\/?a=x+y\u0026iban=[PII:IBAN_1]\"}`},
		{"blanks in a URL in HTML", `<a href="?a=1&amp;b=x&amp;tel=612+345+678">`, `<a href="?a=1&amp;b=x&amp;tel=[PII:PHONE_1]">`},
		{"plus of a number in a URL", `https://example.com/?tel=+49%2030%201234567&fax=%2B49+(30)+1234567`, `https://example.com/?tel=[PII:PHONE_1]&fax=[PII:PHONE_2]`},
		{"plus after a URL", `https://example.com/?a=b\\n+49 30 1234567`, `https://example.com/?a=b\\n[PII:PHONE_1]`},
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
	for _, s := range []string{`C:\new\reports\bin\table.txt`, `^\d{4}-\d{2}\.(\w+)\b\s*$`, `printf("%d%%\n", 100)`, `50 %de descuento`, `a && b & c;`, `\\server\files\n1`,
		`total = 600+345+678`, `total=600+345+678`, `is it? 600+345+678`, `is it?600+345+678`, `https://example.com/?a=b 600+345+678`, `https://example.com/600+345+678`, `"?a=b"+600+345+678`} {
		if got := NewRedactor().Redact(s); got != s {
			t.Errorf("%s became %s", s, got)
		}
	}
}

// url.Values, URLSearchParams and urllib write a blank as "+".
func TestBlanksOfAQuery(t *testing.T) {
	for v, typ := range map[string]string{"ES91 2100 0418 4502 0005 1332": "IBAN", "4111 1111 1111 1111": "CREDIT_CARD", "+34 612 345 678": "PHONE", "+49 30 123 45 67": "PHONE", "612 345 678": "PHONE"} {
		for _, around := range []string{"%s", "See https://example.com/pay?%s now", `{"url": "https://example.com/?%s"}`} {
			query := url.Values{"a": {"x y"}, "b": {v}, "c": {"z"}}.Encode()
			want := strings.Replace(query, url.QueryEscape(v), "[PII:"+typ+"_1]", 1)
			for range maxEscapes { // a URL inside a URL
				s := fmt.Sprintf(around, query)
				r := NewRedactor()
				if got := r.Redact(s); got != fmt.Sprintf(around, want) || r.Rehydrate(got) != s {
					t.Errorf("%s became %s", s, got)
				}
				query, want = "u="+url.QueryEscape("https://example.com/?"+query)+"&x=1", "u="+url.QueryEscape("https://example.com/?"+want)+"&x=1"
				want = strings.NewReplacer("%5BPII%3A", "[PII:", "_1%5D", "_1]").Replace(want)
			}
		}
	}
}

// The gateway bounds the bytes of the bodies in flight, so reading one must not take many times its size.
func TestMemoryOfLargeTexts(t *testing.T) {
	e := engine(t, nil)
	words := strings.Repeat("the cluster is down ", 4<<20/20)
	deep := words + strings.Repeat(`\`, 1<<(maxEscapes-1)) + `n12345678Z`
	for name, c := range map[string]struct {
		text  string
		limit float64 // times the text, garbage included
	}{
		"one escape":         {words + `\n`, 1.5},
		"escaped deeply":     {deep, 2.5}, // the redacted copy counts too
		"escapes only":       {strings.Repeat(`\`, 4<<20), 1.5},
		"broken escapes":     {strings.Repeat(`%2525`, 4<<20/5), 1.5},
		"base64 of a text":   {"data:text/plain;base64," + b64(deep), 4.5},
		"base64 of an image": {"data:image/png;base64," + b64(strings.Repeat("\x00\xff", 2<<20)), 0.1},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		e.Inspect(chatBody(c.text), EndpointChat)
		runtime.ReadMemStats(&after)
		if x := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(c.text)); x > c.limit {
			t.Errorf("%s: %.1f times the text", name, x)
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

// wrap breaks base64 in lines, as encoders for files and mail do.
func wrap(s, eol string) string {
	var b strings.Builder
	for ; len(s) > 76; s = s[76:] {
		b.WriteString(s[:76] + eol)
	}
	return b.String() + s + eol
}

func TestBase64TextInEveryForm(t *testing.T) {
	e := engine(t, nil)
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

// The letters of an image are no words, also when its encoder wraps the lines.
func TestWrappedImagesAreNotReadAsText(t *testing.T) {
	e := engine(t, nil)
	raw := make([]byte, 300<<10)
	for seed := range int64(8) {
		rand.New(rand.NewSource(seed)).Read(raw)
		copy(raw, "\x89PNG\r\n\x1a\n\x00\x00")
		img := b64(string(raw)) + "hiv+" // a word by chance
		for name, p := range map[string]string{"LF": wrap(img, "\n"), "CRLF": "\r\n" + wrap(img, "\r\n"), "full last line": wrap(img[:76*100], "\n"), "escaped": strings.ReplaceAll(wrap(img, "\n"), "\n", `\n`), "URL": url.QueryEscape(img)} {
			body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "Describe it for ana@example.com"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + p}},
				map[string]any{"type": "file", "file": map[string]any{"file_data": p}}}}}}
			in := e.Inspect(body, EndpointChat)
			if in.Art9 || !reflect.DeepEqual(in.PII, map[string]int{TypeEmail: 1}) {
				t.Errorf("image %d, %s: %.2f %v %v", seed, name, in.Art9Score, in.Art9Categories, in.PII)
			}
			if u := WorstCase(body, EndpointChat); u.InputTokens > 3*mediaTokens {
				t.Errorf("image %d, %s: counted as %d tokens", seed, name, u.InputTokens)
			}
		}
	}
	// A column of values is no file, even if its lines have the same length.
	column := "data:image/png;base64," + strings.Repeat("12345678Z\n", 100)
	if in := e.Inspect(chatBody(column), EndpointChat); in.PII[TypeDNI] != 100 {
		t.Errorf("a column of values: %v", in.PII)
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
	for _, s := range []string{`\nana@example.com`, `\\n12345678Z`, `%0Aana%40example.com`, `%2541na@example.com`, `612\u00a0345&nbsp;678`, `\u0041na@example.com%`, `&fjlig;@example.com`, `?a=4111+1111+1111+1111&b=\u002b34+612+345+678`, `%12345678Z\`, `\ud83d\u0031`} {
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
		fs, levels, _ := new(decoder).detect(s)
		for _, x := range fs {
			if x.Start < last || x.End <= x.Start || x.End > len(s) {
				t.Fatalf("bad offsets %+v in %q", x, s)
			}
			last = x.End
		}
		if levels > maxEscapes {
			t.Fatalf("%d levels in %q", levels, s)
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

// Spreadsheets on Windows save CSV files in Latin-1, and browsers there send them as "application/vnd.ms-excel".
func TestLatin1FilesAreRead(t *testing.T) {
	e := engine(t, nil)
	csv := "Nombre;DNI;Correo\r\nJos\xe9 Mu\xf1oz;12345678Z;ana@example.com\r\n" + strings.Repeat("Mar\xeda P\xe9rez;;\r\n", 20)
	want := strings.NewReplacer("12345678Z", "[PII:ES_DNI_1]", "ana@example.com", "[PII:EMAIL_1]").Replace(csv)
	for _, prefix := range []string{"data:application/vnd.ms-excel;base64,", "data:text/csv;base64,", ""} {
		in := e.Inspect(map[string]any{"file": map[string]any{"file_data": prefix + b64(csv)}}, EndpointChat)
		got, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(in.Redacted["file"].(map[string]any)["file_data"].(string), prefix))
		if err != nil || string(got) != want {
			t.Errorf("%q: %v %.80q", prefix, err, got)
		}
		in = e.Inspect(map[string]any{"file": map[string]any{"file_data": prefix + b64("El paciente tiene c\xe1ncer de pulm\xf3n"+strings.Repeat(" ", 300))}}, EndpointChat)
		if !in.Art9 {
			t.Errorf("%q: Art. 9 score %.2f", prefix, in.Art9Score)
		}
		// A broken character does not make a UTF-8 text unreadable.
		if in = e.Inspect(map[string]any{"file": map[string]any{"file_data": prefix + b64("El paciente tiene cáncer de pulmón \xff"+strings.Repeat(" ", 300))}}, EndpointChat); !in.Art9 {
			t.Errorf("%q: Art. 9 score %.2f", prefix, in.Art9Score)
		}
	}
}

// An image inside a text, as in Markdown or in the JSON result of a tool, is still no text. What is around it is.
func TestImagesInsideATextAreNotReadAsText(t *testing.T) {
	e := engine(t, nil)
	raw := make([]byte, 1<<20)
	for seed := range int64(12) {
		rand.New(rand.NewSource(seed)).Read(raw)
		copy(raw, "\x89PNG\r\n\x1a\n\x00\x00")
		uri := "data:image/png;base64," + b64(string(raw))
		tool := string(oai.Encode(map[string]any{"by": "ana@example.com", "shot": uri, "to": "12345678Z\n"}))
		for name, s := range map[string]string{
			"Markdown":       "From ana@example.com: ![shot](" + uri + ") and ![shot](" + uri + ") for 12345678Z",
			"tool result":    tool,
			"nested":         string(oai.Encode(map[string]any{"text": tool})),
			"slashes in PHP": strings.ReplaceAll(tool, "/", `\/`),
		} {
			in := e.Inspect(chatBody(s), EndpointChat)
			got := in.Redacted["messages"].([]any)[0].(map[string]any)["content"].(string)
			want := strings.NewReplacer("ana@example.com", "[PII:EMAIL_1]", "12345678Z", "[PII:ES_DNI_1]").Replace(s)
			if in.Art9 || got != want || !reflect.DeepEqual(in.PII, map[string]int{TypeEmail: 1, TypeDNI: 1}) {
				t.Errorf("image %d, %s: Art. 9 score %.2f %v, PII %v", seed, name, in.Art9Score, in.Art9Categories, in.PII)
			}
		}
	}
	// Text stays text, whatever its label says.
	for _, s := range []string{"![x](data:image/png;base64," + strings.Repeat("abcd", 100) + ") 12345678Z", "![x](data:image/png;base64,12345678Z)"} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.PII[TypeDNI] != 1 {
			t.Errorf("%.60s: %v", s, in.PII)
		}
	}
}

// Notepad and PowerShell write UTF-16, with and without a byte order mark.
func TestUTF16FilesAreRead(t *testing.T) {
	e := engine(t, nil)
	wide := func(s string, bigEndian bool) string {
		var b []byte
		for _, u := range utf16.Encode([]rune(s)) {
			if bigEndian {
				b = append(b, byte(u>>8), byte(u))
			} else {
				b = append(b, byte(u), byte(u>>8))
			}
		}
		return string(b)
	}
	const text = "José Muñoz 😀;12345678Z;ana@example.com;€\r\n"
	for _, big := range []bool{false, true} {
		for _, bom := range []string{"", "\ufeff"} {
			for _, prefix := range []string{"data:application/vnd.ms-excel;base64,", "data:text/plain;base64,", ""} {
				read := func(s string) (*Inspection, string) {
					in := e.Inspect(map[string]any{"file": map[string]any{"file_data": prefix + b64(wide(bom+s, big))}}, EndpointChat)
					raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(in.Redacted["file"].(map[string]any)["file_data"].(string), prefix))
					return in, string(raw)
				}
				want := wide(bom+strings.NewReplacer("12345678Z", "[PII:ES_DNI_1]", "ana@example.com", "[PII:EMAIL_1]").Replace(text), big)
				if _, got := read(text); got != want {
					t.Errorf("big endian %v, mark %q, %q: %q", big, bom, prefix, got)
				}
				if in, _ := read("El paciente tiene cáncer de pulmón"); !in.Art9 {
					t.Errorf("big endian %v, mark %q, %q: Art. 9 score %.2f", big, bom, prefix, in.Art9Score)
				}
			}
		}
	}
}
