package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func stored(endpoint string, body map[string]any, local bool) batch.Task {
	return batch.Task{ID: "t", Tenant: "x", Endpoint: endpoint, LocalOnly: local, Payload: oai.Encode(body)}
}

func execute(t *testing.T, x *Executor, task batch.Task) batch.Outcome {
	t.Helper()
	o, err := x.Execute(context.Background(), task, false)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func allowLocal(c *config.GatewayConfig) { c.Policy.Art9.AllowOnLocalBackends = true }

// closedNow is a window that opens in two hours.
func closedNow() (window string, opens time.Time) {
	opens = time.Now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
	return opens.Format("15:04") + "-" + opens.Add(2*time.Hour).Format("15:04"), opens
}

func TestNextOpening(t *testing.T) {
	day := func(d, h, m int) time.Time { return time.Date(2030, 1, d, h, m, 0, 0, time.UTC) }
	for _, c := range []struct {
		window    string
		now, want time.Time
	}{
		{"00:30-08:30", day(1, 0, 0), day(1, 0, 30)},
		{"00:30-08:30", day(1, 0, 30), day(1, 0, 30)},
		{"00:30-08:30", day(1, 5, 0), day(1, 5, 0)},
		{"00:30-08:30", day(1, 8, 30), day(2, 0, 30)},
		{"00:30-08:30", day(31, 9, 0), day(32, 0, 30)},
		{"22:00-06:00", day(1, 23, 0), day(1, 23, 0)},
		{"22:00-06:00", day(1, 5, 59), day(1, 5, 59)},
		{"22:00-06:00", day(1, 6, 0), day(1, 22, 0)},
		{"00:00-00:00", day(1, 6, 0), day(1, 6, 0)},
		{"00:30-08:30", day(1, 0, 0).In(time.FixedZone("", 9*3600)), day(1, 0, 30)},
	} {
		if got := nextOpening(&config.Backend{Batch: config.Batch{WindowUTC: c.window}}, c.now); !got.Equal(c.want) {
			t.Errorf("%s at %s: %s, want %s", c.window, c.now, got, c.want)
		}
	}
}

// The drain runs while any window is open. Work for a backend that is still closed waits for its own one.
func TestTaskWaitsForTheWindowOfItsBackend(t *testing.T) {
	window, opens := closedNow()
	open, closed := newMock(t, "open"), newMock(t, "closed")
	bo, bc := backend(open, "chat", "decision", "embeddings", "batch"), backend(closed, "chat", "vision", "diffusion", "batch")
	bc.Local, bc.Batch.WindowUTC = true, window
	r, _ := startBatch(t, func(c *config.GatewayConfig) {
		allowLocal(c)
		c.LoRAs = []config.LoRA{{Name: "sre", Backend: "closed", AdapterName: "sre-v1", Fallback: "fail"}}
		c.Domains[0].LoRA = "sre"
	}, bo, bc)
	x := NewExecutor(r.srv)
	if x.Slots(time.Now(), false) != 2 {
		t.Fatal("one backend has to be open")
	}
	for name, task := range map[string]batch.Task{
		"local only":           stored("chat", chat(health), true),
		"other capability":     stored("images", map[string]any{"prompt": "a cat"}, false),
		"adapter of the other": stored("chat", chat("kubernetes"), false),
	} {
		if o := execute(t, x, task); !o.NotBefore.Equal(opens) || o.Retry || o.Status != 0 || o.Error != "" {
			t.Errorf("%s: %+v, want to wait until %s", name, o, opens)
		}
	}
	if len(open.seen("/v1/chat"))+len(closed.seen("")) != 0 {
		t.Error("a backend was called")
	}
	if o := execute(t, x, stored("chat", chat("invoice"), false)); o.Status != 200 || o.Backend != "open" {
		t.Errorf("%+v", o)
	}
	if o, _ := x.Execute(context.Background(), stored("chat", chat(health), true), true); o.Status != 200 || o.Backend != "closed" {
		t.Errorf("forced: %+v", o)
	}

	// The same through the real store and drain.
	img := r.post("/v1/batch/tasks", map[string]any{"endpoint": "images", "priority": -1, "body": map[string]any{"prompt": "a cat"}})
	one := r.post("/v1/batch/tasks", map[string]any{"endpoint": "systemone", "body": decision("x")})
	do(t, http.MethodPost, r.cfg.Endpoints.Batch.StoreURL+"/internal/drain", nil)
	wait(t, func() bool {
		return r.get("/v1/batch/tasks/" + fmt.Sprint(one.json["id"])).json["status"] == "completed"
	})
	if got := r.get("/v1/batch/tasks/" + fmt.Sprint(img.json["id"])); got.json["status"] != "pending" || got.json["attempts"] != 0.0 {
		t.Errorf("%s", got.raw)
	}
}

func wait(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout")
		}
	}
}

