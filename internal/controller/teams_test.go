package controller

import (
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/budget"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func withOIDC(g *v1alpha1.TopologyGateway) *v1alpha1.OIDCAuth {
	g.Spec.GatewayAuth.OIDC = &v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp.example.com/realms/corp", Audience: "gw"}
	return g.Spec.GatewayAuth.OIDC
}

func TestRenderTeams(t *testing.T) {
	type S = v1alpha1.TeamPolicySpec
	team := func(name string, change ...func(*S)) v1alpha1.TeamPolicy { return *testTeam(name, change...) }
	prices := func(in *Inputs) {
		in.Gateway.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true, PrometheusURL: "http://p"}
	}
	hard := config.TeamBudget{State: config.BudgetHard, Action: config.ActionBlock, Window: "24h", LimitUSD: 100, SpendUSD: 105, UtilizationPct: 105}
	wrong := func(s *S) { s.Access.AllowedDomains = []string{"Not a name"} }
	for _, tc := range []struct {
		name          string
		setup         func(*Inputs)
		teams, issues string
		check         func(*testing.T, *config.GatewayConfig)
	}{
		{"sorted by priority and name", func(in *Inputs) {
			in.Teams = []v1alpha1.TeamPolicy{team("c"), team("b"), team("a", func(s *S) { s.Priority = ptr(int32(500)) }), team("z", func(s *S) { s.Priority = ptr(int32(0)) })}
		}, "z,b,c,a", "", func(t *testing.T, c *config.GatewayConfig) {
			if c.Teams[1].Priority != 100 || c.Teams[1].Budget != nil {
				t.Errorf("defaults, and no budget without spec.budgets: %+v", c.Teams[1])
			}
		}},
		{"selector and enabled", func(in *Inputs) {
			in.Teams = []v1alpha1.TeamPolicy{team("a"), team("b"), team("c", func(s *S) { s.Enabled = ptr(false) })}
			in.Gateway.Spec.TeamPolicySelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: "In", Values: []string{"b", "c"}}}}
		}, "b", "", nil},
		{"every field", func(in *Inputs) {
			in.Domains = []v1alpha1.Domain{testDomain("billing", "")}
			in.Teams = []v1alpha1.TeamPolicy{team("a", func(s *S) {
				s.Match.OIDCSubjects, s.Match.Default = []string{"sub"}, true
				s.Access = v1alpha1.TeamAccess{MaxTier: "xl", AllowedDomains: []string{"billing"}, AllowedEndpoints: []v1alpha1.TeamEndpoint{"messages"}, MaxReqCostUSD: ptr(0.0)}
			})}
		}, "a", "", func(t *testing.T, c *config.GatewayConfig) {
			x := c.Teams[0]
			if x.Groups[0] != "grp-a" || x.Subjects[0] != "sub" || !x.Default || x.MaxTier != "xl" || x.AllowedDomains[0] != "billing" ||
				x.AllowedEndpoints[0] != "messages" || x.MaxReqCostUSD == nil || *x.MaxReqCostUSD != 0 {
				t.Errorf("%+v", x)
			}
		}},
		{"a domain that is not there", func(in *Inputs) {
			in.Gateway.Spec.Routing.DefaultDomain = "general"
			in.Teams = []v1alpha1.TeamPolicy{team("a", func(s *S) { s.Access.AllowedDomains = []string{"general", "typo"} })}
		}, "a", "TeamDomainNotFound", nil},
		{"decision of the budget controller", func(in *Inputs) {
			prices(in)
			in.Teams, in.Budgets = []v1alpha1.TeamPolicy{team("a"), team("free", func(s *S) { s.Budget = nil })}, map[string]config.TeamBudget{"a": hard, "gone": hard}
			in.LastTeams = []config.Team{{Name: "a", Budget: &config.TeamBudget{State: config.BudgetNormal, Window: "24h"}}}
		}, "a,free", "", func(t *testing.T, c *config.GatewayConfig) {
			if *c.Team("a").Budget != hard || c.Team("free").Budget != nil {
				t.Errorf("%+v", c.Teams)
			}
		}},
		{"published decision before the first evaluation", func(in *Inputs) {
			prices(in)
			in.Teams, in.LastTeams = []v1alpha1.TeamPolicy{team("a")}, []config.Team{{Name: "a", Budget: &hard}}
		}, "a", "", func(t *testing.T, c *config.GatewayConfig) {
			if *c.Teams[0].Budget != hard {
				t.Errorf("%+v", c.Teams[0].Budget)
			}
		}},
		{"nothing is known yet", func(in *Inputs) {
			prices(in)
			in.Gateway.Spec.Budgets.OnMetricsUnavailable = v1alpha1.MetricsDegradeToLocal
			in.Teams = []v1alpha1.TeamPolicy{team("a")}
		}, "a", "", func(t *testing.T, c *config.GatewayConfig) {
			if b := c.Teams[0].Budget; b.State != config.BudgetUnavailable || b.Action != config.ActionNone || b.LimitUSD != 100 {
				t.Errorf("%+v", b)
			}
		}},
		{"metrics unavailable", func(in *Inputs) {
			prices(in)
			in.Teams, in.BudgetProblem = []v1alpha1.TeamPolicy{team("a")}, "Prometheus: the server answers with status 503"
		}, "a", "BudgetMetricsUnavailable", nil},
		{"invalid from the start", func(in *Inputs) {
			in.Teams = []v1alpha1.TeamPolicy{team("a", wrong, func(s *S) { s.Match.OIDCGroups = []string{"", "g", " "} })}
		}, "a", "TeamPolicyInvalid", func(t *testing.T, c *config.GatewayConfig) {
			if x := c.Teams[0]; len(x.Groups) != 1 || x.Groups[0] != "g" || x.Budget.Action != config.ActionBlock || len(x.AllowedDomains) > 0 {
				t.Errorf("%+v", x)
			}
		}},
		{"a refused team stays refused", func(in *Inputs) {
			prices(in)
			in.Teams = []v1alpha1.TeamPolicy{team("a", wrong)}
			in.LastTeams = []config.Team{blockedTeam(checkTeam(testTeam("a", wrong)).TeamPolicy)}
			in.Budgets = map[string]config.TeamBudget{"a": {State: config.BudgetNormal, Window: "24h"}}
		}, "a", "TeamPolicyInvalid", func(t *testing.T, c *config.GatewayConfig) {
			if c.Teams[0].Budget.Action != config.ActionBlock {
				t.Errorf("a good budget opens a policy that nobody can use: %+v", c.Teams[0])
			}
		}},
		{"invalid later", func(in *Inputs) {
			in.Teams, in.LastTeams = []v1alpha1.TeamPolicy{team("a", wrong)}, []config.Team{{Name: "a", Priority: 7, Groups: []string{"old"}, MaxTier: "s", Budget: &hard}}
		}, "a", "TeamPolicyInvalid", func(t *testing.T, c *config.GatewayConfig) {
			if x := c.Teams[0]; x.Priority != 7 || x.Groups[0] != "old" || x.MaxTier != "s" || x.Budget != nil {
				t.Errorf("want the last version without the budget, which the gateway does not enforce any more: %+v", x)
			}
		}},
		{"invalid budget later", func(in *Inputs) {
			prices(in)
			in.Teams, in.LastTeams = []v1alpha1.TeamPolicy{team("a", func(s *S) { s.Budget.LimitUSD = -1 })}, []config.Team{{Name: "a", Groups: []string{"g"}, Budget: &hard}}
		}, "a", "TeamPolicyInvalid", func(t *testing.T, c *config.GatewayConfig) {
			if *c.Teams[0].Budget != hard {
				t.Errorf("%+v", c.Teams[0].Budget)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inputs(testGateway("b"), testBackend("b"))
			tc.setup(&in)
			out := Render(in)
			raw, err := config.Marshal(&out.Config)
			if err != nil {
				t.Fatal(err)
			}
			l, err := config.LoadBytes(raw, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := joined(l.Config.Teams, func(x *config.Team) string { return x.Name }); got != tc.teams {
				t.Errorf("teams = %q, want %q", got, tc.teams)
			}
			if got := reasons(out.OtherIssues); got != tc.issues {
				t.Errorf("issues = %q, want %q", got, tc.issues)
			}
			if tc.check != nil {
				tc.check(t, l.Config)
			}
			// On top of its own result, like the next reconciliation.
			in.LastTeams = out.Config.Teams
			again := Render(in)
			if raw2, _ := config.Marshal(&again.Config); string(raw2) != string(raw) {
				t.Errorf("not stable:\n%s\n%s", raw, raw2)
			}
		})
	}
}

