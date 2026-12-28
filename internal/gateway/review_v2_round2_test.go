package gateway

// Regression tests for the findings of the second adversarial review of v0.2.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func providerBatches(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }

func inlineBatch(items ...any) obj { return obj{"requests": items} }

func withBatch(b config.Backend) config.Backend {
	b.Capabilities = append(b.Capabilities, config.CapBatch)
	return b
}

// modelsIn returns every model that a request names, wherever it stands.
func modelsIn(v any) (out []string) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			out = append(out, modelsIn(e)...)
		}
	case map[string]any:
		for k, e := range x {
			if s, ok := e.(string); ok && k == "model" {
				out = append(out, s)
			}
			out = append(out, modelsIn(e)...)
		}
	}
	return out
}

// Some tools run at the provider with a model of their own, at its price.
func TestToolsOfTheProviderNameNoOtherModel(t *testing.T) {
	advisor := obj{"type": "advisor_20260301", "name": "advisor", "model": "dear-model"}
	image := obj{"type": "image_generation", "model": "dear-model"}
	vendor := obj{"type": "vendor:advisor", "parameters": obj{"model": "dear-model"}}
	schema := obj{"type": "object", "properties": obj{"model": obj{"type": "string"}}, "model": "of-the-client"}
	with := func(body obj, k string, l ...any) obj { body[k] = l; return body }
	late := agentBody("/v1/responses", "hi")
	late["input"] = append(late["input"].([]any), obj{"type": "additional_tools", "role": "developer", "tools": []any{image}})
	for name, tc := range map[string]struct {
		path    string
		body    obj
		allowed bool // also to a team with a tier limit
	}{
		"messages":            {"/v1/messages", with(agentBody("/v1/messages", "hi"), "tools", advisor), false},
		"responses":           {"/v1/responses", with(agentBody("/v1/responses", "hi"), "tools", image), false},
		"responses namespace": {"/v1/responses", with(agentBody("/v1/responses", "hi"), "tools", obj{"type": "namespace", "name": "n", "tools": []any{image}}), false},
		"responses, late":     {"/v1/responses", late, false},
		"chat tool":           {"/v1/chat/completions", with(chat("hi"), "tools", vendor), false},
		"chat plugin":         {"/v1/chat/completions", with(chat("hi"), "plugins", obj{"id": "fusion", "model": "dear-model"}), false},
		"batch":               {"/v1/batches", inlineBatch(obj{"custom_id": "1", "url": "/v1/responses", "body": obj{"input": "hi", "tools": []any{image}}}), false},
		"batch of messages":   {"/v1/batches", inlineBatch(obj{"custom_id": "1", "params": obj{"tools": []any{advisor}}}), false},
		"own messages":        {"/v1/messages", with(agentBody("/v1/messages", "hi"), "tools", obj{"name": "pick", "input_schema": schema}, obj{"type": "web_search_20250305", "name": "web_search"}), true},
		"own responses":       {"/v1/responses", with(agentBody("/v1/responses", "hi"), "tools", obj{"type": "function", "name": "pick", "parameters": schema}, obj{"type": "image_generation"}), true},
		"own chat":            {"/v1/chat/completions", with(chat("hi"), "tools", obj{"type": "function", "function": obj{"name": "pick", "parameters": schema}}), true},
	} {
		m := newAgentMock(t, "cloud")
		b := withBatch(agentBackend(m, "/v1/responses"))
		if tc.path == "/v1/messages" {
			b = agentBackend(m, tc.path)
		}
		r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints = nil }), providerBatches, b)
		res := r.post(tc.path, tc.body, bearer(p, "bo", "contractors")...)
		calls := m.seen(tc.path)
		switch e, _ := res.json["error"].(obj); {
		case tc.allowed && (res.status != 200 || len(calls) != 1 || !strings.Contains(calls[0].body, "of-the-client")):
			t.Errorf("%s: %d %s, the backend got %v", name, res.status, res.raw, calls)
		case !tc.allowed && (res.status != 403 || e["code"] != "tier_not_allowed" || len(calls) != 0):
			t.Errorf("%s: %d %s, %d calls", name, res.status, res.raw, len(calls))
		}
		m.forget()
		if res := r.post(tc.path, tc.body, bearer(p, "ana", "eng")...); tc.allowed {
			continue
		} else if calls = m.seen(tc.path); res.status != 200 || len(calls) != 1 || !strings.Contains(calls[0].body, "dear-model") {
			t.Errorf("%s, without a limit: %d %s, the backend got %v", name, res.status, res.raw, calls)
		}
	}
}

