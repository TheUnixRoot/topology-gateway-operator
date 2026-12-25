package match

import (
	"strings"
	"testing"
)

func TestFold(t *testing.T) {
	for in, want := range map[string]string{
		"  Año\t NUEVO \n":           "ano nuevo",
		"MIGRACIÓN, Straße":          "migracion, strasse",
		"migracio\u0301n":            "migracion", // decomposed
		"Rate-Limit rate\u2011limit": "rate limit rate limit",
		"git push --force":           "git push --force",
		"a - b -5 x-":                "a - b -5 x-",
		"don’t":                      "don't",
		"user_id":                    "user_id",
		"zero\u200bwidth so\u00adft": "zerowidth soft",
		"":                           "",
		" \u00a0 ":                   "",
		"\xff\xfeok":                 "\ufffd\ufffdok",
		"Ελλάδα Đà Nẵng İstanbul ŁÓDŹ": "ελλαδα da nang istanbul lodz",
	} {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestScanWholeWords(t *testing.T) {
	cases := []struct {
		pattern, text string
		want          bool
	}{
		{"gpu", "My GPU, please", true},
		{"gpu", "gpus and mygpu", false},
		{"gpu", "gpu_pool", false},
		{"migración", "la MIGRACION de datos", true},
		{"data  breach", "a Data\nBreach happened", true},
		{"data breach", "data breaches", false},
		{"data breach", "data, breach", false},
		{"rate limit", "the rate-limit header", true},
		{"rate-limit", "the rate limit", true},
		{"c++", "modern C++17 code", true},
		{"c++", "vitamin c", false},
		{".net", "a .NET service", true},
		{".net", "the net", false},
		{"node.js", "Node.js 22", true},
		{"--force", "git push --force", true},
		{"--force", "use force", false},
		{"§", "see § 4", true},
		{"数据", "大数据库", true},
		{"gpu", "用GPU训练", true},
		{"new york city", "New York, no: new york city", true},
		{"!!!", "", false},
	}
	for _, c := range cases {
		var s Set
		s.Add(7, c.pattern)
		got := false
		s.Scan(Fold(c.text), func(id, _ int) { got = got || id == 7 })
		if got != c.want {
			t.Errorf("%q in %q = %v, want %v", c.pattern, c.text, got, c.want)
		}
	}
}

func TestScanReportsEveryHitWithItsPosition(t *testing.T) {
	var s Set
	if s.Add(1, "  "); !s.Empty() {
		t.Fatal("a blank pattern must be ignored")
	}
	s.Add(1, "red")
	s.Add(2, "red hat")
	s.Add(3, "hat")
	type hit struct{ id, pos int }
	var got []hit
	s.Scan(Fold("Red hat red"), func(id, pos int) { got = append(got, hit{id, pos}) })
	want := []hit{{1, 0}, {2, 0}, {3, 4}, {1, 8}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func FuzzScan(f *testing.F) {
	f.Add("c++ é", "C++ É-x")
	f.Add("\xff-", "a\xff-\xff")
	f.Fuzz(func(t *testing.T, p, text string) {
		var s Set
		s.Add(1, p)
		folded := Fold(text)
		s.Scan(folded, func(_, pos int) {
			if !strings.HasPrefix(folded[pos:], Fold(p)) {
				t.Fatalf("hit at %d is not the pattern", pos)
			}
		})
	})
}

func BenchmarkFoldScan100KB(b *testing.B) {
	var s Set
	for _, w := range strings.Fields("alpha beta gamma delta kubernetes migration deadlock") {
		s.Add(1, w)
	}
	text := strings.Repeat("The quick brown fox jumps over the lazy dog near a migración. ", 1600)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		s.Scan(Fold(text), func(int, int) {})
	}
}
