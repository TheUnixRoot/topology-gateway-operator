package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/gateway"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

// fakePrometheus plays the server that knows the spending of the teams.
type fakePrometheus struct {
	*httptest.Server
	mu      sync.Mutex
	spend   map[string]float64
	mode    string // "" answers, "down" fails, "silent" never answers
	token   string // "" lets everybody in
	answers int
	last    url.Values
}

func newPrometheus(t *testing.T) *fakePrometheus {
	p := &fakePrometheus{spend: map[string]float64{}}
	stop := make(chan struct{})
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		mode, token := p.mode, p.token
		p.last = r.URL.Query()
		type sample struct {
			Metric map[string]string `json:"metric"`
			Value  [2]any            `json:"value"`
		}
		samples := []sample{}
		for team, usd := range p.spend {
			samples = append(samples, sample{map[string]string{"team": team}, [2]any{1.0, strconv.FormatFloat(usd, 'g', -1, 64)}})
		}
		p.mu.Unlock()
		switch {
		case mode == "silent":
			select {
			case <-stop:
			case <-r.Context().Done():
			}
			return
		case mode == "down":
			http.Error(w, "body-of-the-error", http.StatusServiceUnavailable)
		case r.URL.Path != "/api/v1/query":
			http.NotFound(w, r)
		case token != "" && r.Header.Get("Authorization") != "Bearer "+token:
			http.Error(w, "who are you", http.StatusUnauthorized)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": samples}})
		}
		p.mu.Lock()
		p.answers++
		p.mu.Unlock()
	}))
	t.Cleanup(func() {
		close(stop)
		p.Close()
	})
	return p
}

func (p *fakePrometheus) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func (p *fakePrometheus) spends(team string, usd float64) { p.set(func() { p.spend[team] = usd }) }
func (p *fakePrometheus) is(mode string)                  { p.set(func() { p.mode = mode }) }

func (p *fakePrometheus) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.answers
}

// enforced turns the budgets of a gateway on, with the shortest interval.
func (p *fakePrometheus) enforced(change ...func(*v1alpha1.GatewayBudgets)) func(*v1alpha1.TopologyGateway) {
	return func(g *v1alpha1.TopologyGateway) {
		g.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true, PrometheusURL: p.URL, EvaluationIntervalSeconds: 5}
		for _, c := range change {
			c(g.Spec.Budgets)
		}
	}
}

func testTeam(name string, change ...func(*v1alpha1.TeamPolicySpec)) *v1alpha1.TeamPolicy {
	t := &v1alpha1.TeamPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"team": name}}, Spec: v1alpha1.TeamPolicySpec{
		Match: v1alpha1.TeamMatch{OIDCGroups: []string{"grp-" + name}}, Budget: &v1alpha1.TeamBudget{Enabled: true, LimitUSD: 100}}}
	for _, c := range change {
		c(&t.Spec)
	}
	return t
}

func (w *world) team(name string) *v1alpha1.TeamPolicy {
	w.Helper()
	t := &v1alpha1.TeamPolicy{}
	w.mustGet(name, t)
	return t
}

// evaluated waits until the status of a policy says so.
func (w *world) evaluated(name string, ok bool, reason string, state v1alpha1.BudgetState, check func(*v1alpha1.TeamPolicyStatus) bool) *v1alpha1.TeamPolicy {
	w.Helper()
	t := &v1alpha1.TeamPolicy{}
	w.eventually(fmt.Sprintf("the status of TeamPolicy %s is %q, %s", name, state, reason), func() error {
		w.mustGet(name, t)
		if err := hasCondition(t.Status.Conditions, t.Generation, v1alpha1.ConditionBudgetEvaluated, ok, reason); err != nil {
			return err
		}
		if t.Status.EnforcementState != state || t.Status.ObservedGeneration != t.Generation || (check != nil && !check(&t.Status)) {
			return fmt.Errorf("%+v", t.Status)
		}
		return nil
	})
	return t
}

// decision waits until gateway.yaml holds a state and an action for a team.
func (w *world) decision(gateway, team, state, action string) *config.Loaded {
	w.Helper()
	return w.config(gateway, func(c *config.GatewayConfig) bool {
		t := c.Team(team)
		return t != nil && t.Budget != nil && t.Budget.State == state && t.Budget.Action == action
	})
}

// everything adds the policies to the versions of the other objects.
func (w *world) everything() map[string]string {
	w.Helper()
	out := w.versions()
	var l v1alpha1.TeamPolicyList
	if err := k8s.List(w.ctx, &l, client.InNamespace(w.ns)); err != nil {
		w.Fatal(err)
	}
	for _, t := range l.Items {
		out["TeamPolicy/"+t.Name] = t.ResourceVersion
	}
	return out
}

// rounds waits for more evaluations.
func (w *world) rounds(p *fakePrometheus, n int) {
	w.Helper()
	for range n { // one at a time: together they can take longer than a single wait
		from := p.count()
		w.eventually("Prometheus gets a query", func() error {
			if p.count() == from {
				return errors.New("none")
			}
			return nil
		})
	}
}

// restarted returns the controllers of an operator that has just started: they know nothing but the cluster.
func (w *world) restarted() (*TopologyGatewayReconciler, *budgetReconciler) {
	r := w.reconciler()
	r.budgets = &budgetStore{}
	return r, newBudgetReconciler(r)
}

func (w *world) request(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: w.ns, Name: name}}
}

