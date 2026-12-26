package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

type fakeExec struct {
	run    func(ctx context.Context, t Task, force bool) (Outcome, error)
	slots  func(now time.Time, force bool) int
	room   func(waitsFor string) int
	keep   time.Duration
	calls  atomic.Int64
	active atomic.Int64
	peak   atomic.Int64
}

func (f *fakeExec) Execute(ctx context.Context, t Task, force bool) (Outcome, error) {
	f.calls.Add(1)
	n := f.active.Add(1)
	defer f.active.Add(-1)
	for p := f.peak.Load(); n > p && !f.peak.CompareAndSwap(p, n); p = f.peak.Load() {
	}
	if f.run == nil {
		return ok200(), nil
	}
	return f.run(ctx, t, force)
}

func (f *fakeExec) Slots(now time.Time, force bool) int {
	if f.slots == nil {
		return 2
	}
	return f.slots(now, force)
}

func (f *fakeExec) Room(waitsFor string, now time.Time, force bool) int {
	if f.room == nil {
		return f.Slots(now, force)
	}
	return f.room(waitsFor)
}

func (f *fakeExec) Retention() time.Duration { return f.keep }

func ok200() Outcome {
	return Outcome{Status: 200, Body: json.RawMessage(`{"ok":true}`), Backend: "cheap"}
}

type env struct {
	*Client
	srv   *Server
	http  *httptest.Server
	store *Store
	clock *clock
	exec  *fakeExec
	logs  *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func newEnv(t *testing.T, exec *fakeExec, keys ...string) *env {
	t.Helper()
	e := &env{exec: exec, clock: newClock(), logs: &syncBuffer{}}
	e.store = newStore(t, e.clock)
	e.srv = NewServer(ServerOptions{Store: e.store, Executor: exec, Keys: func() []string { return keys },
		Logger: slog.New(slog.NewTextHandler(e.logs, nil)), Now: e.clock.Now})
	e.srv.poll, e.srv.grace, e.srv.hard = time.Millisecond, 50*time.Millisecond, 5*time.Second
	e.http = httptest.NewServer(e.srv.Handler())
	t.Cleanup(func() { e.srv.Close(); e.http.Close() })
	key := ""
	if len(keys) > 0 {
		key = keys[len(keys)-1]
	}
	e.Client = NewClient(e.http.URL, key, e.http.Client())
	return e
}

func (e *env) add(t *testing.T, text string) string {
	t.Helper()
	out, err := e.Enqueue(t.Context(), chat("a", text, 0))
	if err != nil {
		t.Fatal(err)
	}
	return out.ID
}

func (e *env) drainWait(t *testing.T, force bool) DrainResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, err := e.Drain(ctx, force, true)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *env) task(t *testing.T, id string) Task {
	t.Helper()
	out, err := e.Get(t.Context(), "a", id)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func recv[T any](t *testing.T, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(20 * time.Second):
		t.Fatal("timeout")
	}
	return v
}

func TestEndToEnd(t *testing.T) {
	e := newEnv(t, &fakeExec{}, "old-key", "new-key")
	id := e.add(t, "hello")
	if x := e.task(t, id); x.Status != StatusPending || x.Payload != nil {
		t.Fatalf("%+v", x)
	}
	if r := e.drainWait(t, false); r != (DrainResult{State: DrainFinished, Processed: 1}) {
		t.Fatalf("%+v", r)
	}
	x := e.task(t, id)
	if x.Status != StatusCompleted || string(x.Result) != `{"ok":true}` || x.Backend != "cheap" || x.HTTPStatus != 200 || x.Attempts != 1 || x.Payload != nil {
		t.Fatalf("%+v", x)
	}
	l, _, err := e.List(t.Context(), "a", 5, "")
	if err != nil || len(l) != 1 || l[0].Result != nil {
		t.Fatalf("%+v %v", l, err)
	}
	if l, _, err := e.List(t.Context(), "b", 0, ""); err != nil || len(l) != 0 {
		t.Fatalf("%+v %v", l, err)
	}
	_, err = e.Get(t.Context(), "b", id)
	wantCode(t, err, 404, "task_not_found")
	wantCode(t, e.Delete(t.Context(), "b", id), 404, "task_not_found")
	e.clock.Add(time.Minute)
	e.add(t, "second")
	e.clock.Add(90 * time.Second)
	st, err := e.Stats(t.Context())
	if err != nil || st.Pending != 1 || st.Completed != 1 || st.OldestPendingSeconds != 90 || !st.WindowOpen || st.Draining || st.LastDrain == nil ||
		!st.LastDrain.Equal(e.clock.Now().Add(-150*time.Second)) {
		t.Fatalf("%+v %v", st, err)
	}
	if err := e.Delete(t.Context(), "a", id); err != nil {
		t.Fatal(err)
	}
	_, err = e.Get(t.Context(), "a", id)
	wantCode(t, err, 404, "task_not_found")
	if s := e.logs.String(); strings.Contains(s, "hello") || strings.Contains(s, "new-key") {
		t.Fatalf("log leaks: %s", s)
	}
}