// The budget is the reason when the policy alone would let the tool pass. A stored task then waits, and is not refused for good.
func TestToolsOfTheProviderAndTheBudget(t *testing.T) {
	r, _ := startBatch(t, func(c *config.GatewayConfig) {
		c.Teams = teams(func(e, _ *config.Team) { e.Default = true })
		c.Teams[0].Budget = budgetOf(config.BudgetSoft, config.ActionDowngrade, "base")
	}, backend(newMock(t, "cloud")))
	body := chat("hi", "plugins", []any{obj{"id": "fusion", "model": "dear-model"}})
	if res := r.post("/v1/chat/completions", body); res.status != 429 || res.code() != "budget_exceeded" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	task := stored("chat", body, false)
	task.Team = "platform-eng"
	if o := execute(t, NewExecutor(r.srv), task); o.Status != 0 || o.NotBefore.IsZero() {
		t.Errorf("the task does not wait: %+v", o)
	}
}

// The provider refuses a request without a model, which is better than a job that fails late with one that does not fit.
func TestABatchOfAnUnknownPathGetsNoModel(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(), providerBatches, backend(m))
	res := r.post("/v1/batches", inlineBatch(obj{"custom_id": "1", "url": "/v1/moderations", "body": obj{"model": "chat-model", "input": "x"}}), bearer(p, "ana", "eng")...)
	if c := m.seen("/v1/batches"); res.status != 200 || len(c) != 1 || strings.Contains(c[0].body, `"body":{"input":"x","model"`) {
		t.Errorf("%d %s, the backend got %v", res.status, res.raw, c)
	}
}

// A request in a batch gets the model that the same request gets when it is sent alone.
func TestBatchesGetTheModelsOfLiveRequests(t *testing.T) {
	const picture = "https://img.example.com/a.png"
	see := obj{"messages": []any{obj{"role": "user", "content": []any{obj{"type": "text", "text": "what is this"}, obj{"type": "image_url", "image_url": obj{"url": picture}}}}}}
	look := obj{"input": []any{obj{"role": "user", "content": []any{obj{"type": "input_text", "text": "what is this"}, obj{"type": "input_image", "image_url": picture}}}}}
	for name, tc := range map[string]struct {
		path  string // of the same live request, if there is one
		batch obj
		body  obj
		want  string
	}{
		"image in a chat":                   {"/v1/chat/completions", inlineBatch(obj{"custom_id": "1", "url": "/v1/chat/completions", "body": see}), see, "vision-model"},
		"image in a response":               {"/v1/responses", inlineBatch(obj{"custom_id": "1", "url": "/v1/responses", "body": look}), look, "vision-model"},
		"embeddings, endpoint of the batch": {"", obj{"endpoint": "/v1/embeddings", "requests": []any{obj{"custom_id": "1", "body": obj{"model": "embed-model", "input": "x"}}}}, nil, "embed-model"},
		"text in a response":                {"/v1/responses", inlineBatch(obj{"custom_id": "1", "url": "/v1/responses", "body": agentBody("/v1/responses", "hi")}), agentBody("/v1/responses", "hi"), "agent-model"},
	} {
		m := newAgentMock(t, "cloud")
		r, p := sso(t, teams(func(e, _ *config.Team) { e.MaxTier = "" }), providerBatches, withBatch(agentBackend(m, "/v1/responses")))
		model := func(path string, body obj) []string {
			if res := r.post(path, body, bearer(p, "ana", "eng")...); res.status != 200 {
				t.Fatalf("%s, %s: %d %s", name, path, res.status, res.raw)
			}
			sent, _ := oai.DecodeObject([]byte(m.seen(path)[0].body))
			return modelsIn(sent)
		}
		if tc.path != "" {
			if got := model(tc.path, tc.body); fmt.Sprint(got) != "["+tc.want+"]" {
				t.Errorf("%s, live: %q, want %s", name, got, tc.want)
			}
		}
		if got := model("/v1/batches", tc.batch); fmt.Sprint(got) != "["+tc.want+"]" {
			t.Errorf("%s, batch: %q, want %s", name, got, tc.want)
		}
	}
}

