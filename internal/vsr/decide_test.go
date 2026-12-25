package vsr

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func auto(b map[string]any) Input { return Input{Body: b, Enabled: true, Margin: 1} }

func ask(s string) map[string]any { return chat(user(s)) }

const designPrompt = "Design a distributed streaming architecture with strict backpressure, without using external libraries, so that a failure in the consumer never leaks descriptors nor ends in a deadlock:\n" +
	"```ts\ninterface StreamConfig { maxBufferSize: number }\n```"

func TestSignalTiers(t *testing.T) {
	matched := func(margin float64) func(*Input) { return func(i *Input) { i.Matched, i.Margin = true, margin } }
	cases := []struct {
		name, text string
		opt        func(*Input)
		tier       string
		score      float64
	}{
		{"greeting", "Hello!", nil, "s", 0},
		{"greeting in a domain", "¡Hola, buenos días!", matched(1), "s", 0},
		{"plumbing", "ok, recibido", nil, "s", 0},
		{"short note", "Hola, apunta 200g de pollo", nil, "s", 0},
		{"empty", "", nil, "s", 0},
		{"plain question between two domains", "Briefly explain the difference between merge sort and quick sort with a conceptual example, please.", matched(0.05), "base", .25},
		{"short but hard question in a domain", "¿Por qué se detiene la réplica aunque el disco esté intacto?", matched(.19), "base", .45},
		{"short technical question in a domain", "Write a websocket handler", matched(.19), "base", .45},
		{"reasoning and design in a domain", "Diseña la arquitectura de un sistema distribuido con colas y control estricto de la contrapresión de extremo a extremo.", matched(1), "xl", .65},
		{"everything at once", designPrompt, matched(.03), "xxl", 1},
		{"design with code, no domain", designPrompt, nil, "xxl", .80},
		{"long text alone", strings.Repeat("Some plain words about nothing. ", 120), nil, "base", .30},
		{"medium text alone", strings.Repeat("Some plain words about nothing. ", 40), nil, "base", .20},
		{"constraints", "Write a poem about the sea. It must rhyme, use exactly 20 words, at most 5 lines, and it is mandatory to mention salt.", nil, "s", .10},
		{"format beats design", "Diseña un menú y devuelve solo la lista de platos, por favor, sin ninguna explicación adicional.", nil, "s", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := auto(ask(c.text))
			if c.opt != nil {
				c.opt(&in)
			}
			d := Decide(in)
			if d.Tier != c.tier || d.Score != c.score {
				t.Errorf("tier %s score %v, want %s %v; signals %v", d.Tier, d.Score, c.tier, c.score, d.Signals)
			}
			sum := 0.0
			for _, v := range d.Signals {
				sum += v
			}
			if math.Abs(min(max(sum, 0), 1)-d.Score) > 1e-9 {
				t.Errorf("signals %v do not add up to %v", d.Signals, d.Score)
			}
		})
	}
}

func TestBands(t *testing.T) {
	for points, want := range map[int]string{0: "s", 19: "s", 20: "base", 54: "base", 55: "xl", 74: "xl", 75: "xxl", 100: "xxl"} {
		if got := config.Tiers[bandRank(points)]; got != want {
			t.Errorf("%d points = %s, want %s", points, got, want)
		}
	}
}

func TestReask(t *testing.T) {
	talk := func(last string) map[string]any {
		return chat(user("Write a function"), a{"role": "assistant", "content": "func f()"}, user(last))
	}
	cases := []struct {
		name  string
		body  map[string]any
		opt   func(*Input)
		reask bool
		tier  string
	}{
		{"first turn cannot be one", ask("That's wrong, it doesn't work"), nil, false, "s"},
		{"short correction", talk("Try again"), nil, true, "base"},
		{"correction in a domain", talk("Eso está mal, corrígelo"), func(i *Input) { i.Matched = true }, true, "xl"},
		{"curly apostrophe", talk("It doesn’t compile"), nil, true, "base"},
		{"a normal follow-up", talk("Now add a comment"), nil, false, "s"},
		{"what agents append is not the user", chat(user("Write a function"), a{"role": "assistant", "content": "x"}, user("<environment_details>it doesn't work</environment_details>")), nil, false, "s"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := auto(c.body)
			if c.opt != nil {
				c.opt(&in)
			}
			if d := Decide(in); d.Reask != c.reask || d.Tier != c.tier {
				t.Errorf("got %+v", d)
			}
		})
	}
}

