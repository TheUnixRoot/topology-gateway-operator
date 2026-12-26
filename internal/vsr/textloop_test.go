package vsr

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// feed splits a text like a provider does, in pieces of 1 to 9 bytes, and returns where the loop was found.
func feed(text string) (at int, reason string) {
	l := NewTextLoop()
	x := uint32(7)
	for at < len(text) {
		x = x*1103515245 + 12345
		n := min(1+int(x>>16)%9, len(text)-at)
		at += n
		if l.Push(text[at-n : at]) {
			return at, l.Reason()
		}
	}
	return at, l.Reason()
}

const (
	loopHead = "ls ../food/web/content/recipes -> chickpeas-with-spinach\n\nI'll read ../food/web/content/recipes/chickpeas-with-spinach/es.md.\n\n" +
		"Wait, I'll check if I can find any other recipe files using glob.\nglob pattern: ../food/web/content/recipes/**/*.md\n\nI'll do that.\n\n"
	loopCycle = "Wait, I'll check if there are any other recipes.\nls ../food/web/content/recipes\n\nI'll read the file.\n\n"
)

func repeat(n int, f func(i int) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(f(i))
	}
	return b.String()
}

func TestTextLoopDetects(t *testing.T) {
	block := `{"name":"read_file","arguments":{"path":"../food/web/content/recipes/es.md"}},`
	cases := []struct {
		name, text, reason string
		before             int // detected before this offset
	}{
		{"reasoning that goes round", loopHead + strings.Repeat(loopCycle, 40), LoopSentenceCycle, len(loopHead) + 5*len(loopCycle)},
		{"with a counter", repeat(30, func(i int) string {
			return fmt.Sprintf("Attempt %d: I am going to read the recipes again.\nNothing new, checking once more.\n", i)
		}), LoopSentenceCycle, 1200},
		{"with a counter out of ten", repeat(30, func(i int) string {
			return fmt.Sprintf("**Attempt #%d** (%d/10): reading the recipes at 10:%02d:07 again.\n", i, i, i)
		}), LoopSentenceCycle, 1200},
		{"with a counter and no blanks", repeat(30, func(i int) string {
			return fmt.Sprintf("第%d次尝试：我再读一遍配置文件，看看有没有错误。\n", i)
		}), LoopSentenceCycle, 1200},
		{"the same item", strings.Repeat("- I am going to read node-1 again\n", 30), LoopSentenceCycle, 600},
		{"the same item under every ordinal", repeat(30, func(i int) string { return fmt.Sprintf("%d) I am going to read the file again\n", i+1) }), LoopSentenceCycle, 600},
		{"the same marker", strings.Repeat("Sending it to [PII:EMAIL_1] once more.\n", 30), LoopSentenceCycle, 600},
		{"Spanish, with ellipsis", strings.Repeat("Vuelvo a mirar el fichero de configuración… Nada nuevo por aquí… ", 40), LoopSentenceCycle, 1200},
		{"the same row of numbers", strings.Repeat("| 2026 | 17 | 22 | 11 | 19 | 88 |\n", 60), LoopSentenceCycle, 600},
		{"block without line breaks", "[" + strings.Repeat(block, 60), LoopPeriodicBlock, 1400},
		{"single character", "Sure " + strings.Repeat("!", 8000), LoopPeriodicBlock, 4100},
		{"multibyte block", strings.Repeat("数据库迁移失败，请重试并检查配置文件", 90), LoopPeriodicBlock, 1400},
		{"after a closed fence", "```go\nx := 1\n```\n" + strings.Repeat(loopCycle, 20), LoopSentenceCycle, 5 * len(loopCycle)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if at, reason := feed(c.text); reason != c.reason || at > c.before {
				t.Errorf("reason %q at %d, want %q before %d", reason, at, c.reason, c.before)
			}
			l := NewTextLoop() // everything in one delta
			if !l.Push(c.text) || l.Reason() != c.reason || !l.Push("more") {
				t.Errorf("one push: %q", l.Reason())
			}
		})
	}
}

