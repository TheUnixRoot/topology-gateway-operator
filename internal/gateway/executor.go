package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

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

func offpeakOpen(b *config.Backend, now time.Time, force bool) bool {
	if !b.Has(config.CapBatch) || (b.Batch.Mode != config.BatchOffpeak && b.Batch.Mode != config.BatchBoth) {
		return false
	}
	w, err := config.ParseWindow(b.Batch.WindowUTC)
	return force || (err == nil && w.Contains(now))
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
		if b := &cfg.Backends[i]; b.Has(config.CapBatch) && b.Batch.Mode != config.BatchProvider {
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
	now := time.Now()
	t.allow = func(b *config.Backend) bool { return offpeakOpen(b, now, force) }
	fail := func(e *oai.Error) batch.Outcome {
		t.finish(e.Status)
		o := batch.Outcome{Status: e.Status, Body: json.RawMessage(oai.Encode(e.Body())), Error: e.Code}
		o.Retry = e.Status == http.StatusTooManyRequests && e.Type != errPolicy || e.Status >= 500
		return o
	}
	if e := t.guardRequest(body, false); e != nil {
		return fail(e), nil
	}
	t.routeRequest(ctx)
	open := t.allow
	for _, b := range t.candidates() {
		if x.hasRoom(b) { // prefer a backend with a free slot over waiting for a better one
			t.allow = func(b *config.Backend) bool { return open(b) && x.hasRoom(b) }
			break
		}
	}
	held := ""
	drop := func() {
		if held != "" {
			x.release(held)
			held = ""
		}
	}
	defer drop()
	t.acquire = func(b *config.Backend) error {
		if held == b.Name {
			return nil // second attempt on the same backend, without the adapter
		}
		drop()
		if err := x.acquire(ctx, b); err != nil {
			return err
		}
		held = b.Name
		return nil
	}
	res, e := t.call(ctx)
	if e != nil {
		return fail(e), ctx.Err()
	}
	out, usage := t.rehydrate(res.Status, res.Body)
	t.account(res.Backend, usage)
	t.finish(res.Status)
	o := batch.Outcome{Status: res.Status, Body: out, Backend: res.Backend.Name}
	if res.Status >= 400 {
		o.Error = "upstream_rejected"
	}
	return o, nil
}
