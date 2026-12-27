package gateway

// Regression tests for the findings of the adversarial reviews of v0.2.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func batchOf(model, text string) map[string]any {
	return map[string]any{"endpoint": "/v1/chat/completions", "completion_window": "24h", "requests": []any{
		map[string]any{"custom_id": "1", "method": "POST", "url": "/v1/chat/completions", "body": obj{"model": model, "models": []any{"dear"}, "messages": []any{obj{"role": "user", "content": text}}}},
		map[string]any{"custom_id": "2", "params": obj{"model": model, "max_tokens": 5, "messages": []any{}}}}}
}

func TestBatchesStayWithinTheTeam(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints = nil }), func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, backend(m))
	h := bearer(p, "bo", "contractors")
	if res := r.post("/v1/batches", batchOf("expensive", "hi"), h...); res.status != 200 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	if c := m.seen("/v1/batches")[0].body; strings.Contains(c, "expensive") || strings.Contains(c, "dear") || strings.Count(c, `"model":"chat-model"`) < 2 {
		t.Errorf("the model of the client went upstream: %s", c)
	}
	m.forget()
	if res := r.post("/v1/batches", obj{"input_file_id": "file-1", "endpoint": "/v1/chat/completions", "completion_window": "24h"}, h...); res.status != 403 || res.code() != "tier_not_allowed" {
		t.Errorf("a file: %d %s", res.status, res.raw)
	}
	r.cfg.Teams[1].AllowedDomains = []string{"billing"}
	r.reload()
	if res := r.post("/v1/batches", batchOf("x", "the kubernetes cluster is down"), h...); res.status != 403 || res.code() != "domain_not_allowed" {
		t.Errorf("another domain: %d %s", res.status, res.raw)
	}
	if len(m.seen("/v1/batches")) != 0 {
		t.Error("a refused batch was sent")
	}
}

func TestTasksOfARemovedTeamAreRefused(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints = []string{"chat", "batch"} }), func(c *config.GatewayConfig) {
		c.Endpoints.Batch = config.BatchService{Enabled: true, StoreURL: "http://127.0.0.1:1"}
	}, backend(m))
	x := NewExecutor(r.srv)
	task := stored("chat", chat("hello"), false)
	task.Team = "contractors"
	if o := execute(t, x, task); o.Status != 200 {
		t.Fatalf("%+v", o)
	}
	m.forget()
	r.cfg.Teams[1].AllowedEndpoints = []string{"messages"}
	r.reload()
	if o := execute(t, x, task); o.Status != 403 || o.Error != "endpoint_not_allowed" || o.Retry {
		t.Errorf("the endpoint is no longer allowed: %+v", o)
	}
	for _, method := range []string{"GET", "DELETE"} {
		if res := do(t, method, r.data.URL+"/v1/batch/tasks/x", nil, bearer(p, "bo", "contractors")...); res.status != 403 {
			t.Errorf("%s: %d %s", method, res.status, res.raw)
		}
	}
	if res := do(t, "GET", r.data.URL+"/v1/batch/tasks", nil, bearer(p, "bo", "contractors")...); res.status != 403 {
		t.Errorf("list: %d %s", res.status, res.raw)
	}
	r.cfg.Teams = r.cfg.Teams[:1]
	r.reload()
	if o := execute(t, x, task); o.Status != 403 || o.Error != "team_required" || o.Retry {
		t.Errorf("the team is gone: %+v", o)
	}
	r.cfg.Teams = append(r.cfg.Teams, config.Team{Name: "everybody", Priority: 99, Default: true})
	r.reload()
	if len(m.seen("/v1/chat")) != 0 {
		t.Error("a refused task was sent")
	}
	if o := execute(t, x, task); o.Status != 200 {
		t.Errorf("the default team takes it: %+v", o)
	}
}

