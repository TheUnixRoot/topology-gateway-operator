package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/upstream"
)

var errNotNow = errors.New("the backend cannot take the task now")

// failedPause is how long tasks that wait for a slot leave a backend alone that failed one of them without opening its circuit.
const failedPause = time.Minute

// Executor runs stored tasks through the same pipeline as live traffic, on the off-peak backends whose window is open.
type Executor struct {
	srv *Server

	mu     sync.Mutex
	busy   map[string]int       // calls by backend
	failed map[string]time.Time // when a backend failed a task that then waited for the others; until it answers again
}

var _ batch.Executor = (*Executor)(nil)

// NewExecutor returns the executor used by the batch store.
func NewExecutor(s *Server) *Executor {
	return &Executor{srv: s, busy: map[string]int{}, failed: map[string]time.Time{}}
}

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

// waitsFor names the backends that can run the task, now or in their window, for Room.
func (t *turn) waitsFor() string {
	t.allow = offpeak
	var names []string
	for _, b := range t.candidates() {
		names = append(names, b.Name)
	}
	slices.Sort(names) // the order of the candidates changes with the load
	return t.sn.waitPrefix() + strings.Join(names, ",")
}

func (sn *snapshot) waitPrefix() string { return strconv.FormatInt(sn.loadedAt.UnixNano(), 36) + ":" }

// Room is the number of tasks that the backends of a waitsFor can take now. After a change of the configuration it is not known
// which backends those are, so the tasks have to be tried again.
func (x *Executor) Room(waitsFor string, now time.Time, force bool) (n int) {
	sn := x.srv.snap.Load()
	list, ok := strings.CutPrefix(waitsFor, sn.waitPrefix())
	if !ok {
		return x.Slots(now, force)
	}
	names := strings.Split(list, ",")
	for _, st := range sn.client.Status() {
		if st.Breaker == upstream.StateOpen || !slices.Contains(names, st.Name) {
			continue
		}
		if b := sn.cfg.Backend(st.Name); offpeakOpen(b, now, force) {
			free := max(x.free(b), 0)
			at, bad := x.failedAt(st.Name)
			if bad && now.Sub(at) < failedPause {
				continue
			}
			if bad || st.Breaker == upstream.StateHalfOpen { // it lets one call through
				free = min(free, 1)
			}
			n += free
		}
	}
	return n
}

// free is the number of free slots of a backend. It is negative for a while after a reload that lowers the limit.
func (x *Executor) free(b *config.Backend) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return b.Batch.MaxConcurrency - x.busy[b.Name]
}

func (x *Executor) failedAt(name string) (time.Time, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	at, bad := x.failed[name]
	return at, bad
}

// markFailed remembers the backends that were called in vain, so that the waiting tasks do not all try them again at once.
func (x *Executor) markFailed(fallback []string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, f := range fallback {
		if name, outcome, _ := strings.Cut(f, "="); outcome != upstream.OutcomeBreakerOpen {
			x.failed[name] = time.Now()
		}
	}
}

func (x *Executor) markAnswered(name string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.failed, name)
}

func (x *Executor) hasRoom(b *config.Backend) bool { return x.free(b) > 0 }

// acquire takes a slot of the backend, so that maxConcurrency also holds while a task fails over.
func (x *Executor) acquire(b *config.Backend) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.busy[b.Name] >= b.Batch.MaxConcurrency {
		return false
	}
	x.busy[b.Name]++
	return true
}

func (x *Executor) release(name string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.busy[name]--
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
	t.stored, t.mode, t.batchMode, t.localOnly = true, config.ModeBatch, config.BatchOffpeak, task.LocalOnly
	t.ev.Endpoint = string(guard.EndpointBatchTask)
	if t.ep == guard.EndpointChat && isVision(body) {
		t.capability = config.CapVision
	}
	t.tenant = task.Tenant
	team := t.sn.cfg.Team(task.Team)
	if team == nil {
		team, ok = auth.TeamFor(t.sn.cfg.Teams, nil) // the policy went away
		if task.Team != "" && team == nil && len(t.sn.cfg.Teams) > 0 {
			e := errNoTeam(nil) // what the user gets for a new request
			return batch.Outcome{Status: e.Status, Body: json.RawMessage(oai.Encode(e.Body())), Error: e.Code}, nil
		}
	}
	t.join(team)
	for _, ep := range []guard.Endpoint{t.ep, guard.EndpointBatchTask} {
		if e := t.mayUse(ep); e != nil {
			return batch.Outcome{Status: e.Status, Body: json.RawMessage(oai.Encode(e.Body())), Error: e.Code}, nil
		}
	}
	if team != nil && team.Budget != nil && team.Budget.Action == config.ActionBlock {
		return batch.Outcome{NotBefore: time.Now().Add(teamRetry)}, nil // it keeps its attempts until there is budget again
	}
	t.model(body)
	t.allow = offpeak
	fail := func(e *oai.Error) batch.Outcome {
		if e.Code == "budget_exceeded" { // the budget leaves no backend for it now
			return batch.Outcome{NotBefore: time.Now().Add(teamRetry)}
		}
		t.finish(e.Status)
		o := batch.Outcome{Status: e.Status, Body: json.RawMessage(oai.Encode(e.Body())), Error: e.Code}
		// The policy refused the task for good, unless it is only the local backend that is missing at the moment.
		reason, _ := e.Extra["reason"].(string)
		o.Retry = e.Status == http.StatusTooManyRequests && e.Type != errPolicy || e.Status >= 500 || reason == noLocalBackend || reason == localBackendDown
		if s, ok := oai.Int(e.Extra["retry_after"]); ok && o.Retry { // every circuit is open: nothing was sent
			o.NotBefore, o.WaitsFor = time.Now().Add(time.Duration(s)*time.Second), t.waitsFor()
		}
		return o
	}
	if e := t.guardRequest(body, false); e != nil {
		return fail(e), nil
	}
	// The drain runs while any window is open. Without one for this task it has to wait, and nothing may leave before.
	now := time.Now()
	if at := t.opens(now, force); at.After(now) {
		return batch.Outcome{NotBefore: at, WaitsFor: t.waitsFor()}, nil
	}
	if open := t.candidates(); len(open) > 0 && !slices.ContainsFunc(open, x.hasRoom) { // no need to route it now
		return batch.Outcome{NotBefore: now, WaitsFor: t.waitsFor()}, nil
	}
	if e := t.routeRequest(ctx); e != nil {
		return fail(e), nil
	}
	if at := t.opens(now, force); at.After(now) { // the domain can bring an adapter that only a closed backend has
		return batch.Outcome{NotBefore: at, WaitsFor: t.waitsFor()}, nil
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
	full, stale := false, false
	t.acquire = func(b *config.Backend) error {
		if held != b.Name { // else it is the second attempt, without the adapter
			drop()
			if !x.acquire(b) {
				full = true
				return errNotNow
			}
			held = b.Name
		}
		// The window closed or the configuration changed since the task was inspected: it has to start over.
		if stale = !offpeakOpen(b, time.Now(), force) || x.srv.snap.Load() != t.sn; stale {
			return errNotNow
		}
		return nil
	}
	res, e := t.call(ctx)
	switch {
	case stale:
		return batch.Outcome{NotBefore: time.Now()}, nil
	case full:
		x.markFailed(t.fallback)
		return batch.Outcome{NotBefore: time.Now(), WaitsFor: t.waitsFor()}, nil
	}
	if e != nil {
		return fail(e), ctx.Err()
	}
	x.markAnswered(res.Backend.Name)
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