func TestTeamPolicySchema(t *testing.T) {
	w := newWorld(t)
	type S = v1alpha1.TeamPolicySpec
	for i, tc := range []struct {
		name string
		edit func(*S)
		want string // part of the rejection, "" = accepted
	}{
		{"full", func(s *S) {
			s.Match.OIDCSubjects, s.Match.Default = []string{"sub"}, true
			s.Access = v1alpha1.TeamAccess{MaxTier: "xl", AllowedDomains: []string{"billing"}, AllowedEndpoints: []v1alpha1.TeamEndpoint{"chat", "messages"}, MaxReqCostUSD: ptr(0.75)}
		}, ""},
		{"no budget", func(s *S) { s.Budget = nil }, ""},
		{"disabled budget without limit", func(s *S) { s.Budget = &v1alpha1.TeamBudget{} }, ""},
		{"equal thresholds", func(s *S) { s.Budget.SoftThresholdPct, s.Budget.HardThresholdPct = 90, 90 }, ""},
		{"hard over the limit", func(s *S) { s.Budget.HardThresholdPct = 150 }, ""},
		{"nobody", func(s *S) { s.Match = v1alpha1.TeamMatch{} }, "set oidcGroups, oidcSubjects or default"},
		{"empty lists", func(s *S) { s.Match = v1alpha1.TeamMatch{OIDCGroups: []string{}, Default: false} }, "set oidcGroups, oidcSubjects or default"},
		{"empty group", func(s *S) { s.Match.OIDCGroups = []string{""} }, "oidcGroups[0]"},
		{"no limit", func(s *S) { s.Budget.LimitUSD = 0 }, "limitUSD must be greater than 0"},
		{"negative limit", func(s *S) { s.Budget.LimitUSD = -1 }, "limitUSD"},
		{"hard below soft", func(s *S) { s.Budget.SoftThresholdPct, s.Budget.HardThresholdPct = 90, 89 }, "hardThresholdPct must not be lower than softThresholdPct"},
		{"hard below the default of soft", func(s *S) { s.Budget.HardThresholdPct = 79 }, "hardThresholdPct must not be lower than softThresholdPct"},
		{"soft at 100", func(s *S) { s.Budget.SoftThresholdPct = 100 }, "softThresholdPct"},
		{"window", func(s *S) { s.Budget.Window = "1h" }, "window"},
		{"tier", func(s *S) { s.Access.MaxTier = "huge" }, "maxTier"},
		{"endpoint", func(s *S) { s.Access.AllowedEndpoints = []v1alpha1.TeamEndpoint{"admin"} }, "allowedEndpoints[0]"},
		{"cost", func(s *S) { s.Access.MaxReqCostUSD = ptr(-0.1) }, "maxReqCostUSD"},
		{"action", func(s *S) { s.Budget.SoftAction = "block-429" }, "softAction"},
		{"priority", func(s *S) { s.Priority = ptr(int32(-1)) }, "priority"},
	} {
		o := testTeam(fmt.Sprintf("t%d", i), tc.edit)
		o.Namespace = w.ns
		err := k8s.Create(w.ctx, o)
		if (tc.want == "" && err != nil) || (tc.want != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want))) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}

	type G = v1alpha1.TopologyGateway
	oidc := func(o v1alpha1.OIDCAuth) func(*G) { return func(g *G) { g.Spec.GatewayAuth.OIDC = &o } }
	for i, tc := range []struct {
		name string
		edit func(*G)
		want string
	}{
		{"oidc instead of keys", func(g *G) {
			oidc(v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp", Audience: "a"})(g)
			g.Spec.GatewayAuth.Enabled = true
		}, ""},
		{"no issuer", oidc(v1alpha1.OIDCAuth{Enabled: true, Audience: "a"}), "issuerURL and audience are required"},
		{"no audience", oidc(v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp"}), "issuerURL and audience are required"},
		{"symmetric", oidc(v1alpha1.OIDCAuth{AllowedAlgorithms: []v1alpha1.JWTAlgorithm{"HS256"}}), "allowedAlgorithms[0]"},
		{"none", oidc(v1alpha1.OIDCAuth{AllowedAlgorithms: []v1alpha1.JWTAlgorithm{"none"}}), "allowedAlgorithms[0]"},
		{"fallback without keys", oidc(v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp", Audience: "a", AllowAPIKeyFallback: true}), "allowAPIKeyFallback"},
		{"store without keys", func(g *G) {
			oidc(v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp", Audience: "a"})(g)
			g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
		}, "protects the task store"},
		{"budgets without a URL", func(g *G) { g.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true} }, "prometheusURL is required"},
		{"URL with credentials", func(g *G) { g.Spec.Budgets = &v1alpha1.GatewayBudgets{PrometheusURL: "http://a:b@x"} }, "prometheusURL"},
		{"interval", func(g *G) { g.Spec.Budgets = &v1alpha1.GatewayBudgets{EvaluationIntervalSeconds: 1} }, "evaluationIntervalSeconds"},
	} {
		g := testGateway("none")
		g.Name, g.Namespace = fmt.Sprintf("g%d", i), w.ns
		tc.edit(g)
		err := k8s.Create(w.ctx, g)
		if (tc.want == "" && err != nil) || (tc.want != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want))) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// Like TestDefaultsMatchTheSchemas, for what this release adds.
func TestTeamAndIdentityDefaultsMatchTheSchemas(t *testing.T) {
	w := newWorld(t)
	team, gw := testTeam("x"), testGateway("x")
	gw.Spec.GatewayAuth.OIDC = &v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp", Audience: "a"}
	gw.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true, PrometheusURL: "http://127.0.0.1:1"}
	localTeam, localGw := team.DeepCopy(), gw.DeepCopy()
	validation.DefaultTeamPolicy(localTeam)
	validation.DefaultTopologyGateway(localGw)
	w.create(team, gw)
	if want, got := fmt.Sprint(toJSON(t, team.Spec)), fmt.Sprint(toJSON(t, localTeam.Spec)); got != want {
		t.Errorf("schema gives\n%s\nGo gives\n%s", want, got)
	}
	if want, got := fmt.Sprint(toJSON(t, gw.Spec)), fmt.Sprint(toJSON(t, localGw.Spec)); got != want {
		t.Errorf("schema gives\n%s\nGo gives\n%s", want, got)
	}
}

// The oracle of V2-H3: 20 %, 85 % and 105 % of a budget reach the ConfigMap and the status without touching the pods.
func TestBudgetFollowsTheSpending(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	const first, second = "tok-prometheus-one-71aa", "tok-prometheus-two-93bc"
	p.token = first
	p.spends("backend", 20)
	p.spends("stranger", 1e6)
	w.secret("prometheus", first)
	w.create(testTeam("backend"), testTeam("free", func(s *v1alpha1.TeamPolicySpec) { s.Budget = nil }))
	w.quickstart(p.enforced(func(b *v1alpha1.GatewayBudgets) {
		b.AuthSecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "prometheus", Key: "token"}
	}))
	l := w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
	if l.Config.Team("free").Budget != nil || len(l.Config.Teams) != 2 || w.gateway("gw").Status.ResolvedTeams != 2 {
		t.Errorf("teams: %+v", l.Config.Teams)
	}
	st := w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetNormal, func(s *v1alpha1.TeamPolicyStatus) bool { return s.CurrentSpendUSD == 20 }).Status
	if st.UtilizationPct != 20 || st.LastEvaluatedAt == nil || time.Since(st.LastEvaluatedAt.Time) > time.Minute {
		t.Errorf("status: %+v", st)
	}
	if err := hasCondition(w.team("free").Status.Conditions, 1, v1alpha1.ConditionBudgetEvaluated, false, "BudgetDisabled"); err != nil {
		t.Error(err)
	}
	p.set(func() {
		if q := p.last.Get("query"); q != `sum by (team) (increase(topology_gateway_cost_usd_total{gateway="gw",namespace="`+w.ns+`"}[24h]))` {
			t.Errorf("query: %s", q)
		}
	})
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	before, secretHash := w.deployment("gw"), w.gateway("gw").Status.SecretHash

	p.spends("backend", 85)
	soft := w.decision("gw", "backend", config.BudgetSoft, config.ActionDowngrade)
	if b := soft.Config.Team("backend").Budget; b.MaxTier != "base" || b.SpendUSD != 85 || b.UtilizationPct != 85 || b.LimitUSD != 100 || b.Window != "24h" || soft.Hash == l.Hash {
		t.Errorf("budget: %+v", b)
	}
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetSoftDegraded, func(s *v1alpha1.TeamPolicyStatus) bool { return s.UtilizationPct == 85 })

	// Another token is used at once, and no pod notices.
	p.set(func() { p.token = second })
	update(w, "prometheus", &corev1.Secret{}, func(s *corev1.Secret) { s.Data["token"] = []byte(second) })
	p.spends("backend", 105)
	w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, func(s *v1alpha1.TeamPolicyStatus) bool { return s.CurrentSpendUSD == 105 })

	after := w.deployment("gw")
	if after.Generation != before.Generation || after.Spec.Template.Annotations[annotationSecretHash] != secretHash || w.gateway("gw").Status.SecretHash != secretHash {
		t.Error("a budget or the token for Prometheus rolls the pods")
	}
	for _, s := range after.Spec.Template.Spec.Volumes[0].Projected.Sources {
		if s.Secret != nil && s.Secret.Name == "prometheus" {
			t.Error("the pods mount the token for Prometheus")
		}
	}
	// What the kubelet would mount loads in the data plane.
	dir := w.mount(after)
	loaded, err := config.Load(filepath.Join(dir, "gateway.yaml"), filepath.Join(dir, "secrets"))
	if err != nil || loaded.Config.Team("backend").Budget.State != config.BudgetHard || len(loaded.Missing) > 0 {
		t.Errorf("%v: %+v", err, loaded)
	}
	w.noLeak(token, first, second)
	raw, _ := json.Marshal(w.team("backend"))
	for _, s := range []string{first, second, "127.0.0.1"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("the policy shows %q", s)
		}
	}

	// A higher limit counts at once, not after the next interval, and without waiting for Prometheus to change.
	update(w, "backend", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) { o.Spec.Budget.LimitUSD = 1000 })
	w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetNormal, nil)
}

