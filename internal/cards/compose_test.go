package cards

import (
	"reflect"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func body(t testing.TB, messages string) map[string]any {
	t.Helper()
	b, err := oai.DecodeObject([]byte(`{"model":"m","messages":` + messages + `}`))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func picked(slotText ...string) Selection {
	var s Selection
	for i := 0; i < len(slotText); i += 2 {
		s.Cards = append(s.Cards, Selected{Name: slotText[i+1], Slot: slotText[i], Text: slotText[i+1]})
	}
	return s
}

func TestCompose(t *testing.T) {
	p := Prompt{Identity: "ID\n", Domain: "DOM"}
	all := picked(config.SlotSystemSuffix, "S1", config.SlotSystemPrefix, "P1", config.SlotUserContext, "U1", config.SlotSystemPrefix, "P2", config.SlotSystemSuffix, "S2")
	cases := []struct {
		name, in string
		p        Prompt
		s        Selection
		want     string
	}{
		{"client string prompt", `[{"role":"system","content":"client"},{"role":"user","content":"hi"}]`, p, all,
			`[{"role":"system","content":"ID\n\nDOM\n\nP1\n\nP2\n\nclient\n\nS1\n\nS2"},{"role":"user","content":"hi\n\nU1"}]`},
		{"no client prompt", `[{"role":"user","content":"hi"}]`, p, all,
			`[{"role":"system","content":"ID\n\nDOM\n\nP1\n\nP2\n\nS1\n\nS2"},{"role":"user","content":"hi\n\nU1"}]`},
		{"empty client prompt", `[{"role":"system","content":""},{"role":"user","content":"hi"}]`, p, picked(config.SlotSystemSuffix, "S1"),
			`[{"role":"system","content":"ID\n\nDOM\n\nS1"},{"role":"user","content":"hi"}]`},
		{"developer role is kept", `[{"role":"developer","content":"client","name":"n"},{"role":"user","content":"hi"}]`, p, Selection{},
			`[{"role":"developer","name":"n","content":"ID\n\nDOM\n\nclient"},{"role":"user","content":"hi"}]`},
		{"client prompt in parts", `[{"role":"system","content":[{"type":"text","text":"client","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":"hi"}]`,
			p, picked(config.SlotSystemPrefix, "P1", config.SlotSystemSuffix, "S1"),
			`[{"role":"system","content":[{"type":"text","text":"ID\n\nDOM\n\nP1\n\n"},{"type":"text","text":"client","cache_control":{"type":"ephemeral"}},{"type":"text","text":"\n\nS1"}]},{"role":"user","content":"hi"}]`},
		{"several system messages: prefix on the first, suffix on the last", `[{"role":"system","content":"one"},{"role":"developer","content":"two"},{"role":"user","content":"hi"},{"role":"system","content":"late"}]`,
			p, picked(config.SlotSystemSuffix, "S1"),
			`[{"role":"system","content":"ID\n\nDOM\n\none"},{"role":"developer","content":"two\n\nS1"},{"role":"user","content":"hi"},{"role":"system","content":"late"}]`},
		{"a late system message is not the client prompt", `[{"role":"user","content":"hi"},{"role":"system","content":"late"}]`, p, Selection{},
			`[{"role":"system","content":"ID\n\nDOM"},{"role":"user","content":"hi"},{"role":"system","content":"late"}]`},
		{"only suffix cards", `[{"role":"user","content":"hi"}]`, Prompt{}, picked(config.SlotSystemSuffix, "S1"),
			`[{"role":"system","content":"S1"},{"role":"user","content":"hi"}]`},
		{"only user context adds no system message", `[{"role":"user","content":"hi"}]`, Prompt{}, picked(config.SlotUserContext, "U1"),
			`[{"role":"user","content":"hi\n\nU1"}]`},
		{"user content in parts", `[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://x/y.png"}}]}]`, Prompt{}, picked(config.SlotUserContext, "U1", config.SlotUserContext, "U2"),
			`[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://x/y.png"}},{"type":"text","text":"\n\nU1\n\nU2"}]}]`},
		{"a conversation that ends in a tool result", `[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"},{"role":"assistant","content":null,"tool_calls":[{"id":"1"}]},{"role":"tool","tool_call_id":"1","content":"r"}]`,
			Prompt{}, picked(config.SlotUserContext, "U1"),
			`[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c\n\nU1"},{"role":"assistant","content":null,"tool_calls":[{"id":"1"}]},{"role":"tool","tool_call_id":"1","content":"r"}]`},
		{"no user message", `[{"role":"system","content":"client"}]`, Prompt{}, picked(config.SlotUserContext, "U1", config.SlotSystemSuffix, "S1"),
			`[{"role":"system","content":"client\n\nS1\n\nU1"}]`},
		{"no messages", `[]`, p, picked(config.SlotSystemPrefix, "P1"), `[{"role":"system","content":"ID\n\nDOM\n\nP1"}]`},
		{"null messages", `null`, p, Selection{}, `[{"role":"system","content":"ID\n\nDOM"}]`},
		{"null contents", `[{"role":"system","content":null},{"role":"user"}]`, p, all,
			`[{"role":"system","content":"ID\n\nDOM\n\nP1\n\nP2\n\nS1\n\nS2"},{"role":"user","content":"U1"}]`},
		{"odd entries survive", `["x",{"role":"user","content":"hi"},3]`, Prompt{Identity: "ID"}, Selection{},
			`[{"role":"system","content":"ID"},"x",{"role":"user","content":"hi"},3]`},
		{"nothing to add", `[{"role":"user","content":"hi"}]`, Prompt{Identity: " \n"}, Selection{}, `[{"role":"user","content":"hi"}]`},
		{"not a list", `"text"`, p, all, `"text"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := body(t, c.in)
			shared := oai.Clone(b).(map[string]any)
			before := map[string]any{"messages": b["messages"]} // another body with the same message objects
			Compose(b, c.p, c.s)
			if got, want := string(oai.Encode(b)), string(oai.Encode(body(t, c.want))); got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
			if !reflect.DeepEqual(before["messages"], shared["messages"]) {
				t.Error("a shared message was changed")
			}
		})
	}
}

func TestComposeWithoutMessagesKey(t *testing.T) {
	b := map[string]any{"model": "m"}
	Compose(b, Prompt{}, Selection{})
	if len(b) != 1 {
		t.Errorf("no-op expected, got %v", b)
	}
	Compose(b, Prompt{Identity: "ID"}, Selection{})
	if l, _ := b["messages"].([]any); len(l) != 1 {
		t.Errorf("got %v", b)
	}
}

// The provider caches the prompt by its first bytes, so nothing that varies between turns may move them.
func TestPrefixIsStable(t *testing.T) {
	base := []config.Card{
		mk("facts", slot(config.SlotSystemPrefix), prio(50), content(strings.Repeat("fact ", 40), 60)),
		mk("rules", slot(config.SlotSystemPrefix), prio(60), content(strings.Repeat("rule ", 40), 60)),
	}
	p := Prompt{Identity: "You are the gateway.", Domain: "Infra."}
	render := func(cards []config.Card, text, client string) string {
		msgs := `[{"role":"user","content":` + string(oai.Encode(text)) + `}]`
		if client != "" {
			msgs = `[{"role":"system","content":` + client + `},` + msgs[1:]
		}
		b := body(t, msgs)
		Compose(b, p, New(cards, 130).Select(Context{Domain: "infra", Text: text}))
		content := oai.Messages(b)[0]["content"]
		if l, ok := content.([]any); ok {
			return l[0].(map[string]any)["text"].(string)
		}
		return content.(string)
	}
	want := render(base, "hi", "")
	if !strings.Contains(want, "fact") || !strings.Contains(want, "rule") {
		t.Fatalf("both cards fit in the budget: %q", want)
	}
	// Suffix and user cards with a better priority and enough tokens to fill the budget on their own.
	more := append([]config.Card{
		mk("volatile", prio(1), trigger(config.TriggerKeyword, "gpu"), content(strings.Repeat("vol ", 100), 100)),
		mk("small", prio(2), trigger(config.TriggerKeyword, "gpu"), content("small", 5)),
		mk("ctx", prio(3), slot(config.SlotUserContext), content(strings.Repeat("ctx ", 100), 100)),
	}, base...)
	for name, got := range map[string]string{
		"suffix cards do not fire":      render(more, "hi", ""),
		"suffix cards fire":             render(more, "a gpu", ""),
		"client prompt":                 render(more, "a gpu", `"Client prompt."`),
		"another client prompt":         render(base, "bye", `"Another one, longer."`),
		"client prompt in parts":        render(more, "a gpu", `[{"type":"text","text":"Client"}]`),
		"user text that is much longer": render(more, strings.Repeat("gpu ", 5000), ""),
	} {
		if !strings.HasPrefix(got, want) {
			t.Errorf("%s: the prefix changed\n got %q\nwant %q", name, got, want)
		}
	}
}
