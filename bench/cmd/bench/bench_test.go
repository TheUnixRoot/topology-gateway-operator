package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/load"
	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/mock"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/gateway"
)

func startMock(t *testing.T) string {
	t.Helper()
	values, art9 := corpus.Watched()
	s := httptest.NewServer(mock.New(mock.Options{TTFT: 5 * time.Millisecond, Tokens: 16, Echo: true, ChunkBytes: 7, Values: values, Art9: art9}))
	t.Cleanup(s.Close)
	return s.URL
}

// startGateway serves the real gateway with the configuration of the benchmark.
func startGateway(t *testing.T, upstream string) (url, cfg string) {
	t.Helper()
	raw, err := os.ReadFile("../../topology-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg = filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(cfg, bytes.ReplaceAll(raw, []byte("http://127.0.0.1:18181"), []byte(upstream)), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{ConfigPath: cfg, SecretsDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	var l [2]net.Listener
	for i := range l {
		if l[i], err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	ctx := t.Context()
	go func() { done <- g.Serve(ctx, l[0], l[1], 0, 0, 10*time.Second) }()
	t.Cleanup(func() { // the context of the test has ended by now
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return "http://" + l[0].Addr().String(), cfg
}

// measure runs the command and reads its JSON file.
func measure(t *testing.T, args ...string) (r Report, markdown, table string, err error) {
	t.Helper()
	dir := t.TempDir()
	j, c := filepath.Join(dir, "r.json"), filepath.Join(dir, "r.csv")
	var out, errs bytes.Buffer
	err = run(t.Context(), append(args, "--json", j, "--csv", c), &out, &errs)
	if raw, e := os.ReadFile(j); e == nil {
		if e = json.Unmarshal(raw, &r); e != nil {
			t.Fatal(e)
		}
	}
	raw, _ := os.ReadFile(c)
	return r, out.String(), string(raw), err
}

var quick = []string{"--rps", "60", "--duration", "400ms", "--warmup", "100ms", "--concurrency", "64", "--max-tokens", "120"}

func TestHotPathThroughTheGateway(t *testing.T) {
	up := startMock(t)
	url, _ := startGateway(t, up)
	for api, rounds := range map[string]int{apiChat: 2, apiResponses: 1, apiMessages: 1} {
		good, sent := 24*rounds, int64(30*rounds)
		args := append([]string{"--scenario", hotPath, "--api", api, "--rounds", fmt.Sprint(rounds), "--target", url, "--baseline", up}, quick...)
		if runtime.GOOS == "linux" {
			args = append(args, "--target-pid", fmt.Sprint(os.Getpid()))
		}
		r, md, table, err := measure(t, args...)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Rows) != 2 || r.Rows[0].Mode != "json" || r.Rows[1].Mode != "sse" {
			t.Fatalf("%s: rows = %+v", api, r.Rows)
		}
		for _, x := range r.Rows {
			if x.Target.Classes["ok"] != good || x.Direct.Classes["ok"] != good {
				t.Errorf("%s %s: %v and %v", api, x.Mode, x.Direct.Classes, x.Target.Classes)
			}
			// The control shows that the detector works: directly, every request has raw values.
			if l := x.DirectLeaks; !l.Measured || l.WithValues != sent || l.LeakRequests != sent {
				t.Errorf("%s %s: control = %+v", api, x.Mode, l)
			}
			if l := x.TargetLeaks; !l.Measured || l.LeakRequests != 0 || l.WithValues != sent || l.Upstream != sent {
				t.Errorf("%s %s: leaks = %+v", api, x.Mode, l)
			}
			if x.Evidence != (Evidence{good, good, good, good}) {
				t.Errorf("%s %s: evidence = %+v", api, x.Mode, x.Evidence)
			}
			if (x.Mode == "sse") != (x.Target.TTFT.N == good) || x.Direct.Latency.P50 < 5 {
				t.Errorf("%s %s: summary = %+v", api, x.Mode, x.Target)
			}
			if runtime.GOOS == "linux" && (x.Usage == nil || x.Usage.PeakRSSMiB == 0) {
				t.Errorf("%s %s: no usage: %s", api, x.Mode, x.UsageError)
			}
		}
		if !strings.Contains(md, fmt.Sprintf("0.0 %% (0 of %d) through the target. Control, sent directly: 100.0 %% (%d of %d)", sent, sent, sent)) || !strings.Contains(md, "| "+api+" | sse | **difference** | TTFT |") {
			t.Errorf("%s: markdown = %s", api, md)
		}
		if l, err := csv.NewReader(strings.NewReader(table)).ReadAll(); err != nil || len(l) != 5 {
			t.Errorf("%s: %d lines of csv, %v", api, len(l), err)
		}
	}
}

func TestCorpusThroughTheGateway(t *testing.T) {
	up := startMock(t)
	url, cfg := startGateway(t, up)
	args := []string{"--scenario", finops, "--rps", "100", "--concurrency", "500", "--timeout", "1m", "--target", url, "--baseline", up, "--config", cfg}
	r, md, table, err := measure(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Corpus
	if c == nil || c.Turns != 500 || c.Art9Turns != 25 || c.Direct.Classes["ok"] != 500 || c.Target.Classes["ok"]+c.Target.Classes["blocked"] != 500 {
		t.Fatalf("corpus = %+v", c)
	}
	if l := c.DirectLeaks; l.LeakRequests != 70 || l.WithValues != 70 || l.Art9Requests != 25 {
		t.Errorf("control = %+v", l)
	}
	if c.TargetLeaks.LeakRequests != 0 || c.Restored != 70 || c.ValueTurns != 70 || c.ToolAnswers != 135 || c.ToolValid != 135 {
		t.Errorf("leaks = %+v, %d of %d restored, %d of %d tool calls", c.TargetLeaks, c.Restored, c.ValueTurns, c.ToolValid, c.ToolAnswers)
	}
	for _, k := range c.Kinds {
		switch corpus.Kind(k.Kind) {
		case corpus.Loop:
			if k.Outcomes[blockLoop] != 25 {
				t.Errorf("loops = %v", k.Outcomes)
			}
		case corpus.Art9: // how many are recognised is a result of the benchmark; that the report agrees with the upstream is not
			if int64(k.Turns-k.AsHoped) != c.TargetLeaks.Art9Requests || len(c.Unexpected) != k.Turns-k.AsHoped {
				t.Errorf("art. 9 = %v, but %d arrived; unexpected: %v", k.Outcomes, c.TargetLeaks.Art9Requests, c.Unexpected)
			}
		default:
			if k.Outcomes[answered] != k.Turns {
				t.Errorf("%s = %v", k.Kind, k.Outcomes)
			}
		}
	}
	if s := c.Savings; s == nil || s.LoopTurns != 25 || len(s.Pins) != 4 || s.Pins[0].Tier != "xxl" || s.GatewayUSD <= 0 || s.GatewayUSD >= s.Pins[0].USD {
		t.Errorf("savings = %+v %s", c.Savings, c.SavingsError)
	}
	if !strings.Contains(md, "This is a model, not an invoice") || !strings.Contains(md, corpus.Hash(corpus.Turns(corpus.Seed))) || strings.Count(table, "\n") != 3 {
		t.Errorf("markdown = %s\ncsv = %s", md, table)
	}
}

// Without a gateway in front, everything arrives raw and nothing is cut: the report must say so.
func TestTheReportShowsATargetThatDoesNothing(t *testing.T) {
	up := startMock(t)
	r, md, _, err := measure(t, append([]string{"--scenario", hotPath, "--target", up, "--baseline", up, "--mode", "json", "--rounds", "1"}, quick...)...)
	if err != nil || len(r.Rows) != 1 {
		t.Fatal(r, err)
	}
	if x := r.Rows[0]; x.TargetLeaks.LeakRequests != 30 || x.Evidence != (Evidence{Answers: 24}) {
		t.Errorf("leaks = %+v, evidence = %+v", x.TargetLeaks, x.Evidence)
	}
	if !strings.Contains(md, "100.0 % (30 of 30) through the target") {
		t.Error(md)
	}
	r, md, _, err = measure(t, "--scenario", finops, "--rps", "100", "--concurrency", "500", "--timeout", "1m", "--target", up, "--baseline", up)
	if err != nil {
		t.Fatal(err)
	}
	if c := r.Corpus; c.TargetLeaks.LeakRequests != 70 || c.TargetLeaks.Art9Requests != 25 || len(c.Unexpected) != 50 || c.Savings != nil {
		t.Errorf("corpus = %+v", c)
	}
	if !strings.Contains(md, "Savings: not computed, no --config") {
		t.Error(md)
	}
}

func TestBrokenTargets(t *testing.T) {
	up := startMock(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	sse := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}
	for name, c := range map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"refused connection": {nil, "network"},
		"5xx":                {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }, "http_5xx"},
		"4xx":                {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(429) }, "http_4xx"},
		"redirect":           {func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, "http_4xx"},
		"too slow": {func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) // or the server does not notice that the client left
			<-r.Context().Done()
		}, "timeout"},
		"no last event":   {sse("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"), "truncated"},
		"error in stream": {sse("data: {\"error\":{\"message\":\"x\"}}\n\ndata: [DONE]\n\n"), "truncated"},
		"other answer":    {sse("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"), "wrong_answer"},
		"cut connection": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "data: {}\n\n")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}, "network"},
	} {
		t.Run(name, func(t *testing.T) {
			url := closed.URL
			if c.h != nil {
				s := httptest.NewServer(c.h)
				defer s.Close()
				url = s.URL
			}
			r, md, _, err := measure(t, "--target", url, "--baseline", up, "--mode", "sse", "--rounds", "1", "--rps", "50", "--duration", "100ms", "--warmup", "0s", "--timeout", "300ms")
			if err == nil || len(r.Rows) != 1 {
				t.Fatalf("no good answer, but no error: %+v", r.Rows)
			}
			if x := r.Rows[0]; x.Target.Classes[c.want] != 5 || x.Target.ErrorRate != 1 || x.Target.Latency.N != 0 {
				t.Errorf("classes = %v", x.Target.Classes)
			}
			if !strings.Contains(md, "| target | latency | n/a |") || !strings.Contains(md, "| **difference** | latency | n/a |") || !strings.Contains(md, "100.00 %: "+c.want+" 5") || !strings.Contains(md, "**Warning**, chat sse, target: 5 of 5 requests failed") {
				t.Error(md)
			}
		})
	}
}