func TestPrometheusGoesAway(t *testing.T) {
	for _, tc := range []struct {
		policy        v1alpha1.MetricsUnavailablePolicy
		mode          string
		state, action string
	}{
		{"keep-last", "down", config.BudgetHard, config.ActionBlock},
		{"keep-last", "silent", config.BudgetHard, config.ActionBlock},
		{"allow", "down", config.BudgetUnavailable, config.ActionNone},
		{"degrade-to-local", "down", config.BudgetUnavailable, config.ActionLocalOnly},
	} {
		t.Run(string(tc.policy)+" "+tc.mode, func(t *testing.T) {
			w, p := newWorld(t), newPrometheus(t)
			p.spends("backend", 105)
			w.create(testTeam("backend"))
			w.quickstart(p.enforced(func(b *v1alpha1.GatewayBudgets) { b.OnMetricsUnavailable = tc.policy }))
			w.available("gw")
			w.status("gw", v1alpha1.ConditionReady, true, "Available")
			blocked := w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
			w.status("gw", v1alpha1.ConditionDegraded, false, "")
			was := w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, nil).Status

			p.is(tc.mode)
			w.status("gw", v1alpha1.ConditionDegraded, true, "BudgetMetricsUnavailable")
			now := w.decision("gw", "backend", tc.state, tc.action)
			if tc.policy == v1alpha1.MetricsKeepLast && now.Hash != blocked.Hash {
				t.Error("keep-last changes the configuration")
			}
			o := w.evaluated("backend", false, "MetricsUnavailable", v1alpha1.BudgetState(tc.state), nil)
			if o.Status.CurrentSpendUSD != 105 || !o.Status.LastEvaluatedAt.Equal(was.LastEvaluatedAt) {
				t.Errorf("the last known numbers are gone: %+v, before %+v", o.Status, was)
			}
			c := apimeta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionBudgetEvaluated)
			if !strings.Contains(c.Message, string(tc.policy)) || !strings.Contains(c.Message, tc.state) || strings.Contains(c.Message, "body-of-the-error") || strings.Contains(c.Message, "127.0.0.1") {
				t.Errorf("message: %s", c.Message)
			}
			w.status("gw", v1alpha1.ConditionReady, true, "Available")

			// A Prometheus that never answers does not hold up the rest of the gateway.
			d := testDomain("billing", "")
			w.create(&d)
			w.config("gw", func(c *config.GatewayConfig) bool {
				return len(c.Domains) == 1 && c.Team("backend").Budget.State == tc.state
			})

			p.spends("backend", 10)
			p.is("")
			w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
			w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetNormal, nil)
			w.status("gw", v1alpha1.ConditionDegraded, false, "")
		})
	}
}

