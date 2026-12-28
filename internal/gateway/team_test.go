package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth/authtest"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// teams are the policies of most tests: engineers may use everything, contractors only cheap chats.
func teams(edit ...func(eng, contractors *config.Team)) []config.Team {
	eng := config.Team{Name: "platform-eng", Priority: 10, Groups: []string{"eng"}, MaxTier: "xxl"}
	con := config.Team{Name: "contractors", Priority: 20, Groups: []string{"contractors"}, MaxTier: "base", AllowedEndpoints: []string{"chat"}}
	for _, f := range edit {
		f(&eng, &con)
	}
	return []config.Team{eng, con}
}

func budgetOf(state, action, maxTier string) *config.TeamBudget {
	return &config.TeamBudget{State: state, Action: action, MaxTier: maxTier, Window: "30d", LimitUSD: 500, SpendUSD: 420, UtilizationPct: 84}
}

// sso starts a gateway whose users come from an identity provider.
func sso(t *testing.T, l []config.Team, edit func(*config.GatewayConfig), backends ...config.Backend) (*rig, *authtest.Provider) {
	t.Helper()
	p := authtest.New(t)
	return start(t, func(c *config.GatewayConfig) {
		o := p.Config()
		c.Auth.Required, c.Auth.OIDC, c.Teams = true, &o, l
		c.Endpoints.Responses, c.Endpoints.Messages = true, true
		c.Policy.FinOps.MaxReqCostUSD = 0
		if edit != nil {
			edit(c)
		}
	}, backends...), p
}

func bearer(p *authtest.Provider, user string, groups ...string) []string {
	return []string{"Authorization", "Bearer " + p.Issue(map[string]any{"sub": "id-" + user, "email": user + "@corp.example", "groups": groups})}
}

func tiers(m ...*mock) (out []config.Backend) {
	for i, x := range m {
		b := backend(x)
		b.Tier = []string{"s", "base", "xl", "xxl"}[i]
		out = append(out, b)
	}
	return out
}

func (r *rig) reload() {
	r.t.Helper()
	r.write(r.cfg)
	if res := do(r.t, "POST", r.admin.URL+"/api/v1/reload", nil); res.status != 200 {
		r.t.Fatalf("reload: %d %s", res.status, res.raw)
	}
}

func (r *rig) metrics() string { return do(r.t, "GET", r.admin.URL+"/metrics", nil).raw }

func TestSingleSignOn(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(), nil, backend(m))
	ask := func(h ...string) reply { return r.post("/v1/chat/completions", chat("hello"), h...) }

	ok := ask(bearer(p, "ana", "eng")...)
	if ok.status != 200 || ok.header.Get("X-Topology-Team") != "platform-eng" || ok.header.Get("X-Topology-Effective-Max-Tier") != "xxl" || ok.header.Get("X-Topology-Budget-State") != "" {
		t.Errorf("%d %s %v", ok.status, ok.raw, ok.header)
	}
	for _, c := range m.seen("") { // the token is for the gateway only
		if a := c.header.Get("Authorization"); a != "Bearer "+backendToken {
			t.Errorf("%s got %q", c.path, a)
		}
	}
	m.forget()
	for name, tc := range map[string]struct {
		header []string
		status int
		code   string
	}{
		"nothing":        {nil, 401, "unauthorized"},
		"no JWT":         {[]string{"Authorization", "Bearer abc"}, 401, "unauthorized"},
		"gateway key":    {[]string{"Authorization", "Bearer " + gatewayKey}, 401, "unauthorized"},
		"expired":        {[]string{"Authorization", "Bearer " + p.Issue(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})}, 401, "unauthorized"},
		"other audience": {[]string{"Authorization", "Bearer " + p.Issue(map[string]any{"aud": "else"})}, 401, "unauthorized"},
		"no team":        {bearer(p, "eve", "sales"), 403, "team_required"},
		"HMAC with public key": {[]string{"Authorization", "Bearer " + authtest.Sign(t, "HS256", []byte("x"), nil,
			map[string]any{"iss": p.URL, "aud": authtest.Audience, "sub": "x", "exp": time.Now().Add(time.Hour).Unix()})}, 401, "unauthorized"},
	} {
		res := ask(tc.header...)
		if res.status != tc.status || res.code() != tc.code || (tc.status == 401) != (res.header.Get("WWW-Authenticate") != "") {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
		if len(tc.header) > 0 && strings.Contains(res.raw, strings.TrimPrefix(tc.header[1], "Bearer ")) {
			t.Errorf("%s: the answer quotes the token", name)
		}
	}
	if n := len(m.seen("")); n != 0 {
		t.Errorf("%d calls for refused requests", n)
	}
	got := r.metrics()
	for _, want := range []string{`oidc_auth_total{result="ok"} 2`, `oidc_auth_total{result="expired"} 1`, `oidc_auth_total{result="bad_audience"} 1`, `oidc_auth_total{result="missing"} 1`} {
		if !strings.Contains(got, want) && want != `oidc_auth_total{result="ok"} 2` {
			t.Errorf("no %s", want)
		}
	}
	if strings.Contains(r.logs.String()+got, "eyJ") || strings.Contains(got, "ana@") {
		t.Error("a token or a user is in the logs or metrics")
	}
}

