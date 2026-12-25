package cards

import (
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// mk builds a normalised card; the options change it.
func mk(name string, opts ...func(*config.Card)) config.Card {
	c := config.Card{Name: name, Domains: []string{"*"}, Trigger: config.TriggerAlways, Slot: config.SlotSystemSuffix, Priority: 100, MaxTokens: 350,
		MinScore: 0.72, Content: "content of " + name}
	for _, o := range opts {
		o(&c)
	}
	return c
}

func slot(s string) func(*config.Card) { return func(c *config.Card) { c.Slot = s } }
func prio(p int) func(*config.Card)    { return func(c *config.Card) { c.Priority = p } }
func content(s string, max int) func(*config.Card) {
	return func(c *config.Card) { c.Content, c.MaxTokens = s, max }
}
func trigger(mode string, kw ...string) func(*config.Card) {
	return func(c *config.Card) { c.Trigger, c.Keywords = mode, kw }
}

func score(m map[string]float64) func(string) (float64, bool) {
	return func(n string) (float64, bool) { v, ok := m[n]; return v, ok }
}

func reasons(s Selection) map[string]string {
	out := map[string]string{}
	for _, c := range s.Cards {
		out[c.Name] = c.Reason
	}
	return out
}

func TestTriggers(t *testing.T) {
	e := New([]config.Card{
		mk("always"),
		mk("keyword", trigger(config.TriggerKeyword, "Migración", "rate limit")),
		mk("semantic", trigger(config.TriggerSemantic)),
		mk("hybrid", trigger(config.TriggerHybrid, "deadlock")),
	}, 1200)
	cases := []struct {
		name, text string
		score      func(string) (float64, bool)
		want       map[string]string
	}{
		{"nothing fires", "hello", nil, map[string]string{"always": "always"}},
		{"empty text", "", nil, map[string]string{"always": "always"}},
		{"keyword without accents, other case", "LA MIGRACION", nil, map[string]string{"always": "always", "keyword": "keyword"}},
		{"phrase across a line break", "the Rate\n limit header", nil, map[string]string{"always": "always", "keyword": "keyword"}},
		{"not a whole word", "migraciones, rate limits, deadlocks", nil, map[string]string{"always": "always"}},
		{"hybrid by keyword, no vector", "a deadlock", nil, map[string]string{"always": "always", "hybrid": "keyword"}},
		{"keyword wins over semantic in hybrid", "a deadlock", score(map[string]float64{"hybrid": .9}), map[string]string{"always": "always", "hybrid": "keyword"}},
		{"score at the threshold fires", "x", score(map[string]float64{"semantic": .72, "hybrid": .8}), map[string]string{"always": "always", "semantic": "semantic", "hybrid": "semantic"}},
		{"score under the threshold", "x", score(map[string]float64{"semantic": .7199, "hybrid": .1}), map[string]string{"always": "always"}},
		{"a score never fires keyword mode", "x", score(map[string]float64{"keyword": 1}), map[string]string{"always": "always"}},
		{"centroid not ready", "x", func(string) (float64, bool) { return 1, false }, map[string]string{"always": "always"}},
		{"NaN", "x", score(map[string]float64{"semantic": math.NaN()}), map[string]string{"always": "always"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := reasons(e.Select(Context{Domain: "any", Text: c.text, Score: c.score})); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestScopes(t *testing.T) {
	e := New([]config.Card{
		mk("domain", func(c *config.Card) { c.Domains = []string{"infra", "billing"} }),
		mk("sub", func(c *config.Card) { c.Domains, c.Subdomains = []string{"infra"}, []string{"gpu"} }),
		mk("tier", func(c *config.Card) { c.Tiers = []string{"xl", "xxl"} }),
		mk("batch", func(c *config.Card) { c.ExecutionModes = []string{"batch"} }),
		mk("live", func(c *config.Card) { c.ExecutionModes = []string{"live"} }),
		mk("orphan", func(c *config.Card) { c.Domains = nil }),
		mk("empty-domain", func(c *config.Card) { c.Domains = []string{""} }),
	}, 1200)
	cases := []struct {
		name string
		c    Context
		want []string
	}{
		{"zero context", Context{}, []string{"live"}},
		{"domain", Context{Domain: "infra", Mode: "live"}, []string{"domain", "live"}},
		{"secondary domain", Context{Domain: "x", Secondary: "billing"}, []string{"domain", "live"}},
		{"subdomain", Context{Domain: "infra", Subdomain: "gpu"}, []string{"domain", "live", "sub"}},
		{"subdomain of another domain", Context{Domain: "x", Subdomain: "gpu"}, []string{"live"}},
		{"tier", Context{Domain: "x", Tier: "xxl"}, []string{"live", "tier"}},
		{"batch", Context{Domain: "x", Tier: "s", Mode: "batch"}, []string{"batch"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := e.Select(c.c).Names(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestScoreIsOnlyAskedForCardsInScope(t *testing.T) {
	e := New([]config.Card{mk("in", trigger(config.TriggerSemantic)), mk("k", trigger(config.TriggerKeyword, "x")),
		mk("out", trigger(config.TriggerSemantic), func(c *config.Card) { c.Domains = []string{"other"} })}, 100)
	var asked []string
	e.Select(Context{Domain: "d", Text: "t", Score: func(n string) (float64, bool) { asked = append(asked, n); return 0, true }})
	if !reflect.DeepEqual(asked, []string{"in"}) {
		t.Errorf("asked %v", asked)
	}
}

func TestOrder(t *testing.T) {
	in := []config.Card{mk("b", prio(5)), mk("z", prio(-1)), mk("a", prio(5)), mk("p", prio(9), slot(config.SlotSystemPrefix))}
	want := []string{"z", "a", "b", "p"}
	for range 2 {
		if got := New(in, 1200).Select(Context{}).Names(); !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
		in[0], in[3] = in[3], in[0] // the order of the configuration does not matter
		in[1], in[2] = in[2], in[1]
	}
}

func TestCut(t *testing.T) {
	cases := []struct {
		name, in string
		tokens   int
		want     string
	}{
		{"fits", "one two", 2, "one two"},
		{"exact", "12345678", 2, "12345678"},
		{"cut before the broken word", "one two three", 2, "one two"},
		{"cut exactly at a boundary", "one four five", 2, "one four"},
		{"one word over the budget", strings.Repeat("x", 50), 3, strings.Repeat("x", 12)},
		{"multibyte word", strings.Repeat("ñ", 50), 2, strings.Repeat("ñ", 8)},
		{"accent as a combining mark", "aaae\u0301zz", 1, "aaa"},
		{"joined emoji", "ab👩\u200d🔬\u200d🔬 z", 1, "ab"},
		{"skin tone", "abc👍\U0001f3fd!!", 1, "abc"},
		{"line breaks around", "\n\none two\n", 5, "one two"},
		{"inner indentation is kept", "\n  - a\n  - b\n", 9, "  - a\n  - b"},
		{"zero budget", "one", 0, ""},
		{"negative budget", "one", -4, ""},
		{"blank", " \n ", 5, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := cut(trimBlank(c.in), c.tokens)
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func FuzzCut(f *testing.F) {
	f.Add("año 数据库 👩\u200d🔬 text", 2)
	f.Add("e\u0301e\u0301e\u0301e\u0301e\u0301", 1)
	f.Fuzz(func(t *testing.T, s string, n int) {
		n = n&0xff + 1
		got := cut(s, n)
		if oai.EstimateTokens(got) > n {
			t.Fatalf("%d tokens over a budget of %d", oai.EstimateTokens(got), n)
		}
		if utf8.ValidString(s) && !utf8.ValidString(got) {
			t.Fatal("a character was split")
		}
		if !strings.Contains(s, got) {
			t.Fatal("the result is not a part of the text")
		}
	})
}

func TestBudgets(t *testing.T) {
	huge := strings.Repeat("palabra única ", 200_000)
	e := New([]config.Card{
		mk("a", prio(1), content(huge, 50)),
		mk("b", prio(2), content(strings.Repeat("y", 4*60), 60)),
		mk("c", prio(3), content(strings.Repeat("z", 4*40), 60)),
		mk("d", prio(4), content("tiny", 10)),
		mk("nothing", prio(5), content("  \n", 10)),
	}, 100)
	s := e.Select(Context{})
	if got := s.Names(); !reflect.DeepEqual(got, []string{"a", "c", "d"}) {
		t.Fatalf("admitted %v", got)
	}
	if !reflect.DeepEqual(s.Dropped, []string{"b"}) {
		t.Errorf("dropped %v", s.Dropped)
	}
	sum := 0
	for _, c := range s.Cards {
		sum += c.Tokens
		if c.Tokens != oai.EstimateTokens(c.Text) {
			t.Errorf("%s: %d tokens announced, %d in the text", c.Name, c.Tokens, oai.EstimateTokens(c.Text))
		}
	}
	if sum != s.Tokens || s.Tokens > 100 {
		t.Errorf("tokens %d, sum %d", s.Tokens, sum)
	}
	if a := s.Cards[0]; !a.Truncated || a.Tokens > 50 || !strings.HasSuffix(a.Text, "palabra") && !strings.HasSuffix(a.Text, "única") {
		t.Errorf("bad cut: %d tokens, truncated %v", a.Tokens, a.Truncated)
	}
	if s.Cards[1].Truncated {
		t.Error("a card that fits is not truncated")
	}
}

func TestBudgetIsNeverExceeded(t *testing.T) {
	var cards []config.Card
	for i := range 30 {
		cards = append(cards, mk(string(rune('a'+i)), prio(i%4), content(strings.Repeat("añ ", 7*i+1), 5+i),
			slot([]string{config.SlotSystemPrefix, config.SlotSystemSuffix, config.SlotUserContext}[i%3])))
	}
	for budget := -1; budget < 700; budget++ {
		s := New(cards, budget).Select(Context{})
		if s.Tokens > max(budget, 0) {
			t.Fatalf("budget %d: %d tokens", budget, s.Tokens)
		}
		if len(s.Cards)+len(s.Dropped) != len(cards) {
			t.Fatalf("budget %d: %d admitted + %d dropped", budget, len(s.Cards), len(s.Dropped))
		}
	}
}

func TestSelectIsSafeForConcurrentUse(t *testing.T) {
	e := New([]config.Card{mk("a"), mk("k", trigger(config.TriggerKeyword, "gpu")), mk("s", trigger(config.TriggerSemantic))}, 1200)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 200 {
				if n := len(e.Select(Context{Text: "a GPU", Score: score(map[string]float64{"s": 1})}).Cards); n != 3 {
					t.Errorf("%d cards", n)
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkSelect(b *testing.B) {
	var cards []config.Card
	for i := range 200 {
		c := mk(strings.Repeat("n", i+1), trigger(config.TriggerKeyword))
		for j := range 50 {
			c.Keywords = append(c.Keywords, "keyword "+strings.Repeat("k", i)+strings.Repeat("j", j))
		}
		cards = append(cards, c)
	}
	e, text := New(cards, 1200), strings.Repeat("some ordinary text about a kernel ", 300)
	for b.Loop() {
		e.Select(Context{Text: text})
	}
}