// A gateway that is scraped always has a series of every team. An answer without any must not release a team that is blocked.
func TestPrometheusLosesTheSeries(t *testing.T) {
	for _, tc := range []struct {
		policy        v1alpha1.MetricsUnavailablePolicy
		state, action string
	}{
		{"keep-last", config.BudgetHard, config.ActionBlock},
		{"degrade-to-local", config.BudgetUnavailable, config.ActionLocalOnly},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			w, p := newWorld(t), newPrometheus(t)
			p.spends("backend", 105)
			w.create(testTeam("backend"))
			w.quickstart(p.enforced(func(b *v1alpha1.GatewayBudgets) { b.OnMetricsUnavailable, b.UseRecordingRule = tc.policy, true }))
			w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)

			p.set(func() { clear(p.spend) })
			g := w.status("gw", v1alpha1.ConditionDegraded, true, "BudgetMetricsUnavailable")
			if c := apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDegraded); !strings.Contains(c.Message, "no cost series") || !strings.Contains(c.Message, "recording rule") {
				t.Errorf("message: %s", c.Message)
			}
			w.decision("gw", "backend", tc.state, tc.action)
			w.evaluated("backend", false, "NoData", v1alpha1.BudgetState(tc.state), func(s *v1alpha1.TeamPolicyStatus) bool { return s.CurrentSpendUSD == 105 })

			// Neither does an operator that starts now, also when its first question fails.
			_, budgets := w.restarted()
			for _, mode := range []string{"down", "", ""} {
				p.is(mode)
				if _, err := budgets.Reconcile(w.ctx, w.request("gw")); err != nil {
					t.Fatal(err)
				}
				all, problem := budgets.store.published(w.request("gw").NamespacedName, w.gateway("gw").UID)
				if b := all["backend"]; b.State != tc.state || b.Action != tc.action || b.SpendUSD != 105 || problem == "" {
					t.Errorf("after a restart: %+v, %q", all, problem)
				}
			}
		})
	}
}

// Prometheus needs some time to find a new gateway. That is no reason for an alarm, but later it is one.
func TestNewGatewayIsQuietUntilItIsScraped(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	w.create(testTeam("backend"))
	w.quickstart(p.enforced(func(b *v1alpha1.GatewayBudgets) {
		b.OnMetricsUnavailable, b.EvaluationIntervalSeconds = v1alpha1.MetricsDegradeToLocal, 3600
	}))
	w.evaluated("backend", false, "NoData", v1alpha1.BudgetMetricsUnavailable, nil)
	w.decision("gw", "backend", config.BudgetUnavailable, config.ActionNone)
	w.status("gw", v1alpha1.ConditionDegraded, false, "")

	g := w.gateway("gw")
	evaluate := func(age time.Duration) (config.TeamBudget, string, time.Duration) {
		t.Helper()
		_, budgets := w.restarted()
		budgets.Client = agedClient{budgets.Client, age}
		res, err := budgets.Reconcile(w.ctx, w.request("gw"))
		if err != nil {
			t.Fatal(err)
		}
		all, problem := budgets.store.published(w.request("gw").NamespacedName, g.UID)
		return all["backend"], problem, res.RequeueAfter
	}
	if b, problem, next := evaluate(9 * time.Minute); b.State != config.BudgetUnavailable || b.Action != config.ActionNone || problem != "" || next > time.Minute {
		t.Errorf("a new gateway: %+v, %q, again after %s", b, problem, next)
	}
	if b, problem, next := evaluate(11 * time.Minute); b.Action != config.ActionLocalOnly || !strings.Contains(problem, "no cost series") || next != time.Hour {
		t.Errorf("an old gateway: %+v, %q, again after %s", b, problem, next)
	}
}

// agedClient makes gateways look older.
type agedClient struct {
	client.Client
	age time.Duration
}

func (c agedClient) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	err := c.Client.Get(ctx, key, o, opts...)
	if g, ok := o.(*v1alpha1.TopologyGateway); ok {
		g.CreationTimestamp = metav1.NewTime(time.Now().Add(-c.age))
	}
	return err
}

// The last budget goes away while Prometheus does not answer. The gateway may have been reconciled before that evaluation ended, and
// still shows its problem.
func TestGatewayRecoversWithoutBudgets(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	p.is("down")
	w.create(testTeam("backend"))
	w.quickstart(p.enforced())
	w.status("gw", v1alpha1.ConditionDegraded, true, "BudgetMetricsUnavailable")
	_, budgets := w.restarted()
	evaluate := func() (problem string, woken bool) {
		t.Helper()
		if _, err := budgets.Reconcile(w.ctx, w.request("gw")); err != nil {
			t.Fatal(err)
		}
		_, problem = budgets.store.published(w.request("gw").NamespacedName, w.gateway("gw").UID)
		select {
		case <-budgets.gateways:
			return problem, true
		default:
			return problem, false
		}
	}
	if problem, woken := evaluate(); problem == "" || !woken {
		t.Fatalf("%q, woken: %v", problem, woken)
	}
	update(w, "backend", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) { o.Spec.Budget = nil })
	w.eventually("the gateway is told", func() error {
		if problem, woken := evaluate(); problem != "" || !woken {
			return fmt.Errorf("%q, woken: %v", problem, woken)
		}
		return nil
	})
	if _, woken := evaluate(); woken {
		t.Error("the gateway is told again and again")
	}
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
}