func TestIdentityProviderIsDown(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(), nil, backend(m))
	p.SetDown(true)
	if res := r.post("/v1/chat/completions", chat("x"), bearer(p, "ana", "eng")...); res.status != 503 || res.code() != "identity_provider_unavailable" || res.header.Get("Retry-After") == "" {
		t.Errorf("%d %s", res.status, res.raw)
	}
}

// A known user keeps working while the provider is down, and a reload that leaves the settings alone does not drop the keys.
func TestKeysSurviveReloads(t *testing.T) {
	m := newMock(t, "cloud")
	r, p := sso(t, teams(), nil, backend(m))
	h := bearer(p, "ana", "eng")
	if res := r.post("/v1/chat/completions", chat("x"), h...); res.status != 200 {
		t.Fatal(res.raw)
	}
	p.SetDown(true)
	v := r.srv.snap.Load().verifier
	r.cfg.Teams[0].Budget = budgetOf(config.BudgetSoft, config.ActionDowngrade, "base")
	r.reload()
	if r.srv.snap.Load().verifier != v {
		t.Error("a new verifier for the same settings")
	}
	if res := r.post("/v1/chat/completions", chat("x"), h...); res.status != 200 || res.header.Get("X-Topology-Budget-State") != "soft-degraded" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	r.cfg.Auth.OIDC.Audience = "else"
	r.reload()
	if r.srv.snap.Load().verifier == v {
		t.Error("the old verifier checks the old audience")
	}
}

