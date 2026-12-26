package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func decision(state any) map[string]any {
	return map[string]any{"state": state, "questions": map[string]any{"urgent": map[string]any{"type": "noul", "instructions": "Is the kubernetes cluster down?"}}}
}

func TestPersonalDataNeverReachesAnUpstream(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, backend(m))
	if err := r.srv.snap.Load().router.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, upstream string
		body                 map[string]any
	}{
		{"chat", "/v1/chat/completions", "/v1/chat/completions", chat(private)},
		{"chat with every field", "/v1/chat/completions", "/v1/chat/completions", map[string]any{"messages": []any{
			map[string]any{"role": "system", "content": "The customer is " + email},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "f", "arguments": `{"dni":"` + dni + `"}`}}}},
			map[string]any{"role": "tool", "tool_call_id": "a", "content": iban},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": private}}}},
			"metadata": map[string]any{email: iban}, "user": email}},
		{"vision", "/v1/chat/completions", "/v1/chat/completions", map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": private}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png?mail=" + email}}}}}}},
		{"systemone text", "/v1/systemone", "/v1/systemone", decision(private)},
		{"systemone object", "/v1/systemone", "/v1/systemone", decision(map[string]any{"note": private, email: 1})},
		{"decisions alias", "/v1/decisions", "/v1/systemone", decision([]any{private})},
		{"images", "/v1/images/generations", "/v1/images/generations", map[string]any{"prompt": private}},
		{"batches", "/v1/batches", "/v1/batches", map[string]any{"input_file_id": "file-1", "endpoint": "/v1/chat/completions", "metadata": map[string]any{"note": private}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.forget()
			res := r.post(tc.path, tc.body, "X-Tenant-Id", tc.name) // tenants do not share the routing cache
			if res.status != 200 {
				t.Fatalf("status %d: %s", res.status, res.raw)
			}
			if len(m.seen(tc.upstream)) != 1 {
				t.Fatalf("calls to %s: %+v", tc.upstream, m.seen(""))
			}
			m.clean(t)
			if b := m.seen(tc.upstream)[0].body; !strings.Contains(b, "[PII:") {
				t.Errorf("no marker in %s", b)
			}
			for _, p := range personal {
				if !strings.Contains(res.raw, p) {
					t.Errorf("%q was not rehydrated in %s", p, res.raw)
				}
			}
			if strings.Contains(res.raw, "[PII:") {
				t.Errorf("marker left in the answer: %s", res.raw)
			}
			if res.header.Get("X-Topology-PII-Redacted") != "true" || res.header.Get("X-Topology-Guard-Action") != "REDACT" {
				t.Errorf("headers %v", res.header)
			}
			if tc.path != "/v1/batches" && len(m.seen("/v1/embeddings")) != 1 {
				t.Errorf("embeddings calls = %d, want 1", len(m.seen("/v1/embeddings")))
			}
		})
	}
	contains(t, "log", r.logs.String(), append(personal, secrets...))
}

func TestStreamIsRehydrated(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	res := r.post("/v1/chat/completions", chat(private, "stream", true))
	content, args, _, done := sse(t, res.raw)
	if content != private {
		t.Errorf("content = %q", content)
	}
	for _, p := range personal {
		if !strings.Contains(args, p) {
			t.Errorf("%q missing in the arguments %q", p, args)
		}
	}
	if !done || strings.Contains(res.raw, "PII:") || !strings.HasPrefix(res.header.Get("Content-Type"), "text/event-stream") {
		t.Errorf("done=%v headers=%v", done, res.header)
	}
	m.clean(t)
}

const (
	health  = "My patient record says I was diagnosed with HIV and I have depression, my name is Ana, please summarise my medical history."
	healthS = "Soy seropositivo, tengo VIH y me han diagnosticado depresión."
)

func TestArt9IsBlockedEverywhereWithoutExternalCalls(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, nil, backend(m))
	for _, text := range []string{health, healthS} {
		for path, body := range map[string]any{
			"/v1/chat/completions":     chat(text),
			"/v1/chat/routing-preview": chat(text),
			"/v1/systemone":            decision(text),
			"/v1/decisions":            decision(map[string]any{"history": text}),
			"/v1/images/generations":   map[string]any{"prompt": text},
			"/v1/batches":              map[string]any{"input_file_id": "f", "metadata": map[string]any{"note": text}},
			"/v1/batch/tasks":          map[string]any{"endpoint": "chat", "body": chat(text)},
		} {
			res := r.post(path, body)
			if res.status != 451 || res.code() != "gdpr_art9_blocked" || res.header.Get("X-Topology-Guard-Action") != "BLOCK_ART9" {
				t.Errorf("%s: %d %s", path, res.status, res.raw)
			}
			if strings.Contains(res.raw, text) {
				t.Errorf("%s quotes the request", path)
			}
		}
	}
	if c := m.seen(""); len(c) != 0 {
		t.Errorf("%d external calls: %+v", len(c), c)
	}
	st, err := r.srv.snap.Load().store.Stats(context.Background())
	if err != nil || st.Pending+st.Running+st.Completed+st.Failed != 0 {
		t.Errorf("stored tasks: %+v %v", st, err)
	}
}