func TestNothingToDoAndWindow(t *testing.T) {
	var open atomic.Int64
	e := newEnv(t, &fakeExec{slots: func(_ time.Time, force bool) int {
		if force {
			return 1
		}
		return int(open.Load())
	}})
	open.Store(1)
	if r := e.drainWait(t, false); r.State != DrainNothingToDo {
		t.Fatalf("%+v", r)
	}
	open.Store(0)
	id := e.add(t, "x")
	if r := e.drainWait(t, false); r.State != DrainOutsideWindow || r.Pending != 1 || e.exec.calls.Load() != 0 {
		t.Fatalf("%+v", r)
	}
	if st, _ := e.Stats(t.Context()); st.WindowOpen {
		t.Fatal("window reported as open")
	}
	forced := false
	e.exec.run = func(_ context.Context, _ Task, f bool) (Outcome, error) { forced = f; return ok200(), nil }
	if r := e.drainWait(t, true); r.State != DrainFinished || r.Processed != 1 || !forced {
		t.Fatalf("%+v forced=%v", r, forced)
	}
	if e.task(t, id).Status != StatusCompleted {
		t.Fatal("not completed")
	}
}

// The end of the window stops new tasks; the one that runs may finish.
func TestWindowEndStopsNewWork(t *testing.T) {
	c := newClock()
	end := c.Now().Add(time.Hour)
	x := &fakeExec{slots: func(now time.Time, _ bool) int {
		if now.Before(end) {
			return 1
		}
		return 0
	}}
	e := newEnv(t, x)
	x.run = func(context.Context, Task, bool) (Outcome, error) {
		e.clock.Add(25 * time.Minute) // the third task crosses the end
		return ok200(), nil
	}
	for range 5 {
		e.add(t, "x")
	}
	if r := e.drainWait(t, false); r != (DrainResult{State: DrainFinished, Pending: 2, Processed: 3}) {
		t.Fatalf("%+v", r)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	const slots = 3
	gate, entered := make(chan struct{}), make(chan struct{}, 20)
	e := newEnv(t, &fakeExec{slots: func(time.Time, bool) int { return slots },
		run: func(context.Context, Task, bool) (Outcome, error) {
			entered <- struct{}{}
			<-gate
			return ok200(), nil
		}})
	for range 12 {
		e.add(t, "x")
	}
	if r, err := e.Drain(t.Context(), false, false); err != nil || r.State != DrainStarted || r.Pending != 12 {
		t.Fatalf("%+v %v", r, err)
	}
	for range slots { // the limit is also reached, not only respected
		recv(t, entered)
	}
	close(gate)
	if r := e.drainWait(t, false); r.Pending != 0 || e.exec.calls.Load() != 12 {
		t.Fatalf("%+v calls=%d", r, e.exec.calls.Load())
	}
	if p := e.exec.peak.Load(); p != slots {
		t.Fatalf("peak %d, want %d", p, slots)
	}
}

func TestConcurrentDrains(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{}, 4)
	e := newEnv(t, &fakeExec{run: func(context.Context, Task, bool) (Outcome, error) {
		entered <- struct{}{}
		<-gate
		return ok200(), nil
	}})
	e.add(t, "1")
	e.add(t, "2")
	var started, joined atomic.Int64
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			r, err := e.Drain(t.Context(), false, false)
			switch {
			case err != nil:
				t.Error(err)
			case r.State == DrainStarted:
				started.Add(1)
			case r.State == DrainAlreadyRunning:
				joined.Add(1)
			}
		})
	}
	wg.Wait()
	if started.Load() != 1 || joined.Load() != 5 {
		t.Fatalf("started=%d joined=%d", started.Load(), joined.Load())
	}
	recv(t, entered)
	if st, err := e.Stats(t.Context()); err != nil || !st.Draining {
		t.Fatalf("%+v %v", st, err)
	}
	results := make(chan DrainResult, 2)
	for range 2 {
		wg.Go(func() { r, _ := e.Drain(t.Context(), false, true); results <- r })
	}
	close(gate)
	wg.Wait()
	close(results)
	for r := range results {
		if r.State != DrainFinished && r.State != DrainNothingToDo {
			t.Fatalf("%+v", r)
		}
	}
	if n := e.exec.calls.Load(); n != 2 {
		t.Fatalf("%d executions of 2 tasks", n)
	}
}

