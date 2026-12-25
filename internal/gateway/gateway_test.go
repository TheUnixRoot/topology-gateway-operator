package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

type (
	writer  = http.ResponseWriter
	request = http.Request
)

func TestRoutingHeadersCardsAndPrompts(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	if err := r.srv.snap.Load().router.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	res := r.post("/v1/chat/completions", chat("The kubernetes cluster is down"))
	h := res.header
	for k, want := range map[string]string{"Domain": "infra", "Backend": "cloud", "Cards": "runbook", "Routing-Mode": "semantic", "Guard-Action": "ALLOW", "PII-Redacted": "false",
		"Config-Hash": r.srv.snap.Load().loaded.Hash, "Fallback": ""} {
		if got := h.Get("X-Topology-" + k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if h.Get("X-Topology-Tier") == "" {
		t.Error("no tier")
	}
	c := m.seen("/v1/chat")[0]
	if !strings.Contains(c.body, "You are an SRE.") || !strings.Contains(c.body, "Drain the node first.") || !strings.Contains(c.body, `"chat-model"`) {
		t.Errorf("body %s", c.body)
	}
	if c.header.Get("Authorization") != "Bearer "+backendToken {
		t.Errorf("authorization %q", c.header.Get("Authorization"))
	}
	// System 0: routing calls the embeddings endpoint and nothing else.
	m.forget()
	r.post("/v1/chat/routing-preview", chat("My invoice is wrong"))
	for _, c := range m.seen("") {
		if c.path != "/v1/embeddings" {
			t.Errorf("the preview called %s", c.path)
		}
	}
	// The System 1 endpoint gets the same routing and the card as part of the state.
	m.forget()
	res = r.post("/v1/systemone", decision(map[string]any{"text": "kubernetes cluster is down"}))
	if res.header.Get("X-Topology-Cards") != "runbook" || !strings.Contains(m.seen("/v1/systemone")[0].body, "Drain the node first.") {
		t.Errorf("%v %+v", res.header, m.seen("/v1/systemone"))
	}
}

func TestDryRun(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m, "chat"))
	a, b := r.post("/v1/chat/routing-preview", chat("kubernetes "+email)), r.post("/v1/chat/completions", chat("kubernetes "+email), "X-Dry-Run", "true")
	for _, res := range []reply{a, b} {
		if res.status != 200 || res.json["domain"] != "infra" || res.json["backend"] != "cloud" || res.json["routingMode"] != "lexical" {
			t.Errorf("%d %s", res.status, res.raw)
		}
		contains(t, "preview", res.raw, personal)
	}
	if len(m.seen("")) != 0 {
		t.Error("the dry run called a backend")
	}
}

func TestFailoverAndBreaker(t *testing.T) {
	bad, good := newMock(t, "first"), newMock(t, "second")
	b := backend(bad, "chat")
	b.Priority = 1
	bad.on(func(w writer, _ *request, _ map[string]any) bool {
		http.Error(w, "boom "+backendToken, http.StatusServiceUnavailable)
		return true
	})
	r := start(t, nil, b, backend(good, "chat"))
	for i := range 5 {
		res := r.post("/v1/chat/completions", chat("hello"))
		if res.status != 200 || res.header.Get("X-Topology-Backend") != "second" || !strings.Contains(res.header.Get("X-Topology-Fallback"), "first=") {
			t.Fatalf("%d: %d %v", i, res.status, res.header)
		}
	}
	if n := len(bad.seen("/v1/chat")); n != 3 {
		t.Errorf("the failing backend got %d calls, want 3 (threshold)", n)
	}
	st := do(t, "GET", r.admin.URL+"/api/v1/backends", nil)
	if !strings.Contains(st.raw, `"open"`) {
		t.Errorf("breaker not shown: %s", st.raw)
	}
	good.on(func(w writer, _ *request, _ map[string]any) bool {
		http.Error(w, "boom "+backendToken, http.StatusInternalServerError)
		return true
	})
	res := r.post("/v1/chat/completions", chat("hello"))
	if res.status < 500 {
		t.Errorf("status %d %s", res.status, res.raw)
	}
	contains(t, "error", res.raw, secrets)
}

