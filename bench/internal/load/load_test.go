package load

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestRank(t *testing.T) {
	seq := func(n int) []time.Duration {
		out := make([]time.Duration, n)
		for i := range out {
			out[i] = time.Duration(i + 1)
		}
		return out
	}
	for _, c := range []struct{ n, permille, want int }{
		{0, 500, 0}, {1, 500, 1}, {1, 990, 1}, {2, 500, 1}, {3, 500, 2}, {4, 500, 2}, {10, 950, 10}, {20, 950, 19}, {21, 950, 20},
		{99, 990, 99}, {100, 990, 99}, {101, 990, 100}, {100, 950, 95}, {1000, 990, 990}, {100, 1000, 100}, {100, 0, 1},
	} {
		if got := Rank(seq(c.n), c.permille); got != time.Duration(c.want) {
			t.Errorf("Rank(1..%d, %d) = %d, want %d", c.n, c.permille, got, c.want)
		}
	}
	// The definition, on values with ties: at least q of the values are not above the result, and that is not so for any smaller one.
	r := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		d := make([]time.Duration, 1+r.IntN(300))
		for i := range d {
			d[i] = time.Duration(r.IntN(50))
		}
		slices.Sort(d)
		for _, q := range []int{500, 950, 990, 1000} {
			got := Rank(d, q)
			upTo := func(v time.Duration) int { i, _ := slices.BinarySearch(d, v+1); return i }
			if upTo(got)*1000 < q*len(d) || !slices.Contains(d, got) || (got > 0 && upTo(got-1)*1000 >= q*len(d)) {
				t.Fatalf("Rank(%v, %d) = %d", d, q, got)
			}
		}
	}
}

func TestPercentiles(t *testing.T) {
	d := []time.Duration{4 * time.Millisecond, time.Millisecond, 3 * time.Millisecond, 2500 * time.Microsecond}
	p := PercentilesOf(d)
	if p != (Percentiles{N: 4, P50: 2.5, P95: 4, P99: 4, Max: 4}) {
		t.Errorf("percentiles = %+v", p)
	}
	if got := p.Minus(Percentiles{N: 3, P50: 1, P95: 5, P99: 3, Max: 4}); got != (Percentiles{N: 3, P50: 1.5, P95: -1, P99: 1}) {
		t.Errorf("difference = %+v", got)
	}
	if PercentilesOf(nil) != (Percentiles{}) {
		t.Error("nothing was measured, but there is a result")
	}
}

func TestPlan(t *testing.T) {
	for _, c := range []struct {
		p               Plan
		total, measured int
	}{
		{Plan{RPS: 100, Warmup: time.Second, Duration: 2 * time.Second}, 300, 100},
		{Plan{RPS: 3, Duration: time.Second}, 3, 0},
		{Plan{RPS: 0.5, Warmup: time.Second, Duration: 3 * time.Second}, 2, 1},
		{Plan{RPS: 7, Warmup: 100 * time.Millisecond, Duration: 350 * time.Millisecond}, 4, 1},
		{Plan{RPS: 333.3, Warmup: 1100 * time.Millisecond, Duration: 7 * time.Second}, 2700, 367},
		{Plan{RPS: 10, Count: 7, Warmup: time.Hour}, 7, 0},
	} {
		c.p.Concurrency = 1
		if err := c.p.Validate(); err != nil {
			t.Errorf("%+v: %v", c.p, err)
		}
		n, m := c.p.Requests(), c.p.Measured()
		if n != c.total || m != c.measured {
			t.Errorf("%+v: %d requests, %d before the measurement; want %d and %d", c.p, n, m, c.total, c.measured)
		}
		if end := c.p.Warmup + c.p.Duration; c.p.Count == 0 && (c.p.At(n-1) >= end || c.p.At(n) < end || c.p.At(m) < c.p.Warmup) {
			t.Errorf("%+v: the timetable does not match the window", c.p)
		}
	}
	// Request number 1000000 of a rate that is no exact fraction is still on time.
	if at, want := (Plan{RPS: 300}).At(3_000_000), 10_000*time.Second; (at - want).Abs() > time.Microsecond {
		t.Errorf("the timetable drifts: %s", at-want)
	}
	good := Plan{RPS: 1, Duration: time.Second, Concurrency: 1}
	for name, change := range map[string]func(*Plan){
		"no rate": func(p *Plan) { p.RPS = 0 }, "NaN": func(p *Plan) { p.RPS = math.NaN() }, "infinite": func(p *Plan) { p.RPS = math.Inf(1) },
		"no slots": func(p *Plan) { p.Concurrency = 0 }, "no time": func(p *Plan) { p.Duration = 0 }, "negative": func(p *Plan) { p.Warmup = -1 },
		"negative count": func(p *Plan) { p.Count = -1 }, "too long": func(p *Plan) { p.RPS, p.Duration = 1e6, time.Hour }, "too many": func(p *Plan) { p.Count = 1e8 },
		"too many slots": func(p *Plan) { p.Concurrency = 1e6 },
	} {
		p := good
		change(&p)
		if p.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := Run(t.Context(), p, nil, nil); err == nil {
			t.Errorf("%s: it ran", name)
		}
	}
}

