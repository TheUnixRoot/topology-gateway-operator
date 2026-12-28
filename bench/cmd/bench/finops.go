package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/load"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Outcomes of a turn of the corpus.
const (
	answered   = "answered"
	blockArt9  = "blocked: art9"
	blockLoop  = "blocked: loop"
	blockOther = "blocked: other"
	failed     = "failed"
)

type turnResult struct {
	outcome       string
	backend, tier string
	in, cached    int64
	out           int64
	usage         bool
	restored      bool // every value that the upstream sent back as a marker has its original again
	toolOK        bool
}

// KindRow sums up the turns of one kind.
type KindRow struct {
	Kind     string         `json:"kind"`
	Turns    int            `json:"turns"`
	Outcomes map[string]int `json:"outcomes"`
	Tiers    map[string]int `json:"tiers"`
	Expected string         `json:"expected"`
	AsHoped  int            `json:"asExpected"`
}

// Pin is the cost of sending every answered turn to one tier.
type Pin struct {
	Tier       string  `json:"tier"`
	Backend    string  `json:"backend"`
	USD        float64 `json:"usd"`
	SavingsPct float64 `json:"savingsPct"` // of the gateway against it; negative when the gateway costs more
}

// Savings is a model: the usage that was measured, multiplied by the prices of the configuration.
type Savings struct {
	Turns      int     `json:"turns"` // answered both directly and through the target
	GatewayUSD float64 `json:"gatewayUSD"`
	Pins       []Pin   `json:"pins"` // most capable tier first
	LoopTurns  int     `json:"loopTurns"`
	LoopUSD    float64 `json:"loopUSD"` // price at the top tier of the turns of loops that were cut; not part of the savings
}

// CorpusReport is the result of the corpus.
type CorpusReport struct {
	Seed         uint64       `json:"seed"`
	Hash         string       `json:"hash"`
	Turns        int          `json:"turns"`
	Direct       load.Summary `json:"direct"`
	Target       load.Summary `json:"target"`
	Kinds        []KindRow    `json:"kinds"`
	DirectLeaks  Leaks        `json:"directLeaks"`
	TargetLeaks  Leaks        `json:"targetLeaks"`
	Art9Turns    int          `json:"art9Turns"`
	ValueTurns   int          `json:"answeredTurnsWithValues"`
	Restored     int          `json:"restored"`
	ToolAnswers  int          `json:"toolAnswers"`
	ToolValid    int          `json:"toolCallsWithValidJSON"`
	Unexpected   []string     `json:"unexpected"` // turns with another outcome than expected
	Savings      *Savings     `json:"savings,omitempty"`
	SavingsError string       `json:"savingsError,omitempty"`
	Warnings     []string     `json:"warnings"`
}

// corpus sends the 500 turns once directly and once through the target.
func (b *bench) corpus(ctx context.Context) (*CorpusReport, error) {
	turns := corpus.Turns(corpus.Seed)
	r := &CorpusReport{Seed: corpus.Seed, Hash: corpus.Hash(turns), Turns: len(turns), Warnings: []string{}, Unexpected: []string{}}
	bodies := make([][]byte, len(turns))
	sensitive := int64(0)
	for i, t := range turns {
		t.Body["model"] = b.model
		bodies[i] = oai.Encode(t.Body)
		if len(t.Values) > 0 {
			sensitive++
		}
		if t.Art9 != "" {
			r.Art9Turns++
		}
	}
	plan := load.Plan{RPS: b.plan.RPS, Count: len(turns), Concurrency: b.plan.Concurrency}
	one := func(c *client) ([]turnResult, load.Summary, Leaks, error) {
		out, buf := make([]turnResult, len(turns)), make([]buffers, plan.Concurrency)
		b.reset(ctx)
		res, err := load.Run(ctx, plan, func(ctx context.Context, w, i int, due time.Time) load.Sample {
			t, x := &turns[i], &buf[w]
			x.request = append(x.request[:0], bodies[i]...)
			// Many people say "thanks". Without a conversation of its own, the gateway would take them for one client in a loop.
			s, h := c.post(ctx, paths[apiChat], x, t.Stream, due, "X-Session-Id", "bench-"+t.ID)
			out[i] = turnResult{outcome: failed, backend: h.Get("X-Topology-Backend"), tier: h.Get("X-Topology-Tier")}
			o := &out[i]
			switch s.Class {
			case load.HTTP4xx:
				if o.outcome = refusal(x.answer); o.outcome != failed {
					s.Class = load.Blocked
				}
			case load.OK:
				a := read(x.answer, t.Stream)
				if !a.complete {
					s.Class = load.Truncated
					break
				}
				o.outcome, o.in, o.cached, o.out, o.usage = answered, a.in, a.cached, a.out, a.usage
				o.toolOK = t.Tools && validArgs(a.args)
				o.restored = holds(a.text, "", t.Echoed) && (!t.Tools || holds(a.args, "", t.Echoed))
				if !o.restored || o.toolOK != t.Tools {
					s.Class = load.Wrong
				}
			}
			return s
		}, nil)
		if err != nil {
			return nil, load.Summary{}, Leaks{}, err
		}
		for i, s := range res.Samples {
			if s.Class == load.Dropped {
				out[i].outcome = failed
			}
		}
		var l Leaks
		l.add(sensitive, b.stats(ctx))
		return out, load.Summarize(res), l, nil
	}
	b.log("%s: %d turns, direct", b.scenario, len(turns))
	direct, sum, leaks, err := one(b.baseline)
	if err != nil {
		return nil, err
	}
	r.Direct, r.DirectLeaks = sum, leaks
	b.log("%s: %d turns, target", b.scenario, len(turns))
	target, sum, leaks, err := one(b.target)
	if err != nil {
		return nil, err
	}
	r.Target, r.TargetLeaks = sum, leaks
	r.tally(turns, target)
	if b.prices == nil {
		r.SavingsError = "no --config with prices was given"
	} else if r.Savings, err = savings(b.prices, turns, direct, target); err != nil {
		r.SavingsError = err.Error()
	}
	for _, x := range []struct {
		name string
		s    load.Summary
	}{{"direct", r.Direct}, {"target", r.Target}} {
		if x.s.ErrorRate > 0 {
			r.Warnings = append(r.Warnings, x.name+": some turns failed; every figure below leaves them out.")
		}
	}
	return r, nil
}