func TestPrecedence(t *testing.T) {
	agent := func(msgs ...any) map[string]any {
		b := chat(append([]any{user("fix the failing test")}, msgs...)...)
		b["tools"] = named("read", "edit", "bash", "grep")
		return b
	}
	overflow := strings.Repeat("palabra ", DefaultSafePromptTokens/2+10)
	cases := []struct {
		name         string
		in           Input
		tier, reason string
	}{
		{"explicit wins over everything", Input{Body: agent(times(3, badEdit)), RequestedTier: "s", DomainTier: "xl", Sticky: "xxl", Ceiling: "base"}, "s", "explicit"},
		{"explicit over the ceiling is not moved", Input{Body: ask("hi"), RequestedTier: "xxl", Ceiling: "base"}, "xxl", "explicit"},
		{"explicit and overflow", Input{Body: ask(overflow), RequestedTier: "s"}, "s", "explicit"},
		{"an unknown requested tier is ignored", Input{Body: ask("hi"), RequestedTier: "huge"}, "s", "signal"},
		{"domain floor", Input{Body: ask("hi"), DomainTier: "xl"}, "xl", "domain_floor"},
		{"a floor does not lower", Input{Body: ask(designPrompt), Matched: true, DomainTier: "base"}, "xxl", "signal"},
		{"domain floor and ceiling", Input{Body: ask("hi"), DomainTier: "xxl", Ceiling: "base"}, "base", "domain_floor_ceiling"},
		{"score and ceiling", Input{Body: ask(designPrompt), Matched: true, Ceiling: "s"}, "s", "signal_ceiling"},
		{"overflow", Input{Body: ask(overflow)}, "xl", "context_overflow"},
		{"overflow and difficulty", Input{Body: ask(overflow + designPrompt), Ceiling: "xxl"}, "xxl", "signal"},
		{"agent at the start", Input{Body: agent()}, "base", "agentic_floor"},
		{"agent that reads", Input{Body: agent(read("a", "A"), read("b", "B"))}, "base", "agentic_floor"},
		{"agent with three tool turns", Input{Body: agent(read("a", "A"), read("b", "B"), read("c", "C"))}, "xl", "agentic_floor"},
		{"agent that edits", Input{Body: agent(badEdit(0))}, "xl", "agentic_floor"},
		{"agentic floor and ceiling", Input{Body: agent(badEdit(0)), Ceiling: "base"}, "base", "agentic_floor_ceiling"},
		{"sticky raises", Input{Body: agent(), Sticky: "xl"}, "xl", "agentic_sticky"},
		{"sticky never lowers", Input{Body: agent(badEdit(0)), Sticky: "s"}, "xl", "agentic_floor"},
		{"sticky and ceiling", Input{Body: agent(), Sticky: "xxl", Ceiling: "xl"}, "xl", "agentic_sticky_ceiling"},
		{"sticky is only for agents", Input{Body: ask("hi"), Sticky: "xl"}, "s", "signal"},
		{"a loop climbs one tier", Input{Body: agent(times(2, badEdit))}, "xxl", "tool_loop"},
		{"a loop of reads climbs from where it began", Input{Body: agent(times(2, func(int) []any { return read("a", "A") }))}, "xl", "tool_loop"},
		{"its own turns do not count twice", Input{Body: agent(times(3, func(int) []any { return read("a", "A") }))}, "xxl", "tool_loop"},
		{"a loop and the ceiling", Input{Body: agent(times(3, badEdit)), Ceiling: "xl"}, "xl", "tool_loop_ceiling"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.in.Enabled, c.in.Margin = true, 0.01
			if d := Decide(c.in); d.Tier != c.tier || d.Reason != c.reason {
				t.Errorf("got %s (%s), want %s (%s)", d.Tier, d.Reason, c.tier, c.reason)
			}
		})
	}
}

func TestExplicitStillReportsSignals(t *testing.T) {
	in := auto(ask(designPrompt))
	in.RequestedTier = "s"
	if d := Decide(in); d.Tier != "s" || d.Score != .80 || len(d.Signals) == 0 {
		t.Errorf("got %+v", d)
	}
}

