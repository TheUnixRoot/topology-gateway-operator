// Package load generates requests at a constant rate, whatever the target does with them, and measures them from the moment they
// were due. A closed loop, or a clock that starts when a request is really sent, hides the time that requests wait for a slow target:
// that mistake is known as coordinated omission.
package load

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Plan is a timetable that is fixed before the first request. Nothing that happens during the run changes it.
type Plan struct {
	RPS              float64
	Warmup, Duration time.Duration
	// Count of requests. When it is set, Warmup and Duration do not apply.
	Count int
	// Concurrency is the most requests in flight. A request that is due when all of them are taken is dropped and counted.
	Concurrency int
}

const maxRequests = 5_000_000 // 200 MB of samples

// Validate reports a plan that cannot run.
func (p Plan) Validate() error {
	switch {
	case !(p.RPS > 0 && p.RPS <= 1e6):
		return errors.New("the rate must be over 0 and up to 1000000 requests per second")
	case p.Concurrency < 1 || p.Concurrency > 100_000:
		return errors.New("the concurrency must be between 1 and 100000")
	case p.Count < 0 || p.Warmup < 0 || p.Duration < 0:
		return errors.New("negative duration")
	case p.Count == 0 && p.Duration == 0:
		return errors.New("nothing to measure: no duration")
	case float64(p.Count) > maxRequests || p.RPS*(p.Warmup+p.Duration).Seconds() > maxRequests:
		return errors.New("too many requests for one run")
	case p.Requests() == 0:
		return errors.New("the rate gives no request within the duration")
	}
	return nil
}

// At is the time of request i after the start. It is computed from i, not added up, so that errors do not accumulate.
func (p Plan) At(i int) time.Duration {
	return time.Duration(float64(i) / p.RPS * float64(time.Second))
}

// Requests is the size of the timetable.
func (p Plan) Requests() int {
	if p.Count > 0 {
		return p.Count
	}
	n := int(p.RPS * (p.Warmup + p.Duration).Seconds())
	for n > 0 && p.At(n-1) >= p.Warmup+p.Duration {
		n--
	}
	for p.At(n) < p.Warmup+p.Duration {
		n++
	}
	return n
}

// Measured is the index of the first request after the warm-up.
func (p Plan) Measured() int {
	if p.Count > 0 {
		return 0
	}
	i := int(p.RPS * p.Warmup.Seconds())
	for i > 0 && p.At(i-1) >= p.Warmup {
		i--
	}
	for p.At(i) < p.Warmup {
		i++
	}
	return i
}

// Class of an outcome.
type Class uint8

// Classes. Every request of the timetable ends in exactly one of them.
const (
	Dropped   Class = iota // never sent: no free slot when it was due
	OK                     // a complete answer that passed its checks
	Blocked                // refused by the policy of the target
	HTTP4xx                // refused for another reason
	HTTP5xx                //
	Timeout                //
	Network                // connection refused, reset or closed
	Truncated              // a stream without its last event
	Wrong                  // a complete answer with the wrong content
	Classes
)

var classNames = [Classes]string{"dropped", "ok", "blocked", "http_4xx", "http_5xx", "timeout", "network", "truncated", "wrong_answer"}

func (c Class) String() string { return classNames[c] }

// Sample is one request. Its times are measured from the moment it was due.
type Sample struct {
	Due     time.Duration // since the start of the run
	Lag     time.Duration // how late the generator sent it
	TTFT    time.Duration // until the first token of a stream; 0 for JSON
	Latency time.Duration // until the last byte
	Class   Class
}

// Send makes request i and describes it. A worker makes one request at a time, so it can keep buffers. due is when the request
// should have been sent; Send fills everything but Due.
type Send func(ctx context.Context, worker, i int, due time.Time) Sample

// Result of a run.
type Result struct {
	Plan     Plan
	Samples  []Sample // the whole timetable, warm-up included
	Peak     int      // most requests in flight
	Finished time.Duration
}

// Run sends the requests of a plan and waits for the last answer. onMeasure runs once when the warm-up is over; it may be nil.
// When the context ends, the rest of the timetable is not sent and the error says so.
func Run(ctx context.Context, p Plan, send Send, onMeasure func()) (*Result, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	n, measured := p.Requests(), p.Measured()
	res := &Result{Plan: p, Samples: make([]Sample, n)}
	// The slots are counted here and not by the channel: a worker frees its slot when the answer ends, not when it gets to run again.
	var inflight atomic.Int64
	jobs := make(chan int, p.Concurrency)
	var wg sync.WaitGroup
	start := time.Now().Add(10 * time.Millisecond) // the workers are ready by then
	for w := range p.Concurrency {
		wg.Go(func() {
			for i := range jobs {
				s := send(ctx, w, i, start.Add(p.At(i)))
				s.Due = p.At(i)
				res.Samples[i] = s
				inflight.Add(-1)
			}
		})
	}
	var err error
	planned := n
	for i := range n {
		for err = ctx.Err(); err == nil; err = ctx.Err() {
			d := time.Until(start.Add(p.At(i)))
			if d <= 0 {
				break
			}
			sleep(min(d, 100*time.Millisecond)) // in steps, to notice the end of the context
		}
		if err != nil {
			planned = i
			break
		}
		if i == measured && onMeasure != nil {
			onMeasure()
		}
		if inflight.Load() >= int64(p.Concurrency) {
			res.Samples[i] = Sample{Due: p.At(i), Class: Dropped}
			continue
		}
		res.Peak = max(res.Peak, int(inflight.Add(1)))
		jobs <- i // never blocks: the channel has room for every slot
	}
	close(jobs)
	wg.Wait()
	res.Samples = res.Samples[:planned] // only now: the workers were still writing
	res.Finished = time.Since(start)
	return res, err
}
