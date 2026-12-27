package guard

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func TestToolRepeats(t *testing.T) {
	calls := func(n int, call string) map[string]any {
		return decode(t, `{"messages":[`+strings.Repeat(call+",", n)+`{"role":"user","content":"go on"}]}`)
	}
	p := config.LoopGuard{MaxToolRepeats: 5}
	for name, call := range map[string]string{
		"chat":      `{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"search","arguments":"{\"q\":1, \"r\":2}"}}]},{"role":"tool","tool_call_id":"a","content":"error"}`,
		"parts":     `{"role":"assistant","content":[{"type":"tool_use","name":"search","input":{"q":1}}]}`,
		"responses": `{"type":"function_call","name":"search","arguments":"{\"q\":1}"}`,
	} {
		s := NewLoopState()
		if h := s.Check(p, "s", calls(5, call)); h != nil {
			t.Errorf("%s: %+v", name, h)
		}
		if h := s.Check(p, "s", calls(6, call)); h == nil || *h != (LoopHit{Rule: RuleToolRepeats, Tool: "search", Limit: 5, Observed: 6, RetryAfter: toolRetryAfter}) {
			t.Errorf("%s: %+v", name, h)
		}
		if h := s.Check(config.LoopGuard{}, "s", calls(50, call)); h != nil || s.lru.Len() != 0 {
			t.Errorf("%s: 0 must disable the checks", name)
		}
	}
	s := NewLoopState()
	same := `{"tool_calls":[{"function":{"name":"f","arguments":"{\"a\":1,\"b\":2}"}},{"function":{"name":"f","arguments":"{ \"b\":2,\"a\":1 }"}}]}`
	if h := s.Check(config.LoopGuard{MaxToolRepeats: 1}, "s", calls(1, same)); h == nil || h.Observed != 2 {
		t.Errorf("key order and spaces must not matter: %+v", h)
	}
	different := `{"tool_calls":[{"function":{"name":"f","arguments":"{\"a\":1}"}},{"function":{"name":"f","arguments":"{\"a\":2}"}},{"function":{"name":"g","arguments":"{\"a\":1}"}}]}`
	if h := s.Check(config.LoopGuard{MaxToolRepeats: 1}, "s", calls(1, different)); h != nil {
		t.Errorf("different calls: %+v", h)
	}
	if h := s.Check(config.LoopGuard{MaxToolRepeats: 1}, "s", calls(2, `{"tool_calls":[{"function":{"name":"mail ana@example.com","arguments":""}}]}`)); h == nil || strings.Contains(h.Tool, "ana@") {
		t.Errorf("the tool name leaks: %+v", h)
	}
}

func TestIdenticalRequests(t *testing.T) {
	s, now := NewLoopState(), time.Unix(1e9, 0)
	s.now = func() time.Time { return now }
	p := config.LoopGuard{MaxIdenticalRequests: 2, WindowSeconds: 10}
	check := func(session, text string) *LoopHit { return s.Check(p, session, chatBody(text)) }
	for i := range 2 {
		if h := check("a", "x"); h != nil {
			t.Fatalf("%d: %+v", i, h)
		}
	}
	now = now.Add(3500 * time.Millisecond)
	if h := check("a", "x"); h == nil || *h != (LoopHit{Rule: RuleIdenticalRequests, Limit: 2, Observed: 3, RetryAfter: 7}) {
		t.Fatalf("%+v", h)
	}
	if check("b", "x") != nil || check("a", "y") != nil {
		t.Fatal("another session or body pays for the loop")
	}
	now = now.Add(6500 * time.Millisecond)
	if h := check("a", "x"); h != nil {
		t.Fatalf("the window did not end: %+v", h)
	}
	if digest("ab", "c") == digest("a", "bc") {
		t.Fatal("ambiguous key")
	}
}

func TestLoopStateIsAnLRU(t *testing.T) {
	s := NewLoopState()
	s.max = 3
	p := config.LoopGuard{MaxIdenticalRequests: 1, WindowSeconds: 1000}
	for i := range 100 {
		s.Check(p, "hot", nil) // kept alive by its use
		s.Check(p, fmt.Sprint(i), nil)
		if s.lru.Len() > 3 || len(s.by) != s.lru.Len() {
			t.Fatalf("%d entries, %d keys", s.lru.Len(), len(s.by))
		}
	}
	if h := s.Check(p, "hot", nil); h == nil || h.Observed != 101 {
		t.Fatalf("the hot entry was evicted: %+v", h)
	}
	if s.Check(p, "0", nil) != nil {
		t.Fatal("the cold entry was not evicted")
	}
}