func TestTextLoopLetsLegitimateTextThrough(t *testing.T) {
	cases := map[string]string{
		"steps": "1. Wash the lentils. Take your time, it pays off.\n2. Chop the onion and the garlic. Take your time, it pays off.\n" +
			"3. Fry the vegetables in oil. Take your time, it pays off.\n4. Add the paprika. Take your time, it pays off.\n5. Cook for 40 minutes. Take your time, it pays off.\n" +
			"6. Add salt. Take your time, it pays off.\n7. Serve hot. Take your time, it pays off.\n",
		"short answers": strings.Repeat("Yes.\n", 400),
		"blank lines":   strings.Repeat("\n \n", 3000),
		"table of numbers": repeat(80, func(i int) string {
			return fmt.Sprintf("| 2026-01-%02d | %d | %d.%d %% | 100 |\n", i%31, i*37, i, i%7)
		}),
		"pretty JSON series": repeat(80, func(i int) string {
			return fmt.Sprintf("  {\n    \"timestamp_ms\": %d,\n    \"temperature_celsius\": %d.5\n  },\n", 1700000000+i*60, 10+i%9)
		}),
		"minified JSON": "[" + repeat(400, func(i int) string {
			return fmt.Sprintf(`{"id":%d,"name":"item-%d","enabled":true,"weight":%d},`, i, i, i*i)
		}),
		"bullets": repeat(30, func(i int) string { return fmt.Sprintf("- Node %d is ready with %d pods\n", i, 7*i%31) }),
		"ordinals": repeat(30, func(i int) string {
			return fmt.Sprintf("%d. Server %d is ready. It runs %d pods right now.\n", i+1, i, 7*i%31)
		}),
		"nested bullets":            repeat(30, func(i int) string { return fmt.Sprintf("  • **Invoice %d** is due on day %d\n", i, i%28) }),
		"numbered names":            repeat(30, func(i int) string { return fmt.Sprintf("kubectl drain worker-node-%02d\n", i) }),
		"addresses":                 repeat(30, func(i int) string { return fmt.Sprintf("Host 10.0.0.%d answers to the ping\n", i) }),
		"days":                      repeat(30, func(i int) string { return fmt.Sprintf("2026-01-%02d was a day without incidents\n", i+1) }),
		"redacted values":           repeat(30, func(i int) string { return fmt.Sprintf("Email: [PII:EMAIL_%d]\n", i+1) }),
		"redacted bullets":          repeat(30, func(i int) string { return fmt.Sprintf("- Email: [PII:EMAIL_%d]\n", i+1) }),
		"repeated lines in a fence": "Here it is:\n\n```yaml\n" + strings.Repeat("- name: placeholder-value\n  enabled: true\n", 80) + "```\nAnything else?\n",
		"a row of zeros":            "[" + strings.Repeat("0, ", 800) + "0]",
		"a long rule":               strings.Repeat("=", 1500) + "\n",
	}
	for _, f := range []string{"decide.go", "signals.go", "agentic.go", "agentic_test.go", "textloop.go", "../config/config.go", "../../go.sum"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		cases["file "+f] = string(b)
		cases["fenced file "+f] = "Here is the file:\n\n```\n" + string(b) + "\n```\n"
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			if at, reason := feed(text); reason != "" {
				t.Errorf("%s at byte %d: %q", reason, at, text[max(0, at-300):at])
			}
		})
	}
}

func TestTextLoopMemoryIsBounded(t *testing.T) {
	for name, text := range map[string]string{
		"plain":       repeat(20_000, func(i int) string { return fmt.Sprintf("%x,", i*2654435761) }),
		"in a fence":  "```\n" + repeat(20_000, func(i int) string { return fmt.Sprintf("%x,", i*2654435761) }),
		"broken utf8": strings.Repeat("\xe2", 20_000) + strings.Repeat("\xe2\x80", 20_000),
	} {
		t.Run(name, func(t *testing.T) {
			l := NewTextLoop()
			l.Push(text)
			for i := 0; i < len(text); i += 97 {
				l.Push(text[i:min(i+97, len(text))])
				if len(l.pending) > rawTail || cap(l.pending) > 17*rawTail {
					t.Fatalf("%d bytes pending, capacity %d", len(l.pending), cap(l.pending))
				}
			}
		})
	}
}

// The way in which a text is split into deltas must not change the verdict on it.
func FuzzTextLoop(f *testing.F) {
	f.Add("a. b… c!\n```x```\n", 3)
	f.Add("\xe2\x80", 1)
	f.Fuzz(func(t *testing.T, text string, size int) {
		size = size&15 + 1
		a, b := NewTextLoop(), NewTextLoop()
		text = strings.Repeat(text, 30)
		if len(text) > rawMin {
			text = text[:rawMin] // over it the periodic check depends on where the pushes end
		}
		a.Push(text)
		for i := 0; i < len(text); i += size {
			b.Push(text[i:min(i+size, len(text))])
		}
		if a.Reason() != b.Reason() {
			t.Fatalf("one push %q, many pushes %q", a.Reason(), b.Reason())
		}
	})
}

func BenchmarkTextLoopPerToken(b *testing.B) {
	src, err := os.ReadFile("../config/config.go")
	if err != nil {
		b.Fatal(err)
	}
	l, text, i := NewTextLoop(), string(src), 0
	for b.Loop() {
		if i+5 > len(text) {
			i = 0
		}
		l.Push(text[i : i+5])
		i += 5
	}
}