func TestRenderIdentity(t *testing.T) {
	missing := func(v1alpha1.SecretKeyRef) string { return "Secret not found" }
	keys := &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "k"}
	for _, tc := range []struct {
		name     string
		setup    func(*Inputs)
		required bool
		issues   string
		message  string
	}{
		{"open", func(*Inputs) {}, false, "", ""},
		{"disabled", func(in *Inputs) { withOIDC(in.Gateway).Enabled = false }, false, "", ""},
		{"oidc alone", func(in *Inputs) { withOIDC(in.Gateway) }, true, "", ""},
		{"oidc in place of the keys", func(in *Inputs) { withOIDC(in.Gateway); in.Gateway.Spec.GatewayAuth.Enabled = true }, true, "", ""},
		{"keys without a Secret", func(in *Inputs) { in.Gateway.Spec.GatewayAuth.Enabled = true }, true, "GatewayKeysMissing", "every request is refused"},
		{"fallback without its Secret", func(in *Inputs) {
			withOIDC(in.Gateway).AllowAPIKeyFallback = true
			in.Gateway.Spec.GatewayAuth.APIKeySecretRef, in.Backends["b"].Spec.Auth = keys, v1alpha1.BackendAuth{Mode: v1alpha1.AuthModeNone}
			in.SecretProblem = missing
		}, true, "GatewayKeysMissing", "only tokens of the identity provider"},
		{"identity provider out of reach", func(in *Inputs) {
			withOIDC(in.Gateway)
			in.Gateway.Spec.NetworkPolicy = v1alpha1.GatewayNetworkPolicy{Enabled: true, AllowExternalEgress: ptr(false)}
		}, true, "IssuerOutsideTheCluster", "idp.example.com"},
	} {
		in := inputs(testGateway("b"), testBackend("b"))
		tc.setup(&in)
		out := Render(in)
		raw, err := config.Marshal(&out.Config)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if out.Config.Auth.Required != tc.required || reasons(out.OtherIssues) != tc.issues || !strings.Contains(joinIssues(out.OtherIssues), tc.message) {
			t.Errorf("%s: %+v %+v", tc.name, out.Config.Auth, out.OtherIssues)
		}
		if on := oidcEnabled(in.Gateway); on != strings.Contains(string(raw), "issuerURL: https://idp.example.com/realms/corp") {
			t.Errorf("%s: %s", tc.name, raw)
		}
	}
}

