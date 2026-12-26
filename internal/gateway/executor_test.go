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

// More workers than slots of the only suitable backend: the tasks wait for it, whoever wins the race for a slot.
func TestTasksWaitForABusyBackend(t *testing.T) {
	local, cloud := newMock(t, "local"), newMock(t, "cloud")
	l, c := backend(local, "chat", "batch"), backend(cloud, "chat", "batch")
	l.Local, l.Batch.MaxConcurrency, c.Batch.MaxConcurrency = true, 1, 15
	x := NewExecutor(start(t, allowLocal, l, c).srv)
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[string]int{}
	for range x.Slots(time.Now(), false) {
		wg.Go(func() {
			for range 40 {
				o, _ := x.Execute(context.Background(), stored("chat", chat("hello"), true), false)
				mu.Lock()
				codes[fmt.Sprint(o.Status, o.Error, o.NotBefore.IsZero())]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(codes) != 1 || codes["200true"] != 640 {
		t.Errorf("outcomes: %v", codes)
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

// One backend is broken, the other is healthy but busy: the task has to wait for the healthy one.
func TestTaskFailsOverToABusyBackend(t *testing.T) {
	a, z := newMock(t, "a"), newMock(t, "z")
	ba, bz := backend(a, "chat", "batch"), backend(z, "chat", "batch")
	ba.Priority, bz.Priority, ba.Batch.MaxConcurrency, bz.Batch.MaxConcurrency = 1, 2, 1, 1
	failed := make(chan struct{}, 8)
	a.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		w.WriteHeader(500)
		failed <- struct{}{}
		return true
	})
	entered, release := make(chan struct{}, 8), make(chan struct{})
	z.on(func(http.ResponseWriter, *http.Request, map[string]any) bool {
		entered <- struct{}{}
		<-release
		return false
	})
	x := NewExecutor(start(t, nil, ba, bz).srv)
	results := make(chan batch.Outcome, 2)
	run := func() {
		o, _ := x.Execute(context.Background(), stored("chat", chat("hello"), false), false)
		results <- o
	}
	go run() // fails over to z and keeps its only slot
	<-failed
	<-entered
	go run()
	<-failed
	select {
	case o := <-results:
		t.Errorf("the second task did not wait for z: %+v", o)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for range 2 {
		if o := <-results; o.Status != 200 {
			t.Errorf("%d %s", o.Status, o.Error)
		}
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

// fakeTime runs f with an executor on a fake clock that starts at midnight UTC. A call takes as long as call says.
func fakeTime(t *testing.T, window string, call time.Duration, f func(t *testing.T, x *Executor, sent func() []string)) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Backends = []config.Backend{
		{Name: "chatty", BaseURL: "http://chatty.test/v1", Auth: "none", Capabilities: []string{"chat", "batch"}, Models: config.Models{Chat: "m"}, TimeoutSeconds: 3600,
			Batch: config.Batch{Mode: config.BatchOffpeak, WindowUTC: window, MaxConcurrency: 1}},
		{Name: "decider", BaseURL: "http://decider.test/v1", Auth: "none", Capabilities: []string{"decision", "batch"}, Models: config.Models{Decision: "d"},
			Batch: config.Batch{Mode: config.BatchOffpeak, WindowUTC: window, MaxConcurrency: 8}},
	}
	raw, err := config.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "gateway.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var sent []string
		s, err := New(Options{ConfigPath: path, SecretsDir: dir, Logger: slog.New(slog.DiscardHandler), Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			sent = append(sent, time.Now().UTC().Format("15:04"))
			mu.Unlock()
			time.Sleep(call)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"choices":[]}`)), Request: r}, nil
		})})
		if err != nil {
			t.Fatal(err)
		}
		f(t, NewExecutor(s), func() []string { mu.Lock(); defer mu.Unlock(); return sent })
	})
}

// Tasks that wait for a slot must not start after the window of the backend has closed.
func TestWaitingTasksRespectTheWindow(t *testing.T) {
	fakeTime(t, "00:00-00:10", 6*time.Minute, func(t *testing.T, x *Executor, sent func() []string) {
		tomorrow := time.Now().UTC().Add(24 * time.Hour)
		var wg sync.WaitGroup
		var mu sync.Mutex
		done, deferred := 0, 0
		for range x.Slots(time.Now(), false) { // what the drain starts at once
			wg.Go(func() {
				o := execute(t, x, stored("chat", chat("hello"), false))
				mu.Lock()
				defer mu.Unlock()
				if o.Status == 200 {
					done++
				} else if o.NotBefore.Equal(tomorrow) && !o.Retry {
					deferred++
				}
			})
		}
		wg.Wait()
		if got := strings.Join(sent(), " "); got != "00:00 00:06" || done != 2 || deferred != 7 {
			t.Errorf("sent at %s; %d done, %d deferred", got, done, deferred)
		}
	})
}

// Waiting for a slot is not the fault of the task: it goes back to the queue long before its own time is over.
func TestWaitForASlotIsLimited(t *testing.T) {
	fakeTime(t, "00:00-00:00", 50*time.Minute, func(t *testing.T, x *Executor, sent func() []string) {
		first := make(chan batch.Outcome, 1)
		go func() { first <- execute(t, x, stored("chat", chat("hello"), false)) }()
		synctest.Wait()
		begin := time.Now()
		o := execute(t, x, stored("chat", chat("hello"), false))
		if waited := time.Since(begin); waited != maxSlotWait || !o.NotBefore.Equal(time.Now()) || o.Retry || len(sent()) != 1 {
			t.Errorf("after %s: %+v", waited, o)
		}
		if o := <-first; o.Status != 200 {
			t.Errorf("%+v", o)
		}
	})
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
		return strings.Contains(do(t, "GET", r.admin.URL+"/metrics", nil).raw, `topology_gateway_cost_usd_total{backend="cloud"} 1`)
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