// refusal reads the error envelope of the gateway.
func refusal(raw []byte) string {
	var e struct {
		Error struct{ Type, Code string }
	}
	if json.Unmarshal(raw, &e) != nil || e.Error.Type != "topology_policy_violation" {
		return failed
	}
	switch e.Error.Code {
	case "gdpr_art9_blocked":
		return blockArt9
	case "tool_loop_detected", "identical_request_loop":
		return blockLoop
	}
	return blockOther
}

func (r *CorpusReport) tally(turns []corpus.Turn, target []turnResult) {
	for _, k := range corpus.Kinds {
		row := KindRow{Kind: string(k.Kind), Outcomes: map[string]int{}, Tiers: map[string]int{}, Expected: answered}
		switch k.Kind {
		case corpus.Loop:
			row.Expected = blockLoop
		case corpus.Art9:
			row.Expected = blockArt9
		}
		for i, t := range turns {
			if t.Kind != k.Kind {
				continue
			}
			o := target[i]
			row.Turns++
			row.Outcomes[o.outcome]++
			if o.outcome == row.Expected {
				row.AsHoped++
			} else {
				r.Unexpected = append(r.Unexpected, t.ID+" "+o.outcome)
			}
			if o.outcome != answered {
				continue
			}
			if o.tier != "" {
				row.Tiers[o.tier]++
			}
			if len(t.Echoed) > 0 {
				r.ValueTurns++
				if o.restored {
					r.Restored++
				}
			}
			if t.Tools {
				r.ToolAnswers++
				if o.toolOK {
					r.ToolValid++
				}
			}
		}
		r.Kinds = append(r.Kinds, row)
	}
}

func cost(p config.Pricing, o turnResult) float64 {
	cached := p.CachedPer1M
	if cached == 0 {
		cached = p.InputPer1M
	}
	return (float64(o.in-o.cached)*p.InputPer1M + float64(o.cached)*cached + float64(o.out)*p.OutputPer1M) / 1e6
}

// savings compares what the turns cost where the gateway sent them with what they would cost on one fixed tier. The fixed tiers get
// the usage of the direct run: without a gateway there are no cards and prompts to pay for either.
func savings(cfg *config.GatewayConfig, turns []corpus.Turn, direct, target []turnResult) (*Savings, error) {
	s := &Savings{}
	var pins []*config.Backend
	for _, tier := range slices.Backward(config.Tiers) {
		for i := range cfg.Backends { // ordered by priority
			if b := &cfg.Backends[i]; b.Tier == tier && b.Has(config.CapChat) {
				pins = append(pins, b)
				s.Pins = append(s.Pins, Pin{Tier: tier, Backend: b.Name})
				break
			}
		}
	}
	if len(pins) == 0 {
		return nil, errors.New("the configuration has no chat backend")
	}
	for i := range turns {
		d, t := direct[i], target[i]
		if d.outcome != answered || !d.usage {
			continue
		}
		if t.outcome == blockLoop {
			s.LoopTurns++
			s.LoopUSD += cost(pins[0].Pricing, d)
		}
		if t.outcome != answered || !t.usage {
			continue
		}
		b := cfg.Backend(t.backend)
		if b == nil {
			return nil, errors.New("the target does not say which backend of the configuration answered")
		}
		s.Turns++
		s.GatewayUSD += cost(b.Pricing, t)
		for k, p := range pins {
			s.Pins[k].USD += cost(p.Pricing, d)
		}
	}
	if s.Turns == 0 {
		return nil, errors.New("no turn was answered on both sides with its usage")
	}
	for k := range s.Pins {
		if s.Pins[k].USD > 0 {
			s.Pins[k].SavingsPct = 100 * (1 - s.GatewayUSD/s.Pins[k].USD)
		}
	}
	return s, nil
}

func kindNames(m map[string]int, order []string) string {
	var l []string
	for _, k := range order {
		if m[k] > 0 {
			l = append(l, k+" "+itoa(m[k]))
		}
	}
	if len(l) == 0 {
		return "-"
	}
	return strings.Join(l, ", ")
}
