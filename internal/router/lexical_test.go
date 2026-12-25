package router

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func TestWords(t *testing.T) {
	for in, want := range map[string]string{
		"Fosforilación  OXIDATIVA":    "fosforilacion oxidativa",
		"e\u0301cole":                 "ecole",
		"C++, C#; a+b C++11":          "c++ c# a b c 11",
		"node.js snake_case co-op":    "node js snake case co op",
		"mail [PII:EMAIL_1] please":   "mail please",
		"[PII:EMAIL_1 unterminated":   "pii email 1 unterminated",
		"Straße ŁÓDŹ Søren":           "strasse lodz soren",
		"量子力学 test":                   "量 子 力 学 test",
		"ＦＵＬＬ ﬁne":                    "full fine",
		"\xff\xfe bad \x00 bytes\xc3": "bad bytes",
		"soft\u00adhyphen":            "softhyphen",
		"ПРИВЕТ ёлка":                 "привет елка",
		"# + 5#":                      "5#",
		"":                            "",
	} {
		if got := strings.Join(words(in), " "); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func FuzzWords(f *testing.F) {
	f.Add("C++ [PII:X_1] é 量\xff")
	f.Add(strings.Repeat("é", lexicalHead))
	f.Fuzz(func(t *testing.T, s string) {
		for _, w := range words(s) {
			if w == "" || strings.ContainsAny(w, " \n[]") {
				t.Fatalf("word %q", w)
			}
		}
		if n := normalize(s); !utf8.ValidString(n) || utf8.RuneCountInString(n) > maxEmbedUnits || normalize(n) != n && !strings.ContainsAny(s, "\u0130") {
			t.Fatalf("normalize is not idempotent or bounded")
		}
	})
}

func TestNormalize(t *testing.T) {
	if got := normalize("  Hello\n\n\tWORLD \x00 é "); got != "hello world é" {
		t.Fatalf("%q", got)
	}
	if n := len(normalize(strings.Repeat("a", 1<<20))); n != maxEmbedUnits {
		t.Fatalf("%d", n)
	}
	if n := utf8.RuneCountInString(normalize(strings.Repeat("量", 1<<16))); n != maxEmbedUnits/3 {
		t.Fatalf("%d", n)
	}
}

func TestLexicalRouting(t *testing.T) {
	r := New(testConfig(), nil, nil, Options{})
	for _, c := range []struct {
		text, domain, sub, secondary string
		score, margin                float64
	}{
		{"Review my GOLANG change", "software", "", "", 0.5, 0.5},
		{"open a pull request", "software", "", "", 0.6, 0.6},
		{"pull the request", "general", "", "", 0, 0},
		{"golangish invoices", "general", "", "", 0, 0}, // whole words only
		{"polish my resume", "writing", "", "", 0.5, 0.5},
		{"I write C++ code", "software", "", "", 0.5, 0.5},
		{"the letter c", "general", "", "", 0, 0},
		{"software", "software", "", "", 0.5, 0.5},              // the name of the domain
		{"grpc", "software", "backend", "", 0.5, 0.5},           // subdomain keywords lead to the domain
		{"golang frontend", "software", "frontend", "", .5, .5}, // name of the subdomain
		{"grpc or css", "software", "", "", 2. / 3, 2. / 3},     // two subdomains alike: none
		{"golang golang golang", "software", "", "", 0.5, 0.5},  // distinct keywords count, repetitions do not
		{"an invoice for a poem", "finance", "", "writing", 0.5, 0},
		{"write a poem about golang and css", "software", "frontend", "", 2. / 3, 2./3 - 0.5},
		{"contact [PII:EMAIL_1]", "general", "", "", 0, 0},
		{"", "general", "", "", 0, 0},
	} {
		d := r.Route(context.Background(), Query{Text: c.text})
		if d.Domain != c.domain || d.Subdomain != c.sub || d.Secondary != c.secondary || d.Hybrid != (c.secondary != "") ||
			!near(d.Score, c.score) || !near(d.Margin, c.margin) || d.Matched != (c.score > 0) {
			t.Errorf("%q: %+v", c.text, d)
		}
		if d.Mode != ModeLexical || d.Fallback != FallbackNoBackend || d.Cache != CacheBypass || d.Vector != nil {
			t.Errorf("%q: %+v", c.text, d)
		}
	}
}

func TestLexicalTieIsIndependentOfOrder(t *testing.T) {
	c := config.Default()
	c.Routing.HybridMargin = 0
	for _, n := range []string{"zeta", "beta", "alpha", "gamma"} {
		c.Domains = append(c.Domains, config.Domain{Name: n, Keywords: []string{"shared"}})
	}
	for range 4 {
		c.Domains = append(c.Domains[1:], c.Domains[0])
		cfg := c
		cfg.Domains = slices.Clone(c.Domains)
		if d := New(&cfg, nil, nil, Options{}).Route(context.Background(), Query{Text: "shared"}); d.Domain != "alpha" || d.Hybrid {
			t.Fatalf("%+v", d)
		}
	}
}

func TestLexicalByConfiguration(t *testing.T) {
	c := testConfig()
	c.Routing.Mode = config.RoutingLexical
	emb := &fakeEmbedder{model: "m", dims: 8}
	r := New(c, emb, nil, Options{})
	mustWarm(t, r)
	if d := r.Route(context.Background(), Query{Text: "golang"}); d.Domain != "software" || d.Fallback != "" || emb.count() != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestDefaultDomainNameIsNotAKeyword(t *testing.T) {
	c := testConfig()
	c.Domains = append(c.Domains, config.Domain{Name: "general", Keywords: []string{"smalltalk"}})
	r := New(c, nil, nil, Options{})
	if d := r.Route(context.Background(), Query{Text: "in general, golang"}); d.Domain != "software" || d.Hybrid {
		t.Fatalf("%+v", d)
	}
	if d := r.Route(context.Background(), Query{Text: "smalltalk"}); d.Domain != "general" || !d.Matched {
		t.Fatalf("%+v", d)
	}
}

func TestQuestionAfterLongPaste(t *testing.T) {
	r := New(testConfig(), nil, nil, Options{})
	text := strings.Repeat("lorem ipsum é ", 100_000) + "write a poem about it"
	if d := r.Route(context.Background(), Query{Text: text}); d.Domain != "writing" {
		t.Fatalf("%+v", d)
	}
}

func bigLexicon() (*Router, string) {
	c := config.Default()
	for i := range 100 {
		d := config.Domain{Name: fmt.Sprintf("domain-%d", i)}
		for j := range 50 {
			k := fmt.Sprintf("term%dx%d", i, j)
			if j%3 == 0 {
				k = fmt.Sprintf("common phrase %d number %d", i, j)
			}
			d.Keywords = append(d.Keywords, k)
		}
		c.Domains = append(c.Domains, d)
	}
	return New(&c, nil, nil, Options{}),
		strings.Repeat("please explain the common phrase and término number of things ", 30) + "term42x7 and common phrase 42 number 9"
}

func TestLexicalIsSubMillisecond(t *testing.T) {
	r, text := bigLexicon()
	best := time.Hour // the minimum is not affected by a busy machine
	for range 200 {
		start := time.Now()
		d := r.Route(context.Background(), Query{Text: text})
		best = min(best, time.Since(start))
		if d.Domain != "domain-42" {
			t.Fatalf("%+v", d)
		}
	}
	if best > time.Millisecond {
		t.Fatalf("%v", best)
	}
	t.Log(best)
}

func BenchmarkLexical(b *testing.B) {
	r, text := bigLexicon()
	for b.Loop() {
		r.Route(context.Background(), Query{Text: text})
	}
}

func BenchmarkSemanticCached4096(b *testing.B) {
	c := config.Default()
	for i := range 100 {
		c.Domains = append(c.Domains, config.Domain{Name: fmt.Sprint("d", i), Description: fmt.Sprint("description ", i)})
	}
	r := New(&c, &fakeEmbedder{model: "m", dims: 4096}, nil, Options{})
	mustWarm(b, r)
	for b.Loop() {
		r.Route(context.Background(), Query{Text: "description 7"})
	}
}