func TestRetryOutcome(t *testing.T) {
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	e := newEnv(t, x)
	e.srv.backoff = time.Minute
	var starts []time.Time
	x.run = func(_ context.Context, task Task, _ bool) (Outcome, error) {
		if strings.Contains(string(task.Payload), "other") {
			// Runs between the attempts: the delayed task must not hold up the queue.
			e.clock.Add(time.Minute)
			return ok200(), nil
		}
		starts = append(starts, e.clock.Now())
		if task.Attempts < 3 {
			return Outcome{Status: 503, Retry: true, Error: "busy"}, nil
		}
		return ok200(), nil
	}
	id := e.add(t, "flaky")
	for range 6 {
		e.add(t, "other")
	}
	if r := e.drainWait(t, false); r.Processed != 7 || r.Failed != 0 || r.Pending != 0 {
		t.Fatalf("%+v", r)
	}
	if got := e.task(t, id); got.Status != StatusCompleted || got.Attempts != 3 || got.Error != "" {
		t.Fatalf("%+v", got)
	}
	if len(starts) != 3 || starts[1].Sub(starts[0]) != time.Minute || starts[2].Sub(starts[1]) != 4*time.Minute {
		t.Fatalf("%v", starts)
	}
}

func TestRetriesAreExhausted(t *testing.T) {
	x := &fakeExec{run: func(context.Context, Task, bool) (Outcome, error) { return Outcome{Status: 502, Retry: true}, nil }}
	e := newEnv(t, x)
	x.slots = func(time.Time, bool) int { e.clock.Add(time.Minute); return 1 } // time passes with every look at the window
	id := e.add(t, "x")
	if r := e.drainWait(t, false); r.Processed != 1 || r.Failed != 1 {
		t.Fatalf("%+v", r)
	}
	if got := e.task(t, id); got.Status != StatusFailed || got.Attempts != MaxAttempts || got.Error != "retries_exhausted" || got.HTTPStatus != 502 {
		t.Fatalf("%+v", got)
	}
}

