package gateway

import (
	"context"
	"os"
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