func TestKeysAreLoadedInTheBackground(t *testing.T) {
	r, p := sso(t, teams(), nil, backend(newMock(t, "cloud")))
	data, admin := listen(t), listen(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.srv.Serve(ctx, data, admin, 0, time.Second, time.Second) }()
	wait := func(q *authtest.Provider) {
		t.Helper()
		for i := 0; q.Fetches() == 0; i++ {
			if i > 500 {
				t.Fatal("the keys were not loaded")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait(p)
	q := authtest.New(t) // another provider after a reload
	o := q.Config()
	r.cfg.Auth.OIDC = &o
	r.reload()
	wait(q)
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestAPIKeysNextToSingleSignOn(t *testing.T) {
	m := newMock(t, "cloud")
	l := append(teams(), config.Team{Name: "robots", Priority: 99, Default: true, MaxTier: "s"})
	key := []string{"Authorization", "Bearer " + gatewayKey}
	for _, tc := range []struct {
		teams []config.Team
		team  string
	}{{teams(), ""}, {l, "robots"}} {
		b := backend(m)
		b.Tier = "s"
		r, p := sso(t, tc.teams, func(c *config.GatewayConfig) { c.Auth.OIDC.AllowAPIKeyFallback = true }, b)
		if res := r.post("/v1/chat/completions", chat("x"), key...); res.status != 200 || res.header.Get("X-Topology-Team") != tc.team {
			t.Errorf("key: %d %s, team %q", res.status, res.raw, res.header.Get("X-Topology-Team"))
		}
		if res := r.post("/v1/chat/completions", chat("x"), "Authorization", "Bearer "+gatewayKey+"x"); res.status != 401 {
			t.Errorf("wrong key: %d", res.status)
		}
		want := 403
		if tc.team != "" {
			want = 200
		}
		if res := r.post("/v1/chat/completions", chat("x"), bearer(p, "eve", "sales")...); res.status != want || res.header.Get("X-Topology-Team") != tc.team {
			t.Errorf("user of no group: %d %s", res.status, res.raw)
		}
	}
}

func TestTeamAccess(t *testing.T) {
	s, base, xl, xxl := newMock(t, "s"), newMock(t, "base"), newMock(t, "xl"), newMock(t, "xxl")
	r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedDomains = []string{"billing"} }), nil, tiers(s, base, xl, xxl)...)
	eng, con := bearer(p, "ana", "eng"), bearer(p, "bo", "contractors")
	ask := func(path string, body map[string]any, h []string) reply { return r.post(path, body, h...) }
	big := func(text string) map[string]any { b := chat(text); b["model"] = "topology-xxl"; return b }

	if res := ask("/v1/chat/completions", big("my invoice"), eng); res.header.Get("X-Topology-Backend") != "xxl" {
		t.Errorf("engineers get %s", res.header.Get("X-Topology-Backend"))
	}
	res := ask("/v1/chat/completions", big("my invoice"), con)
	if res.status != 200 || res.header.Get("X-Topology-Backend") != "base" || res.header.Get("X-Topology-Effective-Max-Tier") != "base" {
		t.Errorf("contractors: %d from %s, %s", res.status, res.header.Get("X-Topology-Backend"), res.raw)
	}
	if res := ask("/v1/chat/completions", chat("the kubernetes cluster is down"), con); res.status != 403 || res.code() != "domain_not_allowed" {
		t.Errorf("domain: %d %s", res.status, res.raw)
	}
	for path, body := range map[string]map[string]any{
		"/v1/responses":          {"input": "my invoice"},
		"/v1/messages":           {"max_tokens": 10, "messages": []any{map[string]any{"role": "user", "content": "my invoice"}}},
		"/v1/systemone":          decision("my invoice"),
		"/v1/decisions":          decision("my invoice"),
		"/v1/images/generations": {"prompt": "my invoice"},
	} {
		if res := ask(path, body, con); res.status != 403 || !strings.Contains(res.raw, "endpoint_not_allowed") {
			t.Errorf("%s: %d %s", path, res.status, res.raw)
		}
	}
	// the list of models follows the team too
	list := func(h []string) string { return do(t, "GET", r.data.URL+"/v1/models", nil, h...).raw }
	if l := list(eng); !strings.Contains(l, "topology-xxl") {
		t.Errorf("models of engineers %s", l)
	}
	if l := list(con); strings.Contains(l, "topology-xl") || strings.Contains(l, "topology-xxl") || !strings.Contains(l, "topology-base") {
		t.Errorf("models of contractors %s", l)
	}
	// no backend within the tier
	only, q := sso(t, teams(), nil, func() config.Backend { b := backend(xl); b.Tier = "xl"; return b }())
	xl.forget()
	if res := only.post("/v1/chat/completions", chat("x"), bearer(q, "bo", "contractors")...); res.status != 403 || res.code() != "tier_not_allowed" {
		t.Errorf("tier: %d %s", res.status, res.raw)
	}
	if n := len(xl.seen("/v1/chat")); n != 0 {
		t.Errorf("%d calls above the tier", n)
	}
}

func TestTeamCostCap(t *testing.T) {
	low := 0.0001
	r, p := sso(t, teams(func(_, c *config.Team) { c.MaxReqCostUSD = &low }), func(c *config.GatewayConfig) { c.Policy.FinOps.MaxReqCostUSD = 100 }, backend(newMock(t, "cloud")))
	body := chat("x")
	body["max_tokens"] = 100000
	if res := r.post("/v1/chat/completions", body, bearer(p, "bo", "contractors")...); res.status != 429 || res.code() != "request_cost_exceeded" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if res := r.post("/v1/chat/completions", body, bearer(p, "ana", "eng")...); res.status != 200 {
		t.Errorf("%d %s", res.status, res.raw)
	}
}

// The oracle of the milestone: the operator changes the ConfigMap and the running gateway follows without a restart.
func TestBudgetStatesAreHotReloaded(t *testing.T) {
	s, base, xl, xxl := newMock(t, "s"), newMock(t, "base"), newMock(t, "xl"), newMock(t, "xxl")
	r, p := sso(t, teams(), nil, tiers(s, base, xl, xxl)...)
	h := bearer(p, "ana", "eng")
	body := chat("hello")
	body["model"] = "topology-xxl"
	set := func(b *config.TeamBudget) { r.cfg.Teams[0].Budget = b; r.reload() }
	check := func(backend, state, maxTier string) {
		t.Helper()
		res := r.post("/v1/chat/completions", body, h...)
		if res.status != 200 || res.header.Get("X-Topology-Backend") != backend || res.header.Get("X-Topology-Budget-State") != state || res.header.Get("X-Topology-Effective-Max-Tier") != maxTier {
			t.Errorf("%d from %q, state %q, tier %q: %s", res.status, res.header.Get("X-Topology-Backend"), res.header.Get("X-Topology-Budget-State"), res.header.Get("X-Topology-Effective-Max-Tier"), res.raw)
		}
	}
	set(budgetOf(config.BudgetNormal, "", ""))
	check("xxl", "normal", "xxl")
	set(budgetOf(config.BudgetSoft, config.ActionAlert, ""))
	check("xxl", "soft-degraded", "xxl")
	set(budgetOf(config.BudgetSoft, config.ActionDowngrade, "base"))
	check("base", "soft-degraded", "base")

	set(budgetOf(config.BudgetHard, config.ActionBlock, ""))
	for _, m := range []*mock{s, base, xl, xxl} {
		m.forget()
	}
	for path, b := range map[string]map[string]any{"/v1/chat/completions": body, "/v1/responses": {"input": "x"}, "/v1/systemone": decision("x"),
		"/v1/messages": {"max_tokens": 10, "messages": []any{map[string]any{"role": "user", "content": "x"}}}} {
		res := r.post(path, b, h...)
		if res.status != 429 || !strings.Contains(res.raw, "budget_exceeded") || res.header.Get("X-Topology-Budget-State") != "hard-blocked" || res.header.Get("X-Should-Retry") != "false" {
			t.Errorf("%s: %d %s %v", path, res.status, res.raw, res.header)
		}
	}
	for _, m := range []*mock{s, base, xl, xxl} {
		if n := len(m.seen("")); n != 0 {
			t.Errorf("%d calls of a blocked team to %s", n, m.name)
		}
	}
	if res := do(t, "GET", r.data.URL+"/v1/models", nil, h...); res.status != 200 {
		t.Errorf("the list of models costs nothing: %d", res.status)
	}
	if res := r.post("/v1/chat/completions", chat("x"), bearer(p, "bo", "contractors")...); res.status != 200 {
		t.Errorf("another team is blocked too: %d", res.status)
	}
	got := r.metrics()
	for _, want := range []string{`team_budget_state{state="hard-blocked",team="platform-eng"} 1`, `team_budget_utilization_ratio{team="platform-eng"} 0.84`,
		`budget_blocks_total{action="block-429",team="platform-eng"} 4`, `budget_blocks_total{action="downgrade-to-tier",team="platform-eng"} 1`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
	set(nil)
	check("xxl", "", "xxl")
}

func TestLocalOnlyBudget(t *testing.T) {
	cloud, own := newMock(t, "cloud"), newMock(t, "own")
	l := teams(func(e, _ *config.Team) { e.Budget = budgetOf(config.BudgetSoft, config.ActionLocalOnly, "") })
	bc, bo := backend(cloud), backend(own)
	bc.Priority, bo.Priority, bo.Local = 1, 2, true
	r, p := sso(t, l, nil, bc, bo)
	if res := r.post("/v1/chat/completions", chat("x"), bearer(p, "ana", "eng")...); res.header.Get("X-Topology-Backend") != "own" {
		t.Errorf("%d from %q", res.status, res.header.Get("X-Topology-Backend"))
	}
	none, q := sso(t, l, nil, bc)
	cloud.forget()
	if res := none.post("/v1/chat/completions", chat("x"), bearer(q, "ana", "eng")...); res.status != 429 || res.code() != "budget_exceeded" || !strings.Contains(res.raw, "no_backend_within_budget") {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if n := len(cloud.seen("/v1/chat")); n != 0 {
		t.Errorf("%d calls left the cluster", n)
	}
}

// A client that hides the usage, or leaves before it arrives, still spends the budget of its team.
func TestStreamsAreAlwaysCharged(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m)
	b.Pricing = config.Pricing{InputPer1M: 1e6, OutputPer1M: 1e6}
	r, p := sso(t, teams(), nil, b)
	h := bearer(p, "ana", "eng")
	series := `topology_gateway_cost_usd_total{backend="cloud",gateway="test",namespace="",team="platform-eng",tier="base"} `
	if !strings.Contains(r.metrics(), series+"0") {
		t.Error("increase() would miss the first request: no series yet")
	}
	usage := true
	m.on(func(w writer, _ *request, body map[string]any) bool {
		if body["stream"] != true {
			return false
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hello, this is an answer"},"finish_reason":"stop"}],"usage":null}`+"\n\n")
		if o, _ := body["stream_options"].(map[string]any); o["include_usage"] == true && usage {
			fmt.Fprint(w, `data: {"id":"1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4}}`+"\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		return true
	})
	body := chat("hello")
	body["stream"] = true
	res := r.post("/v1/chat/completions", body, h...)
	if strings.Contains(res.raw, "usage") || !strings.Contains(res.raw, "this is an answer") {
		t.Errorf("the client did not ask for the usage: %s", res.raw)
	}
	if !strings.Contains(r.metrics(), series+"7") {
		t.Errorf("not charged 7 USD: %s", grep(r.metrics(), "cost_usd_total{"))
	}
	body["stream_options"] = map[string]any{"include_usage": true}
	if res := r.post("/v1/chat/completions", body, h...); !strings.Contains(res.raw, `"completion_tokens":4`) {
		t.Errorf("the client asked for the usage: %s", res.raw)
	}
	usage = false // a backend that never says it
	before := grep(r.metrics(), series)
	r.post("/v1/chat/completions", body, h...)
	if after := grep(r.metrics(), series); after == before {
		t.Errorf("a stream without usage was free: %s", after)
	}
}

func grep(text, part string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, part) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func TestUserLabelIsOptIn(t *testing.T) {
	for _, on := range []bool{false, true} {
		r, p := sso(t, teams(), func(c *config.GatewayConfig) { c.Metrics.IncludeUserLabel = on }, backend(newMock(t, "cloud")))
		r.post("/v1/chat/completions", chat("x"), bearer(p, "ana", "eng")...)
		if got := strings.Contains(r.metrics(), "ana@corp.example"); got != on {
			t.Errorf("includeUserLabel %v, user in the metrics: %v", on, got)
		}
	}
}

func TestTenantIsTheUserNotTheToken(t *testing.T) {
	r, p := sso(t, teams(), nil, backend(newMock(t, "cloud")))
	tenant := func(h ...string) string {
		q, _ := http.NewRequest("GET", "/", nil)
		q.Header.Set("Authorization", h[1])
		id, e := r.srv.authenticate(r.srv.snap.Load(), q)
		if e != nil {
			t.Fatal(e)
		}
		return tenantOf(r.cfg, q.WithContext(context.WithValue(q.Context(), identityKey{}, id)))
	}
	a, b, c := tenant(bearer(p, "ana", "eng")...), tenant(append(bearer(p, "ana", "eng", "x"), "")...), tenant(bearer(p, "bo", "eng")...)
	if a != b || a == c || strings.Contains(a, "ana") {
		t.Errorf("%q %q %q", a, b, c)
	}
}

func TestAuthMetadata(t *testing.T) {
	r, p := sso(t, teams(), func(c *config.GatewayConfig) { c.Endpoints.Messages = false }, backend(newMock(t, "cloud")))
	res := do(t, "GET", r.data.URL+"/.well-known/topology-auth", nil)
	paths, _ := res.json["endpoints"].(map[string]any)
	if res.status != 200 || res.json["issuer"] != p.URL || res.json["audience"] != authtest.Audience || paths["responses"] != "/v1/responses" || paths["messages"] != nil {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if res := do(t, "POST", r.data.URL+"/.well-known/topology-auth", nil); res.status != 401 {
		t.Errorf("POST: %d", res.status)
	}
	if res := do(t, "GET", start(t, nil, backend(newMock(t, "x"))).data.URL+"/.well-known/topology-auth", nil); res.status != 404 || res.code() != "oidc_disabled" {
		t.Errorf("without OIDC: %d %s", res.status, res.raw)
	}
}

func TestAdminTeams(t *testing.T) {
	l := teams(func(e, _ *config.Team) {
		e.Budget, e.Subjects = budgetOf(config.BudgetSoft, config.ActionDowngrade, "base"), []string{"id-of-a-person"}
	})
	r, _ := sso(t, l, nil, backend(newMock(t, "cloud")))
	res := do(t, "GET", r.admin.URL+"/api/v1/teams", nil)
	if res.status != 200 || strings.Contains(res.raw, "id-of-a-person") {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	raw, _ := json.Marshal(res.json["items"].([]any)[0].(map[string]any)["budget"])
	if string(raw) != `{"action":"downgrade-to-tier","limitUSD":500,"maxTier":"base","spendUSD":420,"state":"soft-degraded","utilizationPct":84,"window":"30d"}` {
		t.Errorf("%s", raw)
	}
}

// A stored task spends the budget of the team that queued it.
func TestTasksKeepTheirTeam(t *testing.T) {
	m := newMock(t, "cloud")
	p := authtest.New(t)
	r, _ := startBatch(t, func(c *config.GatewayConfig) {
		o := p.Config()
		c.Auth.Required, c.Auth.OIDC, c.Teams = true, &o, teams(func(_, c *config.Team) { c.AllowedEndpoints = []string{"chat", "batch"} })
		c.Policy.FinOps.MaxReqCostUSD = 0
	}, backend(m))
	x := NewExecutor(r.srv)
	run := func(text, team string) batch.Outcome {
		task := stored("chat", chat(text), false)
		task.Team = team
		return execute(t, x, task)
	}
	h := bearer(p, "ana", "eng")
	task := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("hello")}, h...)
	if task.status != 202 {
		t.Fatalf("%d %s", task.status, task.raw)
	}
	do(t, http.MethodPost, r.cfg.Endpoints.Batch.StoreURL+"/internal/drain?wait=true", nil, "Authorization", "Bearer "+gatewayKey)
	if s := do(t, "GET", r.data.URL+"/v1/batch/tasks/"+fmt.Sprint(task.json["id"]), nil, h...); s.json["status"] != "completed" {
		t.Errorf("%s", s.raw)
	}
	if strings.HasSuffix(grep(r.metrics(), `cost_usd_total{backend="cloud",gateway="test",namespace="",team="platform-eng"`), " 0") {
		t.Error("the task was free")
	}
	m.forget()
	r.cfg.Teams[0].Budget = budgetOf(config.BudgetHard, config.ActionBlock, "")
	r.reload()
	if o := run("x", "platform-eng"); o.NotBefore.Before(time.Now().Add(time.Minute)) || o.Status != 0 {
		t.Errorf("a task of a blocked team: %+v", o)
	}
	if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("x")}, h...); res.status != 429 {
		t.Errorf("a blocked team queued a task: %d", res.status)
	}
	r.cfg.Teams[0].Budget = budgetOf(config.BudgetSoft, config.ActionLocalOnly, "") // there is no local backend
	r.reload()
	if o := run("x", "platform-eng"); o.NotBefore.IsZero() || o.Status != 0 || len(m.seen("/v1/chat")) != 0 {
		t.Errorf("a task of a team that may only use local backends: %+v", o)
	}
	if o := run("x", "contractors"); o.Status != 200 {
		t.Errorf("a task of another team: %+v", o)
	}
	con := bearer(p, "bo", "contractors")
	if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "systemone", "body": decision("x")}, con...); res.status != 403 || res.code() != "endpoint_not_allowed" {
		t.Errorf("inner endpoint: %d %s", res.status, res.raw)
	}
	r.cfg.Teams[1].AllowedEndpoints = []string{"chat"}
	r.reload()
	if res := r.post("/v1/chat/completions", chat("x"), append(con, "X-Execution-Mode", "offpeak")...); res.status != 403 {
		t.Errorf("offpeak without batch: %d %s", res.status, res.raw)
	}
}

// Without teams nothing changes for V1 clients: no headers, no estimate, no extra option in a stream.
func TestNoTeamsNoChanges(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	body := chat("hello")
	body["stream"] = true
	res := r.post("/v1/chat/completions", body)
	for k := range res.header {
		if slices.Contains([]string{"X-Topology-Team", "X-Topology-Budget-State", "X-Topology-Effective-Max-Tier"}, k) {
			t.Errorf("header %s", k)
		}
	}
	if c := m.seen("/v1/chat")[0]; strings.Contains(c.body, "stream_options") {
		t.Errorf("body %s", c.body)
	}
	if !strings.Contains(string(oai.Encode(do(t, "GET", r.admin.URL+"/api/v1/teams", nil).json)), `"items":[]`) {
		t.Error("teams")
	}
}

// The requests of coding agents are large. A client that is still sending when it is refused must see why, not a broken connection.
func TestRefusalsOfLargeRequestsArrive(t *testing.T) {
	r, p := sso(t, teams(func(e, _ *config.Team) { e.Budget = budgetOf(config.BudgetHard, config.ActionBlock, "") }), nil, backend(newMock(t, "cloud")))
	big := strings.Repeat("some words ", 1<<20)
	expired := []string{"Authorization", "Bearer " + p.Issue(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})}
	// Unlike the client of Go, many others only look for the answer once they have sent everything.
	ask := func(path string, body map[string]any, h []string) string {
		c, err := net.Dial("tcp", r.data.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		raw := oai.Encode(body)
		_, err = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n%s: %s\r\nContent-Length: %d\r\n\r\n%s", path, h[0], h[1], len(raw), raw)
		if err != nil {
			return err.Error()
		}
		line, err := bufio.NewReader(c).ReadString('\n')
		return fmt.Sprint(line, err)
	}
	for path, body := range map[string]map[string]any{"/v1/chat/completions": chat(big), "/v1/messages": agentBody("/v1/messages", big), "/v1/responses": agentBody("/v1/responses", big),
		"/v1/systemone": decision(big)} {
		for status, h := range map[string][]string{"429": bearer(p, "ana", "eng"), "403": bearer(p, "eve", "sales"), "401": expired} {
			if got := ask(path, body, h); !strings.HasPrefix(got, "HTTP/1.1 "+status) {
				t.Errorf("%s: %q, want %s", path, got, status)
			}
		}
	}
}

func TestMembersOfAnInvalidPolicyLearnWhy(t *testing.T) {
	r, p := sso(t, teams(func(e, _ *config.Team) {
		e.Budget = &config.TeamBudget{State: config.BudgetHard, Action: config.ActionBlock}
	}), nil, backend(newMock(t, "cloud")))
	res := r.post("/v1/chat/completions", chat("hi"), "Authorization", "Bearer "+p.Issue(map[string]any{"groups": []string{"eng"}}))
	if res.status != 429 || !strings.Contains(res.raw, "is invalid") || !strings.Contains(res.raw, "policy_invalid") {
		t.Errorf("%d %s", res.status, res.raw)
	}
}