// server answers one request at a time, as a target with a queue does.
type server struct {
	free chan struct{}
	work func(i int) time.Duration
}

func newServer(work func(int) time.Duration) *server {
	s := &server{free: make(chan struct{}, 1), work: work}
	s.free <- struct{}{}
	return s
}

func (s *server) send(_ context.Context, _, i int, due time.Time) Sample {
	x := Sample{Lag: time.Since(due), Class: OK}
	<-s.free
	sleep(s.work(i))
	s.free <- struct{}{}
	x.Latency = time.Since(due)
	return x
}

// A target that stops for 200 ms delays the 20 requests that were due meanwhile. A closed loop would see one slow request.
func TestStallIsSeenByEveryRequestThatWasDue(t *testing.T) {
	s := newServer(func(i int) time.Duration {
		if i == 10 {
			return 200 * time.Millisecond
		}
		return 0
	})
	res, err := Run(t.Context(), Plan{RPS: 100, Count: 50, Concurrency: 50}, s.send, nil)
	if err != nil {
		t.Fatal(err)
	}
	slow := 0
	for i, x := range res.Samples {
		if x.Class != OK || x.Due != time.Duration(i)*10*time.Millisecond {
			t.Fatalf("request %d: %+v", i, x)
		}
		if i > 10 && i < 30 {
			if want := 200*time.Millisecond - time.Duration(i-10)*10*time.Millisecond; x.Latency < want-2*time.Millisecond {
				t.Errorf("request %d waited %s, want %s or more", i, x.Latency, want)
			}
		}
		if x.Latency > 20*time.Millisecond {
			slow++
		}
	}
	if slow < 17 {
		t.Errorf("%d slow requests, the wait was omitted", slow)
	}
	if sum := Summarize(res); sum.Latency.P50 > 200 || sum.Latency.Max < 199 || sum.Requests != 50 || sum.ErrorRate != 0 {
		t.Errorf("summary = %+v", sum)
	}
}

