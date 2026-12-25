package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func TestUsage(t *testing.T) {
	for args, want := range map[string]int{"": 2, "nope": 2, "help": 0, "version": 0, "serve -h": 0, "serve --nope": 2, "serve extra": 2, "serve --log-level loud": 1,
		"serve --config /does/not/exist": 1, "batch-store --config /does/not/exist": 1, "batch-drain": 2, "healthcheck --url http://127.0.0.1:1/": 1} {
		var out, errs output
		if got := run(context.Background(), strings.Fields(args), &out, &errs); got != want {
			t.Errorf("%q: exit code %d, want %d (%s)", args, got, want, errs.String())
		}
	}
}

// The processes of a pod and of the off-peak stack, wired the way the operator does it.
func TestCommands(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()
	dir, data, admin, store := t.TempDir(), freeAddr(t), freeAddr(t), freeAddr(t)
	cfg := config.Default()
	cfg.Auth.Required = true
	cfg.Backends = []config.Backend{{Name: "main", BaseURL: up.URL, Auth: "none", Capabilities: []string{"chat", "batch"}, Models: config.Models{Chat: "m"}, Batch: config.Batch{WindowUTC: "00:00-00:00"}}}
	cfg.Endpoints.Batch = config.BatchService{Enabled: true, StoreURL: "http://" + store}
	write := func() {
		raw, err := config.Marshal(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "gateway.yaml"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	keys := filepath.Join(dir, config.GatewayKeysFile)
	if err := os.WriteFile(keys, []byte("the-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADMIN_API_KEY", "from-the-environment")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logs output
	files := []string{"--config", filepath.Join(dir, "gateway.yaml"), "--secrets-dir", dir, "--watch-interval", "0"}
	codes := make(chan int, 2)
	go func() {
		codes <- run(ctx, append([]string{"serve", "--listen", data, "--admin-listen", admin, "--drain-delay", "0s"}, files...), io.Discard, &logs)
	}()
	go func() {
		codes <- run(ctx, append([]string{"batch-store", "--listen", store, "--db", filepath.Join(dir, "tasks.db")}, files...), io.Discard, &logs)
	}()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s\n%s", what, logs.String())
			}
		}
	}
	for _, url := range []string{"http://" + admin + "/readyz", "http://" + store + "/readyz"} {
		wait(url, func() bool {
			return run(ctx, []string{"healthcheck", "--url", url}, io.Discard, io.Discard) == 0
		})
	}
	call := func(method, url, key, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	if code, body := call("POST", "http://"+data+"/v1/batch/tasks", "the-key", `{"endpoint":"chat","body":{"messages":[{"role":"user","content":"hello"}]}}`); code != 202 {
		t.Fatalf("task: %d %s", code, body)
	}
	var out, errs output
	if code := run(ctx, []string{"batch-drain", "--url", "http://" + store, "--key-file", keys, "--wait"}, &out, &errs); code != 0 {
		t.Fatalf("batch-drain: exit code %d %s", code, errs.String())
	}
	if code := run(ctx, []string{"batch-drain", "--url", "http://" + store}, &out, &errs); code == 0 {
		t.Error("batch-drain without the key succeeded")
	}
	if _, body := call("GET", "http://"+data+"/v1/batch/tasks", "the-key", ""); !strings.Contains(body, `"completed"`) {
		t.Errorf("tasks: %s", body)
	}
	if code, _ := call("GET", "http://"+admin+"/api/v1/status", "wrong", ""); code != 401 {
		t.Errorf("admin API with a wrong key: %d", code)
	}
	// SIGHUP reloads both processes.
	cfg.Name = "renamed"
	write()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	wait("the reload", func() bool {
		_, body := call("GET", "http://"+admin+"/api/v1/status", "from-the-environment", "")
		return strings.Contains(body, `"renamed"`)
	})
	cancel()
	for range 2 {
		if c := <-codes; c != 0 {
			t.Errorf("exit code %d\n%s", c, logs.String())
		}
	}
	for _, s := range []string{"the-key", "from-the-environment", "hello"} {
		if strings.Contains(logs.String(), s) {
			t.Errorf("the log holds %q", s)
		}
	}
}