// More workers than slots of the only suitable backend: those that find it full go back to the queue, whoever wins the race.
func TestTasksWaitForABusyBackend(t *testing.T) {
	local, cloud := newMock(t, "local"), newMock(t, "cloud")
	l, c := backend(local, "chat", "batch"), backend(cloud, "chat", "batch")
	l.Local, l.Batch.MaxConcurrency, c.Batch.MaxConcurrency = true, 1, 15
	var active, peak atomic.Int64
	local.on(func(http.ResponseWriter, *http.Request, map[string]any) bool {
		if n := active.Add(1); n > 1 {
			peak.Store(n)
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
		return false
	})
	x := NewExecutor(start(t, allowLocal, l, c).srv)
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[string]int{}
	for range x.Slots(time.Now(), false) {
		wg.Go(func() {
			for range 10 {
				o := batch.Outcome{WaitsFor: "?"}
				for o.WaitsFor != "" {
					time.Sleep(time.Millisecond)
					o, _ = x.Execute(context.Background(), stored("chat", chat("hello"), true), false)
				}
				mu.Lock()
				codes[fmt.Sprint(o.Status, o.Error, o.NotBefore.IsZero())]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(codes) != 1 || codes["200true"] != 160 || peak.Load() != 0 {
		t.Errorf("outcomes: %v, %d calls at once", codes, peak.Load())
	}
}

// A whole drain with a broken backend that always has room and a healthy one that is always full: nothing hangs, nothing is lost.
func TestDrainOverOneFullHealthyBackend(t *testing.T) {
	a, z := newMock(t, "a"), newMock(t, "z")
	a.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool { w.WriteHeader(500); return true })
	ba, bz := backend(a, "chat", "batch"), backend(z, "chat", "batch")
	ba.Priority, ba.Batch.MaxConcurrency, bz.Batch.MaxConcurrency = 1, 8, 1
	r, _ := startBatch(t, nil, ba, bz)
	for range 40 {
		if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("hello")}); res.status != 202 {
			t.Fatal(res.raw)
		}
	}
	if d := do(t, http.MethodPost, r.cfg.Endpoints.Batch.StoreURL+"/internal/drain?wait=true", nil); d.json["processed"] != 40.0 || d.json["failed"] != 0.0 {
		t.Errorf("%s", d.raw)
	}
	for _, x := range r.get("/v1/batch/tasks?limit=100").json["data"].([]any) {
		if task := x.(map[string]any); task["status"] != "completed" || task["attempts"] != 1.0 || task["backend"] != "z" {
			t.Errorf("%v", task)
		}
	}
}

// One backend is broken, the other is healthy but busy: the task goes back to the queue and only waits for the healthy one.
func TestTaskFailsOverToABusyBackend(t *testing.T) {
	a, z := newMock(t, "a"), newMock(t, "z")
	ba, bz := backend(a, "chat", "batch"), backend(z, "chat", "batch")
	ba.Priority, bz.Priority, ba.Batch.MaxConcurrency, bz.Batch.MaxConcurrency = 1, 2, 1, 1
	a.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool { w.WriteHeader(500); return true })
	entered, release := make(chan struct{}, 8), make(chan struct{})
	z.on(func(http.ResponseWriter, *http.Request, map[string]any) bool {
		entered <- struct{}{}
		<-release
		return false
	})
	x := NewExecutor(start(t, nil, ba, bz).srv)
	first := make(chan batch.Outcome, 1)
	run := func() batch.Outcome {
		o, _ := x.Execute(context.Background(), stored("chat", chat("hello"), false), false)
		return o
	}
	go func() { first <- run() }() // fails over to z and keeps its only slot
	<-entered
	o := run()
	if o.WaitsFor == "" || o.NotBefore.IsZero() || o.Retry || len(z.seen("")) != 1 {
		t.Errorf("%+v, want to go back to the queue", o)
	}
	if n := x.Room(o.WaitsFor, time.Now(), false); n != 0 {
		t.Errorf("room for %d tasks: the broken backend counts", n)
	}
	close(release)
	if o := <-first; o.Status != 200 {
		t.Errorf("%d %s", o.Status, o.Error)
	}
	if n := x.Room(o.WaitsFor, time.Now(), false); n != 1 {
		t.Errorf("room for %d tasks on a free backend", n)
	}
	if o := run(); o.Status != 200 {
		t.Errorf("%d %s", o.Status, o.Error)
	}
}

// While the only local backend is down a local-only task has to wait. A policy that forbids it is final.
func TestLocalOnlyTaskSurvivesAnOutage(t *testing.T) {
	m := newMock(t, "home")
	b := backend(m, "chat", "batch")
	b.Local, b.Breaker = true, config.Breaker{FailureThreshold: 1, OpenDurationSeconds: 30}
	r := start(t, allowLocal, b)
	m.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool { w.WriteHeader(503); return true })
	x, task := NewExecutor(r.srv), stored("chat", chat(health), true)
	if o := execute(t, x, task); !o.Retry || !o.NotBefore.IsZero() || o.Error != "upstream_failed" {
		t.Errorf("real failure: %+v", o)
	}
	if o := execute(t, x, task); !o.Retry || o.Error != "gdpr_art9_blocked" || time.Until(o.NotBefore) < 20*time.Second || time.Until(o.NotBefore) > 30*time.Second {
		t.Errorf("open circuit: %+v", o)
	}
	reload := func(edit func()) {
		t.Helper()
		edit()
		r.write(r.cfg)
		if changed, err := r.srv.Reload(); !changed || err != nil {
			t.Fatal(changed, err)
		}
	}
	reload(func() { r.cfg.Backends[0].Local = false })
	if o := execute(t, x, task); !o.Retry || !o.NotBefore.IsZero() || o.Error != "gdpr_art9_blocked" {
		t.Errorf("no local backend: %+v", o)
	}
	reload(func() { r.cfg.Policy.Art9.AllowOnLocalBackends = false })
	if o := execute(t, x, task); o.Retry || !o.NotBefore.IsZero() || o.Status != 451 {
		t.Errorf("blocked by the policy: %+v", o)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// visits counts how often the drain looks at a task.
type visits struct {
	*Executor
	n atomic.Int64
}

func (v *visits) Execute(ctx context.Context, task batch.Task, force bool) (batch.Outcome, error) {
	v.n.Add(1)
	return v.Executor.Execute(ctx, task, force)
}

type nightRig struct {
	st   *batch.Store
	h    http.Handler
	x    *visits
	mu   sync.Mutex
	sent map[string][]string // times of the calls by backend
}

// night runs the real store, drain and executor on a fake clock that starts at midnight UTC.
func night(t *testing.T, backends []config.Backend, rt roundTrip, f func(t *testing.T, r *nightRig)) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Backends = backends
	raw, err := config.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "gateway.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		r := &nightRig{sent: map[string][]string{}}
		s, err := New(Options{ConfigPath: path, SecretsDir: dir, Logger: slog.New(slog.DiscardHandler), Transport: roundTrip(func(q *http.Request) (*http.Response, error) {
			name, _, _ := strings.Cut(q.URL.Host, ".")
			r.mu.Lock()
			r.sent[name] = append(r.sent[name], time.Now().UTC().Format("15:04"))
			r.mu.Unlock()
			return rt(q)
		})})
		if err != nil {
			t.Fatal(err)
		}
		if r.st, err = batch.Open(filepath.Join(dir, "tasks.db"), time.Now); err != nil {
			t.Fatal(err)
		}
		r.x = &visits{Executor: NewExecutor(s)}
		bs := batch.NewServer(batch.ServerOptions{Store: r.st, Executor: r.x, Logger: slog.New(slog.DiscardHandler)})
		r.h = bs.Handler()
		f(t, r)
		bs.Close()
		_ = r.st.Close()
	})
}