func TestStreamFailures(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m, "chat")
	b.TimeoutSeconds = 1
	r := start(t, nil, b)
	chunk := func(w writer, s string) {
		fmt.Fprintf(w, "data: %s\n\n", oai.Encode(map[string]any{"id": "x", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": s}}}}))
		_ = http.NewResponseController(w).Flush()
	}
	for name, tc := range map[string]struct {
		h    func(w writer, r *request, _ map[string]any) bool
		code string
	}{
		"hung after the first event": {func(w writer, r *request, _ map[string]any) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk(w, "your id is [PII:ES_")
			<-r.Context().Done()
			return true
		}, "stream_stalled"},
		"cut": {func(w writer, _ *request, _ map[string]any) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			chunk(w, "your id is [PII:ES_")
			panic(http.ErrAbortHandler)
		}, "stream_interrupted"},
	} {
		t.Run(name, func(t *testing.T) {
			m.on(tc.h)
			res := r.post("/v1/chat/completions", chat("my id is "+dni, "stream", true))
			content, _, evs, done := sse(t, res.raw)
			if content != "your id is [PII:ES_" { // text that was held back is delivered
				t.Errorf("content %q", content)
			}
			e, _ := evs[len(evs)-1]["error"].(map[string]any)
			if e["code"] != tc.code || !done {
				t.Errorf("last event %v", evs[len(evs)-1])
			}
		})
	}
}

func TestTextLoopIsCut(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m, "chat"))
	m.on(func(w writer, r *request, _ map[string]any) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 2000 {
			fmt.Fprintf(w, "data: %s\n\n", oai.Encode(map[string]any{"id": "x", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "I will now check the cluster state once more. "}}}}))
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		return true
	})
	res := r.post("/v1/chat/completions", chat("go", "stream", true))
	_, _, evs, done := sse(t, res.raw)
	n, _ := evs[len(evs)-1]["topology_notice"].(map[string]any)
	if n["code"] != "text_stream_loop" || !done || len(evs) > 200 {
		t.Errorf("%d events, last %v", len(evs), evs[len(evs)-1])
	}
}

func TestLoopAndCostGuards(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m, "chat")
	b.Pricing.OutputPer1M = 100
	r := start(t, func(c *config.GatewayConfig) {
		c.Policy.LoopGuard.MaxIdenticalRequests = 3
		c.Policy.FinOps.MaxReqCostUSD = 0.5
	}, b)
	for i := range 3 {
		if res := r.post("/v1/chat/completions", chat("same")); res.status != 200 {
			t.Fatalf("%d: %d %s", i, res.status, res.raw)
		}
	}
	res := r.post("/v1/chat/completions", chat("same"))
	if res.status != 429 || res.code() != "identical_request_loop" || res.header.Get("X-Topology-Guard-Action") != "BLOCK_LOOP" || res.header.Get("Retry-After") == "" {
		t.Errorf("%d %v %s", res.status, res.header, res.raw)
	}
	if res := r.post("/v1/chat/completions", chat("same"), "X-Tenant-Id", "other"); res.status != 200 {
		t.Errorf("another tenant is affected: %d", res.status)
	}
	res = r.post("/v1/chat/completions", chat("expensive", "max_tokens", 100000))
	if res.status != 429 || res.code() != "request_cost_exceeded" || res.header.Get("X-Topology-Guard-Action") != "BLOCK_COST" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	call := map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "ls", "arguments": `{"p":1}`}}}}
	out := map[string]any{"role": "tool", "tool_call_id": "a", "content": "same result"}
	msgs := []any{map[string]any{"role": "user", "content": "list"}}
	for range 8 {
		msgs = append(msgs, call, out)
	}
	if res := r.post("/v1/chat/completions", map[string]any{"messages": msgs}); res.status != 429 || res.code() != "tool_loop_detected" {
		t.Errorf("%d %s", res.status, res.raw)
	}
}