// An operator that restarts while Prometheus is down must not release a team.
func TestRestartKeepsTheBlock(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	p.spends("backend", 105)
	w.create(testTeam("backend"))
	w.quickstart(p.enforced())
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	hash := w.decision("gw", "backend", config.BudgetHard, config.ActionBlock).Hash
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, nil)
	p.is("down")
	w.evaluated("backend", false, "MetricsUnavailable", v1alpha1.BudgetHardBlocked, nil)

	gateways, budgets := w.restarted()
	in, err := gateways.gather(w.ctx, defaulted(w.gateway("gw")))
	if err != nil {
		t.Fatal(err)
	}
	in.SecretProblem = func(v1alpha1.SecretKeyRef) string { return "" }
	out := Render(in)
	if raw, err := config.Marshal(&out.Config); err != nil || config.Hash(raw) != hash {
		t.Errorf("before the first evaluation: %v %s", err, raw)
	}
	for range 2 {
		if _, err := budgets.Reconcile(w.ctx, w.request("gw")); err != nil {
			t.Fatal(err)
		}
		all, problem := budgets.store.published(w.request("gw").NamespacedName, w.gateway("gw").UID)
		if b := all["backend"]; b.State != config.BudgetHard || b.Action != config.ActionBlock || b.SpendUSD != 105 || !strings.Contains(problem, "503") {
			t.Errorf("after the first evaluation: %+v, %q", all, problem)
		}
		if _, err := gateways.Reconcile(w.ctx, w.request("gw")); err != nil {
			t.Fatal(err)
		}
		if h := w.config("gw", nil).Hash; h != hash {
			t.Error("the restart changes the configuration")
		}
	}

	// The decision goes with its gateway.
	if budgets.store.get(w.request("gw").NamespacedName, "another") != nil {
		t.Error("a new gateway with the same name inherits the decisions")
	}
	if _, err := budgets.Reconcile(w.ctx, w.request("gone")); err != nil {
		t.Error(err)
	}
	budgets.store.put(w.request("gone").NamespacedName, &gatewayBudgets{gateway: "x"})
	if _, err := budgets.Reconcile(w.ctx, w.request("gone")); err != nil || budgets.store.get(w.request("gone").NamespacedName, "x") != nil {
		t.Error("the decisions of a deleted gateway stay")
	}
}

func defaulted(g *v1alpha1.TopologyGateway) *v1alpha1.TopologyGateway {
	validation.DefaultTopologyGateway(g)
	return g
}

// Evaluations that say nothing new write nothing, however often they run.
func TestEvaluationsDoNotCauseWrites(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	p.spends("backend", 40)
	p.spends("data", 85)
	w.create(testTeam("backend"), testTeam("data"), testTeam("idle"))
	w.quickstart(p.enforced())
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	w.decision("gw", "data", config.BudgetSoft, config.ActionDowngrade)
	w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
	for _, name := range []string{"backend", "data", "idle"} {
		w.evaluated(name, true, "Evaluated", w.team(name).Status.EnforcementState, func(s *v1alpha1.TeamPolicyStatus) bool { return s.EnforcementState != "" })
	}
	w.rounds(p, 1)
	w.converged("gw")
	before := w.everything()
	for i := range 3 { // the utilization moves by less than one point
		p.spends("backend", 40+0.3*float64(i+1))
		w.rounds(p, 1)
	}
	w.converged("gw")
	if after := w.everything(); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}

	// Two points are news for the status, not for the pods.
	hash := w.config("gw", nil).Hash
	p.spends("backend", 42)
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetNormal, func(s *v1alpha1.TeamPolicyStatus) bool { return s.UtilizationPct == 42 })
	w.converged("gw")
	after := w.everything()
	if after["ConfigMap/gw-config"] != before["ConfigMap/gw-config"] || after["Deployment/gw"] != before["Deployment/gw"] || w.config("gw", nil).Hash != hash {
		t.Error("a small change of the spending reaches the pods")
	}
}