// With every backend down the drain must not burn the attempts of the whole queue.
func TestOutagePausesTheDrain(t *testing.T) {
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	e := newEnv(t, x)
	tried := make(chan struct{}, 100)
	x.run = func(context.Context, Task, bool) (Outcome, error) {
		tried <- struct{}{}
		return Outcome{}, &oai.Error{Status: 503, Code: "backends_unavailable"}
	}
	for range 20 {
		e.add(t, "x")
	}
	if _, err := e.Drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	for range outageStreak {
		recv(t, tried)
	}
	select {
	case <-tried:
		t.Fatal("no pause after repeated failures")
	case <-time.After(50 * time.Millisecond):
	}
	e.clock.Add(outagePause) // one probe
	recv(t, tried)
	select {
	case <-tried:
		t.Fatal("more than one probe")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSettle(t *testing.T) {
	big := json.RawMessage(`"` + strings.Repeat("a", MaxResult) + `"`)
	for name, c := range map[string]struct {
		out      Outcome
		err      error
		attempts int
		status   string
		code     string
	}{
		"ok":            {ok200(), nil, 1, StatusCompleted, ""},
		"4xx":           {Outcome{Status: 400, Body: json.RawMessage(`{}`)}, nil, 1, StatusFailed, "upstream_status"},
		"no status":     {Outcome{}, nil, 1, StatusFailed, "upstream_status"},
		"error text":    {Outcome{Status: 200, Error: "bad"}, nil, 1, StatusFailed, "bad"},
		"long error":    {Outcome{Status: 500, Error: strings.Repeat("e", 9999)}, nil, 1, StatusFailed, strings.Repeat("e", maxErrorText)},
		"retry":         {Outcome{Retry: true}, nil, 2, StatusPending, ""},
		"retry spent":   {Outcome{Retry: true}, nil, 3, StatusFailed, "retries_exhausted"},
		"foreign error": {Outcome{}, errors.New(`Get "http://host/?secret"`), 1, StatusPending, "execution_failed"},
		"foreign spent": {Outcome{}, errors.New(`Get "http://host/?secret"`), 3, StatusFailed, "execution_failed"},
		"guard":         {Outcome{}, &oai.Error{Status: 451, Code: "blocked", Message: "secret"}, 1, StatusFailed, "blocked"},
		"rate limit":    {Outcome{}, &oai.Error{Status: 429, Code: "slow"}, 1, StatusPending, "slow"},
		"not json":      {Outcome{Status: 200, Body: json.RawMessage(`<html>`)}, nil, 1, StatusFailed, "invalid_result"},
		"too large":     {Outcome{Status: 200, Body: big}, nil, 1, StatusFailed, "result_too_large"},
	} {
		if o, status := settle(c.out, c.err, c.attempts); status != c.status || o.Error != c.code {
			t.Errorf("%s: %s %.40q", name, status, o.Error)
		}
	}
}

func TestPanicIsContained(t *testing.T) {
	e := newEnv(t, &fakeExec{run: func(context.Context, Task, bool) (Outcome, error) { panic("private text") }})
	id := e.add(t, "x")
	if r := e.drainWait(t, false); r.Failed != 1 {
		t.Fatalf("%+v", r)
	}
	if got := e.task(t, id); got.Error != "internal_error" || strings.Contains(e.logs.String(), "private text") {
		t.Fatalf("%+v %s", got, e.logs)
	}
}

func TestDeleteCancelsRunningTask(t *testing.T) {
	entered, cancelled := make(chan string, 1), make(chan error, 1)
	e := newEnv(t, &fakeExec{run: func(ctx context.Context, task Task, _ bool) (Outcome, error) {
		entered <- task.ID
		<-ctx.Done()
		cancelled <- ctx.Err()
		return Outcome{}, ctx.Err()
	}})
	id := e.add(t, "x")
	if _, err := e.Drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	recv(t, entered)
	wantCode(t, e.Delete(t.Context(), "b", id), 404, "task_not_found")
	select {
	case <-cancelled:
		t.Fatal("another tenant cancelled the task")
	default:
	}
	if err := e.Delete(t.Context(), "a", id); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	e.drainWait(t, false)
	_, err := e.Get(t.Context(), "a", id)
	wantCode(t, err, 404, "task_not_found")
	if st, _ := e.Stats(t.Context()); st != (Stats{LastDrain: st.LastDrain, WindowOpen: true}) {
		t.Fatalf("%+v", st)
	}
	if e.exec.calls.Load() != 1 || len(e.srv.tasks) != 0 {
		t.Fatalf("calls %d, registered %d", e.exec.calls.Load(), len(e.srv.tasks))
	}
}

func TestRetention(t *testing.T) {
	e := newEnv(t, &fakeExec{keep: 72 * time.Hour})
	old := e.add(t, "old")
	e.drainWait(t, false)
	e.clock.Add(48 * time.Hour)
	recent := e.add(t, "recent")
	e.drainWait(t, false)
	if e.task(t, old).Status != StatusCompleted {
		t.Fatal("purged too early")
	}
	e.clock.Add(24*time.Hour + time.Second)
	if r := e.drainWait(t, false); r.State != DrainNothingToDo { // also purges when there is no work
		t.Fatalf("%+v", r)
	}
	_, err := e.Get(t.Context(), "a", old)
	wantCode(t, err, 404, "task_not_found")
	e.task(t, recent)
}

// Close returns interrupted tasks to the queue without charging the attempt, and nothing new starts afterwards.
func TestCloseRequeues(t *testing.T) {
	entered := make(chan struct{}, 4)
	e := newEnv(t, &fakeExec{slots: func(time.Time, bool) int { return 1 },
		run: func(ctx context.Context, _ Task, _ bool) (Outcome, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return Outcome{}, ctx.Err()
		}})
	id := e.add(t, "1")
	e.add(t, "2")
	waited := make(chan DrainResult, 1)
	go func() { r, _ := e.Drain(context.Background(), false, true); waited <- r }()
	recv(t, entered)
	e.srv.Close()
	if r := recv(t, waited); r.State != DrainFinished || r.Pending != 2 {
		t.Fatalf("%+v", r)
	}
	if got := get(t, e.store, "a", id); got.Status != StatusPending || got.Attempts != 0 {
		t.Fatalf("%+v", got)
	}
	if e.exec.calls.Load() != 1 {
		t.Fatal("a task started during the shutdown")
	}
	_, err := e.Drain(t.Context(), false, false)
	wantCode(t, err, 502, "batch_store_unavailable")
	if code := status(t, e, "GET", "/readyz", nil, ""); code != 503 {
		t.Fatalf("readyz %d", code)
	}
}

// A result that cannot be written leaves the row running; the next drain picks it up.
func TestOrphanIsRecoveredByTheNextDrain(t *testing.T) {
	e := newEnv(t, &fakeExec{})
	id := e.add(t, "x")
	if c := claim(t, e.store); c.ID != id {
		t.Fatal("wrong task")
	}
	if r := e.drainWait(t, false); r.Processed != 1 {
		t.Fatalf("%+v", r)
	}
	if got := e.task(t, id); got.Status != StatusCompleted || got.Attempts != 2 {
		t.Fatalf("%+v", got)
	}
}

func status(t *testing.T, e *env, method, path string, h map[string]string, body string) int {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), method, e.http.URL+path, strings.NewReader(body))
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := e.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(raw), "private") {
		t.Errorf("%s %s echoes the body: %s", method, path, raw)
	}
	return resp.StatusCode
}