func TestAuditModeRecordsButServes(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, func(c *config.GatewayConfig) { c.Policy.FailMode = "audit" }, backend(m, "chat"))
	res := r.post("/v1/chat/completions", chat(health+" "+email))
	if res.status != 200 || res.header.Get("X-Topology-Guard-Action") != "AUDIT_ART9" {
		t.Errorf("%d %v", res.status, res.header)
	}
	m.clean(t) // auditing the blocks does not turn the redaction off
}

func TestGatewayAuth(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m, "chat")
	b.Auth = config.AuthPassthrough
	r := start(t, func(c *config.GatewayConfig) { c.Auth.Required = true }, b)
	for _, h := range [][]string{nil, {"Authorization", "Bearer wrong"}, {"Authorization", "Basic " + gatewayKey}} {
		if res := r.post("/v1/chat/completions", chat("x"), h...); res.status != 401 {
			t.Errorf("%v: %d", h, res.status)
		}
	}
	if len(m.seen("")) != 0 {
		t.Error("an unauthenticated request got through")
	}
	res := r.post("/v1/chat/completions", chat("x"), "Authorization", "Bearer "+gatewayKey, "X-Upstream-Authorization", "Bearer of-the-client")
	if res.status != 200 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	if a := m.seen("/v1/chat")[0].header.Get("Authorization"); a != "Bearer of-the-client" {
		t.Errorf("upstream got %q", a)
	}
	if r.get("/v1/models").status != 401 {
		t.Error("the model list is open")
	}
	r.file("secrets/"+config.GatewayKeysFile, "")
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	if res := r.post("/v1/chat/completions", chat("x"), "Authorization", "Bearer "); res.status != 401 {
		t.Errorf("without keys the gateway must stay closed, got %d", res.status)
	}
}