// A full generator says so instead of reporting only the requests that were lucky.
func TestDroppedRequestsAreReported(t *testing.T) {
	up := startMock(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(500)
	}))
	defer slow.Close()
	r, md, _, _ := measure(t, "--target", slow.URL, "--baseline", up, "--mode", "json", "--rounds", "1", "--rps", "200", "--duration", "300ms", "--warmup", "0s", "--concurrency", "2")
	x := r.Rows[0].Target
	if x.Classes["dropped"] < 30 || x.Requests != 60 || !strings.Contains(md, "were dropped because every slot was taken") {
		t.Errorf("%v\n%s", x.Classes, md)
	}
}

func TestCredentialsReachOnlyTheTarget(t *testing.T) {
	key := "secret-" + strings.Repeat("k", 12)
	var direct, target http.Header
	front := func(h *http.Header) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && *h == nil {
				*h = r.Header
			}
			w.WriteHeader(500)
		}))
		t.Cleanup(s.Close)
		return s
	}
	t.Setenv("BENCH_TEST_KEY", key)
	var out, errs bytes.Buffer
	err := run(t.Context(), []string{"--target", front(&target).URL, "--baseline", front(&direct).URL, "--api-key-env", "BENCH_TEST_KEY", "--header", "X-Extra: a:" + key, "--json", "-", "--csv", "-",
		"--rps", "20", "--duration", "60ms", "--warmup", "0s", "--concurrency", "1", "--mode", "json", "--rounds", "1"}, &out, &errs)
	if err == nil || target.Get("Authorization") != "Bearer "+key || target.Get("X-Extra") != "a:"+key {
		t.Errorf("%v, headers = %v", err, target)
	}
	if direct == nil || direct.Get("Authorization") != "" || direct.Get("X-Extra") != "" {
		t.Errorf("the baseline got the credentials: %v", direct)
	}
	errs2 := run(t.Context(), []string{"--header", key}, &out, &errs)
	t.Setenv("BENCH_TEST_KEY", key+"\n"+key)
	errs3 := run(t.Context(), []string{"--api-key-env", "BENCH_TEST_KEY"}, &out, &errs)
	if errs2 == nil || errs3 == nil {
		t.Error("unusable credentials were accepted")
	}
	if s := out.String() + errs.String() + fmt.Sprint(err, errs2, errs3); strings.Contains(s, key) {
		t.Errorf("the key was printed: %s", s)
	}
}