func TestHTTPErrors(t *testing.T) {
	e := newEnv(t, &fakeExec{}, "k1", "", "k2")
	good := map[string]string{"Authorization": "Bearer k1", TenantHeader: "a"}
	for _, c := range []struct {
		name, method, path string
		h                  map[string]string
		body               string
		want               int
	}{
		{"health is open", "GET", "/healthz", nil, "", 200},
		{"ready is open", "GET", "/readyz", nil, "", 200},
		{"no key", "GET", "/internal/stats", nil, "", 401},
		{"wrong key", "GET", "/internal/stats", map[string]string{"Authorization": "Bearer k3"}, "", 401},
		{"blank key", "GET", "/internal/stats", map[string]string{"Authorization": "Bearer "}, "", 401},
		{"other scheme", "GET", "/internal/stats", map[string]string{"Authorization": "Basic k1"}, "", 401},
		{"drain needs a key", "POST", "/internal/drain?force=true", nil, "", 401},
		{"first key", "GET", "/internal/stats", good, "", 200},
		{"second key", "GET", "/internal/stats", map[string]string{"Authorization": "bearer k2"}, "", 200},
		{"no tenant", "GET", "/internal/tasks", map[string]string{"Authorization": "Bearer k1"}, "", 400},
		{"bad json", "POST", "/internal/tasks", good, `{"endpoint":"private`, 400},
		{"bad type", "POST", "/internal/tasks", good, `{"endpoint":"chat","priority":"private","payload":{}}`, 400},
		{"bad limit", "GET", "/internal/tasks?limit=-1", good, "", 400},
		{"bad cursor", "GET", "/internal/tasks?after=x", good, "", 400},
		{"bad flag", "POST", "/internal/drain?force=maybe", good, "", 400},
		{"unknown task", "GET", "/internal/tasks/task_x", good, "", 404},
		{"unknown route", "GET", "/internal/other", good, "", 404},
		{"too large", "POST", "/internal/tasks", good, strings.Repeat(" ", MaxBody+1), 413},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := status(t, e, c.method, c.path, c.h, c.body); got != c.want {
				t.Fatalf("status %d, want %d", got, c.want)
			}
		})
	}
	// The body cannot choose its tenant, id or status.
	if got := status(t, e, "POST", "/internal/tasks", good, `{"endpoint":"chat","tenant":"b","id":"x","status":"completed","payload":{}}`); got != 201 {
		t.Fatal(got)
	}
	if l, _, err := e.List(t.Context(), "a", 1, ""); err != nil || len(l) != 1 || l[0].Status != StatusPending || l[0].ID == "x" {
		t.Fatalf("%+v %v", l, err)
	}
}

func TestClientErrors(t *testing.T) {
	var code int
	var body string
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	c := NewClient(srv.URL+"/", "secret-key", nil)
	env := `{"error":{"message":"m","type":"server_error","code":"batch_store_error"}}`
	for _, x := range []struct {
		code int
		body string
		want int
		name string
	}{
		{401, "", 401, "batch_store_unauthorized"},
		{404, "", 404, "task_not_found"},
		{409, "", 409, "conflict"},
		{409, `{"error":{"code":"running","message":"m"}}`, 409, "running"},
		{503, env, 503, "batch_store_error"},
		{503, "<html>", 502, "batch_store_unavailable"},
		{302, "", 502, "batch_store_unavailable"},
		{200, "<html>", 502, "batch_store_unavailable"},
	} {
		code, body = x.code, x.body
		_, err := c.Get(t.Context(), "a", "task_1")
		wantCode(t, err, x.want, x.name)
	}
	code, body = 404, "" // not a task route: a wrong address
	_, err := c.Stats(t.Context())
	wantCode(t, err, 502, "batch_store_unavailable")

	n := calls.Load()
	_, err = c.Get(t.Context(), "a", "../drain")
	wantCode(t, err, 404, "task_not_found")
	_, err = c.Enqueue(t.Context(), Task{Tenant: "a", Endpoint: EndpointChat, Payload: json.RawMessage(`nope`)})
	wantCode(t, err, 400, "invalid_payload")
	_, _, err = c.List(t.Context(), "", 0, "")
	wantCode(t, err, 400, "tenant_required")
	if calls.Load() != n {
		t.Fatal("an invalid call reached the store")
	}

	srv.Close()
	_, err = c.Get(t.Context(), "a", "task_1")
	wantCode(t, err, 502, "batch_store_unavailable")
	if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "secret-key") {
		t.Fatalf("leaks: %v", err)
	}
}