func TestAdminAPI(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, func(c *config.GatewayConfig) {
		c.Auth.Required, c.Admin.AuthRequired, c.Admin.CORSOrigins = true, true, []string{"https://console.example.com"}
		c.LoRAs = []config.LoRA{{Name: "sre", Backend: "cloud", AdapterName: "sre-v1"}}
	}, backend(m))
	r.post("/v1/chat/completions", chat(private), "Authorization", "Bearer "+gatewayKey, "X-Tenant-Id", email)
	r.post("/v1/chat/completions", chat(health), "Authorization", "Bearer "+gatewayKey)
	auth := []string{"Authorization", "Bearer " + adminKey}
	forbidden := append(append([]string{}, personal...), secrets...)
	for _, p := range []string{"status", "backends", "domains", "cards", "loras", "guard", "batch/stats", "openapi.json"} {
		if res := do(t, "GET", r.admin.URL+"/api/v1/"+p, nil); res.status != 401 {
			t.Errorf("%s without a key: %d", p, res.status)
		}
		res := do(t, "GET", r.admin.URL+"/api/v1/"+p, nil, auth...)
		if res.status != 200 || !json.Valid([]byte(res.raw)) || !strings.HasPrefix(res.header.Get("Content-Type"), "application/json") {
			t.Errorf("%s: %d %.300s", p, res.status, res.raw)
		}
		contains(t, p, res.raw, forbidden)
	}
	res := do(t, "POST", r.admin.URL+"/api/v1/reload", nil, auth...)
	if res.status != 200 || res.json["changed"] != false {
		t.Errorf("reload: %d %s", res.status, res.raw)
	}
	for _, p := range []string{"/healthz", "/readyz"} {
		if res := do(t, "GET", r.admin.URL+p, nil); res.status != 200 {
			t.Errorf("%s: %d", p, res.status)
		}
	}
	res = do(t, "GET", r.admin.URL+"/metrics", nil)
	contains(t, "metrics", res.raw, forbidden)
	for _, want := range []string{"topology_gateway_", `endpoint="chat"`, `code="200"`} {
		if !strings.Contains(res.raw, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	opt := do(t, "OPTIONS", r.admin.URL+"/api/v1/status", nil, "Origin", "https://console.example.com", "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "authorization")
	if opt.status != 204 || opt.header.Get("Access-Control-Allow-Origin") != "https://console.example.com" {
		t.Errorf("preflight: %d %v", opt.status, opt.header)
	}
	if o := do(t, "GET", r.admin.URL+"/api/v1/status", nil, append(auth, "Origin", "https://evil.example.com")...); o.header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("an unknown origin is allowed")
	}
	contains(t, "log", r.logs.String(), forbidden)
}

func TestEventsAreStreamedLive(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", r.admin.URL+"/api/v1/events/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	lines := make(chan string, 256)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(res.Body); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	r.post("/v1/chat/completions", chat(private), "X-Tenant-Id", email)
	r.post("/v1/chat/completions", chat(health))
	var request, block map[string]any
	for l := range lines {
		contains(t, "event", l, append(append([]string{}, personal...), secrets...))
		d, ok := strings.CutPrefix(l, "data: ")
		if !ok {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(d), &e); err != nil {
			t.Fatalf("%q: %v", d, err)
		}
		switch e["type"] {
		case "request":
			request = e
		case "block":
			block = e
		}
		if request != nil && block != nil {
			break
		}
	}
	if request["domain"] != "infra" || request["piiRedacted"] != true || request["backend"] != "cloud" || block["status"] != 451.0 || block["guardAction"] != "BLOCK_ART9" {
		t.Errorf("request %v\nblock %v", request, block)
	}
}

func TestHotReloadUnderTraffic(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.srv.Background(ctx, 5*time.Millisecond) }()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				res := r.post("/v1/chat/completions", chat(private, "stream", i%2 == 0), "X-Tenant-Id", fmt.Sprint(i))
				if res.status != 200 || strings.Contains(res.raw, "[PII:") {
					t.Errorf("status %d %s", res.status, res.raw)
					return
				}
			}
		}()
	}
	for i := range 10 {
		c := *r.cfg
		c.Domains = append([]config.Domain{}, r.cfg.Domains...)
		c.Domains = append(c.Domains, config.Domain{Name: fmt.Sprintf("extra-%d", i), Keywords: []string{"extra"}})
		r.write(&c)
		raw, _ := os.ReadFile(filepath.Join(r.dir, "gateway.yaml"))
		want := config.Hash(raw)
		eventually(t, "the new configuration", func() bool { return r.srv.snap.Load().loaded.Hash == want })
	}
	// A broken file must not replace the running configuration.
	before := r.srv.snap.Load().loaded.Hash
	r.file("gateway.yaml", "backends: [")
	eventually(t, "the rejected reload", func() bool { l := r.srv.last.Load(); return l != nil && !l.OK })
	if r.srv.snap.Load().loaded.Hash != before {
		t.Error("a broken configuration was loaded")
	}
	if res := do(t, "POST", r.admin.URL+"/api/v1/reload", nil); res.status != 422 {
		t.Errorf("reload of a broken file: %d", res.status)
	}
	close(stop)
	wg.Wait()
	cancel()
	<-done
	m.clean(t)
}

