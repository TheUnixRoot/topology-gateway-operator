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
	for name, body := range map[string]obj{
		"a file":                  {"input_file_id": "file-1", "endpoint": "/v1/chat/completions", "completion_window": "24h"},
		"files in another field":  {"input_files": []any{"file-1"}, "endpoint": "/v1/chat/completions"},
		"a file besides requests": {"requests": batchOf("x", "hi")["requests"], "input_file": "file-1"},
		"no requests":             {"requests": []any{}},
	} {
		if res := r.post("/v1/batches", body, h...); res.status != 403 || res.code() != "tier_not_allowed" {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	noModel := batchOf("emb", "hi")
	noModel["requests"].([]any)[0].(map[string]any)["url"] = "/v1/images/generations"
	r.cfg.Backends[0].Models.Diffusion = ""
	r.reload()
	if res := r.post("/v1/batches", noModel, h...); res.status != 200 || strings.Contains(m.seen("/v1/batches")[0].body, `"model":""`) {
		t.Errorf("no model for the path: %d %s", res.status, res.raw)
	}
	m.forget()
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
	if res := do(t, "GET", r.data.URL+"/v1/batch/tasks/x", nil, bearer(p, "bo", "contractors")...); res.status != 403 {
		t.Errorf("get: %d %s", res.status, res.raw)
	}
	if res := do(t, "DELETE", r.data.URL+"/v1/batch/tasks/x", nil, bearer(p, "bo", "contractors")...); res.status == 403 {
		t.Errorf("people cannot remove what they stored: %d %s", res.status, res.raw)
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
	guests := config.Team{Name: "guests", Priority: 1, Subjects: []string{"user-9"}}
	contractors := config.Team{Name: "contractors", Priority: 2, Groups: []string{"contractors"}, Subjects: []string{"user-8"}}
	everybody := config.Team{Name: "everybody", Priority: 9, Default: true}
	for name, claims := range map[string]obj{
		"distributed claim": {"groups": nil, "_claim_names": obj{"groups": "src1"}, "_claim_sources": obj{"src1": obj{"endpoint": "https://graph.example.com"}}},
		"implicit flow":     {"groups": nil, "hasgroups": true},
	} {
		for _, c := range []struct {
			teams []config.Team
			sub   string
			team  string // "-": refused
		}{
			{nil, "user-1", ""},
			{[]config.Team{everybody}, "user-1", "everybody"},
			{[]config.Team{guests, contractors, everybody}, "user-1", "-"},
			{[]config.Team{guests, contractors, everybody}, "user-9", "guests"},
			{[]config.Team{guests, contractors, everybody}, "user-8", "contractors"},
		} {
			r, p := sso(t, c.teams, nil, backend(newMock(t, "cloud")))
			claims["sub"] = c.sub
			res := r.post("/v1/chat/completions", chat("hi"), "Authorization", "Bearer "+p.Issue(claims))
			switch {
			case c.team == "-":
				if res.status != 403 || res.code() != "team_required" || !strings.Contains(res.raw, "identity provider") {
					t.Errorf("%s, %s: %d %s", name, c.sub, res.status, res.raw)
				}
			case res.status != 200 || res.header.Get("X-Topology-Team") != c.team:
				t.Errorf("%s, %s: %d %q %s", name, c.sub, res.status, res.header.Get("X-Topology-Team"), res.raw)
			}
		}
	}
}