func TestDrainCLI(t *testing.T) {
	var open atomic.Bool
	e := newEnv(t, &fakeExec{slots: func(_ time.Time, force bool) int {
		if force || open.Load() {
			return 1
		}
		return 0
	}}, "the-key")
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	key, wrong, blank := file("key", "\n the-key \nother\n"), file("wrong", "nope"), file("blank", "\n\n")
	e.add(t, "x")
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer slow.Close()
	defer close(release)
	dead := httptest.NewServer(nil)
	dead.Close()

	for _, c := range []struct {
		name     string
		args     []string
		code     int
		out, err string
	}{
		{"outside the window", []string{"--url", e.http.URL, "--key-file", key}, 0, `"outside_window"`, ""},
		{"force and wait", []string{"--url", e.http.URL, "--key-file", key, "--force", "--wait", "--timeout", "20s"}, 0, `"processed":1,"failed":0`, ""},
		{"wrong key", []string{"--url", e.http.URL, "--key-file", wrong}, 1, "", "batch_store_unauthorized"},
		{"no key", []string{"--url", e.http.URL}, 1, "", "batch_store_unauthorized"},
		{"blank key", []string{"--url", e.http.URL, "--key-file", blank}, 1, "", "empty"},
		{"missing key file", []string{"--url", e.http.URL, "--key-file", filepath.Join(dir, "none")}, 1, "", "cannot read the key file"},
		{"unreachable", []string{"--url", dead.URL}, 1, "", "batch_store_unavailable"},
		{"timeout", []string{"--url", slow.URL, "--wait", "--timeout", "20ms"}, 1, "", "no answer within 20ms"},
		{"no url", nil, 2, "", "--url"},
		{"url with credentials", []string{"--url", "http://user:hunter2@host"}, 2, "", "--url"},
		{"unknown flag", []string{"--nope"}, 2, "", "nope"},
		{"stray argument", []string{"--url", e.http.URL, "now"}, 2, "", "unexpected"},
		{"help", []string{"-h"}, 0, "", "-timeout"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := Drain(t.Context(), c.args, &out, &errOut)
			if code != c.code || !strings.Contains(out.String(), c.out) || !strings.Contains(errOut.String(), c.err) {
				t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
			}
			if all := out.String() + errOut.String(); strings.Contains(all, "the-key") || strings.Contains(all, "hunter2") {
				t.Fatalf("leaks a credential: %s", all)
			}
		})
	}
}

// A task whose window is closed waits without losing an attempt, does not hold up the others, and is no sign of an outage.
func TestDeferredTaskKeepsItsAttempts(t *testing.T) {
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	e := newEnv(t, x)
	opens := e.clock.Now().Add(6 * time.Hour)
	var deferred atomic.Int64
	x.run = func(_ context.Context, task Task, _ bool) (Outcome, error) {
		if strings.Contains(string(task.Payload), "later") && e.clock.Now().Before(opens) {
			deferred.Add(1)
			return Outcome{NotBefore: opens}, nil
		}
		return ok200(), nil
	}
	var ids []string
	for range 2 * outageStreak {
		ids = append(ids, e.add(t, "later"))
	}
	now := e.add(t, "now")
	r, err := e.Drain(t.Context(), false, false)
	if err != nil || r.State != DrainStarted {
		t.Fatalf("%+v %v", r, err)
	}
	until(t, func() bool { return e.task(t, now).Status == StatusCompleted })
	for _, id := range ids {
		if got := e.task(t, id); got.Status != StatusPending || got.Attempts != 0 || got.Error != "" {
			t.Fatalf("%+v", got)
		}
	}
	if n := deferred.Load(); n != int64(len(ids)) {
		t.Errorf("%d executions of %d closed tasks", n, len(ids))
	}
	e.clock.Set(opens)
	if r := e.drainWait(t, false); r.Pending != 0 {
		t.Fatalf("%+v", r)
	}
	if got := e.task(t, ids[0]); got.Status != StatusCompleted || got.Attempts != 1 {
		t.Fatalf("%+v", got)
	}
}

// Forcing an active drain also runs what waits for its window.
func TestForceJoinsAnActiveDrain(t *testing.T) {
	x := &fakeExec{}
	e := newEnv(t, x)
	x.run = func(_ context.Context, _ Task, force bool) (Outcome, error) {
		if !force {
			return Outcome{NotBefore: e.clock.Now().Add(time.Hour)}, nil
		}
		return ok200(), nil
	}
	id := e.add(t, "x")
	if _, err := e.Drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { return x.calls.Load() == 1 && e.task(t, id).Status == StatusPending })
	if r := e.drainWait(t, true); r.Pending != 0 || r.Processed != 1 {
		t.Fatalf("%+v", r)
	}
}

