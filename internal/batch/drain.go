package batch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	defaultRetention = 72 * time.Hour
	defaultBackoff   = time.Minute
	taskTimeout      = time.Hour
	drainPoll        = time.Second
	// After this many retries in a row the backends are considered down, and the drain pauses instead of burning the attempts
	// of the whole queue.
	outageStreak  = 3
	outagePause   = 5 * time.Second
	outagePauseMx = 5 * time.Minute

	endShutdown = "shutdown"
)

// Modes of the drain mark in the store, which survives a restart.
const (
	drainNone = iota
	drainNormal
	drainForced
)

func drainMode(force bool) int {
	if force {
		return drainForced
	}
	return drainNormal
}

// ending is what the end of one execution says about the backends.
type ending int

const (
	silent   ending = iota // nothing: the task was deferred, deleted or interrupted
	answered               // they work
	failing                // the task has to be retried
)

// drainRun is the one drain that may be active.
type drainRun struct {
	done              chan struct{}
	force             atomic.Bool
	processed, failed atomic.Int64
}

func (r *drainRun) result(state string, pending int64) DrainResult {
	return DrainResult{State: state, Pending: pending, Processed: r.processed.Load(), Failed: r.failed.Load()}
}

// drain starts a drain, or joins the active one. With wait it returns when the drain ends or ctx does; the drain itself
// does not depend on ctx.
func (s *Server) drain(ctx context.Context, force, wait bool) (DrainResult, error) {
	run, res, err := s.startDrain(ctx, force)
	if err != nil || run == nil || !wait {
		return res, err
	}
	select {
	case <-run.done:
	case <-ctx.Done():
		return DrainResult{}, errUnavailable("the request ended before the drain")
	}
	n, err := s.store.pending(ctx)
	return run.result(DrainFinished, n), err
}

func (s *Server) startDrain(ctx context.Context, force bool) (*drainRun, DrainResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop.Err() != nil {
		return nil, DrainResult{}, errUnavailable("the batch store is shutting down")
	}
	if run := s.run; run != nil {
		if force && !run.force.Swap(true) {
			s.markDrain(drainForced)
			if err := s.store.lift(ctx); err != nil { // the forced drain also runs what waits for its window
				return nil, DrainResult{}, err
			}
		}
		n, err := s.store.pending(ctx)
		return run, run.result(DrainAlreadyRunning, n), err
	}
	pending, err := s.store.prepareDrain(ctx)
	if err != nil {
		return nil, DrainResult{}, err
	}
	state := DrainStarted
	switch {
	case s.exec.Slots(s.now(), force) <= 0:
		state = DrainOutsideWindow
	case pending == 0:
		state = DrainNothingToDo
	default:
		run := &drainRun{done: make(chan struct{})}
		run.force.Store(force)
		s.run = run
		s.markDrain(drainMode(force))
		s.wg.Go(func() { s.loop(run) })
		return run, DrainResult{State: state, Pending: pending}, nil
	}
	s.markDrain(drainNone)
	s.purge()
	return nil, DrainResult{State: state, Pending: pending}, nil
}

// resume goes on with a drain that a restart interrupted. The CronJob would only ask again in the next window.
func (s *Server) resume() {
	ctx, cancel := writeContext()
	defer cancel()
	mode, err := s.store.drainMark(ctx)
	if err == nil && mode != drainNone {
		_, _, err = s.startDrain(ctx, mode == drainForced)
	}
	if err != nil {
		s.log.Error("interrupted batch drain not resumed", "error", err)
	}
}

func (s *Server) markDrain(mode int) {
	ctx, cancel := writeContext()
	defer cancel()
	if err := s.store.setDrainMark(ctx, mode); err != nil {
		s.log.Error("batch store write failed", "op", "mark", "error", err)
	}
}