func TestArt9GoesToLocalBackendsWhenAllowed(t *testing.T) {
	cloud, local := newMock(t, "cloud"), newMock(t, "onprem")
	lb := backend(local, "chat", "decision")
	lb.Local, lb.Priority = true, 500
	allow := func(c *config.GatewayConfig) { c.Policy.Art9.AllowOnLocalBackends = true }
	r := start(t, allow, backend(cloud), lb)
	for path, body := range map[string]any{"/v1/chat/completions": chat(health + " " + email), "/v1/systemone": decision(health)} {
		res := r.post(path, body)
		if res.status != 200 || res.header.Get("X-Topology-Backend") != "onprem" || res.header.Get("X-Topology-Guard-Action") != "ART9_LOCAL_ONLY" {
			t.Errorf("%s: %d %v %s", path, res.status, res.header, res.raw)
		}
	}
	if res := r.post("/v1/images/generations", map[string]any{"prompt": health}); res.status != 451 {
		t.Errorf("no local diffusion backend, got %d", res.status)
	}
	local.clean(t) // skipForLocalBackends is off, so the e-mail stays redacted
	// A failing local backend must not make the request leave the premises.
	local.Close()
	for range 5 {
		if res := r.post("/v1/chat/completions", chat(health)); res.status < 400 {
			t.Fatalf("answered %d by %s", res.status, res.header.Get("X-Topology-Backend"))
		}
	}
	if res := r.post("/v1/chat/completions", chat(health)); res.status != 451 { // breaker open
		t.Errorf("all local backends down: %d %s", res.status, res.raw)
	}
	if c := cloud.seen(""); len(c) != 0 {
		t.Errorf("special-category data left the premises: %+v", c)
	}
}

func TestLocalBackendMayGetTheOriginal(t *testing.T) {
	cloud, local := newMock(t, "cloud"), newMock(t, "onprem")
	lb := backend(local, "chat")
	lb.Local, lb.Priority = true, 1
	r := start(t, func(c *config.GatewayConfig) { c.Policy.PII.SkipForLocalBackends = true }, backend(cloud), lb)
	res := r.post("/v1/chat/completions", chat(private))
	if res.header.Get("X-Topology-Backend") != "onprem" || !strings.Contains(local.seen("/v1/chat")[0].body, dni) {
		t.Fatalf("local backend did not get the original: %v", res.header)
	}
	cloud.clean(t) // embeddings go to the cloud backend
	local.on(func(w writer, _ *request, _ map[string]any) bool { w.WriteHeader(500); return true })
	res = r.post("/v1/chat/completions", chat(private))
	if res.status != 200 || res.header.Get("X-Topology-Backend") != "cloud" || !strings.Contains(res.raw, dni) {
		t.Fatalf("%d %v %s", res.status, res.header, res.raw)
	}
	cloud.clean(t)
}

func TestRedactionCanBeDisabled(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, func(c *config.GatewayConfig) { c.Policy.PII.Redact = false }, backend(m))
	res := r.post("/v1/chat/completions", chat(private))
	if res.status != 200 || !strings.Contains(m.seen("/v1/chat")[0].body, dni) || res.header.Get("X-Topology-PII-Redacted") != "false" {
		t.Errorf("%d %v", res.status, res.header)
	}
}

