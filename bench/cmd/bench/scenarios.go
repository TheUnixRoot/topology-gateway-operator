package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/load"
	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/mock"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Names of the scenarios.
const (
	passthrough = "passthrough"
	hotPath     = "production-hotpath"
	finops      = "finops-privacy-corpus"
)

// bench is one run of the command.
type bench struct {
	scenario, api, model string
	streams              []bool
	plan                 load.Plan
	rounds, maxTokens    int
	baseline, target     *client
	pid                  int                   // 0 = no reading of /proc
	prices               *config.GatewayConfig // nil = no savings
	log                  func(format string, a ...any)
}

// Evidence that the target did the work that the scenario is about, from the headers of its answers.
type Evidence struct {
	Answers  int `json:"answers"`
	Domain   int `json:"domain"`
	Card     int `json:"card"`
	Redacted int `json:"redacted"`
}

// Leaks counted by the mock upstream, warm-up included.
type Leaks struct {
	Measured     bool  `json:"measured"` // false: the upstream has no /stats, which does not mean that nothing leaked
	WithValues   int64 `json:"requestsWithValues"`
	LeakRequests int64 `json:"leakRequests"`
	Upstream     int64 `json:"upstreamRequests"`
	Art9Requests int64 `json:"art9Requests"`
}

func (l *Leaks) add(sent int64, s *mock.Stats) {
	l.WithValues += sent
	if s != nil {
		l.LeakRequests, l.Upstream, l.Art9Requests = l.LeakRequests+s.LeakRequests, l.Upstream+s.Requests, l.Art9Requests+s.Art9Requests
	}
	l.Measured = s != nil
}

// Row is one load scenario in one mode.
type Row struct {
	Scenario string       `json:"scenario"`
	API      string       `json:"api"`
	Mode     string       `json:"mode"` // json | sse
	Direct   load.Summary `json:"direct"`
	Target   load.Summary `json:"target"`
	// Differences between the percentiles of both, which are not percentiles of the added time.
	Overhead     load.Percentiles `json:"differenceOfPercentilesMS"`
	OverheadTTFT load.Percentiles `json:"differenceOfTTFTPercentilesMS"`
	Usage        *load.Usage      `json:"targetUsage,omitempty"`
	UsageError   string           `json:"targetUsageError,omitempty"`
	Evidence     Evidence         `json:"evidence"`
	DirectLeaks  Leaks            `json:"directLeaks"` // the control: here the detector must find everything
	TargetLeaks  Leaks            `json:"targetLeaks"`
	Warnings     []string         `json:"warnings"`
}