func TestInvalidTeamPolicyFailsClosed(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	p.spends("contractors", 10)
	w.create(testTeam("contractors", func(s *v1alpha1.TeamPolicySpec) { s.Access.MaxTier = "s" }),
		testTeam("everybody", func(s *v1alpha1.TeamPolicySpec) { s.Match, s.Budget = v1alpha1.TeamMatch{Default: true}, nil }))
	w.quickstart(p.enforced())
	w.decision("gw", "contractors", config.BudgetNormal, "")

	// The schema cannot see that the name of the domain is wrong. The members must not become "everybody".
	update(w, "contractors", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) {
		o.Spec.Access.MaxTier, o.Spec.Access.AllowedDomains = "xxl", []string{"Not a name"}
	})
	w.create(testTeam("newcomers", func(s *v1alpha1.TeamPolicySpec) { s.Match.OIDCGroups = append(s.Match.OIDCGroups, " ") }))
	w.status("gw", v1alpha1.ConditionDegraded, true, "TeamPolicyInvalid")
	l := w.config("gw", func(c *config.GatewayConfig) bool { return c.Team("newcomers") != nil })
	if x := l.Config.Team("contractors"); x == nil || x.MaxTier != "s" || len(x.AllowedDomains) > 0 {
		t.Errorf("the last good version is lost: %+v", x)
	}
	if x := l.Config.Team("newcomers"); len(x.Groups) != 1 || x.Groups[0] != "grp-newcomers" || x.Budget == nil || x.Budget.Action != config.ActionBlock {
		t.Errorf("an unusable policy must refuse its members: %+v", x)
	}
	w.eventually("the policy says why", func() error {
		o := w.team("contractors")
		return hasCondition(o.Status.Conditions, o.Generation, v1alpha1.ConditionReady, false, "InvalidSpec")
	})

	// Its budget is still enforced, also by an operator that has just started.
	p.spends("contractors", 101)
	l = w.decision("gw", "contractors", config.BudgetHard, config.ActionBlock)
	if l.Config.Team("contractors").MaxTier != "s" {
		t.Error("the budget brought the invalid version along")
	}
	gateways, _ := w.restarted()
	if _, err := gateways.Reconcile(w.ctx, w.request("gw")); err != nil {
		t.Fatal(err)
	}
	w.converged("gw")
	if after := w.config("gw", nil); after.Hash != l.Hash {
		t.Error("a restart changes the teams")
	}

	update(w, "contractors", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) { o.Spec.Access.AllowedDomains = nil })
	update(w, "newcomers", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) { o.Spec.Match.OIDCGroups = []string{"new"} })
	w.config("gw", func(c *config.GatewayConfig) bool {
		n := c.Team("newcomers")
		return c.Team("contractors").MaxTier == "xxl" && n.Groups[0] == "new" && n.Budget.State == config.BudgetNormal
	})
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
}

// The pods keep the last good configuration, but not its budgets: a team must not spend without limit because of a mistake elsewhere.
func TestBudgetsApplyToAnUnpublishedConfiguration(t *testing.T) {
	for _, tc := range []struct {
		reason string
		change func(*world)
	}{
		{"InvalidSpec", func(w *world) {
			update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Service.AdminPort = g.Spec.Service.Port })
		}},
		{"ConfigTooLarge", func(w *world) {
			for i := range 17 {
				k := testCard(fmt.Sprintf("big-%d", i))
				k.Spec.Content = strings.Repeat("x", 1<<16)
				w.create(&k)
			}
		}},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			w, p := newWorld(t), newPrometheus(t)
			p.spends("backend", 20)
			w.create(testTeam("backend"))
			w.quickstart(p.enforced())
			w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
			tc.change(w)
			w.status("gw", v1alpha1.ConditionDegraded, true, tc.reason)
			p.spends("backend", 105)
			w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
			w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, nil)
			p.spends("backend", 20) // and the other way round
			w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
			w.status("gw", v1alpha1.ConditionDegraded, true, tc.reason)
		})
	}
}

// A decision is longer than "normal". Where the ConfigMap has no room for it, the status says that nobody is limited.
func TestDecisionsThatDoNotFitAreReported(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	p.spends("backend", 20)
	w.create(testTeam("backend"))
	w.quickstart(p.enforced())
	const cards = 16
	content := strings.Repeat("x", 65000)
	for i := range cards {
		k := testCard(fmt.Sprintf("big-%d", i))
		k.Spec.Content = content
		w.create(&k)
	}
	w.config("gw", func(c *config.GatewayConfig) bool {
		return len(c.Cards) == cards && c.Team("backend").Budget.State == config.BudgetNormal
	})
	size := func() int {
		cm := &corev1.ConfigMap{}
		w.mustGet("gw-config", cm)
		return len(cm.Data[configKey])
	}
	const room = 5
	missing := maxConfigBytes - room - size()
	for i := 0; missing > 0; i++ {
		n := min(missing, 1<<16-len(content))
		update(w, fmt.Sprintf("big-%d", i), &v1alpha1.FactualCard{}, func(k *v1alpha1.FactualCard) { k.Spec.Content = strings.Repeat("x", len(content)+n) })
		missing -= n
	}
	w.eventually("the ConfigMap is almost full", func() error {
		if n := size(); n != maxConfigBytes-room {
			return fmt.Errorf("%d bytes", n)
		}
		return nil
	})
	const said = "the budgets are not enforced as evaluated"
	reported := func(reason string) {
		t.Helper()
		w.eventually(reason+" says so", func() error {
			g := w.gateway("gw")
			if err := hasCondition(g.Status.Conditions, g.Generation, v1alpha1.ConditionDegraded, true, reason); err != nil {
				return err
			}
			if c := apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDegraded); !strings.Contains(c.Message, said) {
				return errors.New(c.Message)
			}
			return nil
		})
	}
	p.spends("backend", 105)
	reported("ConfigTooLarge")
	gateway := func(change func(*v1alpha1.TopologyGateway)) { update(w, "gw", &v1alpha1.TopologyGateway{}, change) }
	gateway(func(g *v1alpha1.TopologyGateway) { g.Spec.Service.AdminPort = g.Spec.Service.Port })
	reported("InvalidSpec")
	if n := size(); n != maxConfigBytes-room {
		t.Errorf("%d bytes published", n)
	}
	gateway(func(g *v1alpha1.TopologyGateway) { g.Spec.Service.AdminPort = 0 })
	k := testCard("big-0")
	w.delete(&k)
	w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
}