func (s *Server) loop(run *drainRun) {
	var reason string
	defer func() {
		s.mu.Lock()
		if reason != endShutdown {
			s.markDrain(drainNone)
		}
		s.run = nil
		s.mu.Unlock()
		close(run.done)
	}()
	s.log.Info("batch drain started", "force", run.force.Load())
	reason = s.dispatch(run)
	ctx, cancel := writeContext()
	defer cancel()
	if err := s.store.drained(ctx); err != nil {
		s.log.Error("batch store write failed", "op", "drained", "error", err)
	}
	s.purge()
	s.log.Info("batch drain finished", "reason", reason, "processed", run.processed.Load(), "failed", run.failed.Load())
}

// dispatch starts tasks while there are slots, and returns once nothing is in flight. The window is checked before every task.
func (s *Server) dispatch(run *drainRun) (reason string) {
	var (
		inflight, streak int
		pauseUntil       time.Time
		done             = make(chan ending)
		tick             = time.NewTicker(s.poll)
	)
	defer tick.Stop()
	ended := func(e ending) {
		inflight--
		switch e {
		case answered:
			streak, pauseUntil = 0, time.Time{}
		case failing:
			if streak++; streak >= outageStreak {
				pauseUntil = s.now().Add(min(outagePause<<min(streak-outageStreak, 10), outagePauseMx))
			}
		}
	}
	defer func() {
		for inflight > 0 {
			ended(<-done)
		}
	}()
	for {
		if s.stop.Err() != nil {
			return endShutdown
		}
		now := s.now()
		slots := s.exec.Slots(now, run.force.Load())
		if slots <= 0 {
			return "window_closed"
		}
		if inflight < slots && !now.Before(pauseUntil) {
			t, err := s.claim()
			if err != nil {
				s.log.Error("batch store read failed", "op", "claim", "error", err)
				return "store_error"
			}
			if t != nil {
				inflight++
				s.wg.Go(func() { done <- s.runTask(run, t) })
				continue
			}
			if inflight == 0 {
				ctx, cancel := writeContext()
				n, err := s.store.pending(ctx)
				cancel()
				if err != nil {
					s.log.Error("batch store read failed", "op", "pending", "error", err)
					return "store_error"
				}
				if n == 0 {
					return "queue_empty"
				}
			}
		}
		// The tick notices new tasks, more slots, a closed window, and delayed tasks that became due.
		select {
		case e := <-done:
			ended(e)
		case <-tick.C:
		case <-s.stop.Done():
		}
	}
}

// running is a task that a DELETE can cancel.
type running struct {
	*claimed
	ctx    context.Context
	cancel context.CancelFunc
}

// claim takes a task and registers its cancel function in one step, so that a DELETE never falls in between.
func (s *Server) claim() (*running, error) {
	ctx, cancel := writeContext()
	defer cancel()
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	c, err := s.store.claim(ctx)
	if c == nil || err != nil {
		return nil, err
	}
	r := &running{claimed: c}
	r.ctx, r.cancel = context.WithTimeout(s.kill, taskTimeout)
	s.tasks[c.ID] = r.cancel
	return r, nil
}

// remove deletes a task and cancels it when it is running.
func (s *Server) remove(tenant, id string) error {
	ctx, cancel := writeContext()
	defer cancel()
	s.tasksMu.Lock()
	defer s.tasksMu.Unlock()
	if err := s.store.Delete(ctx, tenant, id); err != nil {
		return err
	}
	if c := s.tasks[id]; c != nil {
		c()
	}
	return nil
}

