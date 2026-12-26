package upstream

import (
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// Breaker states, as reported by Status and OnBreaker.
const (
	StateClosed   = "closed"
	StateOpen     = "open"
	StateHalfOpen = "half-open"
)

type verdict int

const (
	neutral verdict = iota // says nothing about the health of the backend
	success
	failure
)

// token ties a call to the breaker generation that admitted it: the result of a call that started before a state change is
// counted, but cannot change the state again.
type token struct {
	gen   uint64
	probe bool
}

type transition struct{ from, to string }

// circuits of one backend. Embeddings have their own: the router calls them in the background, and an endpoint that is broken
// there says nothing about the one that answers clients. Their state is never published as the state of the backend.
type circuits struct{ main, embeddings *breaker }

func newCircuits(name string, now func() time.Time, on func(string, string, string)) *circuits {
	return &circuits{newBreaker(name, now, on), newBreaker(name, now, nil)}
}

func (c *circuits) of(capability string) *breaker {
	if capability == config.CapEmbeddings {
		return c.embeddings
	}
	return c.main
}

// status is the state of the main circuit with the calls of both.
func (c *circuits) status() BackendStatus {
	s, e := c.main.status(), c.embeddings.status()
	s.Requests += e.Requests
	s.Failures += e.Failures
	return s
}

// breaker is one circuit of a backend: closed -> open after N consecutive failures -> half-open after the pause (one probe) -> closed.
type breaker struct {
	name string
	now  func() time.Time
	on   func(backend, from, to string)

	mu          sync.Mutex
	state       string
	gen         uint64
	consecutive int
	openUntil   time.Time
	probing     bool
	retired     bool
	requests    int64
	failures    int64
	events      []transition

	notifyMu sync.Mutex // keeps the callbacks in the order of the transitions
}

func newBreaker(name string, now func() time.Time, on func(string, string, string)) *breaker {
	return &breaker{name: name, now: now, on: on, state: StateClosed}
}

// move changes the state. The caller holds mu and calls notify after releasing it.
func (b *breaker) move(to string) {
	if b.on != nil && !b.retired {
		b.events = append(b.events, transition{b.state, to})
	}
	b.state = to
	b.gen++
	b.probing = false
}

// notify delivers the pending transitions without holding mu, so that the callback may read the status.
func (b *breaker) notify() {
	if b.on == nil {
		return
	}
	b.notifyMu.Lock()
	defer b.notifyMu.Unlock()
	for {
		b.mu.Lock()
		if len(b.events) == 0 {
			b.mu.Unlock()
			return
		}
		e := b.events[0]
		b.events = b.events[1:]
		b.mu.Unlock()
		b.on(b.name, e.from, e.to)
	}
}

// acquire admits a call. Every admitted call must be finished with done.
func (b *breaker) acquire() (token, bool) {
	b.mu.Lock()
	if b.state == StateOpen && !b.now().Before(b.openUntil) {
		b.move(StateHalfOpen)
	}
	ok := b.state == StateClosed || (b.state == StateHalfOpen && !b.probing)
	t := token{gen: b.gen, probe: b.state == StateHalfOpen}
	if ok {
		b.requests++
		b.probing = t.probe
	}
	b.mu.Unlock()
	b.notify()
	return t, ok
}

// done reports the result of an admitted call.
func (b *breaker) done(t token, v verdict, cfg config.Breaker) {
	b.mu.Lock()
	if v == failure {
		b.failures++
	}
	if t.gen == b.gen {
		switch v {
		case success:
			b.consecutive = 0
			if t.probe {
				b.move(StateClosed)
			}
		case failure:
			b.consecutive++
			if t.probe || b.consecutive >= max(cfg.FailureThreshold, 1) {
				b.openUntil = b.now().Add(time.Duration(max(cfg.OpenDurationSeconds, 1)) * time.Second)
				b.move(StateOpen)
			}
		case neutral:
			if t.probe {
				b.probing = false
			}
		}
	}
	b.mu.Unlock()
	b.notify()
}

// promote closes the circuit when the probe is a stream that has started, instead of blocking everybody else until the
// stream ends. The returned token carries the rest of the stream. A normal call keeps its token.
func (b *breaker) promote(t token) token {
	if !t.probe {
		return t
	}
	b.mu.Lock()
	if t.gen == b.gen {
		b.consecutive = 0
		b.move(StateClosed)
		t.gen = b.gen
	}
	t.probe = false
	b.mu.Unlock()
	b.notify()
	return t
}

// retryAfter returns the seconds until the next probe, at least 1.
func (b *breaker) retryAfter() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != StateOpen {
		return 1
	}
	return max(int((b.openUntil.Sub(b.now())+time.Second-1)/time.Second), 1)
}

// retire is called when the backend leaves the configuration: observers see the circuit closed and nothing more after that.
func (b *breaker) retire() {
	b.mu.Lock()
	if b.state != StateClosed {
		b.move(StateClosed)
	}
	b.retired = true
	b.mu.Unlock()
	b.notify()
}

func (b *breaker) status() BackendStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := BackendStatus{Name: b.name, Breaker: b.state, ConsecutiveFailures: b.consecutive, Requests: b.requests, Failures: b.failures}
	if b.state == StateOpen {
		if b.now().Before(b.openUntil) {
			u := b.openUntil
			s.OpenUntil = &u
		} else {
			// The next call is a probe. Reporting "open" could keep a pod unready, and so without the traffic that closes it.
			s.Breaker = StateHalfOpen
		}
	}
	return s
}