// Errors in the part of the spec that an evaluation needs stop it. The status and the gauge of the alert say so, and nobody is released.
func TestInvalidBudgetsKeepTheDecisionsAndSaySo(t *testing.T) {
	for name, spoil := range map[string]func(*v1alpha1.TopologyGateway){
		"budgets": func(g *v1alpha1.TopologyGateway) { g.Spec.Budgets.PrometheusURL = "http://[::1" },
		"selector": func(g *v1alpha1.TopologyGateway) {
			g.Spec.TeamPolicySelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: "Like"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, p := newWorld(t), newPrometheus(t)
			p.spends("backend", 105)
			w.create(testTeam("backend"))
			w.quickstart(p.enforced())
			w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
			w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, nil)

			before := w.gateway("gw")
			update(w, "gw", &v1alpha1.TopologyGateway{}, spoil)
			w.status("gw", v1alpha1.ConditionDegraded, true, "InvalidSpec")
			if name == "budgets" {
				o := w.evaluated("backend", false, "InvalidSpec", v1alpha1.BudgetHardBlocked, nil)
				if c := apimeta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionBudgetEvaluated); !strings.Contains(c.Message, "gw: nothing is evaluated") || !strings.Contains(c.Message, "spec.budgets.prometheusURL") {
					t.Errorf("message: %s", c.Message)
				}
			} else { // such a selector selects nothing
				w.evaluated("backend", false, "NotSelected", "", nil)
			}

			// An operator that starts now knows as little, and must not release the team later, when Prometheus does not answer.
			_, r := w.restarted()
			if _, err := r.Reconcile(w.ctx, w.request("gw")); err != nil {
				t.Fatal(err)
			}
			b := r.store.get(w.request("gw").NamespacedName, before.UID)
			if b == nil || b.invalid == "" {
				t.Fatalf("no problem stored: %+v", b)
			}
			p.is("down")
			update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec = before.Spec })
			w.eventually("the cache has the valid spec again", func() error {
				if _, err := r.Reconcile(w.ctx, w.request("gw")); err != nil {
					return err
				}
				if b := r.store.get(w.request("gw").NamespacedName, before.UID); b.invalid != "" || b.problem == "" {
					return fmt.Errorf("%+v", b)
				}
				return nil
			})
			if d := r.store.get(w.request("gw").NamespacedName, before.UID).teams["backend"].published; d.State != config.BudgetHard {
				t.Errorf("released after a restart: %+v", d)
			}
			w.evaluated("backend", false, "MetricsUnavailable", v1alpha1.BudgetHardBlocked, nil)
			w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
		})
	}
}

func TestTeamStatusSaysWhyNothingIsEnforced(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	w.create(testTeam("backend"))
	ready := func(ok bool, reason string) {
		t.Helper()
		w.eventually("Ready "+reason, func() error {
			o := w.team("backend")
			return hasCondition(o.Status.Conditions, o.Generation, v1alpha1.ConditionReady, ok, reason)
		})
	}
	ready(false, "NotSelected")
	w.evaluated("backend", false, "NotSelected", "", nil)

	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.TeamPolicySelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "backend"}}
	})
	ready(true, "Accepted")
	w.evaluated("backend", false, "GatewayBudgetsDisabled", "", nil)
	if b := w.config("gw", func(c *config.GatewayConfig) bool { return len(c.Teams) == 1 }).Config.Teams[0].Budget; b != nil {
		t.Errorf("a budget that nobody evaluates: %+v", b)
	}
	edit := func(change func(*v1alpha1.TopologyGateway)) { update(w, "gw", &v1alpha1.TopologyGateway{}, change) }
	edit(p.enforced())
	w.evaluated("backend", false, "NoData", v1alpha1.BudgetMetricsUnavailable, nil) // nobody scrapes the pods yet
	p.spends("backend", 100)
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, nil)
	w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)

	released := func(c *config.GatewayConfig) bool { return len(c.Teams) == 1 && c.Teams[0].Budget == nil }
	team := func(change func(*v1alpha1.TeamPolicy)) { update(w, "backend", &v1alpha1.TeamPolicy{}, change) }
	team(func(o *v1alpha1.TeamPolicy) { o.Spec.Budget.Enabled = false })
	w.evaluated("backend", false, "BudgetDisabled", "", func(s *v1alpha1.TeamPolicyStatus) bool { return s.CurrentSpendUSD == 0 && s.LastEvaluatedAt == nil })
	w.config("gw", released)
	team(func(o *v1alpha1.TeamPolicy) { o.Spec.Budget.Enabled = true })
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetHardBlocked, nil)
	edit(func(g *v1alpha1.TopologyGateway) { g.Spec.Budgets.Enabled = false })
	w.evaluated("backend", false, "GatewayBudgetsDisabled", "", nil)
	w.config("gw", released)
	team(func(o *v1alpha1.TeamPolicy) { o.Spec.Enabled = ptr(false) })
	ready(false, "Disabled")
	w.evaluated("backend", false, "Disabled", "", nil)
	w.config("gw", func(c *config.GatewayConfig) bool { return len(c.Teams) == 0 })
	team(func(o *v1alpha1.TeamPolicy) { o.Spec.Enabled, o.Labels = ptr(true), nil })
	ready(false, "NotSelected")
}

func TestTeamStatusWithSeveralGateways(t *testing.T) {
	w, low, high := newWorld(t), newPrometheus(t), newPrometheus(t)
	low.spends("backend", 30)
	high.spends("backend", 90)
	w.create(testTeam("backend"))
	w.quickstart(low.enforced())
	other := testGateway("main")
	other.Name = "other"
	high.enforced()(other)
	w.create(other)
	o := w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetSoftDegraded, func(s *v1alpha1.TeamPolicyStatus) bool { return s.CurrentSpendUSD == 90 })
	if c := apimeta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionBudgetEvaluated); !strings.Contains(c.Message, "gateway other") {
		t.Errorf("message: %s", c.Message)
	}
	// Each gateway enforces its own number.
	w.decision("gw", "backend", config.BudgetNormal, config.ActionNone)
	w.decision("other", "backend", config.BudgetSoft, config.ActionDowngrade)
	// One of them without metrics is worth a warning, also when it is not the one that is shown.
	low.is("down")
	o = w.evaluated("backend", false, "MetricsUnavailable", v1alpha1.BudgetSoftDegraded, nil)
	if c := apimeta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionBudgetEvaluated); !strings.HasPrefix(c.Message, "gw: ") {
		t.Errorf("message: %s", c.Message)
	}
	w.delete(other)
	w.evaluated("backend", false, "MetricsUnavailable", v1alpha1.BudgetNormal, func(s *v1alpha1.TeamPolicyStatus) bool { return s.CurrentSpendUSD == 30 })
}