// What a gateway without the new fields publishes is what the release before published.
func TestNewFieldsStayOutUntilUsed(t *testing.T) {
	out := Render(inputs(testGateway("b"), testBackend("b")))
	raw, err := config.Marshal(&out.Config)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"oidc", "teams", "protocol", "includeUserLabel"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("%q in\n%s", s, raw)
		}
	}
	native := testBackend("b", v1alpha1.CapabilityMessages)
	native.Spec.Protocol, native.Spec.Models = v1alpha1.ProtocolAnthropic, v1alpha1.BackendModels{Messages: "m"}
	in := inputs(testGateway("b"), native)
	in.Gateway.Spec.Metrics.IncludeUserLabel, in.Gateway.Spec.Endpoints.Responses, in.Gateway.Spec.Endpoints.Messages = true, ptr(false), ptr(true)
	c := Render(in).Config
	if len(c.Backends) != 1 || c.Backends[0].Protocol != config.ProtocolAnthropic || c.Backends[0].Models.Messages != "m" || !c.Metrics.IncludeUserLabel ||
		c.Endpoints.Responses || !c.Endpoints.Messages {
		t.Errorf("%+v", c)
	}
}

func TestSecretFilesOfTheIdentityProvider(t *testing.T) {
	g := testGateway("b")
	withOIDC(g)
	g.Spec.GatewayAuth.APIKeySecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "k"}
	g.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true, AuthSecretRef: &v1alpha1.OptionalSecretKeyRef{Name: "prometheus", Key: "k"}}
	in := inputs(g, testBackend("b"))
	names := func(l []secretFile) string { return joined(l, func(f *secretFile) string { return f.File }) }
	if got := names(secretFiles(g, in.Backends)); got != "_gateway-api-keys,b" {
		t.Errorf("files = %s", got)
	}
	g.Spec.GatewayAuth.OIDC.Enabled = false
	if got := names(secretFiles(g, in.Backends)); got != "b" {
		t.Errorf("files = %s", got)
	}
}