func TestBatchStoreOnlyHoldsRedactedText(t *testing.T) {
	m := newMock(t, "cloud")
	r, db := startBatch(t, nil, backend(m))
	var ids []string
	for _, b := range []any{
		map[string]any{"endpoint": "chat", "body": chat(private)},
		map[string]any{"endpoint": "/v1/systemone", "body": decision(private)},
		map[string]any{"endpoint": "images", "body": map[string]any{"prompt": private}},
	} {
		res := r.post("/v1/batch/tasks", b)
		if res.status != 202 {
			t.Fatalf("%d %s", res.status, res.raw)
		}
		ids = append(ids, res.json["id"].(string))
	}
	if res := r.post("/v1/chat/completions", chat(private), "X-Execution-Mode", "offpeak"); res.status != 202 {
		t.Fatalf("offpeak header: %d %s", res.status, res.raw)
	}
	if m.seen("/v1/chat") != nil {
		t.Error("a task ran before the drain")
	}
	disk := func() {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if raw, err := os.ReadFile(db + suffix); err == nil {
				contains(t, "database"+suffix, string(raw), personal)
			}
		}
	}
	disk()
	if _, err := r.srv.snap.Load().store.Drain(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
	m.clean(t)
	disk()
	for _, id := range ids {
		res := r.get("/v1/batch/tasks/" + id)
		if res.status != 200 || res.json["status"] != "completed" || !strings.Contains(res.raw, "[PII:") {
			t.Errorf("task: %d %s", res.status, res.raw)
		}
		if other := r.get("/v1/batch/tasks/"+id, "X-Tenant-Id", "someone-else"); other.status != 404 {
			t.Errorf("another tenant got %d", other.status)
		}
	}
	if l := r.get("/v1/batch/tasks"); len(l.json["data"].([]any)) != 4 {
		t.Errorf("list: %s", l.raw)
	}
	if s := do(t, "GET", r.admin.URL+"/api/v1/batch/stats", nil); s.json["completed"] != 4.0 {
		t.Errorf("stats: %s", s.raw)
	}
}

func TestStrictInput(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	for name, tc := range map[string]struct {
		path, body string
		h          []string
		want       int
	}{
		"not json":           {"/v1/chat/completions", "{", nil, 400},
		"two documents":      {"/v1/chat/completions", `{"messages":[{"role":"user","content":"a"}]}{"x":1}`, nil, 400},
		"array":              {"/v1/chat/completions", `[]`, nil, 400},
		"no messages":        {"/v1/chat/completions", `{}`, nil, 400},
		"string messages":    {"/v1/chat/completions", `{"messages":["` + email + `"]}`, nil, 400},
		"compressed":         {"/v1/chat/completions", "x", []string{"Content-Encoding", "gzip"}, 415},
		"multipart":          {"/v1/images/generations", "x", []string{"Content-Type", "multipart/form-data; boundary=x"}, 415},
		"empty prompt":       {"/v1/images/generations", `{"prompt":" "}`, nil, 400},
		"questions as array": {"/v1/systemone", `{"state":"x","questions":[]}`, nil, 400},
		"no state":           {"/v1/systemone", `{"questions":{"a":{"type":"noul","instructions":"x"}}}`, nil, 400},
		"too large":          {"/v1/chat/completions", `{"messages":"` + strings.Repeat("a", maxRequestBytes) + `"}`, nil, 413},
		"unknown path":       {"/v1/unknown", `{}`, nil, 404},
		"batch is off":       {"/v1/batches", `{}`, nil, 404},
	} {
		t.Run(name, func(t *testing.T) {
			if res := r.post(tc.path, tc.body, tc.h...); res.status != tc.want || res.code() == "" {
				t.Errorf("%d %s, want %d", res.status, res.raw, tc.want)
			}
		})
	}
	if len(m.seen("")) != 0 {
		t.Error("an invalid request reached the upstream")
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A special-category request that is allowed on local backends must not reach a remote embeddings backend either.
func TestArt9IsNotEmbeddedRemotely(t *testing.T) {
	cloud, local := newMock(t, "cloud"), newMock(t, "onprem")
	lb := backend(local, "chat")
	lb.Local = true
	r := start(t, func(c *config.GatewayConfig) { c.Policy.Art9.AllowOnLocalBackends = true }, backend(cloud), lb)
	if err := r.srv.snap.Load().router.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	cloud.forget() // the centroids
	if res := r.post("/v1/chat/completions", chat(health)); res.status != 200 || res.header.Get("X-Topology-Backend") != "onprem" {
		t.Fatalf("%d %v", res.status, res.header)
	}
	if c := cloud.seen(""); len(c) != 0 {
		t.Errorf("special-category data left the premises: %+v", c)
	}
}

// The key of the gateway must never be used as the credential of a passthrough backend.
func TestGatewayKeyIsNotPassedThrough(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m)
	b.Auth = config.AuthPassthrough
	r := start(t, func(c *config.GatewayConfig) { c.Auth.Required = true }, b)
	if res := r.post("/v1/chat/completions", chat("hello"), "Authorization", "Bearer "+gatewayKey); res.status != 200 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	for _, c := range m.seen("") {
		if a := c.header.Get("Authorization"); a != "" {
			t.Errorf("%s got the credential %q", c.path, a)
		}
	}
	r.post("/v1/chat/completions", chat("hello"), "Authorization", "Bearer "+gatewayKey, "X-Upstream-Authorization", "Bearer mine")
	calls := m.seen("/v1/chat")
	if a := calls[len(calls)-1].header.Get("Authorization"); a != "Bearer mine" {
		t.Errorf("credential %q", a)
	}
}

// Without X-Tenant-Id the API key is the tenant: nobody reads, lists or deletes the tasks of another key.
func TestAPIKeysAreTenants(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, nil, backend(m))
	res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("hello")}, "Authorization", "Bearer key-of-a")
	if res.status != 202 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	path := "/v1/batch/tasks/" + res.json["id"].(string)
	for _, h := range [][]string{{"Authorization", "Bearer key-of-b"}, {"Authorization", "Bearer key-of-a", "X-Tenant-Id", "other"}, nil} {
		if o := r.get(path, h...); o.status != 404 {
			t.Errorf("%v reads the task: %d %s", h, o.status, o.raw)
		}
		if o := do(t, "DELETE", r.data.URL+path, nil, h...); o.status != 404 {
			t.Errorf("%v deletes the task: %d %s", h, o.status, o.raw)
		}
		if o := r.get("/v1/batch/tasks", h...); o.status != 200 || len(o.json["data"].([]any)) != 0 {
			t.Errorf("%v lists the task: %d %s", h, o.status, o.raw)
		}
	}
	if o := r.get("/v1/batch/tasks", "Authorization", "Bearer key-of-a"); len(o.json["data"].([]any)) != 1 {
		t.Errorf("the owner lists %s", o.raw)
	}
	if o := do(t, "DELETE", r.data.URL+path, nil, "Authorization", "Bearer key-of-a"); o.status != 200 {
		t.Errorf("the owner deletes: %d %s", o.status, o.raw)
	}
}

