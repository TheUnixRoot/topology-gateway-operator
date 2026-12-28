package validation

import (
	"math"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

func TestTeamPolicy(t *testing.T) {
	type P = v1alpha1.TeamPolicy
	run(t, func() *P {
		return &P{Spec: v1alpha1.TeamPolicySpec{Match: v1alpha1.TeamMatch{OIDCGroups: []string{"eng"}},
			Budget: &v1alpha1.TeamBudget{Enabled: true, LimitUSD: 50}}}
	}, DefaultTeamPolicy, TeamPolicy, []tc[P]{
		{"nobody", func(t *P) { t.Spec.Match = v1alpha1.TeamMatch{} }, "spec.match"},
		{"default", func(t *P) { t.Spec.Match = v1alpha1.TeamMatch{Default: true} }, ""},
		{"subjects", func(t *P) { t.Spec.Match = v1alpha1.TeamMatch{OIDCSubjects: []string{"1234"}} }, ""},
		{"blank claims", func(t *P) {
			t.Spec.Match = v1alpha1.TeamMatch{OIDCGroups: []string{"a", " "}, OIDCSubjects: []string{"\t"}}
		}, "spec.match.oidcGroups[1] spec.match.oidcSubjects[0]"},
		{"priority", func(t *P) { t.Spec.Priority = p(int32(-1)) }, "spec.priority"},
		{"access", func(t *P) {
			t.Spec.Access = v1alpha1.TeamAccess{MaxTier: "xs", AllowedDomains: []string{"a", "Not a name"}, AllowedEndpoints: []v1alpha1.TeamEndpoint{"chat", "admin"}, MaxReqCostUSD: p(-1.0)}
		}, "spec.access.maxTier spec.access.allowedDomains[1] spec.access.allowedEndpoints[1] spec.access.maxReqCostUSD"},
		{"cost NaN", func(t *P) { t.Spec.Access.MaxReqCostUSD = p(math.NaN()) }, "spec.access.maxReqCostUSD"},
		{"free requests only", func(t *P) { t.Spec.Access.MaxReqCostUSD = p(0.0) }, ""},
		{"no budget", func(t *P) { t.Spec.Budget = nil }, ""},
		{"no limit", func(t *P) { t.Spec.Budget.LimitUSD = 0 }, "spec.budget.limitUSD"},
		{"no limit needed", func(t *P) { t.Spec.Budget.Enabled, t.Spec.Budget.LimitUSD = false, 0 }, ""},
		{"window", func(t *P) { t.Spec.Budget.Window = "1h] or vector(0)" }, "spec.budget.window"},
		{"thresholds", func(t *P) { t.Spec.Budget.SoftThresholdPct, t.Spec.Budget.HardThresholdPct = 100, 1001 }, "spec.budget.softThresholdPct spec.budget.hardThresholdPct"},
		{"hard below soft", func(t *P) { t.Spec.Budget.HardThresholdPct = 79 }, "spec.budget.hardThresholdPct"},
		{"hard equals soft", func(t *P) { t.Spec.Budget.HardThresholdPct = 80 }, ""},
		{"actions", func(t *P) {
			t.Spec.Budget.SoftAction, t.Spec.Budget.HardAction, t.Spec.Budget.SoftMaxTier = "block-429", "alert-only", "q"
		}, "spec.budget.softAction spec.budget.hardAction spec.budget.softMaxTier"},
	})
}

func TestIdentityProviderAndBudgets(t *testing.T) {
	type G = v1alpha1.TopologyGateway
	oidc := func(change func(*G, *v1alpha1.OIDCAuth)) func(*G) {
		return func(g *G) {
			g.Spec.GatewayAuth.OIDC = &v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "https://idp.example.com/realms/corp", Audience: "gw"}
			DefaultTopologyGateway(g)
			change(g, g.Spec.GatewayAuth.OIDC)
		}
	}
	budgets := func(change func(*v1alpha1.GatewayBudgets)) func(*G) {
		return func(g *G) {
			g.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true, PrometheusURL: "http://prometheus:9090/prefix"}
			DefaultTopologyGateway(g)
			change(g.Spec.Budgets)
		}
	}
	keys := &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "k"}
	run(t, gateway, DefaultTopologyGateway, TopologyGateway, []tc[G]{
		{"oidc", oidc(func(*G, *v1alpha1.OIDCAuth) {}), ""},
		{"issuer and audience", oidc(func(_ *G, o *v1alpha1.OIDCAuth) { o.IssuerURL, o.Audience = "", " " }), "spec.gatewayAuth.oidc.issuerURL spec.gatewayAuth.oidc.audience"},
		{"disabled needs neither", oidc(func(_ *G, o *v1alpha1.OIDCAuth) { o.Enabled, o.IssuerURL, o.Audience = false, "", "" }), ""},
		{"credentials in the URLs", oidc(func(_ *G, o *v1alpha1.OIDCAuth) {
			o.IssuerURL, o.JWKSURL = "https://a:hunter2@idp", "https://a:hunter2@idp/keys"
		}), "spec.gatewayAuth.oidc.issuerURL spec.gatewayAuth.oidc.jwksURL"},
		{"issuer with a query", oidc(func(_ *G, o *v1alpha1.OIDCAuth) { o.IssuerURL = "https://idp?x=hunter2" }), "spec.gatewayAuth.oidc.issuerURL"},
		{"keys with a query", oidc(func(_ *G, o *v1alpha1.OIDCAuth) { o.JWKSURL = "https://idp/keys?p=policy" }), ""},
		{"symmetric and none", oidc(func(_ *G, o *v1alpha1.OIDCAuth) {
			o.AllowedAlgorithms = []v1alpha1.JWTAlgorithm{"RS256", "HS256", "none"}
		}), "spec.gatewayAuth.oidc.allowedAlgorithms[1] spec.gatewayAuth.oidc.allowedAlgorithms[2]"},
		{"times", oidc(func(_ *G, o *v1alpha1.OIDCAuth) { o.JWKSRefreshSeconds, o.ClockSkewSeconds = 1, p(int32(301)) }), "spec.gatewayAuth.oidc.jwksRefreshSeconds spec.gatewayAuth.oidc.clockSkewSeconds"},
		{"fallback without keys", oidc(func(_ *G, o *v1alpha1.OIDCAuth) { o.AllowAPIKeyFallback = true }), "spec.gatewayAuth.apiKeySecretRef"},
		{"fallback", oidc(func(g *G, o *v1alpha1.OIDCAuth) {
			o.AllowAPIKeyFallback, g.Spec.GatewayAuth.APIKeySecretRef = true, keys
		}), ""},
		{"store without keys", oidc(func(g *G, _ *v1alpha1.OIDCAuth) {
			g.Spec.Endpoints.Batch.Enabled, g.Spec.Endpoints.Batch.Offpeak.Enabled = true, true
		}), "spec.gatewayAuth.apiKeySecretRef"},
		{"both kinds without keys", oidc(func(g *G, _ *v1alpha1.OIDCAuth) { g.Spec.GatewayAuth.Enabled = true }), ""},
		{"budgets", budgets(func(*v1alpha1.GatewayBudgets) {}), ""},
		{"no URL", budgets(func(b *v1alpha1.GatewayBudgets) { b.PrometheusURL = "" }), "spec.budgets.prometheusURL"},
		{"disabled needs no URL", budgets(func(b *v1alpha1.GatewayBudgets) { b.Enabled, b.PrometheusURL = false, "" }), ""},
		{"URL with credentials", budgets(func(b *v1alpha1.GatewayBudgets) { b.PrometheusURL = "http://a:hunter2@x" }), "spec.budgets.prometheusURL"},
		{"file URL", budgets(func(b *v1alpha1.GatewayBudgets) { b.PrometheusURL = "file:///etc/hunter2" }), "spec.budgets.prometheusURL"},
		{"the rest", budgets(func(b *v1alpha1.GatewayBudgets) {
			b.EvaluationIntervalSeconds, b.OnMetricsUnavailable, b.AuthSecretRef = 1, "panic", &v1alpha1.OptionalSecretKeyRef{Name: "x"}
		}), "spec.budgets.evaluationIntervalSeconds spec.budgets.onMetricsUnavailable spec.budgets.authSecretRef.key"},
		{"team selector", func(g *G) {
			g.Spec.TeamPolicySelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Near"}}}
		}, "spec.teamPolicySelector.matchExpressions[0].operator"},
	})

	for name, c := range map[string]struct {
		change func(*G, *v1alpha1.OIDCAuth)
		want   string // part of the only warning, "" = none
	}{
		"nothing to say":   {func(*G, *v1alpha1.OIDCAuth) {}, ""},
		"plain http":       {func(_ *G, o *v1alpha1.OIDCAuth) { o.IssuerURL = "http://idp" }, "plain http"},
		"keys without use": {func(g *G, _ *v1alpha1.OIDCAuth) { g.Spec.GatewayAuth.APIKeySecretRef = keys }, "allowAPIKeyFallback"},
		"open Service":     {func(g *G, _ *v1alpha1.OIDCAuth) { g.Spec.Service.Type = "LoadBalancer" }, "adminAPI"},
		"issuer out of reach": {func(g *G, _ *v1alpha1.OIDCAuth) {
			g.Spec.NetworkPolicy = v1alpha1.GatewayNetworkPolicy{Enabled: true, AllowExternalEgress: p(false)}
		}, `"idp.example.com"`},
		"token over http": {func(g *G, _ *v1alpha1.OIDCAuth) {
			g.Spec.Budgets = &v1alpha1.GatewayBudgets{Enabled: true, PrometheusURL: "http://x", AuthSecretRef: keys}
		}, "the token travels unencrypted"},
	} {
		g := gateway()
		oidc(c.change)(g)
		w := TopologyGatewayWarnings(g)
		if (c.want == "" && len(w) > 0) || (c.want != "" && (len(w) != 1 || !strings.Contains(w[0], c.want))) {
			t.Errorf("%s: %q, want %q", name, w, c.want)
		}
	}
}