func TestTheClientCannotBringItsOwnFallbackModels(t *testing.T) {
	m := newAgentMock(t, "cloud")
	r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints = nil }), nil, agentBackend(m, ""))
	for path, body := range map[string]obj{"/v1/chat/completions": chat("hi"), "/v1/responses": {"input": "hi"}} {
		m.forget()
		body["models"], body["fallbacks"] = []any{"vendor/dear"}, []any{obj{"model": "vendor/dear"}}
		if res := r.post(path, body, bearer(p, "bo", "contractors")...); res.status != 200 {
			t.Fatalf("%s: %d %s", path, res.status, res.raw)
		}
		if c := m.seen("")[0]; strings.Contains(c.body, "vendor/dear") {
			t.Errorf("%s: %s", path, c.body)
		}
	}
}

func TestARefusedDomainIsNotRemembered(t *testing.T) {
	r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedDomains = []string{"billing", "general"} }), nil, backend(newMock(t, "cloud")))
	h := append(bearer(p, "bo", "contractors"), "X-Session-Id", "s1")
	for i, want := range []int{200, 403, 200, 200} {
		text := "good morning, please help me"
		if want == 403 {
			text = "the kubernetes cluster is down"
		}
		if res := r.post("/v1/chat/completions", chat(text), h...); res.status != want {
			t.Errorf("request %d: %d %s", i, res.status, res.raw)
		}
	}
}

func TestKeysInXAPIKeyAreTenants(t *testing.T) {
	r := start(t, withAgents(func(c *config.GatewayConfig) { c.Policy.LoopGuard.MaxIdenticalRequests = 2 }), agentBackend(newAgentMock(t, "cloud"), ""))
	for i := range 5 {
		if res := r.post("/v1/messages", obj{"max_tokens": 10, "messages": []any{obj{"role": "user", "content": "thanks"}}}, "X-Api-Key", fmt.Sprint("client-", i)); res.status != 200 {
			t.Fatalf("client %d: %d %s", i, res.status, res.raw)
		}
	}
}

func TestAChangedSettingKeepsTheKeys(t *testing.T) {
	r, p := sso(t, nil, nil, backend(newMock(t, "cloud")))
	h := bearer(p, "ana", "eng")
	if res := r.post("/v1/chat/completions", chat("hi"), h...); res.status != 200 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	p.SetDown(true)
	r.cfg.Auth.OIDC.AllowAPIKeyFallback = true
	r.reload()
	if res := r.post("/v1/chat/completions", chat("hi"), h...); res.status != 200 {
		t.Errorf("%d %s", res.status, res.raw)
	}
}

func TestATierAboveTheTeamIsNotReported(t *testing.T) {
	r, p := sso(t, teams(), func(c *config.GatewayConfig) {
		c.Cards = []config.Card{{Name: "for-xxl", Domains: []string{"*"}, Tiers: []string{"xxl"}, Trigger: "always", Slot: "system-suffix", MaxTokens: 50, Content: "X"},
			{Name: "for-base", Domains: []string{"*"}, Tiers: []string{"base"}, Trigger: "always", Slot: "system-suffix", MaxTokens: 50, Content: "B"}}
	}, tiers(newMock(t, "one"), newMock(t, "two"), newMock(t, "three"), newMock(t, "four"))...)
	body := chat("hi")
	body["model"] = "topology-xxl"
	res := r.post("/v1/chat/completions", body, bearer(p, "bo", "contractors")...)
	if res.status != 200 || res.header.Get("X-Topology-Tier") != "base" || res.header.Get("X-Topology-Cards") != "for-base" {
		t.Errorf("%d %v", res.status, res.header)
	}
}

func TestGroupsThatAreElsewhere(t *testing.T) {
	r, p := sso(t, []config.Team{{Name: "everybody", Default: true}}, nil, backend(newMock(t, "cloud")))
	for name, claims := range map[string]obj{
		"distributed claim": {"groups": nil, "_claim_names": obj{"groups": "src1"}, "_claim_sources": obj{"src1": obj{"endpoint": "https://graph.example.com"}}},
		"implicit flow":     {"groups": nil, "hasgroups": true},
	} {
		if res := r.post("/v1/chat/completions", chat("hi"), "Authorization", "Bearer "+p.Issue(claims)); res.status != 401 || !strings.Contains(res.raw, "groups") {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
}