// A task that was accepted under a laxer policy is judged again when it runs.
func TestStoredTasksFollowTheCurrentPolicy(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, func(c *config.GatewayConfig) { c.Policy.Art9.Block = false }, backend(m))
	res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat(health)})
	if res.status != 202 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	r.cfg.Policy.Art9.Block = true
	r.write(r.cfg)
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.snap.Load().store.Drain(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
	if o := r.get("/v1/batch/tasks/" + res.json["id"].(string)); o.json["status"] != "failed" || o.json["error"] != "gdpr_art9_blocked" {
		t.Errorf("task: %s", o.raw)
	}
	if c := m.seen("/v1/chat"); len(c) != 0 {
		t.Errorf("the task reached the provider: %+v", c)
	}
}

// Only the provider that holds the file may get the batch.
func TestBatchOfAFileDoesNotFailOver(t *testing.T) {
	a, b := newMock(t, "a"), newMock(t, "b")
	a.on(func(w writer, _ *request, _ map[string]any) bool { w.WriteHeader(500); return true })
	r := start(t, func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, backend(a), backend(b))
	res := r.post("/v1/batches", map[string]any{"input_file_id": "file-1", "endpoint": "/v1/chat/completions"})
	if res.status != 502 || len(b.seen("")) != 0 {
		t.Errorf("%d %s, calls to b: %+v", res.status, res.raw, b.seen(""))
	}
	r = start(t, func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, backend(newMock(t, "c")))
	res = r.post("/v1/batches", map[string]any{"input_file_id": "file-1", "endpoint": "/v1/chat/completions"})
	if res.header.Get("X-Topology-Guard-Action") != "ALLOW_UNINSPECTED" {
		t.Errorf("%v", res.header)
	}
}