func TestLoopStateConcurrent(t *testing.T) {
	s := NewLoopState()
	s.max = 50
	p := config.LoopGuard{MaxToolRepeats: 5, MaxIdenticalRequests: 100, WindowSeconds: 1000}
	var wg sync.WaitGroup
	var hits atomic.Int64
	for g := range 8 {
		wg.Go(func() {
			for i := range 100 {
				if s.Check(p, "shared", chatBody("same")) != nil {
					hits.Add(1)
				}
				s.Check(p, fmt.Sprint(g, i%20), chatBody("own"))
			}
		})
	}
	wg.Wait()
	if s.lru.Len() > 50 || len(s.by) != s.lru.Len() {
		t.Fatalf("%d entries, %d keys", s.lru.Len(), len(s.by))
	}
	if hits.Load() != 700 { // the shared key is always among the most recent ones
		t.Fatalf("%d hits", hits.Load())
	}
}

func TestWorstCase(t *testing.T) {
	text := strings.Repeat("a", 4000)
	for _, c := range []struct {
		name, body string
		ep         Endpoint
		in, slack  int64
		out        int64
	}{
		{"default", `{"messages":[{"role":"user","content":"` + text + `"}]}`, EndpointChat, 1000, 10, 4096},
		{"max_tokens and n", `{"messages":[],"max_tokens":100,"n":3}`, EndpointChat, 0, 10, 300},
		{"largest limit wins", `{"max_tokens":100,"max_completion_tokens":200,"max_output_tokens":50}`, EndpointChat, 0, 20, 200},
		{"invalid limits", `{"max_tokens":-5,"n":-3}`, EndpointChat, 0, 10, 4096},
		{"huge", `{"max_tokens":1e300,"n":99999999999999999999}`, EndpointChat, 0, 10, maxCount},
		{"huge n", `{"max_tokens":4096,"n":9223372036854775807}`, EndpointChat, 0, 10, maxCount},
		{"tool schema", `{"tools":[{"description":"` + text + `"}]}`, EndpointChat, 1000, 10, 4096},
		{"image", `{"messages":[{"content":[{"image_url":{"url":"data:image/png;base64,` + text + `"}}]}]}`, EndpointChat, mediaTokens, 20, 4096},
		{"token ids", `{"input":[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20]}`, EndpointChat, 20, 3, 4096},
		{"batch", `{"requests":[{"body":{"input":"` + text + `","max_tokens":10}},{"body":{"input":"` + text + `","max_tokens":20,"n":2}}]}`, EndpointBatches, 2000, 20, 50},
	} {
		u := WorstCase(decode(t, c.body), c.ep)
		if u.InputTokens < c.in || u.InputTokens > c.in+c.slack || u.OutputTokens != c.out {
			t.Errorf("%s: %+v", c.name, u)
		}
	}
	if u := WorstCase(map[string]any{"max_tokens": 1e300}, EndpointChat); u.OutputTokens != maxCount {
		t.Errorf("float64: %+v", u)
	}
}

func TestCost(t *testing.T) {
	p, u := config.Pricing{InputPer1M: 2, OutputPer1M: 8, DecisionPer1KCalls: 5}, Usage{1_000_000, 500_000}
	for _, c := range []struct {
		ep       Endpoint
		discount float64
		want     float64
	}{{EndpointChat, 1, 6}, {EndpointChat, 0.5, 3}, {EndpointSystemOne, 1, 6.005}, {EndpointChat, -1, 6}, {EndpointChat, math.NaN(), 6}, {EndpointChat, math.Inf(1), 6}, {EndpointChat, 0, 0}} {
		if got := Cost(p, c.ep, u, c.discount); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s x%v: %v want %v", c.ep, c.discount, got, c.want)
		}
	}
}

// Codex waits for a running command with write_stdin and no characters. A poll neither counts nor makes the repeated calls around it new.
func TestPollsAreNoRepeats(t *testing.T) {
	call := func(name, args string) string {
		return fmt.Sprintf(`{"type":"function_call","call_id":"c","name":%q,"arguments":%s}`, name, args)
	}
	const poll, run = `"{\"session_id\":7,\"chars\":\"\",\"yield_time_ms\":5000}"`, `"{\"cmd\":\"make\"}"`
	for name, c := range map[string]struct {
		calls []string
		want  int
	}{
		"empty":            {[]string{call("write_stdin", poll)}, 0},
		"missing":          {[]string{call("write_stdin", `"{\"session_id\":7}"`)}, 0},
		"as an object":     {[]string{call("write_stdin", `{"session_id":7,"chars":""}`)}, 0},
		"characters":       {[]string{call("write_stdin", `"{\"session_id\":7,\"chars\":\"y\\n\"}"`)}, 8},
		"another tool":     {[]string{call("read", poll)}, 8},
		"no JSON":          {[]string{call("write_stdin", `"x"`)}, 8},
		"between repeats":  {[]string{call("exec_command", run), call("write_stdin", poll)}, 8},
		"other session id": {[]string{call("exec_command", run), call("write_stdin", `"{\"session_id\":8}"`)}, 8},
	} {
		body := `{"input":[` + strings.Repeat(strings.Join(c.calls, ",")+",", 7) + strings.Join(c.calls, ",") + `]}`
		if n, _ := maxRepeats(decode(t, body)); n != c.want {
			t.Errorf("%s: %d repeats, want %d", name, n, c.want)
		}
	}
}