// What waits for a full backend or an open circuit is tried once and then stays in the queue, in its order and with its attempts,
// until there is room. The other tasks go on.
func TestPutBackTasksWaitForRoom(t *testing.T) {
	const tasks = 20
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	e := newEnv(t, x)
	var room atomic.Int64
	x.room = func(string) int { return int(room.Load()) }
	order := make(chan string, tasks)
	x.run = func(_ context.Context, task Task, _ bool) (Outcome, error) {
		switch {
		case task.Endpoint != EndpointChat:
		case room.Load() == 0:
			return Outcome{Status: 503, Error: "backends_unavailable", Retry: true, NotBefore: e.clock.Now(), WaitsFor: "a"}, nil
		default:
			order <- task.ID
		}
		return ok200(), nil
	}
	var ids []string
	for range tasks {
		ids = append(ids, e.add(t, "x"))
	}
	other, err := e.Enqueue(t.Context(), Task{Tenant: "a", Endpoint: EndpointImages, Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { return e.task(t, other.ID).Status == StatusCompleted })
	time.Sleep(100 * e.srv.poll)
	if n := x.calls.Load(); n != tasks+1 {
		t.Errorf("%d executions of %d tasks without room", n, tasks+1)
	}
	if got := e.task(t, ids[0]); got.Status != StatusPending || got.Attempts != 0 || got.Error != "backends_unavailable" {
		t.Errorf("%+v", got)
	}
	room.Store(1)
	if r := e.drainWait(t, false); r.Processed != tasks+1 || r.Failed != 0 || r.Pending != 0 {
		t.Errorf("%+v", r)
	}
	if got := recv(t, order); got != ids[0] {
		t.Errorf("%s came first, want the oldest task", got)
	}
}

// Trouble with the backends of one kind of task is no reason to stop the others.
func TestOutageStopsOnlyItsKind(t *testing.T) {
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	e := newEnv(t, x)
	x.run = func(_ context.Context, task Task, _ bool) (Outcome, error) {
		if task.Endpoint == EndpointChat && !task.LocalOnly {
			return Outcome{Status: 502, Retry: true}, nil
		}
		return ok200(), nil
	}
	for range 20 {
		e.add(t, "x")
	}
	for _, task := range []Task{{Endpoint: EndpointSystemOne}, {Endpoint: EndpointChat, LocalOnly: true}} {
		task.Tenant, task.Payload = "a", json.RawMessage(`{}`)
		if _, err := e.Enqueue(t.Context(), task); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.Drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	until(t, func() bool { st, err := e.Stats(t.Context()); return err == nil && st.Completed == 2 })
	if n := x.calls.Load(); n != outageStreak+2 {
		t.Errorf("%d executions, want a pause after %d failures", n, outageStreak)
	}
}

// Nobody asks for a drain here: the store has to notice by itself that a window is open and that there is work.
func TestDrainStartsByItself(t *testing.T) {
	var open atomic.Bool
	x := &fakeExec{slots: func(time.Time, bool) int {
		if open.Load() {
			return 1
		}
		return 0
	}}
	e := newEnv(t, x)
	opens := e.clock.Now().Add(time.Hour)
	x.run = func(context.Context, Task, bool) (Outcome, error) {
		if e.clock.Now().Before(opens) {
			open.Store(false) // and with it the drain ends
			return Outcome{NotBefore: opens}, nil
		}
		return ok200(), nil
	}
	idle := func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.run == nil }
	look := func(want int64, why string) {
		t.Helper()
		e.srv.drainWhenDue()
		until(t, idle)
		if n := x.calls.Load(); n != want {
			t.Fatalf("%s: %d executions, want %d", why, n, want)
		}
	}
	id := e.add(t, "x")
	look(0, "the window is closed")
	open.Store(true)
	look(1, "the window is open")
	open.Store(true)
	look(1, "the task waits for a later window")
	e.clock.Set(opens)
	look(2, "that window is open")
	if got := e.task(t, id); got.Status != StatusCompleted || got.Attempts != 1 {
		t.Errorf("%+v", got)
	}
}

// A forced request that arrives while tasks are being put back has to reach those too.
func TestForceReachesTasksThatArePutBack(t *testing.T) {
	const tasks = 24
	for round := range tasks {
		c := newClock()
		st := newStore(t, c)
		for range tasks {
			put(t, st, chat("a", "x", 0))
		}
		started := make(chan struct{}, 2*tasks)
		x := &fakeExec{slots: func(time.Time, bool) int { return 8 }}
		x.run = func(_ context.Context, _ Task, force bool) (Outcome, error) {
			if !force {
				started <- struct{}{}
				return Outcome{NotBefore: c.Now().Add(20 * time.Hour)}, nil
			}
			return ok200(), nil
		}
		s := NewServer(ServerOptions{Store: st, Executor: x, Now: c.Now})
		s.poll = time.Millisecond
		if _, err := s.drain(t.Context(), false, false); err != nil {
			t.Fatal(err)
		}
		for range 1 + round {
			recv(t, started)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		_, err := s.drain(ctx, true, true)
		cancel()
		n, _ := st.pending(t.Context())
		s.Close()
		_ = st.Close()
		if err != nil || n != 0 {
			t.Fatalf("round %d: %v, %d tasks still wait for a window", round, err, n)
		}
	}
}

// A task that fails for the last time is as much a sign of an outage as the ones before.
func TestLastAttemptDoesNotEndTheOutagePause(t *testing.T) {
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	e := newEnv(t, x)
	e.srv.backoff = time.Nanosecond
	tried := make(chan struct{}, 100)
	x.run = func(context.Context, Task, bool) (Outcome, error) {
		tried <- struct{}{}
		return Outcome{Status: 502, Retry: true}, nil
	}
	for range 20 {
		e.add(t, "x")
	}
	if _, err := e.Drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	for range outageStreak {
		recv(t, tried)
	}
	select {
	case <-tried:
		t.Fatal("no pause")
	case <-time.After(50 * time.Millisecond):
	}
	if st, err := e.Stats(t.Context()); err != nil || st.Failed != 1 {
		t.Fatalf("%+v %v: the third failure has to be the last attempt of a task", st, err)
	}
}

// The process is replaced in the middle of the window: the CronJob will not ask again until tomorrow.
func TestInterruptedDrainResumesAfterARestart(t *testing.T) {
	for _, force := range []bool{false, true} {
		c := newClock()
		st := newStore(t, c)
		for range 3 {
			put(t, st, chat("a", "x", 0))
		}
		entered := make(chan struct{}, 8)
		slots := func(_ time.Time, f bool) int { // only the forced drain finds an open window
			if f == force {
				return 1
			}
			return 0
		}
		hang := &fakeExec{slots: slots, run: func(ctx context.Context, _ Task, _ bool) (Outcome, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return Outcome{}, ctx.Err()
		}}
		start := func(x *fakeExec) *Server { return NewServer(ServerOptions{Store: st, Executor: x, Now: c.Now}) }
		first := start(hang)
		first.grace = time.Millisecond
		if r, err := first.drain(t.Context(), force, false); err != nil || r.State != DrainStarted {
			t.Fatal(r, err)
		}
		recv(t, entered)
		first.Close()

		exec := &fakeExec{slots: slots}
		second := start(exec)
		until(t, func() bool { n, _ := st.pending(t.Context()); return n == 0 })
		until(t, func() bool { m, err := st.drainMark(t.Context()); return err == nil && m == drainNone })
		second.Close()
		if n := exec.calls.Load(); n != 3 {
			t.Errorf("force %v: %d executions of 3 tasks", force, n)
		}

		// A drain that ended by itself is not resumed.
		put(t, st, chat("a", "x", 0))
		idle := &fakeExec{slots: slots}
		third := start(idle)
		third.Close()
		if n := idle.calls.Load(); n != 0 {
			t.Errorf("force %v: a finished drain was resumed", force)
		}
	}
}

func until(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout")
		}
	}
}

