package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// The store runs its tasks in a process of its own. What they cost must be there for Prometheus, or a budget never sees it.
func TestTheStoreReportsWhatItsTasksCost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
	}))
	defer up.Close()
	dir, data, admin, store, metrics := t.TempDir(), freeAddr(t), freeAddr(t), freeAddr(t), freeAddr(t)
	cfg := config.Default()
	cfg.Name, cfg.Namespace, cfg.Policy.FinOps.MaxReqCostUSD = "gw", "ns", 0
	cfg.Backends = []config.Backend{{Name: "main", BaseURL: up.URL, Auth: "none", Capabilities: []string{"chat", "batch"}, Models: config.Models{Chat: "m"},
		Pricing: config.Pricing{InputPer1M: 1e6, OutputPer1M: 1e6}, Batch: config.Batch{WindowUTC: "00:00-00:00"}}}
	cfg.Teams = []config.Team{{Name: "everybody", Default: true, Budget: &config.TeamBudget{State: config.BudgetNormal, Window: "24h", LimitUSD: 100}}, {Name: "idle", Groups: []string{"g"}}}
	cfg.Endpoints.Batch = config.BatchService{Enabled: true, StoreURL: "http://" + store}
	raw, err := config.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gateway.yaml"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var logs output
	files := []string{"--config", filepath.Join(dir, "gateway.yaml"), "--secrets-dir", dir, "--watch-interval", "0"}
	codes := make(chan int, 2)
	defer func() {
		cancel()
		for range 2 {
			if c := <-codes; c != 0 {
				t.Errorf("exit code %d\n%s", c, logs.String())
			}
		}
	}()
	go func() {
		codes <- run(ctx, append([]string{"serve", "--listen", data, "--admin-listen", admin, "--drain-delay", "0s"}, files...), io.Discard, &logs)
	}()
	go func() {
		codes <- run(ctx, append([]string{"batch-store", "--listen", store, "--metrics-listen", metrics, "--db", filepath.Join(dir, "tasks.db")}, files...), io.Discard, &logs)
	}()
	for _, url := range []string{"http://" + admin + "/readyz", "http://" + store + "/readyz", "http://" + metrics + "/healthz"} {
		for end := time.Now().Add(15 * time.Second); run(ctx, []string{"healthcheck", "--url", url}, io.Discard, io.Discard) != 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s does not answer\n%s", url, logs.String())
			}
		}
	}
	get := func(url string) (int, string) {
		t.Helper()
		res, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	cost := func(addr, team, usd string) {
		t.Helper()
		want := `topology_gateway_cost_usd_total{backend="main",gateway="gw",namespace="ns",team="` + team + `",tier="base"} ` + usd + "\n"
		if code, body := get("http://" + addr + "/metrics"); code != 200 || !strings.Contains(body, want) {
			t.Errorf("%d, no %s in\n%s", code, want, body)
		}
	}
	cost(metrics, "everybody", "0") // increase() does not see the first value of a series
	res, err := http.Post("http://"+data+"/v1/batch/tasks", "application/json", strings.NewReader(`{"endpoint":"chat","body":{"messages":[{"role":"user","content":"hello"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	var out, errs output
	if code := run(ctx, []string{"batch-drain", "--url", "http://" + store, "--wait"}, &out, &errs); res.StatusCode != 202 || code != 0 {
		t.Fatalf("task: %d, batch-drain: exit code %d %s", res.StatusCode, code, errs.String())
	}
	cost(metrics, "everybody", "7")
	cost(metrics, "idle", "0")
	cost(admin, "everybody", "0")

	// The gateways tell the state of the budgets, and nothing else is on this port.
	if _, body := get("http://" + metrics + "/metrics"); strings.Contains(body, "topology_gateway_team_budget_") {
		t.Error("the alerts about budgets fire twice")
	}
	for _, path := range []string{"/api/v1/status", "/api/v1/teams", "/internal/stats", "/"} {
		if code, _ := get("http://" + metrics + path); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
}