func TestTokenForPrometheus(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	const value = "tok-prometheus-late-2f6e"
	p.token = value
	p.spends("backend", 85)
	w.create(testTeam("backend"))
	w.quickstart(p.enforced(func(b *v1alpha1.GatewayBudgets) {
		b.AuthSecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "prometheus", Key: "token"}
		b.EvaluationIntervalSeconds, b.UseRecordingRule = 3600, true // nothing happens here by waiting
	}))
	o := w.evaluated("backend", false, "MetricsUnavailable", v1alpha1.BudgetMetricsUnavailable, nil)
	if c := apimeta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionBudgetEvaluated); !strings.Contains(c.Message, `Secret "prometheus" not found`) {
		t.Errorf("message: %s", c.Message)
	}
	if p.count() > 0 {
		t.Error("asked without the token")
	}
	w.secret("prometheus", value+"\n")
	w.evaluated("backend", true, "Evaluated", v1alpha1.BudgetSoftDegraded, nil)
	p.set(func() {
		if q := p.last; !strings.Contains(q.Get("query"), "topology_gateway_team_cost_usd_1h{") || q.Get("time") == "" {
			t.Errorf("not the recording rule: %v", q)
		}
	})
	w.noLeak(value)
}

// The sample of this release, from the manifests to the file that the data plane loads.
func TestEnterpriseSample(t *testing.T) {
	w, p := newWorld(t), newPrometheus(t)
	p.spends("backend-team", 45)
	raw, err := os.ReadFile("../../config/samples/03-enterprise-sso-teams-budgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const url = "http://prometheus-operated.monitoring.svc:9090"
	if !strings.Contains(string(raw), url) {
		t.Fatal("the sample names another Prometheus")
	}
	for dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.Replace(string(raw), url, p.URL, 1)), 4096); ; {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			break
		}
		if len(u.Object) > 0 {
			w.create(u)
		}
	}
	w.decision("enterprise", "backend-team", config.BudgetSoft, config.ActionDowngrade)
	w.status("enterprise", v1alpha1.ConditionDegraded, false, "")
	dir := w.mount(w.deployment("enterprise"))
	l, err := config.Load(filepath.Join(dir, "gateway.yaml"), filepath.Join(dir, "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	c := l.Config
	if o := c.Auth.OIDC; !c.Auth.Required || o == nil || o.IssuerURL != "https://idp.example.com/realms/corp" || o.Audience != "topology-gateway" || o.AllowAPIKeyFallback || o.ClockSkewSeconds != 30 {
		t.Errorf("auth: %+v", c.Auth)
	}
	if names := joined(c.Teams, func(t *config.Team) string { return t.Name }); names != "platform-team,backend-team,everybody" {
		t.Errorf("teams by priority: %s", names)
	}
	if a, o := c.Backend("anthropic-frontier"), c.Backend("openai-base"); a.Protocol != config.ProtocolAnthropic || o.Protocol != "" || a.Models.Messages == "" || len(l.Tokens) != 2 {
		t.Errorf("backends: %+v %+v", a, o)
	}
	if !c.Endpoints.Responses || !c.Endpoints.Messages || c.Metrics.IncludeUserLabel {
		t.Errorf("endpoints: %+v, metrics %+v", c.Endpoints, c.Metrics)
	}

	// The real data plane starts with it, tells who issues the tokens, and lets nobody in without one.
	s, err := gateway.New(gateway.Options{ConfigPath: filepath.Join(dir, "gateway.yaml"), SecretsDir: filepath.Join(dir, "secrets"), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		h                  http.Handler
		method, path, want string
		status             int
	}{
		{s.DataHandler(), http.MethodGet, "/.well-known/topology-auth", "https://idp.example.com/realms/corp", http.StatusOK},
		{s.DataHandler(), http.MethodPost, "/v1/messages", "", http.StatusUnauthorized},
		{s.AdminHandler(), http.MethodGet, "/api/v1/teams", `"backend-team"`, http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		x.h.ServeHTTP(rec, httptest.NewRequest(x.method, x.path, strings.NewReader("{}")))
		if rec.Code != x.status || !strings.Contains(rec.Body.String(), x.want) {
			t.Errorf("%s: %d %s", x.path, rec.Code, rec.Body)
		}
	}
}

// Several broken objects of a kind must not change places in the status: each change would be a write, and the next reconciliation.
func TestIssuesKeepTheirOrder(t *testing.T) {
	w := newWorld(t)
	for i := range 4 {
		d, k := testDomain(fmt.Sprintf("d%d", i), ""), testCard(fmt.Sprintf("k%d", i))
		d.Spec.Description, k.Spec.Scope.Domains = " ", []string{"Not a name"}
		w.create(&d, &k, testTeam(fmt.Sprintf("t%d", i), func(s *v1alpha1.TeamPolicySpec) { s.Match.OIDCGroups = []string{" "} }))
	}
	w.quickstart()
	w.available("gw")
	w.status("gw", v1alpha1.ConditionDegraded, true, "DomainInvalid")
	w.converged("gw")
	c := apimeta.FindStatusCondition(w.gateway("gw").Status.Conditions, v1alpha1.ConditionDegraded)
	at := -1
	for _, name := range []string{"d0", "d1", "d2", "d3", "k0", "k1", "k2", "k3", "t0", "t1"} { // it lists ten
		i := strings.Index(c.Message, `"`+name+`"`)
		if i <= at {
			t.Fatalf("%s is not in its place: %s", name, c.Message)
		}
		at = i
	}
}