func TestNoHTMLAnswers(t *testing.T) {
	e := newEnv(t, &fakeExec{})
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []string{"//healthz", "/./healthz", "/internal", "/internal//stats", "/nope"} {
		resp, err := hc.Get(e.http.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 404 || strings.Contains(resp.Header.Get("Content-Type"), "html") || strings.Contains(string(raw), "<") {
			t.Errorf("%s: %d %s %q", p, resp.StatusCode, resp.Header.Get("Content-Type"), raw)
		}
	}
}

// deadlineConn records the last read deadline of the server side of a connection.
type deadlineConn struct {
	net.Conn
	last *atomic.Pointer[time.Time]
}

func (c deadlineConn) SetReadDeadline(t time.Time) error {
	c.last.Store(&t)
	return c.Conn.SetReadDeadline(t)
}

type deadlineListener struct {
	net.Listener
	last atomic.Pointer[time.Time]
}

func (l *deadlineListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return deadlineConn{c, &l.last}, nil
}

// A caller without a key announces a body and never sends it: the connection must not stay for ever.
func TestUnreadBodyHasADeadline(t *testing.T) {
	e := newEnv(t, &fakeExec{}, "key")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &deadlineListener{Listener: ln}
	hs := &http.Server{Handler: e.srv.Handler()}
	go func() { _ = hs.Serve(l) }()
	defer hs.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "POST /internal/tasks HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n")
	until(t, func() bool { d := l.last.Load(); return d != nil && !d.IsZero() })
	if d := time.Until(*l.last.Load()); d > transferTime {
		t.Errorf("deadline in %s", d)
	}
}

// A client that hangs up in the middle of a forced request must not leave a forced drain behind that never reaches the waiting tasks.
func TestForceWorksWhenItsClientIsGone(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	put(t, st, chat("a", "x", 0))
	back := make(chan struct{}, 8)
	x := &fakeExec{slots: func(time.Time, bool) int { return 1 }}
	x.run = func(_ context.Context, _ Task, force bool) (Outcome, error) {
		if !force {
			back <- struct{}{}
			return Outcome{NotBefore: c.Now().Add(20 * time.Hour)}, nil
		}
		return ok200(), nil
	}
	s := NewServer(ServerOptions{Store: st, Executor: x, Now: c.Now})
	defer s.Close()
	s.poll = time.Millisecond
	if _, err := s.drain(t.Context(), false, false); err != nil {
		t.Fatal(err)
	}
	recv(t, back)
	for n := int64(0); n == 0; time.Sleep(time.Millisecond) { // until the task waits for its window
		n, _ = st.pending(t.Context())
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, _ = s.drain(gone, true, false)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := s.drain(ctx, true, true); err != nil {
		n, _ := st.pending(t.Context())
		t.Errorf("the second forced request hangs too, %d task(s) wait 20 hours", n)
	}
}