func TestBatchesKeepToTheEndpointsOfTheTeam(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints = []string{"chat", "batch"} }), providerBatches, backend(m))
	h, cat := bearer(p, "bo", "contractors"), obj{"prompt": "a cat"}
	if res := r.post("/v1/images/generations", cat, h...); res.code() != "endpoint_not_allowed" {
		t.Fatalf("live: %d %s", res.status, res.raw)
	}
	hello := obj{"custom_id": "1", "url": "/v1/chat/completions", "body": chat("hi")}
	for name, body := range map[string]obj{
		"url of the request":    inlineBatch(hello, obj{"custom_id": "2", "url": "/v1/images/generations", "body": cat}),
		"endpoint of the batch": {"endpoint": "/v1/images/generations", "requests": []any{obj{"custom_id": "1", "body": cat}}},
		"form of messages":      inlineBatch(obj{"custom_id": "1", "params": chat("hi")}),
		"unknown path":          inlineBatch(obj{"custom_id": "1", "url": "/v1/embeddings", "body": obj{"input": "x"}}),
		"hidden in a query":     inlineBatch(obj{"custom_id": "1", "url": "/v1/images/generations?x=/chat/completions", "body": cat}),
		"file":                  {"input_file_id": "file-1", "endpoint": "/v1/images/generations"},
		"file for any endpoint": {"input_file_id": "file-1"},
		"file next to requests": {"input_file_id": "file-1", "requests": []any{hello}},
	} {
		if res := r.post("/v1/batches", body, h...); res.status != 403 || res.code() != "endpoint_not_allowed" {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	if c := m.seen("/v1/batches"); len(c) != 0 {
		t.Errorf("a batch that is not allowed was sent: %s", c[0].body)
	}
	if res := r.post("/v1/batches", inlineBatch(hello), h...); res.status != 200 {
		t.Errorf("an allowed endpoint: %d %s", res.status, res.raw)
	}
	r.cfg.Teams[1].MaxTier = ""
	r.reload()
	if res := r.post("/v1/batches", obj{"input_file_id": "file-1", "endpoint": "/v1/chat/completions"}, h...); res.status != 200 {
		t.Errorf("a file for an allowed endpoint: %d %s", res.status, res.raw)
	}
}

func TestTheHighestTierLimitsNoFiles(t *testing.T) {
	r, p := sso(t, teams(), providerBatches, backend(newMock(t, "cloud")))
	if res := r.post("/v1/batches", obj{"input_file_id": "file-1", "endpoint": "/v1/chat/completions"}, bearer(p, "ana", "eng")...); res.status != 200 {
		t.Errorf("%d %s", res.status, res.raw)
	}
}

// A backend that fails after some work says in its last event what the work cost.
func TestAFailedResponseCostsWhatItReports(t *testing.T) {
	for _, tc := range []struct {
		usage string
		want  float64
	}{{`{"input_tokens":1100,"output_tokens":900}`, 2000}, {"null", 0}} {
		m := newMock(t, "cloud")
		m.on(func(w writer, q *request, _ map[string]any) bool {
			if q.URL.Path != "/v1/responses" {
				return false
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`+"\n\n",
				`data: {"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"server_error","message":"m"},"usage":`+tc.usage+"}}\n\n")
			return true
		})
		r, p := sso(t, teams(), nil, priced(agentBackend(m, "/v1/responses")))
		r.post("/v1/responses", agentBody("/v1/responses", bigPrompt, "stream", true), bearer(p, "ana", "eng")...)
		if got := r.spent("platform-eng", "cloud"); got != tc.want {
			t.Errorf("usage %s: %v USD, want %v", tc.usage, got, tc.want)
		}
	}
}

// Groups that nobody can read are not "no groups": their owner may belong to a restricted team.
func TestGroupsThatNobodyCanRead(t *testing.T) {
	l := []config.Team{{Name: "contractors", Priority: 1, Groups: []string{"contractors"}, MaxTier: "s"}, {Name: "everybody", Priority: 9, Default: true}}
	b := backend(newMock(t, "cloud"))
	b.Tier = "s"
	r, p := sso(t, l, nil, b)
	for name, tc := range map[string]struct {
		groups any
		team   string // "": refused
	}{
		"object":  {obj{"contractors": obj{"org": "corp.example"}}, ""},
		"objects": {[]any{obj{"name": "contractors"}}, ""},
		"list":    {[]any{"contractors"}, "contractors"},
		"others":  {[]any{"sales"}, "everybody"},
		"empty":   {[]any{}, "everybody"},
		"null":    {nil, "everybody"},
	} {
		res := r.post("/v1/chat/completions", chat("hi"), "Authorization", "Bearer "+p.Issue(obj{"groups": tc.groups}))
		if refused := res.status == 403 && res.code() == "team_required"; refused != (tc.team == "") || !refused && res.header.Get("X-Topology-Team") != tc.team {
			t.Errorf("%s: %d as team %q, want %q", name, res.status, res.header.Get("X-Topology-Team"), tc.team)
		}
	}
}

// A user who reads that the budget is used up waits for the next window. That must not be said when the policy itself refuses.
func TestARefusedFileNamesTheRightLimit(t *testing.T) {
	b := backend(newMock(t, "cloud"))
	b.Local = true
	for _, tc := range []struct {
		name, tier string
		budget     *config.TeamBudget
		want       string
	}{
		{"policy only", "base", nil, "tier_not_allowed"},
		{"policy, and a budget that asks for local backends", "base", budgetOf(config.BudgetSoft, config.ActionLocalOnly, ""), "tier_not_allowed"},
		{"budget only", "", budgetOf(config.BudgetSoft, config.ActionDowngrade, "base"), "budget_exceeded"},
	} {
		r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints, c.MaxTier, c.Budget = nil, tc.tier, tc.budget }), providerBatches, b)
		if res := r.post("/v1/batches", obj{"input_file_id": "file-1"}, bearer(p, "bo", "contractors")...); res.code() != tc.want {
			t.Errorf("%s: %d %s", tc.name, res.status, res.raw)
		}
	}
}