func TestUnreachableIssuer(t *testing.T) {
	g := gateway()
	if UnreachableIssuer(g) != "" {
		t.Error("no identity provider")
	}
	o := &v1alpha1.OIDCAuth{Enabled: true}
	g.Spec.GatewayAuth.OIDC = o
	g.Spec.NetworkPolicy = v1alpha1.GatewayNetworkPolicy{Enabled: true, AllowExternalEgress: p(false)}
	for _, tc := range []struct{ issuer, keys, want string }{
		{"https://idp.example.com/x", "", "idp.example.com"},
		{"https://idp.example.com/x", "http://dex.auth.svc:5556/keys", ""},
		{"http://dex:5556", "", ""},
		{"http://dex.auth.svc.cluster.local./x", "", ""},
		{"http://dex.auth.svc", "https://keys.example.com:8443", "keys.example.com"},
		{"https://svc.example.com", "", "svc.example.com"},
		{"http://%zz", "", ""},
	} {
		o.IssuerURL, o.JWKSURL = tc.issuer, tc.keys
		if got := UnreachableIssuer(g); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
	o.IssuerURL, o.JWKSURL, g.Spec.NetworkPolicy.AllowExternalEgress = "https://idp.example.com", "", p(true)
	if UnreachableIssuer(g) != "" {
		t.Error("external egress is open")
	}
}

func TestAnthropicBackend(t *testing.T) {
	b := &v1alpha1.InferenceBackend{Spec: v1alpha1.InferenceBackendSpec{BaseURL: "https://x/v1", Protocol: "anthropic", Auth: v1alpha1.BackendAuth{Mode: "passthrough"},
		Capabilities: []v1alpha1.Capability{"messages", "vision"}, Models: v1alpha1.BackendModels{Messages: "m"}}}
	DefaultInferenceBackend(b)
	if errs, w := InferenceBackend(b), InferenceBackendWarnings(b); len(errs)+len(w) > 0 {
		t.Errorf("%v %v", errs, w)
	}
	b.Spec.Capabilities = append(b.Spec.Capabilities, "chat")
	if errs := InferenceBackend(b); len(errs) != 1 || errs[0].Field != "spec.capabilities[2]" {
		t.Errorf("chat on an anthropic backend: %v", errs)
	}
	b.Spec.Protocol = "grpc"
	if errs := InferenceBackend(b); len(errs) != 1 || errs[0].Field != "spec.protocol" {
		t.Errorf("unknown protocol: %v", errs)
	}
}