func TestDisabled(t *testing.T) {
	image := chat(a{"role": "user", "content": []any{a{"type": "image_url", "image_url": a{"url": "x"}}}})
	for _, c := range []struct {
		in           Input
		tier, reason string
	}{
		{Input{RequestedTier: "xl", DomainTier: "s"}, "xl", "explicit"},
		{Input{DomainTier: "s"}, "s", "domain_preferred"},
		{Input{Sticky: "xxl"}, "base", "default"},
	} {
		c.in.Body = image
		if d := Decide(c.in); d.Tier != c.tier || d.Reason != c.reason || !d.Vision || d.Score != 0 || d.Signals == nil {
			t.Errorf("got %+v, want %s (%s)", d, c.tier, c.reason)
		}
	}
}

func TestVision(t *testing.T) {
	part := func(p any) map[string]any {
		return chat(a{"role": "user", "content": []any{a{"type": "text", "text": designPrompt}, p}})
	}
	for name, c := range map[string]struct {
		body map[string]any
		want bool
	}{
		"image_url":         {part(a{"type": "image_url", "image_url": a{"url": "x"}}), true},
		"untyped image_url": {part(a{"image_url": "x"}), true},
		"input_image":       {part(a{"type": "input_image"}), true},
		"video":             {part(a{"type": "video_url", "video_url": a{"url": "x"}}), true},
		"audio":             {part(a{"type": "input_audio", "input_audio": a{"data": "x"}}), false},
		"text":              {ask("an image_url in the text"), false},
		"earlier turn":      {chat(a{"role": "user", "content": []any{a{"type": "image_url"}}}, user("and now?")), true},
		"result of a tool":  {chat(user("x"), a{"role": "tool", "content": []any{a{"type": "image_url"}}}), true},
		"nil body":          {nil, false},
	} {
		if got := Vision(c.body); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	d := Decide(auto(part(a{"type": "image_url", "image_url": a{"url": "x"}})))
	if !d.Vision || d.Tier != "xxl" {
		t.Errorf("the tier is still computed for images: %+v", d)
	}
}

func TestTechnicalSignals(t *testing.T) {
	for text, want := range map[string]bool{
		"use `desiredSize` here": true, "a ` b ` c": false, "``": false, "x => y": true, `{"a": 1}`: true, "it costs 5 €": true, "€5": true, "raise 20%": true,
		"100 % sure": true, "a $ sign": false, "just a walk": false, "∑ of x": true, "C++ rules": true, "vitamin c": false, "": false, "%": false, "O(n log n)": true,
	} {
		if s := readSignals(text); s.technical != want {
			t.Errorf("%q: %v", text, s.technical)
		}
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		" a <!-- b --> c ": "a  c", "<system-reminder>x</system-reminder>fix<system-reminder>y</system-reminder>": "fix", "a <!-- open": "a <!-- open",
		"--> a <!--": "--> a <!--", "": "",
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
}

// The request is stated at the start or at the end of a long paste: both are read.
func TestLongTextIsSampledAtBothEnds(t *testing.T) {
	filler := strings.Repeat("ñandú ", 30_000)
	for _, text := range []string{"Compare them. " + filler, filler + " compare them"} {
		if d := Decide(auto(ask(text))); d.Signals["reasoning"] == 0 {
			t.Errorf("signals %v", d.Signals)
		}
	}
	if n := len(sample(filler)); n > sampleBytes+1 {
		t.Errorf("sample of %d bytes", n)
	}
}

func bigConversation() map[string]any {
	var msgs []any
	msgs = append(msgs, a{"role": "system", "content": strings.Repeat("You are a coding agent. Follow the rules of the repository. ", 200)}, user(strings.Repeat("Refactor the module, then why does it fail? ", 400)))
	for i := range 40 {
		msgs = append(msgs, turn(call{"bash", a{"command": "make test", "n": i}, strings.Repeat(fmt.Sprintf("line %d ok\n", i), 180)})...)
	}
	msgs = append(msgs, times(6, badEdit)...)
	b := chat(msgs)
	b["tools"] = named("read", "edit", "bash", "grep", "glob")
	return b
}

func BenchmarkDecide(b *testing.B) {
	in := auto(bigConversation())
	b.ReportAllocs()
	for b.Loop() {
		Decide(in)
	}
}

func BenchmarkDecideHugeTurn(b *testing.B) {
	in := auto(ask(strings.Repeat("Refactor `x` <!-- a --> why does it fail 5% ", 100_000/44)))
	for b.Loop() {
		Decide(in)
	}
}