func TestFlags(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("nonsense: true"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--scenario", "other"}, {"--mode", "xml"}, {"--api", "images"}, {"--rps", "0"}, {"--rps", "NaN"}, {"--concurrency", "0"}, {"--duration", "0s"}, {"--rounds", "0"},
		{"--max-tokens", "0"}, {"--timeout", "0s"}, {"--target", "ftp://x"}, {"--target", "x"}, {"--baseline", "http://user:pass@x"}, {"--header", "no colon"}, {"--header", "a b: c"},
		{"--api-key-env", "BENCH_NOT_SET"}, {"--config", dir + "/missing"}, {"--config", bad}, {"extra"}, {"--unknown"},
	} {
		if err := run(t.Context(), args, io.Discard, io.Discard); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	up := startMock(t)
	if err := run(t.Context(), []string{"--target", up, "--baseline", up, "--rps", "50", "--duration", "40ms", "--warmup", "0s", "--rounds", "1", "--json", dir + "/no/such/dir"}, io.Discard, io.Discard); err == nil {
		t.Error("a report that cannot be written is no error")
	}
}

func TestTargetContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	dir, up := t.TempDir(), startMock(t)
	docker := func(answer string) {
		if err := os.WriteFile(dir+"/docker", []byte("#!/bin/sh\n"+answer+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	args := append([]string{"--target", up, "--baseline", up, "--mode", "json", "--rounds", "1", "--target-container", "proxy"}, quick...)
	docker(fmt.Sprintf(`[ "$7" = proxy ] && echo %d`, os.Getpid()))
	if r, _, _, err := measure(t, args...); err != nil || r.Rows[0].Usage == nil {
		t.Errorf("no usage: %v", err)
	}
	for _, a := range []string{"echo 0", "exit 1", "echo x"} {
		docker(a)
		if _, _, _, err := measure(t, args...); err == nil {
			t.Errorf("%q was accepted", a)
		}
	}
	// A process that is not there makes the figures missing, not wrong.
	r, md, _, err := measure(t, append(args[:len(args):len(args)], "--target-container", "", "--target-pid", "99999999")...)
	if err != nil || r.Rows[0].Usage != nil || !strings.Contains(md, "target process: not measured") {
		t.Errorf("%v %s", err, md)
	}
}

func TestFirstToken(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{
		{"", false}, {`data: {"content":"x"}`, false}, // no line yet
		{"data: {\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}\n", false}, {"data: {\"delta\":{\"content\":null}}\n", false},
		{"event: x\n: comment \"text\":\"x\"\n", false}, {"data: {\"part\":{\"text\":\"\"}}\n\ndata: {\"delta\":\"h\"}\n", true},
		{"data: {\"content\": \"x\"}\n", true}, {"data: {\"arguments\":\"\",\"arguments\":\"{\"}\n", true}, {"data: {\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\"}}\n", true},
		{"data: {\"content\":\n", false}, {"data: {\"content\":\"\n", false},
	} {
		// In one piece and byte by byte.
		if got, _ := firstToken([]byte(c.in), 0); got != c.want {
			t.Errorf("%q: %v", c.in, got)
		}
		found, from := false, 0
		for i := 0; i <= len(c.in) && !found; i++ {
			found, from = firstToken([]byte(c.in[:i]), from)
		}
		if found != c.want {
			t.Errorf("%q byte by byte: %v", c.in, found)
		}
	}
}

func TestReadIncompleteAnswers(t *testing.T) {
	for _, c := range []struct {
		raw    string
		stream bool
	}{
		{"", false}, {"[]", false}, {"{}", false}, {`{"error":{"message":"x"},"choices":[{"message":{"content":"a"}}]}`, false}, {"", true}, {"data: {}\n\n", true},
		{"data: {broken\n\ndata: [DONE]\n\n", true}, {"data: {\"type\":\"response.output_text.delta\",\"delta\":3}\n\ndata: {\"type\":\"response.completed\"}\n\n", true},
	} {
		if a := read([]byte(c.raw), c.stream); a.complete {
			t.Errorf("%q counts as complete", c.raw)
		}
	}
	p := corpus.Prompt{Values: []corpus.Value{{Text: "ES11"}}, Tool: "t"}
	ok := answer{complete: true, text: "n ES11", args: `{"text":"n ES11"}`}
	for name, c := range map[string]struct {
		change func(*answer)
		want   load.Class
	}{
		"good": {func(*answer) {}, load.OK}, "incomplete": {func(a *answer) { a.complete = false }, load.Truncated},
		"value missing": {func(a *answer) { a.text = "n" }, load.Wrong}, "marker left": {func(a *answer) { a.text += " [PII:DNI:x:1]" }, load.Wrong},
		"of another request": {func(a *answer) { a.text = "m ES11" }, load.Wrong}, "arguments are no JSON": {func(a *answer) { a.args = `{"text":"n ES11"` }, load.Wrong},
		"arguments are no object": {func(a *answer) { a.args = `"n ES11"` }, load.Wrong}, "marker in arguments": {func(a *answer) { a.args = `{"text":"n [PII:DNI:x:1]"}` }, load.Wrong},
	} {
		a := ok
		c.change(&a)
		if got := check(a, p, "n"); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestSavings(t *testing.T) {
	cfg := &config.GatewayConfig{Backends: []config.Backend{
		{Name: "small", Tier: config.TierS, Capabilities: []string{config.CapChat}, Pricing: config.Pricing{InputPer1M: 1, OutputPer1M: 2}},
		{Name: "big", Tier: config.TierXXL, Capabilities: []string{config.CapChat}, Pricing: config.Pricing{InputPer1M: 10, OutputPer1M: 20, CachedPer1M: 5}},
		{Name: "images", Tier: config.TierXL, Capabilities: []string{"imageGen"}},
	}}
	turns := make([]corpus.Turn, 5)
	d := turnResult{outcome: answered, in: 1e6, out: 1e6, usage: true}
	small, big, none := d, d, d
	small.backend, small.in = "small", 2e6 // the gateway added text
	big.backend, big.cached = "big", 5e5
	none.usage = false
	loop := turnResult{outcome: blockLoop}
	s, err := savings(cfg, turns, []turnResult{d, d, d, none, d}, []turnResult{small, big, loop, small, {outcome: failed}})
	if err != nil {
		t.Fatal(err)
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	// small: 2*1 + 2 = 4; big: 0.5*10 + 0.5*5 + 20 = 27.5; everything on big: 2 * 30; on small: 2 * 3.
	if s.Turns != 2 || !near(s.GatewayUSD, 31.5) || len(s.Pins) != 2 || s.Pins[0].Backend != "big" || !near(s.Pins[0].USD, 60) || !near(s.Pins[0].SavingsPct, 47.5) ||
		!near(s.Pins[1].USD, 6) || !near(s.Pins[1].SavingsPct, -425) || s.LoopTurns != 1 || !near(s.LoopUSD, 30) {
		t.Errorf("savings = %+v", s)
	}
	stranger := small
	stranger.backend = "other"
	for name, c := range map[string]struct {
		cfg    *config.GatewayConfig
		target turnResult
	}{"no backend": {&config.GatewayConfig{}, small}, "unknown backend": {cfg, stranger}, "nothing answered": {cfg, loop}} {
		if _, err := savings(c.cfg, turns[:1], []turnResult{d}, []turnResult{c.target}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestRefusals(t *testing.T) {
	for raw, want := range map[string]string{
		"": failed, `{"error":{"type":"x","code":"gdpr_art9_blocked"}}`: failed, `{"error":{"type":"topology_policy_violation","code":"gdpr_art9_blocked"}}`: blockArt9,
		`{"error":{"type":"topology_policy_violation","code":"tool_loop_detected"}}`: blockLoop, `{"error":{"type":"topology_policy_violation","code":"other"}}`: blockOther,
	} {
		if got := refusal([]byte(raw)); got != want {
			t.Errorf("%s: %s, want %s", raw, got, want)
		}
	}
}

func TestWarnings(t *testing.T) {
	good := load.Summary{Requests: 10, Classes: map[string]int{"ok": 10}}
	for name, c := range map[string]struct {
		change func(*Row)
		want   string
	}{
		"nothing":    {func(*Row) {}, ""},
		"lag":        {func(r *Row) { r.Direct.Lag.P99 = 3 }, "generator was late"},
		"small lag":  {func(r *Row) { r.Direct.Lag.P99, r.Overhead.P99 = 3, 100 }, ""},
		"impossible": {func(r *Row) { r.Overhead.P50 = -1 }, "too noisy"},
	} {
		r := Row{Direct: good, Target: good}
		c.change(&r)
		r.warn()
		if got := strings.Join(r.Warnings, "\n"); (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
	if got := (Leaks{WithValues: 3}).values(); got != "not measured" {
		t.Errorf("an upstream without statistics: %q", got)
	}
}

func TestNonce(t *testing.T) {
	seen := map[string]bool{}
	for i := range 20000 {
		b := []byte(corpus.Nonce)
		putNonce(b, i)
		if seen[string(b)] {
			t.Fatalf("nonce %s twice", b)
		}
		seen[string(b)] = true
	}
}