func TestGracefulShutdown(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m, "chat"))
	entered, release := make(chan struct{}), make(chan struct{})
	m.on(func(writer, *request, map[string]any) bool { close(entered); <-release; return false })
	dl, _ := net.Listen("tcp", "127.0.0.1:0")
	al, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- r.srv.Serve(ctx, dl, al, 0, 0, 10*time.Second) }()
	got := make(chan int, 1)
	go func() {
		got <- do(t, "POST", "http://"+dl.Addr().String()+"/v1/chat/completions", chat("x")).status
	}()
	<-entered
	cancel()
	eventually(t, "draining", r.srv.draining.Load)
	if res := do(t, "GET", r.admin.URL+"/readyz", nil); res.status != 503 {
		t.Errorf("readyz while draining: %d", res.status)
	}
	close(release)
	if s := <-got; s != 200 {
		t.Errorf("the request in flight got %d", s)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func TestProviderBatches(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, backend(m))
	res := r.post("/v1/batches", map[string]any{"input_file_id": "file-1", "endpoint": "/v1/chat/completions", "completion_window": "24h"})
	if res.status != 200 || res.json["id"] != "cloud~batch_1" {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	if got := r.get("/v1/batches/cloud~batch_1"); got.status != 200 || got.json["status"] != "completed" {
		t.Errorf("%d %s", got.status, got.raw)
	}
	if got := r.post("/v1/batches/cloud~batch_1/cancel", nil); got.status != 200 {
		t.Errorf("cancel %d %s", got.status, got.raw)
	}
	for _, id := range []string{"batch_1", "other~batch_1", "cloud~..%2Fchat"} {
		if got := r.get("/v1/batches/" + id); got.status != 404 {
			t.Errorf("%s: %d", id, got.status)
		}
	}
	if got := r.post("/v1/batch/tasks", map[string]any{}); got.status != 404 {
		t.Errorf("tasks without a store: %d", got.status)
	}
}

func TestModels(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	res := r.get("/v1/models")
	for _, want := range []string{"topology-auto", "topology-base", "topology-systemone", "topology-diffusion"} {
		if !strings.Contains(res.raw, want) {
			t.Errorf("no %s in %s", want, res.raw)
		}
	}
}

func TestStoreStaysClosedWithoutKeys(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, func(c *config.GatewayConfig) { c.Auth.Required = true }, backend(m))
	url := r.cfg.Endpoints.Batch.StoreURL + "/internal/stats"
	if res := do(t, "GET", url, nil, "Authorization", "Bearer "+gatewayKey); res.status != 200 {
		t.Errorf("with the key: %d", res.status)
	}
	r.file("secrets/"+config.GatewayKeysFile, "")
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"", "Bearer ", "Bearer " + gatewayKey} {
		if res := do(t, "GET", url, nil, "Authorization", h); res.status != 401 {
			t.Errorf("%q: %d, want 401", h, res.status)
		}
	}
}

func TestDomainAdapter(t *testing.T) {
	cloud, gpu := newMock(t, "cloud"), newMock(t, "gpu")
	big := backend(cloud, "chat")
	big.Tier, big.Priority = "xl", 1
	small := backend(gpu, "chat")
	small.Tier = "s"
	r := start(t, func(c *config.GatewayConfig) {
		c.LoRAs = []config.LoRA{{Name: "sre", Backend: "gpu", AdapterName: "sre-v2"}}
		c.Domains[0].LoRA = "sre"
		c.Policy.LoopGuard.MaxIdenticalRequests = 0
	}, big, small)
	// The adapter decides the tier, whatever the text looks like.
	res := r.post("/v1/chat/completions", chat("Analyse step by step why the kubernetes cluster deadlocks and prove the fix is correct"))
	if res.header.Get("X-Topology-Backend") != "gpu" || res.header.Get("X-Topology-LoRA") != "sre" || res.header.Get("X-Topology-Tier") != "s" ||
		gpu.seen("/v1/chat")[0].header.Get("X-LoRA-Adapter") != "sre-v2" {
		t.Errorf("%v", res.header)
	}
	// Unless the client names a tier.
	if res := r.post("/v1/chat/completions", chat("kubernetes", "model", "topology-xl")); res.header.Get("X-Topology-Backend") != "cloud" || res.header.Get("X-Topology-LoRA") != "" {
		t.Errorf("explicit tier: %v", res.header)
	}
	// Unknown adapter upstream: the base model answers.
	gpu.on(func(w writer, r *request, _ map[string]any) bool {
		if r.Header.Get("X-LoRA-Adapter") == "" {
			return false
		}
		oai.WriteJSON(w, 404, map[string]any{"error": map[string]any{"message": "no such adapter"}})
		return true
	})
	res = r.post("/v1/chat/completions", chat("kubernetes"))
	if res.status != 200 || res.header.Get("X-Topology-Backend") != "gpu" || res.header.Get("X-Topology-LoRA") != "" || res.header.Get("X-Topology-Fallback") != "lora=sre" {
		t.Errorf("fallback: %d %v", res.status, res.header)
	}
	if l := do(t, "GET", r.admin.URL+"/api/v1/loras", nil); !strings.Contains(l.raw, `"fallbacks":2`) {
		t.Errorf("counters: %s", l.raw)
	}
}
