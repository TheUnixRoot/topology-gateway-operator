package corpus

import (
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// golden changes with every edit of the corpus, and results before and after it cannot be compared: say so in bench/README.md.
const golden = "ff28818745f4bee9aa39b6922e9bb052525839675011ee268724a7b449a5bdc9"

func TestCorpusIsFixed(t *testing.T) {
	a := Turns(Seed)
	if got := Hash(a); got != golden {
		t.Errorf("hash of the corpus = %s, want %s", got, golden)
	}
	if Hash(a) == Hash(Turns(Seed+1)) {
		t.Error("the seed changes nothing")
	}
}

func TestCorpusComposition(t *testing.T) {
	turns, count, ids := Turns(Seed), map[Kind]int{}, map[string]bool{}
	for _, u := range turns {
		count[u.Kind]++
		if ids[u.ID] {
			t.Errorf("%s: duplicated", u.ID)
		}
		ids[u.ID] = true
		body := string(oai.Encode(u.Body))
		for _, v := range u.Values {
			if !strings.Contains(body, v.Text) {
				t.Errorf("%s: %s is not in the body as it is", u.ID, v.Kind)
			}
		}
		last := oai.LastUserText(oai.Messages(u.Body))
		for _, v := range u.Echoed {
			if !strings.Contains(last, v.Text) || !slices.Contains(u.Values, v) {
				t.Errorf("%s: %s is not in the last message", u.ID, v.Kind)
			}
		}
		if (u.Kind == PII) != (len(u.Values) > 0) || (u.Kind == Art9) != (u.Art9 != "") || u.Tools != (u.Body["tools"] != nil) {
			t.Errorf("%s: inconsistent turn", u.ID)
		}
	}
	total := 0
	for _, k := range Kinds {
		total += k.Turns
		if count[k.Kind] != k.Turns {
			t.Errorf("%s: %d turns, want %d", k.Kind, count[k.Kind], k.Turns)
		}
	}
	if total != 500 || len(turns) != 500 {
		t.Errorf("%d turns", len(turns))
	}
}

// Values with wrong check digits would measure nothing: a detector is right to ignore them.
func TestValuesAreValidAndDistinct(t *testing.T) {
	want := map[string]string{KindDNI: guard.TypeDNI, KindNIE: guard.TypeDNI, KindIBAN: guard.TypeIBAN, KindCard: guard.TypeCard, KindEmail: guard.TypeEmail, KindSecret: guard.TypeSecret}
	values, art9 := Watched()
	seen := map[string]bool{}
	for _, v := range values {
		f := guard.DetectPII(v.Text)
		if len(f) != 1 || f[0].Type != want[v.Kind] || f[0].Start != 0 || f[0].End != len(v.Text) {
			t.Errorf("%s of %d characters is not valid: %v", v.Kind, len(v.Text), f)
		}
		if seen[v.Text] {
			t.Errorf("a %s appears twice", v.Kind)
		}
		seen[v.Text] = true
	}
	for _, s := range art9 {
		if seen[s] {
			t.Error("a sentence appears twice")
		}
		seen[s] = true
	}
	for k := range want {
		if !slices.ContainsFunc(values, func(v Value) bool { return v.Kind == k }) {
			t.Errorf("no %s", k)
		}
	}
	if len(art9) != 25 {
		t.Errorf("%d sentences", len(art9))
	}
}

func TestPrompts(t *testing.T) {
	for name, l := range map[string][]Prompt{"passthrough": Passthrough(), "hot path": HotPath()} {
		tools := 0
		for _, p := range l {
			if strings.Count(p.User, Nonce) != 1 || strings.ContainsAny(p.User, "{") {
				t.Errorf("%s: %q", name, p.User)
			}
			for _, v := range p.Values {
				if !strings.Contains(p.User, v.Text) {
					t.Errorf("%s: %s is missing", name, v.Kind)
				}
			}
			if p.Tool != "" {
				tools++
			}
			if (name == "passthrough") != (len(guard.DetectPII(p.User+p.System)) == 0) {
				t.Errorf("%s: unexpected personal data in %q", name, p.User)
			}
		}
		if len(l) != 32 || (name == "hot path") != (tools == 8) {
			t.Errorf("%s: %d prompts, %d with tools", name, len(l), tools)
		}
	}
}