func (r *nightRig) times(backend string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.sent[backend], " ")
}

func (r *nightRig) add(t *testing.T, n int, endpoint string, body map[string]any) {
	t.Helper()
	for range n {
		if _, err := r.st.Enqueue(t.Context(), stored(endpoint, body, false)); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *nightRig) drain() string {
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/drain", nil))
	return w.Body.String()
}

// count returns how many tasks of an endpoint have a status, and the attempts of all of them.
func (r *nightRig) count(t *testing.T, endpoint, status string) (n, attempts int) {
	t.Helper()
	for after := ""; ; {
		l, more, err := r.st.List(t.Context(), "x", 100, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range l {
			if after = k.ID; k.Endpoint == endpoint && k.Status == status {
				n, attempts = n+1, attempts+k.Attempts
			}
		}
		if !more {
			return n, attempts
		}
	}
}

func offpeakBackend(name, window string, slots int, capabilities ...string) config.Backend {
	return config.Backend{Name: name, BaseURL: "http://" + name + ".test/v1", Auth: config.AuthNone, Capabilities: append(capabilities, "batch"),
		Models: config.Models{Chat: "m", Vision: "v", Decision: "d"}, TimeoutSeconds: 3600, Breaker: config.Breaker{FailureThreshold: 3, OpenDurationSeconds: 30},
		Batch: config.Batch{Mode: config.BatchOffpeak, WindowUTC: window, MaxConcurrency: slots}}
}

func answer(q *http.Request, status int) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[],"answers":{}}`)), Request: q}, nil
}

func seeing(text string) map[string]any {
	return map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": text},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img.example.com/1.png"}}}}}}
}

// A backend that is down for the whole window only holds up its own tasks, also when they came first and share the endpoint with others.
func TestOutageOfOneBackendDoesNotBlockTheOthers(t *testing.T) {
	const tasks = 100
	night(t, []config.Backend{offpeakBackend("down", "00:00-01:00", 4, "vision"), offpeakBackend("chatty", "00:00-01:00", 1, "chat"), offpeakBackend("decider", "00:00-01:00", 4, "decision")},
		func(q *http.Request) (*http.Response, error) {
			if strings.HasPrefix(q.URL.Host, "down") {
				return answer(q, 503)
			}
			return answer(q, 200)
		}, func(t *testing.T, r *nightRig) {
			r.add(t, tasks, "chat", seeing("hello"))
			r.add(t, 5, "chat", chat("hello"))
			r.add(t, 5, "systemone", decision("x"))
			r.drain()
			time.Sleep(5 * time.Minute)
			chats, _ := r.count(t, "chat", "completed")
			decisions, _ := r.count(t, "systemone", "completed")
			if chats != 5 || decisions != 5 {
				t.Errorf("%d of 5 chats and %d of 5 decisions done on healthy, idle backends", chats, decisions)
			}
			time.Sleep(10 * time.Minute)
			if n, _ := r.count(t, "chat", "failed"); n > 5 {
				t.Errorf("the outage used up %d of %d tasks", n, tasks)
			}
			if n := r.x.n.Load(); n > 3*tasks {
				t.Errorf("%d looks at %d tasks in 15 minutes: the drain spins", n, tasks)
			}
		})
}

// A long queue for the only slot of one backend, and two idle ones.
func TestFullBackendDoesNotBlockTheOthers(t *testing.T) {
	const tasks = 30
	night(t, []config.Backend{offpeakBackend("looker", "00:00-01:00", 1, "vision"), offpeakBackend("chatty", "00:00-01:00", 4, "chat"), offpeakBackend("decider", "00:00-01:00", 4, "decision")},
		func(q *http.Request) (*http.Response, error) {
			if strings.HasPrefix(q.URL.Host, "looker") {
				time.Sleep(10 * time.Second)
			}
			return answer(q, 200)
		}, func(t *testing.T, r *nightRig) {
			r.add(t, tasks, "chat", seeing("hello"))
			r.add(t, 5, "chat", chat("hello"))
			r.add(t, 5, "systemone", decision("x"))
			r.drain()
			time.Sleep(8 * time.Second)
			chats, _ := r.count(t, "chat", "completed")
			decisions, _ := r.count(t, "systemone", "completed")
			if chats != 5 || decisions != 5 {
				t.Errorf("%d of 5 chats and %d of 5 decisions done on healthy, idle backends", chats, decisions)
			}
			time.Sleep(tasks * 10 * time.Second) // and its slot is never left empty
			if n, attempts := r.count(t, "chat", "completed"); n != tasks+5 || attempts != n {
				t.Errorf("%d of %d chats done with %d attempts", n, tasks+5, attempts)
			}
			if n := r.x.n.Load(); n > 4*tasks {
				t.Errorf("%d looks at %d tasks: the drain spins", n, tasks)
			}
		})
}

// After an outage the queue is worked off with every slot again, not only with the one of the probe.
func TestDrainRecoversFromAnOutage(t *testing.T) {
	var up atomic.Bool
	night(t, []config.Backend{offpeakBackend("chatty", "00:00-00:00", 4, "chat")}, func(q *http.Request) (*http.Response, error) {
		if !up.Load() {
			return answer(q, 503)
		}
		time.Sleep(20 * time.Second)
		return answer(q, 200)
	}, func(t *testing.T, r *nightRig) {
		r.add(t, 60, "chat", chat("hello"))
		r.drain()
		time.Sleep(5 * time.Minute)
		up.Store(true)
		time.Sleep(11 * time.Minute) // at most 5 of them are the last pause, 5 are needed
		done, _ := r.count(t, "chat", "completed")
		if failed, _ := r.count(t, "chat", "failed"); done+failed != 60 || failed > 5 {
			t.Errorf("%d done, %d failed", done, failed)
		}
	})
}

// Each backend has its own window; one request for a drain a day, or none at all, has to be enough for all of them. No task starts
// after its window has closed, however long it was in the queue.
func TestEveryWindowIsUsed(t *testing.T) {
	night(t, []config.Backend{offpeakBackend("chatty", "00:00-00:10", 1, "chat"), offpeakBackend("decider", "12:00-12:10", 4, "decision")},
		func(q *http.Request) (*http.Response, error) {
			time.Sleep(6 * time.Minute)
			return answer(q, 200)
		}, func(t *testing.T, r *nightRig) {
			r.add(t, 9, "chat", chat("hello"))
			r.add(t, 1, "systemone", decision("x"))
			r.drain()
			time.Sleep(23 * time.Hour)
			if chats, decisions := r.times("chatty"), r.times("decider"); chats != "00:00 00:06" || decisions != "12:00" && decisions != "12:01" {
				t.Errorf("chats sent at %s, decisions at %s", chats, decisions)
			}
			if n, attempts := r.count(t, "chat", "pending"); n != 7 || attempts != 0 {
				t.Errorf("%d chats wait with %d attempts", n, attempts)
			}
			time.Sleep(24 * time.Hour)
			if n, _ := r.count(t, "chat", "completed"); n != 4 {
				t.Errorf("%d chats done on two days without a CronJob on the second", n)
			}
			if n := r.x.n.Load(); n > 60 {
				t.Errorf("%d looks at 10 tasks", n)
			}
		})
}

// A call can outlast the window. When it fails, nothing is sent to the next backend.
func TestFailoverRespectsTheWindow(t *testing.T) {
	first := offpeakBackend("first", "00:00-00:10", 1, "chat")
	first.Priority = -1
	night(t, []config.Backend{first, offpeakBackend("second", "00:00-00:10", 1, "chat")}, func(q *http.Request) (*http.Response, error) {
		time.Sleep(11 * time.Minute)
		return answer(q, 503)
	}, func(t *testing.T, r *nightRig) {
		r.add(t, 1, "chat", chat("hello"))
		r.drain()
		time.Sleep(time.Hour)
		if n, attempts := r.count(t, "chat", "pending"); r.times("first") != "00:00" || r.times("second") != "" || n != 1 || attempts != 0 {
			t.Errorf("sent at %q and %q, %d tasks wait with %d attempts", r.times("first"), r.times("second"), n, attempts)
		}
	})
}

// What a task was inspected for may not hold any more when it gets to a backend.
func TestTaskStartsOverWhenTheConfigurationChanged(t *testing.T) {
	a, cloud := newMock(t, "a"), newMock(t, "cloud")
	ba, bc := backend(a, "chat", "batch"), backend(cloud, "chat", "batch")
	ba.Priority = 1
	r := start(t, func(c *config.GatewayConfig) { c.Policy.Art9.Block = false }, ba, bc)
	a.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		r.cfg.Policy.Art9.Block = true
		r.write(r.cfg)
		if changed, err := r.srv.Reload(); !changed || err != nil {
			t.Error(changed, err)
		}
		w.WriteHeader(500) // and now the task fails over
		return true
	})
	x, task := NewExecutor(r.srv), stored("chat", chat(health), false)
	if o := execute(t, x, task); o.NotBefore.IsZero() || o.NotBefore.After(time.Now()) || o.Retry || o.Status != 0 {
		t.Errorf("%+v, want to go back to the queue", o)
	}
	if o := execute(t, x, task); o.Status != 451 || o.Retry {
		t.Errorf("%+v", o)
	}
	if n := len(cloud.seen("")); n != 0 {
		t.Errorf("Art. 9 data was sent %d time(s) after the policy blocked it", n)
	}
	if x.Slots(time.Now(), false) != 4 || !x.hasRoom(&ba) || x.busy["a"]+x.busy["cloud"] != 0 {
		t.Errorf("slots still taken: %v", x.busy)
	}
}

// What waits for a backend is tried again after any change of the configuration: another one may serve it now.
func TestWaitingTasksNoticeANewConfiguration(t *testing.T) {
	m, spare := newMock(t, "home"), newMock(t, "spare")
	b := backend(m, "chat", "batch")
	b.Breaker = config.Breaker{FailureThreshold: 1, OpenDurationSeconds: 300}
	m.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool { w.WriteHeader(503); return true })
	r := start(t, nil, b)
	x, task := NewExecutor(r.srv), stored("chat", chat("hello"), false)
	execute(t, x, task)
	o := execute(t, x, task)
	if o.WaitsFor == "" || x.Room(o.WaitsFor, time.Now(), false) != 0 {
		t.Fatalf("%+v with an open circuit", o)
	}
	r.cfg.Backends = append(r.cfg.Backends, backend(spare, "chat", "batch"))
	r.write(r.cfg)
	if changed, err := r.srv.Reload(); !changed || err != nil {
		t.Fatal(changed, err)
	}
	if x.Room(o.WaitsFor, time.Now(), false) == 0 {
		t.Error("the task still waits for the old backends")
	}
	if o := execute(t, x, task); o.Backend != "spare" {
		t.Errorf("%+v", o)
	}
}

// Failing backends, reloads, new tasks and requests for a drain at the same time: every task is answered once, and the drain ends.
func TestDrainUnderStress(t *testing.T) {
	const tasks = 200
	flaky, local, eyes := newMock(t, "flaky"), newMock(t, "local"), newMock(t, "eyes")
	var mu sync.Mutex
	answers := map[string]int{}
	count := func(fail int) func(w http.ResponseWriter, _ *http.Request, body map[string]any) bool {
		var calls atomic.Int64
		return func(w http.ResponseWriter, _ *http.Request, body map[string]any) bool {
			if fail > 0 && calls.Add(1)%int64(fail) == 0 {
				w.WriteHeader(503)
				return true
			}
			mu.Lock()
			answers[fmt.Sprint(body["messages"])]++
			mu.Unlock()
			return false
		}
	}
	flaky.on(count(2))
	local.on(count(0))
	eyes.on(count(0))
	bf, bl, be := backend(flaky, "chat", "batch"), backend(local, "chat", "batch"), backend(eyes, "vision", "batch")
	bf.Priority, bl.Local, be.Batch.MaxConcurrency = 1, true, 1
	r, _ := startBatch(t, nil, bf, bl, be)
	drain := r.cfg.Endpoints.Batch.StoreURL + "/internal/drain"
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range tasks / 4 {
				body := chat(fmt.Sprintf("task %d of %d", i, w))
				if i%2 == 0 {
					body = seeing(fmt.Sprintf("task %d of %d", i, w))
				}
				if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": body}); res.status != 202 {
					t.Error(res.raw)
				}
				if i%10 == 0 {
					do(t, http.MethodPost, fmt.Sprint(drain, "?force=", w == 0), nil)
				}
			}
		})
	}
	wg.Go(func() {
		for i := range 20 {
			r.file("secrets/flaky", fmt.Sprint(backendToken, i%2))
			if _, err := r.srv.Reload(); err != nil {
				t.Error(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	wg.Wait()
	do(t, http.MethodPost, drain+"?wait=true", nil)
	for after := ""; ; {
		l := r.get("/v1/batch/tasks?limit=100" + after)
		for _, x := range l.json["data"].([]any) {
			task := x.(map[string]any)
			if after = "&after=" + fmt.Sprint(task["id"]); task["status"] != "completed" {
				t.Errorf("%v", task)
			}
		}
		if l.json["has_more"] != true {
			break
		}
	}
	for text, n := range answers {
		if n != 1 {
			t.Errorf("%s: answered %d times", text, n)
		}
	}
	if len(answers) != tasks {
		t.Errorf("%d of %d tasks answered", len(answers), tasks)
	}
}

// The credential of the client is not stored, so a backend that needs it can never run a task.
func TestPassthroughBackendsRunNoTasks(t *testing.T) {
	needKey := func(w http.ResponseWriter, q *http.Request, _ map[string]any) bool {
		if q.Header.Get("Authorization") != "" {
			return false
		}
		oai.WriteJSON(w, 401, map[string]any{"error": map[string]any{"message": "no key", "code": "unauthorized"}})
		return true
	}
	a, b := newMock(t, "a-pass"), newMock(t, "b-secret")
	a.on(needKey)
	b.on(needKey)
	ba, bb := backend(a, "chat", "decision", "batch"), backend(b, "chat", "batch")
	ba.Auth, ba.Priority, bb.Priority = config.AuthPassthrough, 1, 2
	r, _ := startBatch(t, nil, ba, bb)
	h := []string{"X-Upstream-Authorization", "Bearer client-key", "X-Tenant-Id", "t"}
	task := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("hello")}, h...)
	do(t, http.MethodPost, r.cfg.Endpoints.Batch.StoreURL+"/internal/drain?wait=true", nil)
	if g := r.get("/v1/batch/tasks/"+fmt.Sprint(task.json["id"]), h...); g.json["status"] != "completed" || g.json["backend"] != "b-secret" {
		t.Errorf("accepted with %d, then: %s", task.status, g.raw)
	}
	if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "systemone", "body": decision("x")}, h...); res.status != 503 || res.code() != "no_backend_available" {
		t.Errorf("only the passthrough backend serves it: %d %s", res.status, res.raw)
	}

	only, _ := startBatch(t, nil, ba)
	if res := only.post("/v1/chat/completions", chat("hello"), append(h, "X-Execution-Mode", "offpeak")...); res.status != 503 {
		t.Errorf("execution mode offpeak: %d %s", res.status, res.raw)
	}
	if n := NewExecutor(only.srv).Slots(time.Now(), true); n != 0 {
		t.Errorf("%d slots", n)
	}
}

func TestRejectedTaskCostsNothing(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m, "decision", "batch")
	b.Pricing.DecisionPer1KCalls = 1000
	r := start(t, func(c *config.GatewayConfig) { c.Policy.FinOps.MaxReqCostUSD = 0 }, b)
	m.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		oai.WriteJSON(w, 400, map[string]any{"error": map[string]any{"message": "bad"}})
		return true
	})
	x := NewExecutor(r.srv)
	cost := func() bool {
		return strings.Contains(do(t, "GET", r.admin.URL+"/metrics", nil).raw, `topology_gateway_cost_usd_total{backend="cloud",gateway="test",namespace="",team="",tier="base"} 1`)
	}
	if o := execute(t, x, stored("systemone", decision("x"), false)); o.Error != "upstream_rejected" || cost() {
		t.Errorf("%+v, charged: %v", o, cost())
	}
	m.on(nil)
	if o := execute(t, x, stored("systemone", decision("x"), false)); o.Status != 200 || !cost() {
		t.Errorf("%+v, charged: %v", o, cost())
	}
}

// The store is a service of the same cluster: its calls carry the key of the gateway and must never go through a proxy. The
// proxy settings are read once per process, so the gateway runs in a child.
func TestStoreCallsIgnoreTheProxy(t *testing.T) {
	if os.Getenv("STORE_PROXY_CHILD") == "1" {
		r := start(t, func(c *config.GatewayConfig) {
			c.Auth.Required = true
			c.Endpoints.Batch = config.BatchService{Enabled: true, StoreURL: "http://gw-batch-store.invalid:8080"}
		}, backend(newMock(t, "p")))
		r.get("/v1/batch/tasks", "Authorization", "Bearer "+gatewayKey)
		return
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the proxy received %s %s with Authorization %q", r.Method, r.URL, r.Header.Get("Authorization"))
		w.WriteHeader(502)
	}))
	defer proxy.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStoreCallsIgnoreTheProxy$")
	cmd.Env = append(os.Environ(), "STORE_PROXY_CHILD=1", "HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL, "NO_PROXY=", "no_proxy=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A fault of a minute that opens no circuit must not keep the queue away from a backend for the rest of the night.
func TestBackendIsUsedAgainAfterAShortFault(t *testing.T) {
	for name, fault := range map[string]func(*http.Response){
		"not found":        func(r *http.Response) { r.StatusCode = 404 },
		"maintenance page": func(r *http.Response) { r.Body = io.NopCloser(strings.NewReader("<html>back soon</html>")) },
	} {
		t.Run(name, func(t *testing.T) {
			small, big := offpeakBackend("small", "00:00-08:00", 1, "chat"), offpeakBackend("big", "00:00-08:00", 4, "chat")
			big.Priority = 1
			night(t, []config.Backend{small, big}, func(q *http.Request) (*http.Response, error) {
				res, err := answer(q, 200)
				if strings.HasPrefix(q.URL.Host, "big") && time.Now().Format("15:04") == "00:00" {
					fault(res)
					return res, err
				}
				select {
				case <-time.After(time.Minute):
				case <-q.Context().Done():
					return nil, q.Context().Err()
				}
				return res, err
			}, func(t *testing.T, r *nightRig) {
				r.add(t, 200, "chat", chat("hello"))
				r.drain()
				time.Sleep(time.Hour)
				if n, _ := r.count(t, "chat", "completed"); n != 200 {
					t.Errorf("%d of 200 tasks of a minute done after an hour with 5 slots", n)
				}
			})
		})
	}
}

// Tasks that wait for a window follow it when it is moved, with and without a restart of the store.
func TestTasksFollowAMovedWindow(t *testing.T) {
	for name, restart := range map[string]bool{"reload": false, "restart": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "gateway.yaml")
			cfg := config.Default()
			cfg.Backends = []config.Backend{offpeakBackend("chatty", "12:00-14:00", 4, "chat"), offpeakBackend("decider", "00:00-20:00", 4, "decision")}
			write := func() {
				raw, err := config.Marshal(&cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write()
			synctest.Test(t, func(t *testing.T) {
				open := func() (*Server, *batch.Store, *batch.Server) {
					s, err := New(Options{ConfigPath: path, SecretsDir: dir, Logger: slog.New(slog.DiscardHandler), Transport: roundTrip(func(q *http.Request) (*http.Response, error) { return answer(q, 200) })})
					if err != nil {
						t.Fatal(err)
					}
					st, err := batch.Open(filepath.Join(dir, "tasks.db"), time.Now)
					if err != nil {
						t.Fatal(err)
					}
					return s, st, batch.NewServer(batch.ServerOptions{Store: st, Executor: NewExecutor(s), Logger: slog.New(slog.DiscardHandler)})
				}
				s, st, bs := open()
				task, err := st.Enqueue(t.Context(), stored("chat", chat("hello"), false))
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(30 * time.Minute) // the store looked at it and put it back until 12:00
				cfg.Backends[0].Batch.WindowUTC = "01:00-03:00"
				write()
				if restart {
					bs.Close()
					_ = st.Close()
					_, st, bs = open()
				} else if changed, err := s.Reload(); !changed || err != nil {
					t.Fatal(changed, err)
				}
				time.Sleep(2 * time.Hour)
				for _, r := range []string{"by itself", "after a request for a drain"} {
					if g, err := st.Get(t.Context(), "x", task.ID); err != nil || g.Status != "completed" {
						t.Errorf("%s in the new window, %s: %v", g.Status, r, err)
					}
					bs.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/internal/drain", nil))
					time.Sleep(time.Minute)
				}
				bs.Close()
				_ = st.Close()
			})
		})
	}
}