func (s *Server) runTask(run *drainRun, t *running) ending {
	defer func() {
		s.tasksMu.Lock()
		delete(s.tasks, t.ID)
		s.tasksMu.Unlock()
		t.cancel()
	}()
	force := run.force.Load()
	out, err := s.execute(t, force)
	out, status := settle(out, err, t.Attempts)
	deferred := !out.NotBefore.IsZero()
	ctx, cancel := writeContext()
	defer cancel()

	end := answered
	if out.Retry { // also when it was the last attempt
		end = failing
	}
	var found bool
	switch {
	case status != StatusCompleted && s.kill.Err() != nil:
		// Interrupted by the shutdown: not the fault of the task.
		end = silent
		found, err = s.store.requeue(ctx, t.seq, Outcome{}, time.Time{}, true)
	case deferred:
		if !out.Retry {
			end = silent
		}
		if !force && run.force.Load() { // forced meanwhile: the window does not matter any more
			out.NotBefore = s.now()
		}
		found, err = s.store.requeue(ctx, t.seq, out, out.NotBefore, true)
	case status == StatusPending:
		found, err = s.store.requeue(ctx, t.seq, out, s.now().Add(s.backoff*time.Duration(t.Attempts*t.Attempts)), false)
	default:
		found, err = s.store.finish(ctx, t.seq, status, out)
		if err != nil { // disk full, for example: the short version may still fit
			status = StatusFailed
			found, err = s.store.finish(ctx, t.seq, status, Outcome{Status: out.Status, Backend: out.Backend, Error: "result_not_stored"})
		}
		if found {
			run.processed.Add(1)
			if status == StatusFailed {
				run.failed.Add(1)
			}
		}
	}
	switch {
	case err != nil:
		// The row stays "running"; the next drain or start recovers it.
		s.log.Error("batch store write failed", "op", "finish", "task", t.ID, "error", err)
	case !found:
		s.log.Info("batch task cancelled", "task", t.ID)
		return silent
	case deferred:
		s.log.Debug("batch task deferred", "task", t.ID, "endpoint", t.Endpoint, "until", out.NotBefore, "error", out.Error)
	default:
		s.log.Info("batch task ended", "task", t.ID, "endpoint", t.Endpoint, "status", status, "httpStatus", out.Status, "backend", out.Backend, "attempt", t.Attempts)
	}
	return end
}

func (s *Server) execute(t *running, force bool) (out Outcome, err error) {
	defer func() {
		if p := recover(); p != nil {
			// The value may hold text of the request: only its type is safe to log.
			s.log.Error("batch task panicked", "task", t.ID, "type", fmt.Sprintf("%T", p))
			out, err = Outcome{Status: http.StatusInternalServerError, Error: "internal_error"}, nil
		}
	}()
	return s.exec.Execute(t.ctx, t.Task, force)
}

// settle turns what the executor returned into the next status of the task: completed, failed or pending.
func settle(o Outcome, err error, attempts int) (Outcome, string) {
	if err != nil {
		// Only the code is kept: the text of a foreign error may hold a URL or a piece of the request.
		var e *oai.Error
		o.Body, o.Error, o.Retry, o.NotBefore = nil, "execution_failed", true, time.Time{}
		if errors.As(err, &e) {
			o.Status, o.Error = e.Status, e.Code
			o.Retry = e.Status >= 500 || e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout
		}
	}
	if len(o.Error) > maxErrorText {
		o.Error = strings.ToValidUTF8(o.Error[:maxErrorText], "")
	}
	if len(o.Body) > MaxResult {
		o.Body, o.Error, o.Retry = nil, "result_too_large", false
	} else if len(o.Body) > 0 && !json.Valid(o.Body) {
		o.Body, o.Error, o.Retry = nil, "invalid_result", false
	}
	switch {
	case !o.NotBefore.IsZero(), o.Retry && attempts < MaxAttempts:
		return o, StatusPending
	case !o.Retry && o.Error == "" && o.Status >= 200 && o.Status < 300:
		return o, StatusCompleted
	case o.Error == "" && o.Retry:
		o.Error = "retries_exhausted"
	case o.Error == "":
		o.Error = "upstream_status"
	}
	return o, StatusFailed
}

// purge drops finished tasks after the retention time.
func (s *Server) purge() {
	keep := s.exec.Retention()
	if keep <= 0 {
		keep = defaultRetention
	}
	ctx, cancel := writeContext()
	defer cancel()
	n, err := s.store.purge(ctx, s.now().Add(-keep))
	if err != nil {
		s.log.Error("batch store write failed", "op", "purge", "error", err)
	}
	if n > 0 {
		s.log.Info("expired batch tasks deleted", "count", n)
	}
}

// writeContext bounds a store operation that must not be abandoned because a request or a task was cancelled.
func writeContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), writeTimeout)
}

// taskSet maps running task ids to their cancel functions.
type taskSet struct {
	tasksMu sync.Mutex
	tasks   map[string]context.CancelFunc
}
