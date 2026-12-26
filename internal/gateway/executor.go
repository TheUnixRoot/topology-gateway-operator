package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// maxSlotWait is how long a task waits for a slot before it goes back to the queue. Most of its hour is then left for the call.
const maxSlotWait = 20 * time.Minute

var errNotNow = errors.New("the backend cannot take the task now")

// Executor runs stored tasks through the same pipeline as live traffic, on the off-peak backends whose window is open.
type Executor struct {
	srv *Server

	mu   sync.Mutex
	sems map[string]*slots
}

type slots struct {
	limit int
	busy  int
	free  chan struct{} // closed and replaced when a slot is released
}

var _ batch.Executor = (*Executor)(nil)

// NewExecutor returns the executor used by the batch store.
func NewExecutor(s *Server) *Executor { return &Executor{srv: s, sems: map[string]*slots{}} }

// offpeak says whether a backend can run stored tasks. One in passthrough mode cannot: the credential of the client is never stored.
func offpeak(b *config.Backend) bool {
	return b.Has(config.CapBatch) && b.Batch.Mode != config.BatchProvider && b.Auth != config.AuthPassthrough
}

func offpeakOpen(b *config.Backend, now time.Time, force bool) bool {
	return offpeak(b) && (force || !nextOpening(b, now).After(now))
}

// nextOpening returns now while the window of a backend is open, else the moment it opens next.
func nextOpening(b *config.Backend, now time.Time) time.Time {
	w, err := config.ParseWindow(b.Batch.WindowUTC)
	if err != nil { // the configuration was validated
		return now.Add(24 * time.Hour)
	}
	if w.Contains(now) {
		return now
	}
	y, m, d := now.UTC().Date()
	at := time.Date(y, m, d, 0, w.Start, 0, 0, time.UTC)
	if !at.After(now) {
		at = at.AddDate(0, 0, 1)
	}
	return at
}

// opens returns when the task can run: now while the window of a suitable backend is open, else the next time one opens, zero
// without any suitable backend. From then on the turn only sees the backends that are open now.
func (t *turn) opens(now time.Time, force bool) (at time.Time) {
	t.allow = offpeak
	for _, b := range t.candidates() {
		next := now
		if !force {
			next = nextOpening(b, now)
		}
		if at.IsZero() || next.Before(at) {
			at = next
		}
	}
	t.allow = func(b *config.Backend) bool { return offpeakOpen(b, now, force) }
	return at
}

// Slots is the number of tasks that may run now.
func (x *Executor) Slots(now time.Time, force bool) int {
	n := 0
	cfg := x.srv.snap.Load().cfg
	for i := range cfg.Backends {
		if b := &cfg.Backends[i]; offpeakOpen(b, now, force) {
			n += b.Batch.MaxConcurrency
		}
	}
	return n
}

// Retention of finished tasks: the longest one any off-peak backend asks for.
func (x *Executor) Retention() time.Duration {
	h := 0
	cfg := x.srv.snap.Load().cfg
	for i := range cfg.Backends {
		if b := &cfg.Backends[i]; offpeak(b) {
			h = max(h, b.Batch.RetentionHours)
		}
	}
	if h == 0 {
		h = 72
	}
	return time.Duration(h) * time.Hour
}

func (x *Executor) slot(b *config.Backend) *slots {
	s := x.sems[b.Name]
	if s == nil {
		s = &slots{free: make(chan struct{})}
		x.sems[b.Name] = s
	}
	s.limit = b.Batch.MaxConcurrency
	return s
}

func (x *Executor) hasRoom(b *config.Backend) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	s := x.slot(b)
	return s.busy < s.limit
}