// A protected admin API whose key is missing lets nobody in.
func TestMissingAdminKeyFailsClosed(t *testing.T) {
	r := start(t, func(c *config.GatewayConfig) { c.Admin.AuthRequired = true }, backend(newMock(t, "cloud")))
	if err := os.Remove(filepath.Join(r.dir, "secrets", config.AdminKeyFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	for _, h := range [][]string{nil, {"Authorization", "Bearer "}, {"Authorization", "Bearer " + adminKey}} {
		if res := do(t, "GET", r.admin.URL+"/api/v1/status", nil, h...); res.status != 401 {
			t.Errorf("%v: %d %s", h, res.status, res.raw)
		}
	}
}

// A key is a verified identity and the header is not: naming the tenant of another key gives nothing.
func TestTenantHeaderDoesNotCrossKeys(t *testing.T) {
	m := newMock(t, "cloud")
	r, db := startBatch(t, func(c *config.GatewayConfig) { c.Auth.Required = true }, backend(m))
	r.file("secrets/"+config.GatewayKeysFile, "key-of-alice\nkey-of-bob\n")
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	alice, bob := []string{"Authorization", "Bearer key-of-alice", "X-Tenant-Id", "acme"}, []string{"Authorization", "Bearer key-of-bob", "X-Tenant-Id", "acme"}
	c := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("merger plan")}, alice...)
	if c.status != 202 {
		t.Fatalf("%d %s", c.status, c.raw)
	}
	path := "/v1/batch/tasks/" + c.json["id"].(string)
	for name, h := range map[string][]string{"bob": bob, "alice for another tenant": {"Authorization", "Bearer key-of-alice", "X-Tenant-Id", "other"}} {
		if l := r.get("/v1/batch/tasks", h...); l.status != 200 || len(l.json["data"].([]any)) != 0 {
			t.Errorf("%s lists %d %s", name, l.status, l.raw)
		}
		if g := r.get(path, h...); g.status != 404 {
			t.Errorf("%s reads %d %s", name, g.status, g.raw)
		}
		if d := do(t, http.MethodDelete, r.data.URL+path, nil, h...); d.status != 404 {
			t.Errorf("%s deletes %d %s", name, d.status, d.raw)
		}
	}
	if g := r.get(path, "Authorization", "bearer  key-of-alice", "X-Tenant-Id", "acme"); g.status != 200 { // the same key, written differently
		t.Errorf("alice reads %d %s", g.status, g.raw)
	}
	raw, _ := os.ReadFile(db)
	wal, _ := os.ReadFile(db + "-wal")
	for _, id := range []string{"k:Bearer key-of-alice", "k:key-of-alice", "k:key-of-alice\x00t:acme", "t:acme"} {
		if strings.Contains(string(raw)+string(wal), digest(id)) {
			t.Errorf("the task database holds a plain hash of %q", id)
		}
	}
}

func TestTenantOf(t *testing.T) {
	open, closed, other := config.Default(), config.Default(), config.Default()
	open.Name, open.Namespace, closed.Name, closed.Namespace, other.Name, other.Namespace = "gw", "a", "gw", "a", "gw", "b"
	closed.Auth.Required = true
	id := func(cfg *config.GatewayConfig, key, tenant string) string {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if key != "" {
			r.Header.Set("Authorization", key)
		}
		if tenant != "" {
			r.Header.Set("X-Tenant-Id", tenant)
		}
		return tenantOf(cfg, r)
	}
	ids := map[string]string{
		"nobody": id(&open, "", ""), "header": id(&open, "", "acme"), "credential": id(&open, "Bearer k1", ""), "another credential": id(&open, "Bearer k2", ""),
		"key": id(&closed, "Bearer k1", ""), "key and header": id(&closed, "Bearer k1", "acme"), "another key and header": id(&closed, "Bearer k2", "acme"),
		"another gateway": id(&other, "Bearer k1", ""), "credential named like a tenant": id(&open, "acme", ""),
	}
	seen := map[string]string{}
	for name, v := range ids {
		if seen[v] != "" {
			t.Errorf("%s and %s are one tenant", name, seen[v])
		}
		seen[v] = name
	}
	if id(&open, "Bearer k1", "acme") != ids["header"] {
		t.Error("without gateway keys the header alone names the tenant")
	}
}

// A task that may only run on premises stays there, also when the policy no longer finds a reason for it.
func TestStoredTaskStaysLocal(t *testing.T) {
	cloud, local := newMock(t, "cloud"), newMock(t, "onprem")
	lb := backend(local, "chat", "batch")
	lb.Local, lb.Priority = true, 200
	r, _ := startBatch(t, allowLocal, backend(cloud, "chat", "batch"), lb)
	if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat(health)}); res.status != 202 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	r.cfg.Policy.Art9.Block = false
	r.write(r.cfg)
	if changed, err := r.srv.Reload(); !changed || err != nil {
		t.Fatal(changed, err)
	}
	do(t, http.MethodPost, r.cfg.Endpoints.Batch.StoreURL+"/internal/drain?wait=true", nil)
	if c := cloud.seen(""); len(c) != 0 || len(local.seen("/v1/chat")) != 1 {
		t.Errorf("the task left the premises: %+v", c)
	}
}