// No retry helps when no backend is configured for images. An agent has to hear that, not that the API is overloaded.
func TestImageWithoutVisionBackend(t *testing.T) {
	image := map[string]any{
		"/v1/responses": obj{"type": "message", "role": "user", "content": []any{obj{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="}}},
		"/v1/messages":  obj{"role": "user", "content": []any{obj{"type": "image", "source": obj{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}}}},
	}
	for _, a := range agents {
		m := newAgentMock(t, "cloud")
		b := agentBackend(m, a.upstream)
		b.Capabilities = slices.DeleteFunc(b.Capabilities, func(c string) bool { return c == config.CapVision })
		r := start(t, withAgents(), b)
		body, list := agentBody(a.path, "look"), "input"
		if a.path == "/v1/messages" {
			list = "messages"
		}
		body[list] = append(body[list].([]any), image[a.path])
		res := r.post(a.path, body)
		if e, _ := res.json["error"].(obj); res.status != 400 || e["type"] != "invalid_request_error" {
			t.Errorf("%s: %d %s", a.name, res.status, res.raw)
		}
		if n := len(m.seen(a.upstream)); n != 0 {
			t.Errorf("%s: %d calls", a.name, n)
		}
	}
}

// With the provider that "topology configure codex" writes, Codex asks for the models at every start and logs an error for an
// answer without the array "models". An empty one keeps its own list.
func TestCodexReadsTheModels(t *testing.T) {
	r := start(t, withAgents(), agentBackend(newAgentMock(t, "cloud"), "/v1/responses"))
	res := r.get("/v1/models?client_version=0.180.0")
	if l, ok := res.json["models"].([]any); res.status != 200 || !ok || len(l) != 0 {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if l, _ := res.json["data"].([]any); len(l) == 0 {
		t.Errorf("no data: %s", res.raw)
	}
}

// A stored task that waits for its budget is not a request that got 429, which is what an alert says about this metric.
func TestWaitingTasksAreNoRefusals(t *testing.T) {
	r, _ := startBatch(t, func(c *config.GatewayConfig) {
		c.Teams = teams(func(e, _ *config.Team) { e.Default = true }) // for the holder of a gateway key
		c.Teams[0].Budget = budgetOf(config.BudgetSoft, config.ActionLocalOnly, "")
	}, backend(newMock(t, "cloud"))) // there is no local backend
	refused := func() string {
		w := httptest.NewRecorder()
		r.srv.StoreMetricsHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return grep(w.Body.String(), `budget_blocks_total{action="block-429",team="platform-eng"`)
	}
	task := stored("chat", chat("hello"), false)
	task.Team = "platform-eng"
	if o := execute(t, NewExecutor(r.srv), task); o.Status != 0 || o.NotBefore.IsZero() {
		t.Fatalf("the task does not wait: %+v", o)
	}
	if s := refused(); s != "" {
		t.Errorf("nobody got 429: %s", s)
	}
	// The refusal of a new request still counts, also when it asks for the off-peak window.
	if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("hello")}); res.status != http.StatusTooManyRequests {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	if s := refused(); !strings.HasSuffix(s, " 1") {
		t.Errorf("one request got 429: %q", s)
	}
}