// An overloaded target must not slow down the generator: what has no slot is dropped at once and counted.
func TestOverloadDropsAndKeepsTheTimetable(t *testing.T) {
	const slots = 4
	gate, sent, most, now := make(chan struct{}), atomic.Int64{}, atomic.Int64{}, atomic.Int64{}
	time.AfterFunc(300*time.Millisecond, func() { close(gate) })
	res, err := Run(t.Context(), Plan{RPS: 200, Warmup: 100 * time.Millisecond, Duration: 400 * time.Millisecond, Concurrency: slots},
		func(_ context.Context, worker, _ int, due time.Time) Sample {
			if worker < 0 || worker >= slots {
				t.Errorf("worker %d", worker)
			}
			sent.Add(1)
			for n := now.Add(1); ; {
				if m := most.Load(); n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			x := Sample{Class: OK, Lag: time.Since(due)}
			<-gate
			x.Latency = time.Since(due)
			now.Add(-1)
			return x
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dropped := 0
	for i, x := range res.Samples {
		if x.Class == Dropped {
			dropped++
			if x.Latency != 0 || x.Due != res.Plan.At(i) {
				t.Fatalf("dropped request %d: %+v", i, x)
			}
		}
		if i < slots && x.Class != OK {
			t.Errorf("request %d was dropped with free slots", i)
		}
		if i >= slots && i < 50 && x.Class != Dropped {
			t.Errorf("request %d found a slot while all were taken", i)
		}
	}
	if len(res.Samples) != 100 || int(sent.Load())+dropped != 100 || res.Peak != slots || most.Load() > slots {
		t.Errorf("%d samples, %d sent, %d dropped, peak %d, %d at once", len(res.Samples), sent.Load(), dropped, res.Peak, most.Load())
	}
	s := Summarize(res)
	if s.Requests != 80 || s.Classes["dropped"]+s.Classes["ok"] != 80 || s.Classes["dropped"] < 36 || s.Latency.N != s.Classes["ok"] || s.Lag.N != s.Classes["ok"] {
		t.Errorf("summary = %+v", s)
	}
	if want := float64(s.Classes["dropped"]) / 80; math.Abs(s.ErrorRate-want) > 1e-9 {
		t.Errorf("error rate = %v, want %v", s.ErrorRate, want)
	}
	if res.Finished > 5*time.Second {
		t.Errorf("the run took %s", res.Finished)
	}
}

func TestMeasurementBeginsAfterTheWarmup(t *testing.T) {
	calls := 0
	begin := time.Now()
	_, err := Run(t.Context(), Plan{RPS: 100, Warmup: 100 * time.Millisecond, Duration: 50 * time.Millisecond, Concurrency: 2},
		func(_ context.Context, _, _ int, due time.Time) Sample { return Sample{Class: OK} }, func() {
			calls++
			if d := time.Since(begin); d < 100*time.Millisecond {
				t.Errorf("the measurement began after %s", d)
			}
		})
	if err != nil || calls != 1 {
		t.Errorf("%d calls, %v", calls, err)
	}
}

func TestCancelEndsTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := Run(ctx, Plan{RPS: 100, Duration: time.Hour, Concurrency: 8}, func(ctx context.Context, _, i int, _ time.Time) Sample {
		if i == 5 {
			cancel()
		}
		<-ctx.Done() // the requests in flight end with the context
		return Sample{Class: Network}
	}, nil)
	if !errors.Is(err, context.Canceled) || len(res.Samples) < 6 || len(res.Samples) > 100 {
		t.Fatalf("%d samples, %v", len(res.Samples), err)
	}
	for i, x := range res.Samples {
		if i < 6 && x.Class != Network {
			t.Errorf("sample %d: %+v", i, x)
		}
	}
	Summarize(res) // shorter than the plan
}

func TestSummaryJoinsSamplesAndNotPercentiles(t *testing.T) {
	p := Plan{RPS: 1, Warmup: time.Second, Duration: 4 * time.Second}
	run := func(d ...int) *Result {
		r := &Result{Plan: p, Samples: []Sample{{Latency: time.Hour, Class: OK}}} // warm-up
		for i, x := range d {
			r.Samples = append(r.Samples, Sample{Due: p.At(i + 1), Latency: time.Duration(x) * time.Millisecond, TTFT: time.Millisecond, Class: OK})
		}
		return r
	}
	a, b := run(1, 1, 1, 1), run(9, 9, 9, 9)
	b.Peak = 3
	b.Samples[2].Class, b.Samples[3].Class = HTTP5xx, Blocked
	s := Summarize(a, b)
	if s.Requests != 8 || s.Latency != (Percentiles{N: 6, P50: 1, P95: 9, P99: 9, Max: 9}) || s.TTFT.N != 6 || s.Lag.N != 8 || s.Peak != 3 {
		t.Errorf("summary = %+v", s)
	}
	if !slices.Equal(s.RoundP50, []float64{1, 9}) || !slices.Equal(s.RoundP99, []float64{1, 9}) {
		t.Errorf("rounds = %v %v", s.RoundP50, s.RoundP99)
	}
	if s.Classes["http_5xx"] != 1 || s.Classes["blocked"] != 1 || s.ErrorRate != 0.125 || s.OfferedRPS != 1 || s.AchievedRPS != 7.0/8 {
		t.Errorf("summary = %+v", s)
	}
	if e := Summarize(); e.Requests != 0 || e.AchievedRPS != 0 || e.ErrorRate != 0 {
		t.Errorf("nothing = %+v", e)
	}
}

// Answers that end after the window are not throughput of the window.
func TestAchievedRateOfASlowTarget(t *testing.T) {
	r := &Result{Plan: Plan{RPS: 10, Duration: time.Second}}
	for i := range 10 {
		r.Samples = append(r.Samples, Sample{Due: r.Plan.At(i), Latency: time.Duration(i) * 200 * time.Millisecond, Class: OK})
	}
	if s := Summarize(r); s.AchievedRPS != 4 { // 0, 0.3, 0.6 and 0.9 s
		t.Errorf("achieved = %v", s.AchievedRPS)
	}
}

func TestClassNames(t *testing.T) {
	seen := map[string]bool{}
	for c := range Classes {
		if n := c.String(); n == "" || seen[n] {
			t.Errorf("class %d is called %q", c, n)
		} else {
			seen[n] = true
		}
	}
}
