package load

import (
	"math"
	"slices"
	"time"
)

// Percentiles in milliseconds, exact: each is a time that was really measured, not an interpolation or the edge of a bucket.
type Percentiles struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

// Rank returns the nearest-rank percentile of sorted values: the smallest one that is not below permille/1000 of them.
func Rank(sorted []time.Duration, permille int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := (len(sorted)*permille + 999) / 1000 // integers: 0.95*n is not exact in floating point
	return sorted[min(max(i, 1), len(sorted))-1]
}

// PercentilesOf sorts the values in place.
func PercentilesOf(d []time.Duration) Percentiles {
	slices.Sort(d)
	return Percentiles{N: len(d), P50: ms(Rank(d, 500)), P95: ms(Rank(d, 950)), P99: ms(Rank(d, 990)), Max: ms(Rank(d, 1000))}
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Minus subtracts percentile by percentile. The result is a difference of percentiles, not a percentile of differences.
func (p Percentiles) Minus(q Percentiles) Percentiles {
	return Percentiles{N: min(p.N, q.N), P50: p.P50 - q.P50, P95: p.P95 - q.P95, P99: p.P99 - q.P99, Max: p.Max - q.Max}
}

// Summary of one or more runs of the same plan. Only requests after the warm-up count.
type Summary struct {
	Requests    int            `json:"requests"` // due after the warm-up
	Classes     map[string]int `json:"classes"`
	Latency     Percentiles    `json:"latencyMS"`      // of the good answers
	TTFT        Percentiles    `json:"ttftMS"`         // of the good answers, streams only
	Lag         Percentiles    `json:"generatorLagMS"` // of everything that was sent
	OfferedRPS  float64        `json:"offeredRPS"`
	AchievedRPS float64        `json:"achievedRPS"` // good answers that ended inside the measured window, per second
	ErrorRate   float64        `json:"errorRate"`   // share of the requests without a good answer, dropped ones included
	Peak        int            `json:"peakInFlight"`
	RoundP50    []float64      `json:"roundP50MS"` // latency of every run, to see how much they differ
	RoundP99    []float64      `json:"roundP99MS"`
}

// Summarize joins the samples of all the runs before it looks for percentiles: percentiles cannot be averaged.
func Summarize(runs ...*Result) Summary {
	s := Summary{Classes: map[string]int{}}
	var latency, ttft, lag []time.Duration
	achieved, seconds := 0, 0.0
	for _, r := range runs {
		s.OfferedRPS, s.Peak = r.Plan.RPS, max(s.Peak, r.Peak)
		from, to := r.Plan.Warmup, r.Plan.Warmup+r.Plan.Duration
		if r.Plan.Count > 0 {
			from, to = 0, r.Finished
		}
		seconds += (to - from).Seconds()
		first, mark := min(r.Plan.Measured(), len(r.Samples)), len(latency)
		for i, x := range r.Samples {
			end := x.Due + x.Latency
			// The answers to the end of the warm-up make up for those that the end of the window cuts off.
			if (x.Class == OK || x.Class == Blocked) && end >= from && end <= to {
				achieved++
			}
			if i < first {
				continue
			}
			s.Requests++
			s.Classes[x.Class.String()]++
			if x.Class != Dropped {
				lag = append(lag, x.Lag)
			}
			if x.Class == OK {
				latency = append(latency, x.Latency)
				if x.TTFT > 0 {
					ttft = append(ttft, x.TTFT)
				}
			}
		}
		round := PercentilesOf(slices.Clone(latency[mark:]))
		s.RoundP50, s.RoundP99 = append(s.RoundP50, round.P50), append(s.RoundP99, round.P99)
	}
	s.Latency, s.TTFT, s.Lag = PercentilesOf(latency), PercentilesOf(ttft), PercentilesOf(lag)
	if seconds > 0 {
		s.AchievedRPS = float64(achieved) / seconds
	}
	if s.Requests > 0 {
		s.ErrorRate = 1 - float64(s.Classes[OK.String()]+s.Classes[Blocked.String()])/float64(s.Requests)
		s.ErrorRate = math.Max(s.ErrorRate, 0)
	}
	return s
}
