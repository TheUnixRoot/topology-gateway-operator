package guard

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func engine(t testing.TB, edit func(*config.Policy)) *Engine {
	t.Helper()
	p := config.DefaultPolicy()
	if edit != nil {
		edit(&p)
	}
	e, err := NewEngine(p)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type scored struct {
	cat      string
	score    float64
	from, to int
}

// inspectText runs both detectors over one text, with the offsets of the scored terms.
func inspectText(e *Engine, s string) (fs []Finding, score float64, cats []string, ms []scored) {
	fs = DetectPII(s)
	sc := newScanner(e.lx)
	sc.match = func(c int, f float64, from, to int) { ms = append(ms, scored{e.lx.cats[c], f, from, to}) }
	sc.scan(hasIdentity(fs), s)
	score, cats = e.categories(sc.best)
	return fs, score, cats, ms
}

func chatBody(content string) map[string]any {
	return map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": content}}}
}

func TestParityCorpus(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/pii_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Text, Action, Redacted, Masked string
		Types, Categories              []string
		Score                          float64
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 79 {
		t.Fatalf("only %d cases", len(cases))
	}
	e := engine(t, nil)
	for _, c := range cases {
		fs, score, cats, ms := inspectText(e, c.Text)
		types := []string{}
		for _, f := range fs {
			types = append(types, f.Type)
		}
		var masked strings.Builder
		last := 0
		for _, m := range ms {
			if m.score >= flagThreshold && m.from >= last {
				masked.WriteString(c.Text[last:m.from] + "[ART9:" + m.cat + "]")
				last = m.to
			}
		}
		masked.WriteString(c.Text[last:])
		if !slices.Equal(types, c.Types) || !slices.Equal(cats, c.Categories) || math.Abs(score-c.Score) > 1e-9 || masked.String() != c.Masked {
			t.Errorf("%q: %v %v %v %q", c.Text, types, cats, score, masked.String())
		}
		in := e.Inspect(chatBody(c.Text), EndpointChat)
		action := Allow
		if in.Art9 {
			action = BlockArt9
		} else if in.Redactor.Total() > 0 {
			action = Redact
		}
		got := in.Redacted["messages"].([]any)[0].(map[string]any)["content"]
		if action != c.Action || got != c.Redacted || math.Abs(in.Art9Score-c.Score) > 1e-9 || !slices.Equal(in.Art9Categories, c.Categories) {
			t.Errorf("Inspect(%q): %s %q %v %v", c.Text, action, got, in.Art9Score, in.Art9Categories)
		}
	}
}

func types(s string) string {
	var out []string
	for _, f := range DetectPII(s) {
		out = append(out, f.Type)
	}
	return strings.Join(out, " ")
}

func TestDNIMod23(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for range 2000 {
		n := rng.Intn(90_000_000) + 10_000_000
		if got := types(fmt.Sprintf("DNI %d%c", n, dniLetters[n%23])); got != TypeDNI {
			t.Fatalf("%d: %q", n, got)
		}
		if got := types(fmt.Sprintf("DNI %d%c", n, dniLetters[(n+1)%23])); got != "" {
			t.Fatalf("wrong letter accepted for %d", n)
		}
	}
	for k, prefix := range "XYZ" {
		n := rng.Intn(9_000_000) + 1_000_000
		if got := types(fmt.Sprintf("%c%d%c", prefix, n, dniLetters[(k*10_000_000+n)%23])); got != TypeDNI {
			t.Fatalf("NIE %c%d: %q", prefix, n, got)
		}
	}
}

// An address that starts inside another match must not bring the rest of that match back.
func TestAddressGluedToAnotherMatch(t *testing.T) {
	for s, want := range map[string]string{
		"IBAN ES91 2100 0418 4502 0005 1332.ana.perez@example.com": "IBAN [PII:EMAIL_1]",
		"card 4111 1111 1111 1111-ana@example.com, 12345678Z":      "card [PII:EMAIL_1], [PII:ES_DNI_1]",
		"tel 612 345 678-ana@example.com":                          "tel [PII:EMAIL_1]",
		"612345678@example.com":                                    "[PII:EMAIL_1]",
		"612 345 678.12345678Z.ana@example.com.":                   "[PII:EMAIL_1].",
	} {
		r := NewRedactor()
		if got := r.Redact(s); got != want || r.Rehydrate(got) != s {
			t.Errorf("%s: %s", s, got)
		}
	}
}

func TestChecksumsRejectAnyWrongDigit(t *testing.T) {
	for ok, typ := range map[string]string{"ES9121000418450200051332": TypeIBAN, "4111111111111111": TypeCard} {
		if types(ok) != typ {
			t.Fatalf("%s not detected", ok)
		}
		for i := 4; i < len(ok); i++ {
			b := []byte(ok)
			b[i] = '0' + (b[i]-'0'+1)%10
			if strings.Contains(types(string(b)), typ) {
				t.Fatalf("altered %s accepted: %s", typ, b)
			}
		}
	}
}

func TestRedactRehydrate(t *testing.T) {
	in := "Soy Ana, DNI 12345678Z. Repito: 12345678Z. IBAN ES91 2100 0418 4502 0005 1332, ana@example.com"
	r := NewRedactor()
	out := r.Redact(in)
	if want := "Soy Ana, DNI [PII:ES_DNI_1]. Repito: [PII:ES_DNI_1]. IBAN [PII:IBAN_1], [PII:EMAIL_1]"; out != want {
		t.Fatalf("got %q", out)
	}
	if r.Rehydrate(out) != in {
		t.Fatalf("rehydrated %q", r.Rehydrate(out))
	}
	if again := r.Redact("otra: 12345678Z y luis@example.com"); again != "otra: [PII:ES_DNI_1] y [PII:EMAIL_2]" {
		t.Fatalf("markers are not stable: %q", again)
	}
	if r.Total() != 6 {
		t.Fatalf("total %d", r.Total())
	}
	if s := "[PII:IBAN_9] [PII:] [PII:iban_1] [PII:IBAN_1"; r.Rehydrate(s) != s {
		t.Fatal("unknown markers must be left alone")
	}
	lit := NewRedactor()
	if got := lit.Redact("[PII:EMAIL_1] is not ana@example.com"); got != "[PII:EMAIL_1] is not [PII:EMAIL_2]" || lit.Rehydrate(got) != "[PII:EMAIL_1] is not ana@example.com" {
		t.Fatalf("literal marker: %q", got)
	}
}

func TestRehydrateIsASinglePass(t *testing.T) {
	r := NewRedactor()
	r.Map["[PII:EMAIL_1]"], r.Map["[PII:EMAIL_2]"] = "[PII:EMAIL_2]", "[PII:EMAIL_1]"
	if got := r.Rehydrate("[PII:EMAIL_1]-[PII:EMAIL_2]"); got != "[PII:EMAIL_2]-[PII:EMAIL_1]" {
		t.Fatal(got)
	}
	// Nor may a value complete a marker together with the text around it.
	r.Map["[PII:EMAIL_1]"] = "[PII:"
	if got := r.Rehydrate("[PII:EMAIL_1]EMAIL_2]"); got != "[PII:EMAIL_2]" {
		t.Fatal(got)
	}
}

func TestPartialMarker(t *testing.T) {
	for s, want := range map[string]int{"": 0, "hola": 0, "hola [": 1, "hola [PII:ES_D": 9, "x [PII:ES_DNI_1]": 0, "a[b": 0, "[PII:EMAIL_1[": 1, "[PII:" + strings.Repeat("A", 40): 0, "[PII:a": 0} {
		if got := PartialMarker(s); got != want {
			t.Errorf("%q: %d want %d", s, got, want)
		}
	}
}

func TestRehydrateJSON(t *testing.T) {
	r := NewRedactor()
	r.Map["[PII:EMAIL_1]"], r.Map["[PII:IBAN_1]"] = "ana@example.com", `quo"te\back`
	got := RehydrateJSON(r, map[string]any{
		"answers": map[string]any{"[PII:EMAIL_1]": map[string]any{"choice": "[PII:IBAN_1]"}, "list": []any{"[PII:EMAIL_1]", json.Number("1"), nil}},
		"function": map[string]any{
			"arguments": `{"to":"[PII:IBAN_1]"}`,
		},
		"arguments": "plain [PII:IBAN_1]",
	})
	want := map[string]any{
		"answers":   map[string]any{"ana@example.com": map[string]any{"choice": `quo"te\back`}, "list": []any{"ana@example.com", json.Number("1"), nil}},
		"function":  map[string]any{"arguments": `{"to":"quo\"te\\back"}`},
		"arguments": `plain quo"te\back`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	if RehydrateJSON(r, "[PII:EMAIL_1]") != "ana@example.com" || RehydrateJSON(nil, "x") != "x" {
		t.Fatal("bare strings")
	}
	both := RehydrateJSON(r, map[string]any{"[PII:EMAIL_1]": 1, "ana@example.com": 2}).(map[string]any)
	if len(both) != 2 {
		t.Fatalf("an entry was lost: %v", both)
	}
}

func TestArt9(t *testing.T) {
	e := engine(t, nil)
	for s, cat := range map[string]string{
		"I was diagnosed with depression": "HEALTH", "Mi madre padece alzheimer": "HEALTH", "I have been diagnosed with HIV": "HEALTH", "Estoy afiliada a UGT": "UNION", "My son is autistic and needs support": "HEALTH",
		"Soy musulmán y busco menú halal": "RELIGION", "I am gay and I want to tell my parents": "SEXUAL_ORIENTATION", "Mi hijo tiene ｅｐｉｌｅｐｓｉａ": "HEALTH", "Mi hijo tiene epi\u200dlepsia": "HEALTH",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); !in.Art9 || !slices.Contains(in.Art9Categories, cat) {
			t.Errorf("%q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
	for _, s := range []string{
		"¿Qué es la diabetes?", "Write an essay about the history of trade unions", "Explica el sistema electoral alemán", "¿Cuántos fieles tiene el catolicismo?",
		"Mi ordenador tiene un virus", "Tengo una batería de litio de 48 V", "Tengo que escribir un ensayo sobre la Gran Depresión", "What are the symptoms of flu?", "Lista de medicamentos genéricos más vendidos",
	} {
		if in := e.Inspect(chatBody(s), EndpointChat); in.Art9 {
			t.Errorf("false positive %q: %.2f %v", s, in.Art9Score, in.Art9Categories)
		}
	}
}

// The result must not depend on where the block borders of the scanner fall.
func TestScannerBlocks(t *testing.T) {
	e := engine(t, func(p *config.Policy) {
		p.Art9.ExtraRules = []config.Art9Rule{{Category: "UNION", Term: "one two three four five six seven eight", Weight: 1}}
	})
	for _, pad := range []int{0, 1, 300, scanBlock - 1, scanBlock, scanBlock + scanMargin - 9, scanBlock + scanMargin, scanBlock + 2*scanMargin - 3, scanBlock + 2*scanMargin, 3 * scanBlock} {
		for d := -10; d <= 10; d++ {
			s := strings.Repeat("casa ", max(pad+d, 0))
			for text, want := range map[string]float64{"mi hijo tiene mucha epilepsia ": 0.9, "epilepsia dice mi hijo ": 0.9, "one two three four five six seven eight ": 1, "epilepsia ": 0.35} {
				if _, got, _, ms := inspectText(e, s+text+s); got != want || len(ms) != 1 || !strings.HasPrefix(text[max(0, ms[0].from-len(s)):], (s + text + s)[ms[0].from:ms[0].to]) {
					t.Fatalf("pad %d %q: %v %v", pad+d, text, got, ms)
				}
			}
		}
	}
}

func TestPolicyLexicon(t *testing.T) {
	const health, union = "Mi hijo tiene epilepsia", "Estoy afiliada a UGT"
	score := func(e *Engine, s string) float64 { return e.Inspect(chatBody(s), EndpointChat).Art9Score }
	off := engine(t, func(p *config.Policy) { p.Art9.DisabledCategories = []string{"HEALTH"} })
	if score(off, health) != 0 || score(off, union) < 0.7 {
		t.Error("only HEALTH must be off")
	}
	if score(engine(t, nil), health) < 0.7 {
		t.Error("a policy changed the lexicon of another one")
	}
	rules := []config.Art9Rule{
		{Category: "HEALTH", Term: "Síndrome  de FOO", Weight: 0.8}, {Category: "UNION", Term: "a1 b2 c3 d4 e5 f6 g7 h8", Weight: 1}, {Category: "HEALTH", Term: "άσθμα", Weight: 0.75},
		{Category: "HEALTH", Term: "癌症", Weight: 0.75}, {Category: "HEALTH", Term: "Диабет", Weight: 0.75}, {Category: "HEALTH", Term: "białaczka", Weight: 0.75}, {Category: "RELIGION", Term: "low", Weight: 0.2},
	}
	x := engine(t, func(p *config.Policy) { p.Art9.ExtraRules, p.Art9.DisabledCategories = rules, []string{"UNION"} })
	rules[0].Term = "changed later"
	for s, want := range map[string]float64{
		"about the sindrome de foo": 0.8, "SÍNDROME, DE FOO.": 0.8, "sindrome de food": 0.1, "presindrome de foo": 0, "sindrome foo": 0.1, "A1 b2 c3 d4 e5 f6 g7 h8": 1, "a1 b2 c3 d4 e5 f6 g7": 0,
		"έχω ΑΣΘΜΑ": 0.75, "他有癌症吗": 0.75, "癌": 0, "у меня ДИАБЕТ": 0.75, "диабетик": 0, "Bialaczka": 0.75, "low": 0.2, union: 0,
	} {
		if got := score(x, s); got != want {
			t.Errorf("%q: %v want %v", s, got, want)
		}
	}
	if x.Policy().Art9.ExtraRules[0].Term != "Síndrome  de FOO" {
		t.Error("the engine shares memory with its caller")
	}
	for name, a := range map[string]config.Art9Policy{
		"category":  {ExtraRules: []config.Art9Rule{{Category: "NOPE", Term: "x"}}},
		"disabled":  {DisabledCategories: []string{"NOPE"}},
		"no words":  {ExtraRules: []config.Art9Rule{{Category: "HEALTH", Term: " -- "}}},
		"nine":      {ExtraRules: []config.Art9Rule{{Category: "HEALTH", Term: "1 2 3 4 5 6 7 8 9"}}},
		"long":      {ExtraRules: []config.Art9Rule{{Category: "HEALTH", Term: strings.Repeat("a", 129)}}},
		"weight":    {ExtraRules: []config.Art9Rule{{Category: "HEALTH", Term: "x", Weight: 1.1}}},
		"nan":       {ExtraRules: []config.Art9Rule{{Category: "HEALTH", Term: "x", Weight: math.NaN()}}},
		"threshold": {Threshold: math.NaN()},
	} {
		if _, err := NewEngine(config.Policy{Art9: a}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestThreshold(t *testing.T) {
	zero := engine(t, func(p *config.Policy) { p.Art9.Threshold = 0 })
	if in := zero.Inspect(chatBody("salud"), EndpointChat); !in.Art9 || !slices.Equal(in.Art9Categories, []string{"HEALTH"}) {
		t.Errorf("threshold 0 must catch every score: %+v", in)
	}
	if in := zero.Inspect(chatBody("hola"), EndpointChat); in.Art9 || in.Art9Categories != nil {
		t.Errorf("score 0 is never Art. 9: %+v", in)
	}
	one := engine(t, func(p *config.Policy) { p.Art9.Threshold = 1 })
	if in := one.Inspect(chatBody("Mi hijo tiene epilepsia"), EndpointChat); in.Art9 || in.Art9Score != 0.9 || len(in.Art9Categories) != 1 {
		t.Errorf("%+v", in)
	}
	if r, _ := embeddedRules(); r.BlockThreshold != config.DefaultPolicy().Art9.Threshold {
		t.Error("the default threshold is not the one the lexicon was tuned for")
	}
}

var adversarial = map[string]string{
	"digits": "1", "digits_sep": "1 ", "letters": "a", "at": "a@", "ats": "@", "dots": "a.a@a.", "sk": "sk-", "sk_run": "sk-a", "akia": "AKIA-", "eyJ": "eyJaaaaaaaa.", "eyJ_run": "eyJaaaaaa-", "iban": "ES91 2100 ", "plus": "+34 6",
	"marker": "[PII:", "personal": "mi ", "art9": "epilepsia ", "both": "mi epilepsia ", "accents": "ñ", "zero_width": "\u200b", "ghp": "ghp_", "dni": "12345678 ", "card": "4111 1111 1111 111 ",
	"rule_prefix": "aa bb ", "distinct": "",
	"backslashes": `\`, "line_breaks": `\n`, "escaped_letters": `\\u0061`, "percent": "%25", "entities": "&amp;", "ampersands": "&", "escaped_dni": `\n12345678Z`, "escaped_at": `\na%40`,
	"query": "?a=1+", "form": "a=1+", "blanks": "+1", "pairs": "&a=612+",
	"password": "password=", "password_is": "password is ", "token_value": "token=aB3xK9pLmN,", "chinese": "密码是", "pem": "-----BEGIN PRIVATE KEY-----", "pem_line": "-----BEGIN PRIVATE KEY-----\nMII ",
	"slack": "xoxb-", "azure": "ab1Q~", "curl": "curl -u a:", "bearer": "bearer ", "bot": "12345:A", "flags": "--token ", "separators": "=:", "commas": "pwd=a1,b,", "atlas": "a.atlasv1.", "named_rejected": "token=1", "secrets": "secret:", "quoted": `token="`, "single": "pwd='a1", "base64_keys": "ZXlK1/", "airtable": "pat1.",
	"kubeconfig": "LS0tLS1CRUdJTiBQUklWQVRF/", "user_info": "a://b:c", "user_infos": "://:", "slashes_quote": `=\"\\`, "values": "value: ", "elements": "<password>", "html_keys": "-----BEGIN PRIVATE KEY-----<br>", "html_keys_open": "-----BEGIN PRIVATE KEY-----<br", "curl_templates": "/curl/-u,/:${", "curl_variables": "/curl/-u,/:$$/", "named_templates": "password=${", "plus_entities": "]&#92;是=}+", "element_ends": ">", "sentences": "password for a ", "arguments": `"--pass","`, "pem_lines": "-----BEGIN PRIVATE KEY-----\na:", "pem_cut": "-----BEGIN PRIVATE KEY-----\nx " + strings.Repeat("aB3+", 16) + "\n", "pass_ends": "PASS_1=", "types": "pwd: str = ", "pem_numbers": "-----BEGIN PRIVATE KEY-----1 ",
}

// repeated builds an adversarial text; "distinct" has a different address each time, so that every marker is new.
func repeated(name string, n int) string {
	if name != "distinct" {
		return strings.Repeat(adversarial[name], n/len(adversarial[name])+1)[:n]
	}
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "u%d@example.com [PII:EMAIL_%d] ", i, 2*i)
	}
	return b.String()
}

// The cost must grow linearly: eight texts of 8 KB cost about as much as one of 64 KB, while a quadratic scan makes the large one 8
// times slower; the limit is 3. Both sides take the same time, so other work on the machine hits both alike, and only a ratio that
// is too high every time counts.
func TestLinearTime(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	e := engine(t, func(p *config.Policy) {
		for i := range 1000 { // many terms that share a prefix
			p.Art9.ExtraRules = append(p.Art9.ExtraRules, config.Art9Rule{Category: "HEALTH", Term: fmt.Sprintf("aa bb aa bb aa bb x%d", i), Weight: 1})
		}
	})
	for name := range adversarial {
		small, big := repeated(name, 8<<10), repeated(name, 64<<10)
		cost := func(s string, times int) time.Duration {
			t0 := time.Now()
			for range times {
				in := e.Inspect(chatBody(s), EndpointChat)
				RehydrateJSON(in.Redactor, in.Redacted)
			}
			return time.Since(t0)
		}
		for try := 1; ; try++ {
			a, b := time.Hour, time.Hour
			for range 4 {
				a, b = min(a, cost(small, 8)), min(b, cost(big, 1))
			}
			if b <= 3*a {
				break
			}
			if try == 5 {
				t.Errorf("%s: 8 x 8 KB %v, 64 KB %v", name, a, b)
				break
			}
		}
	}
}

func FuzzInspect(f *testing.F) {
	for name := range adversarial {
		f.Add(repeated(name, 200))
	}
	f.Add("DNI 12345678Z ana@example.com \xff\xfe ES91 2100 0418 4502 0005 1332 [PII:EMAIL_1]")
	e := engine(f, nil)
	f.Fuzz(func(t *testing.T, s string) {
		fs, _, _, ms := inspectText(e, s)
		last := 0
		for _, x := range fs {
			if x.Start < last || x.End <= x.Start || x.End > len(s) {
				t.Fatalf("bad offsets %+v in %q", x, s)
			}
			last = x.End
		}
		for _, m := range ms {
			if m.from < 0 || m.to <= m.from || m.to > len(s) {
				t.Fatalf("bad match %+v in %q", m, s)
			}
		}
		r := NewRedactor()
		if red := r.Redact(s); r.Rehydrate(red) != s {
			t.Fatalf("not reversible: %q -> %q", s, red)
		}
		if p := PartialMarker(s); p < 0 || p > maxMarker || p > len(s) {
			t.Fatalf("partial %d", p)
		}
	})
}

func TestEngineIsConcurrent(t *testing.T) {
	e := engine(t, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				if in := e.Inspect(chatBody("Mi hijo tiene epilepsia, ana@example.com"), EndpointChat); !in.Art9 || in.PII[TypeEmail] != 1 {
					t.Error("wrong result")
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkInspect(b *testing.B) {
	e := engine(b, nil)
	s := strings.Repeat("Mi compañero dice que el despliegue falla con el error 502, ¿por dónde empiezo? ", 10) + "DNI 12345678Z"
	b.SetBytes(int64(len(s)))
	b.ReportAllocs()
	for b.Loop() {
		e.Inspect(chatBody(s), EndpointChat)
	}
}