// acquire waits for a slot of the backend, so that maxConcurrency also holds while a task fails over.
func (x *Executor) acquire(ctx context.Context, b *config.Backend) error {
	for {
		x.mu.Lock()
		s := x.slot(b)
		if s.busy < s.limit {
			s.busy++
			x.mu.Unlock()
			return nil
		}
		wait := s.free
		x.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

func (x *Executor) release(name string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if s := x.sems[name]; s != nil {
		s.busy--
		close(s.free)
		s.free = make(chan struct{})
	}
}

// Execute runs one task. The payload was redacted before it was stored; the guard still looks at it again, so that a policy that
// became stricter in the meantime applies.
func (x *Executor) Execute(ctx context.Context, task batch.Task, force bool) (batch.Outcome, error) {
	kind, ok := taskEndpoints[task.Endpoint]
	if !ok {
		return batch.Outcome{Status: http.StatusBadRequest, Error: "unknown_endpoint"}, nil
	}
	body, err := oai.DecodeObject(task.Payload)
	if err != nil {
		return batch.Outcome{Status: http.StatusBadRequest, Error: "invalid_payload"}, nil
	}
	t := x.srv.newTurn(kind.ep, kind.capability)
	t.mode, t.batchMode, t.localOnly = config.ModeBatch, config.BatchOffpeak, task.LocalOnly
	t.ev.Endpoint = string(guard.EndpointBatchTask)
	if t.ep == guard.EndpointChat && isVision(body) {
		t.capability = config.CapVision
	}
	t.tenant, t.session = task.Tenant, task.ID
	t.model(body)
	t.allow = offpeak
	fail := func(e *oai.Error) batch.Outcome {
		t.finish(e.Status)
		o := batch.Outcome{Status: e.Status, Body: json.RawMessage(oai.Encode(e.Body())), Error: e.Code}
		// The policy refused the task for good, unless it is only the local backend that is missing at the moment.
		reason, _ := e.Extra["reason"].(string)
		o.Retry = e.Status == http.StatusTooManyRequests && e.Type != errPolicy || e.Status >= 500 || reason == noLocalBackend || reason == localBackendDown
		if s, ok := oai.Int(e.Extra["retry_after"]); ok && o.Retry { // every circuit is open: nothing was sent
			o.NotBefore = time.Now().Add(time.Duration(s) * time.Second)
		}
		return o
	}
	if e := t.guardRequest(body, false); e != nil {
		return fail(e), nil
	}
	// The drain runs while any window is open. Without one for this task it has to wait, and nothing may leave before.
	now := time.Now()
	if at := t.opens(now, force); at.After(now) {
		return batch.Outcome{NotBefore: at}, nil
	}
	t.routeRequest(ctx)
	if at := t.opens(now, force); at.After(now) { // the domain can bring an adapter that only a closed backend has
		return batch.Outcome{NotBefore: at}, nil
	}
	t.prefer = x.hasRoom // a free slot is better than waiting for the best backend
	held := ""
	drop := func() {
		if held != "" {
			x.release(held)
			held = ""
		}
	}
	defer drop()
	notNow := false
	t.acquire = func(b *config.Backend) error {
		if held == b.Name {
			return nil // second attempt on the same backend, without the adapter
		}
		drop()
		wait, cancel := context.WithTimeout(ctx, maxSlotWait)
		defer cancel()
		if x.acquire(wait, b) != nil {
			notNow = true
			return errNotNow
		}
		held = b.Name
		if !offpeakOpen(b, time.Now(), force) { // it closed while the task was waiting
			notNow = true
			return errNotNow
		}
		return nil
	}
	res, e := t.call(ctx)
	if notNow {
		return batch.Outcome{NotBefore: t.opens(time.Now(), force)}, nil
	}
	if e != nil {
		return fail(e), ctx.Err()
	}
	out, usage := t.rehydrate(res.Status, res.Body)
	t.finish(res.Status)
	o := batch.Outcome{Status: res.Status, Body: out, Backend: res.Backend.Name}
	if res.Status >= 400 {
		o.Error = "upstream_rejected"
	} else { // a rejected call costs nothing
		t.account(res.Backend, usage)
	}
	return o, nil
}