func body(api, model string, p corpus.Prompt, stream bool, maxTokens int) map[string]any {
	b := map[string]any{"model": model}
	schema := map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}, "required": []any{"text"}}
	const about = "Opens a support ticket."
	user := []any{map[string]any{"role": "user", "content": p.User}}
	var tool map[string]any
	switch api {
	case apiResponses:
		b["instructions"], b["input"], b["max_output_tokens"] = p.System, p.User, maxTokens
		tool = map[string]any{"type": "function", "name": p.Tool, "description": about, "parameters": schema}
	case apiMessages:
		b["system"], b["messages"], b["max_tokens"] = p.System, user, maxTokens
		tool = map[string]any{"name": p.Tool, "description": about, "input_schema": schema}
	default:
		b["messages"], b["max_tokens"] = append([]any{map[string]any{"role": "system", "content": p.System}}, user...), maxTokens
		tool = map[string]any{"type": "function", "function": map[string]any{"name": p.Tool, "description": about, "parameters": schema}}
	}
	if p.Tool != "" {
		b["tools"] = []any{tool}
	}
	if stream {
		b["stream"] = true
		if api == apiChat {
			b["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	return b
}

// template is an encoded request with a hole for the nonce.
type template struct {
	prompt corpus.Prompt
	raw    []byte
	at     int
}

func putNonce(b []byte, n int) {
	for i := len(corpus.Nonce) - 1; i >= 0; i-- {
		b[i] = byte('a' + n%26)
		n /= 26
	}
}

const (
	sawDomain = 1 << iota
	sawCard
	sawRedacted
)

// load measures one mode of a load scenario: the same timetable and the same bodies, directly against the upstream and through the
// target, in the order ABBA, so that a machine that gets slower with time does not count against one of them.
func (b *bench) load(ctx context.Context, prompts []corpus.Prompt, stream bool) (*Row, error) {
	templates := make([]template, len(prompts))
	for i, p := range prompts {
		raw := oai.Encode(body(b.api, b.model, p, stream, b.maxTokens))
		templates[i] = template{p, raw, bytes.Index(raw, []byte(corpus.Nonce))}
	}
	row := &Row{Scenario: b.scenario, API: b.api, Mode: "json", Warnings: []string{}}
	if stream {
		row.Mode = "sse"
	}
	var direct, target []*load.Result
	var used load.Usage
	marks := make([]uint8, b.plan.Requests())
	one := func(c *client, round int) error {
		buf := make([]buffers, b.plan.Concurrency)
		clear(marks)
		send := func(ctx context.Context, w, i int, due time.Time) load.Sample {
			t, x := &templates[i%len(templates)], &buf[w]
			x.request = append(x.request[:0], t.raw...)
			nonce := x.request[t.at : t.at+len(corpus.Nonce)]
			putNonce(nonce, round*len(marks)+i)
			s, h := c.post(ctx, paths[b.api], x, stream, due)
			if s.Class != load.OK {
				return s
			}
			// From here on nothing counts as latency.
			if h.Get("X-Topology-Domain") != "" {
				marks[i] |= sawDomain
			}
			if h.Get("X-Topology-Cards") != "" {
				marks[i] |= sawCard
			}
			if h.Get("X-Topology-PII-Redacted") == "true" {
				marks[i] |= sawRedacted
			}
			s.Class = check(read(x.answer, stream), t.prompt, string(nonce))
			return s
		}
		b.reset(ctx)
		var m *load.Monitor
		var broken error
		res, err := load.Run(ctx, b.plan, send, func() {
			if c == b.target && b.pid > 0 {
				m, broken = load.Watch(b.pid)
			}
		})
		if err != nil {
			return err
		}
		if m != nil {
			u, err := m.Stop()
			broken = err
			used.CPUSeconds, used.Seconds = used.CPUSeconds+u.CPUSeconds, used.Seconds+u.Seconds
			used.AvgRSSMiB, used.PeakRSSMiB, used.Processes = used.AvgRSSMiB+u.AvgRSSMiB/float64(b.rounds), max(used.PeakRSSMiB, u.PeakRSSMiB), max(used.Processes, u.Processes)
		}
		if broken != nil {
			row.UsageError = broken.Error()
		}
		stats, sent := b.stats(ctx), int64(0)
		for _, s := range res.Samples {
			if s.Class != load.Dropped && len(prompts[0].Values) > 0 {
				sent++
			}
		}
		if c == b.target {
			target = append(target, res)
			row.TargetLeaks.add(sent, stats)
			for i := b.plan.Measured(); i < len(marks); i++ {
				if res.Samples[i].Class == load.OK {
					row.Evidence.Answers++
					row.Evidence.Domain += int(marks[i] & sawDomain)
					row.Evidence.Card += int(marks[i] & sawCard / sawCard)
					row.Evidence.Redacted += int(marks[i] & sawRedacted / sawRedacted)
				}
			}
		} else {
			direct = append(direct, res)
			row.DirectLeaks.add(sent, stats)
		}
		return nil
	}
	for round := range b.rounds {
		order := []*client{b.baseline, b.target}
		if round%2 == 1 {
			slices.Reverse(order)
		}
		for _, c := range order {
			name := "target"
			if c == b.baseline {
				name = "direct"
			}
			b.log("%s %s %s, round %d of %d: %s", b.scenario, b.api, row.Mode, round+1, b.rounds, name)
			if err := one(c, round); err != nil {
				return nil, err
			}
		}
	}
	row.Direct, row.Target = load.Summarize(direct...), load.Summarize(target...)
	row.Overhead, row.OverheadTTFT = row.Target.Latency.Minus(row.Direct.Latency), row.Target.TTFT.Minus(row.Direct.TTFT)
	if used.Seconds > 0 {
		row.Usage = &used
	}
	row.warn()
	return row, nil
}

// check says whether an answer is complete, belongs to its request and has every original value.
func check(a answer, p corpus.Prompt, nonce string) load.Class {
	if !a.complete {
		return load.Truncated
	}
	if p.Tool != "" && (!validArgs(a.args) || !holds(a.args, nonce, p.Values)) {
		return load.Wrong
	}
	if !holds(a.text, nonce, p.Values) {
		return load.Wrong
	}
	return load.OK
}

func holds(text, nonce string, values []corpus.Value) bool {
	for _, v := range values {
		if !strings.Contains(text, v.Text) {
			return false
		}
	}
	return strings.Contains(text, nonce) && !strings.Contains(text, "[PII:")
}

func (r *Row) warn() {
	add := func(format string, a ...any) { r.Warnings = append(r.Warnings, fmt.Sprintf(format, a...)) }
	for _, x := range []struct {
		name string
		s    load.Summary
	}{{"direct", r.Direct}, {"target", r.Target}} {
		if n := x.s.Classes[load.Dropped.String()]; n > 0 {
			add("%s: %d of %d requests were dropped because every slot was taken. The percentiles leave them out and look better than the truth.", x.name, n, x.s.Requests)
		}
		if n := x.s.Requests - x.s.Classes[load.Dropped.String()] - x.s.Classes[load.OK.String()]; n > 0 {
			add("%s: %d of %d requests failed. The percentiles only cover the good answers.", x.name, n, x.s.Requests)
		}
		// Lag that is comparable to the difference being measured means that the generator, not the target, is what was measured.
		if x.s.Lag.P99 > 1 && x.s.Lag.P99 > r.Overhead.P99/4 {
			add("%s: the generator was late by %.2f ms at p99. The tail of the latency is partly its own.", x.name, x.s.Lag.P99)
		}
	}
	if r.Overhead.P50 < 0 {
		add("the target was faster than the direct runs at p50, which is impossible: the machine was too noisy for this measurement.")
	}
}

// reset and stats use the control endpoints of the mock. Another upstream does not have them.
func (b *bench) reset(ctx context.Context) { _, _ = b.control(ctx, http.MethodDelete) }

func (b *bench) stats(ctx context.Context) *mock.Stats {
	raw, err := b.control(ctx, http.MethodGet)
	var s mock.Stats
	if err != nil || json.Unmarshal(raw, &s) != nil || s.LeakValues == nil {
		return nil
	}
	return &s
}

func (b *bench) control(ctx context.Context, method string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, b.baseline.base+"/stats", nil)
	if err != nil {
		return nil, err
	}
	res, err := b.baseline.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err == nil && res.StatusCode >= 300 {
		err = errors.New(res.Status)
	}
	return raw, err
}
