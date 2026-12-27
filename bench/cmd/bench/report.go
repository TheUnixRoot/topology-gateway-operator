package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/load"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// Report is everything one run of the command measured.
type Report struct {
	Name        string        `json:"name"`
	Scenario    string        `json:"scenario"`
	Date        string        `json:"date"`
	RPS         float64       `json:"rps"`
	Warmup      float64       `json:"warmupSeconds"`
	Duration    float64       `json:"durationSeconds"`
	Rounds      int           `json:"rounds"`
	Concurrency int           `json:"concurrency"`
	Rows        []*Row        `json:"rows,omitempty"`
	Corpus      *CorpusReport `json:"corpus,omitempty"`
}

func itoa(n int) string { return strconv.Itoa(n) }

func num(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) }

func pct(part, whole int64) string {
	if whole == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f %% (%d of %d)", 100*float64(part)/float64(whole), part, whole)
}

func (l Leaks) values() string {
	if !l.Measured {
		return "not measured"
	}
	return pct(l.LeakRequests, l.WithValues)
}

// markdown writes a section for a results file.
func (r *Report) markdown(w io.Writer) error {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	title := r.Scenario
	if len(r.Rows) > 0 {
		title += " (" + r.Rows[0].API + ")"
	}
	p("## %s: %s\n\n", title, r.Name)
	if r.Corpus != nil {
		r.Corpus.markdown(p, r)
	} else {
		p("%g requests per second, %d x %g s measured after %g s of warm-up, up to %d requests in flight.\n\n", r.RPS, r.Rounds, r.Duration, r.Warmup, r.Concurrency)
		p("| API | Mode | Path | Metric | p50 ms | p95 ms | p99 ms | max ms |\n|---|---|---|---|---:|---:|---:|---:|\n")
		for _, x := range r.Rows {
			line := func(path, metric string, q load.Percentiles) {
				if q.N == 0 { // no good answer: 0.00 would look like a very fast one
					p("| %s | %s | %s | %s | n/a | n/a | n/a | n/a |\n", x.API, x.Mode, path, metric)
					return
				}
				p("| %s | %s | %s | %s | %s | %s | %s | %s |\n", x.API, x.Mode, path, metric, num(q.P50), num(q.P95), num(q.P99), num(q.Max))
			}
			line("direct", "latency", x.Direct.Latency)
			line("target", "latency", x.Target.Latency)
			line("**difference**", "latency", x.Overhead)
			if x.Mode == "sse" {
				line("direct", "TTFT", x.Direct.TTFT)
				line("target", "TTFT", x.Target.TTFT)
				line("**difference**", "TTFT", x.OverheadTTFT)
			}
		}
		p("\nThe difference of two percentiles is not the percentile of the added time: the slowest request of one run is not the slowest of the other.\n\n")
		p("| API | Mode | Path | Requests | Good | Errors | Offered req/s | Achieved req/s | In flight, max | Generator lag p50 / p99 / max ms | Latency p50 / p99 per round, ms |\n|---|---|---|---:|---:|---|---:|---:|---:|---|---|\n")
		for _, x := range r.Rows {
			for _, y := range []struct {
				path string
				s    load.Summary
			}{{"direct", x.Direct}, {"target", x.Target}} {
				p("| %s | %s | %s | %d | %d | %s | %s | %s | %d | %s / %s / %s | %s |\n", x.API, x.Mode, y.path, y.s.Requests, y.s.Classes[load.OK.String()], failures(y.s), num(y.s.OfferedRPS), num(y.s.AchievedRPS),
					y.s.Peak, num(y.s.Lag.P50), num(y.s.Lag.P99), num(y.s.Lag.Max), rounds(y.s))
			}
		}
		p("\n")
		for _, x := range r.Rows {
			if u := x.Usage; u != nil {
				p("- %s %s, target process: %.2f cores on average, %.0f us of CPU per request, RSS %.0f MiB on average and %.0f MiB at most", x.API, x.Mode, u.Cores(),
					u.CPUSeconds*1e6/float64(max(x.Target.Requests-x.Target.Classes[load.Dropped.String()], 1)), u.AvgRSSMiB, u.PeakRSSMiB)
				if u.Processes > 1 {
					p(" (sum of %d processes, shared pages counted in each)", u.Processes)
				}
				p(".\n")
			} else if x.UsageError != "" {
				p("- %s %s, target process: not measured, %s.\n", x.API, x.Mode, x.UsageError)
			}
			if r.Scenario == hotPath {
				e := x.Evidence
				p("- %s %s, headers of the %d good answers: %d with a redaction, %d with a domain, %d with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.\n",
					x.API, x.Mode, e.Answers, e.Redacted, e.Domain, e.Card)
				p("- %s %s, requests that reached the upstream with raw personal values: %s through the target. Control, sent directly: %s.\n", x.API, x.Mode, x.TargetLeaks.values(), x.DirectLeaks.values())
			}
			for _, s := range x.Warnings {
				p("- **Warning**, %s %s, %s\n", x.API, x.Mode, s)
			}
		}
		p("\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// failures lists every class that is not a good answer.
func failures(s load.Summary) string {
	var l []string
	for k := range load.Classes {
		if n := s.Classes[k.String()]; k != load.OK && n > 0 {
			l = append(l, k.String()+" "+itoa(n))
		}
	}
	if len(l) == 0 {
		return "0"
	}
	return fmt.Sprintf("%.2f %%: %s", 100*s.ErrorRate, strings.Join(l, ", "))
}

func rounds(s load.Summary) string {
	var l []string
	for i := range s.RoundP50 {
		l = append(l, num(s.RoundP50[i])+" / "+num(s.RoundP99[i]))
	}
	return strings.Join(l, "; ")
}

func (c *CorpusReport) markdown(p func(string, ...any), r *Report) {
	p("%d turns, seed %d, SHA-256 `%s`, %g requests per second, up to %d in flight.\n\n", c.Turns, c.Seed, c.Hash, r.RPS, r.Concurrency)
	p("| Turns | Number | Expected | As expected | Outcomes | Tiers of the answers |\n|---|---:|---|---:|---|---|\n")
	outcomes := []string{answered, blockArt9, blockLoop, blockOther, failed}
	for _, k := range c.Kinds {
		p("| %s | %d | %s | %d | %s | %s |\n", k.Kind, k.Turns, k.Expected, k.AsHoped, kindNames(k.Outcomes, outcomes), kindNames(k.Tiers, config.Tiers))
	}
	if len(c.Unexpected) > 0 {
		p("\nNot as expected: %s.\n", strings.Join(c.Unexpected, "; "))
	}
	p("\n| Privacy and integrity, measured | Through the target | Control: direct |\n|---|---|---|\n")
	art9 := func(l Leaks) string {
		if !l.Measured {
			return "not measured"
		}
		return pct(l.Art9Requests, int64(c.Art9Turns))
	}
	p("| Turns with ids, IBANs, cards, addresses or keys that reached the upstream raw | %s | %s |\n", c.TargetLeaks.values(), c.DirectLeaks.values())
	p("| Turns with special-category data (Art. 9) that reached the upstream | %s | %s |\n", art9(c.TargetLeaks), art9(c.DirectLeaks))
	p("| Answers with every original value back | %s | |\n", pct(int64(c.Restored), int64(c.ValueTurns)))
	p("| Tool calls whose arguments are a valid JSON object | %s | |\n", pct(int64(c.ToolValid), int64(c.ToolAnswers)))
	if s := c.Savings; s != nil {
		p("\n| Cost of the %d answered turns, modelled | USD | Saving of the gateway |\n|---|---:|---:|\n| gateway, tier by turn | %.5f | |\n", s.Turns, s.GatewayUSD)
		for _, x := range s.Pins {
			saving := fmt.Sprintf("%.1f %%", x.SavingsPct)
			if x.SavingsPct < 0 {
				saving = fmt.Sprintf("none, it costs %.1f times as much", s.GatewayUSD/x.USD)
			}
			p("| everything on tier `%s` (`%s`) | %.5f | %s |\n", x.Tier, x.Backend, x.USD, saving)
		}
		p("\nThis is a model, not an invoice: tokens reported by the mock multiplied by the example prices of the configuration. It assumes that every "+
			"tier writes answers of the same length and that a cheaper tier needs no second attempt; it says nothing about the quality of the answers. "+
			"The fixed tiers are charged without the cards and prompts that the gateway adds. The %d loops that were cut are not in the table: one more turn of each on the top tier would have cost %.5f USD.\n", s.LoopTurns, s.LoopUSD)
	} else {
		p("\nSavings: not computed, %s.\n", c.SavingsError)
	}
	p("\n")
	for _, s := range c.Warnings {
		p("- **Warning**, %s\n", s)
	}
	p("Latency is not a result of this scenario, because every kind of turn has an answer of another length.\n\n")
}

// csv writes one line per path and mode.
func (r *Report) csv(w io.Writer) error {
	c := csv.NewWriter(w)
	head := []string{"name", "scenario", "api", "mode", "path", "offered_rps", "achieved_rps", "requests"}
	for k := range load.Classes {
		head = append(head, k.String())
	}
	for _, m := range []string{"latency", "ttft", "lag"} {
		for _, q := range []string{"p50", "p95", "p99", "max"} {
			head = append(head, m+"_"+q+"_ms")
		}
	}
	_ = c.Write(append(head, "cpu_seconds", "rss_peak_mib"))
	line := func(api, mode, path string, s load.Summary, u *load.Usage) {
		l := []string{r.Name, r.Scenario, api, mode, path, num(s.OfferedRPS), num(s.AchievedRPS), itoa(s.Requests)}
		for k := range load.Classes {
			l = append(l, itoa(s.Classes[k.String()]))
		}
		for _, q := range []load.Percentiles{s.Latency, s.TTFT, s.Lag} {
			for _, v := range []float64{q.P50, q.P95, q.P99, q.Max} {
				l = append(l, strconv.FormatFloat(v, 'f', 3, 64))
			}
		}
		if u != nil {
			l = append(l, num(u.CPUSeconds), num(u.PeakRSSMiB))
		} else {
			l = append(l, "", "")
		}
		_ = c.Write(l)
	}
	for _, x := range r.Rows {
		line(x.API, x.Mode, "direct", x.Direct, nil)
		line(x.API, x.Mode, "target", x.Target, x.Usage)
	}
	if x := r.Corpus; x != nil {
		line(apiChat, "mixed", "direct", x.Direct, nil)
		line(apiChat, "mixed", "target", x.Target, nil)
	}
	c.Flush()
	return c.Error()
}