// 10 of 100 USD in a day and 300 of 3000 in a month are both 10 %. Between the two there is no evaluation of the new budget.
func TestStatusHasTheNumbersOfTheNewBudget(t *testing.T) {
	gw := testGateway("b")
	gw.Namespace, gw.UID, gw.Spec.Budgets = "ns", "u", &v1alpha1.GatewayBudgets{Enabled: true}
	o, store := testTeam("a"), &budgetStore{}
	o.Namespace = "ns"
	evaluated := func(usd float64) {
		b := checkTeam(o).budget()
		d := budget.Decide(b, usd)
		store.put(client.ObjectKeyFromObject(gw), &gatewayBudgets{gateway: gw.UID, teams: map[string]evaluation{"a": {spec: *b, now: d, published: d, at: time.Now()}}})
	}
	report := func(want float64) {
		t.Helper()
		budgetStatus(o, checkTeam(o), []*v1alpha1.TopologyGateway{gw}, "", store)
		o.Status.ObservedGeneration = o.Generation
		if o.Status.CurrentSpendUSD != want || o.Status.UtilizationPct != 10 {
			t.Errorf("generation %d: %+v, want %v USD", o.Generation, o.Status, want)
		}
	}
	o.Generation = 1
	evaluated(10)
	report(10)
	o.Generation, o.Spec.Budget.Window, o.Spec.Budget.LimitUSD = 2, "30d", 3000
	report(10) // not evaluated yet
	evaluated(300)
	report(300)
	evaluated(300.5) // no news
	report(300)
}

// The alert TopologyGatewayBudgetsNotEvaluated watches this gauge.
func TestGaugeCountsGatewaysWithoutAnEvaluation(t *testing.T) {
	value := func() float64 {
		l, err := metrics.Registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l {
			if f.GetName() == "topology_operator_budgets_unavailable" {
				return f.GetMetric()[0].GetGauge().GetValue()
			}
		}
		t.Fatal("no gauge")
		return 0
	}
	s := &budgetStore{}
	for i, tc := range []struct {
		b    *gatewayBudgets
		want float64
	}{{&gatewayBudgets{}, 0}, {&gatewayBudgets{problem: "Prometheus is away"}, 1}, {&gatewayBudgets{invalid: "spec.budgets is wrong"}, 2}, {nil, 2}} {
		s.put(types.NamespacedName{Name: strconv.Itoa(i)}, tc.b)
		if got := value(); got != tc.want {
			t.Errorf("%d: %v, want %v", i, got, tc.want)
		}
	}
}
