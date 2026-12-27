package webhook

import (
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

func TestTeamPolicy(t *testing.T) {
	const mutate, validate = "/mutate-topology-theunixroot-dev-v1alpha1-teampolicy", "/validate-topology-theunixroot-dev-v1alpha1-teampolicy"
	h := mux(t)
	team := object(&v1alpha1.TeamPolicy{})
	team.Spec = v1alpha1.TeamPolicySpec{Match: v1alpha1.TeamMatch{OIDCGroups: []string{"eng"}}, Budget: &v1alpha1.TeamBudget{Enabled: true, LimitUSD: 50}}
	if r := review(t, h, mutate, nil, team); !r.Allowed || !strings.Contains(string(r.Patch), `"path":"/spec/priority"`) || !strings.Contains(string(r.Patch), "softThresholdPct") {
		t.Errorf("allowed=%v patch=%s", r.Allowed, r.Patch)
	}
	teamHook.fill(team)
	if r := review(t, h, validate, nil, team); !r.Allowed || len(r.Warnings) > 0 {
		t.Errorf("%+v", r)
	}
	bad := team.DeepCopy()
	bad.Spec.Access.AllowedDomains, bad.Spec.Budget.HardThresholdPct = []string{"Not a name"}, 10
	r := review(t, h, validate, team, bad)
	if r.Allowed || !strings.Contains(r.Result.Message, "spec.access.allowedDomains[0]") || !strings.Contains(r.Result.Message, "spec.budget.hardThresholdPct") {
		t.Errorf("%+v", r)
	}
	relabelled := bad.DeepCopy()
	relabelled.Labels = map[string]string{"gateway": "prod"}
	if r := review(t, h, validate, bad, relabelled); !r.Allowed {
		t.Errorf("metadata of an old invalid policy cannot be changed: %+v", r.Result)
	}
}

func TestIdentityProviderWarnings(t *testing.T) {
	h := mux(t)
	g := object(&v1alpha1.TopologyGateway{})
	g.Spec.Backends = []v1alpha1.GatewayBackendRef{{Name: "b"}}
	g.Spec.GatewayAuth.OIDC = &v1alpha1.OIDCAuth{Enabled: true, IssuerURL: "http://idp.example.com", Audience: "gw"}
	gatewayHook.fill(g)
	if r := review(t, h, "/validate-topology-theunixroot-dev-v1alpha1-topologygateway", nil, g); !r.Allowed || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "plain http") {
		t.Errorf("%+v", r)
	}
	g.Spec.GatewayAuth.OIDC.AllowedAlgorithms = []v1alpha1.JWTAlgorithm{"HS256"}
	if r := review(t, h, "/validate-topology-theunixroot-dev-v1alpha1-topologygateway", nil, g); r.Allowed {
		t.Error("a symmetric algorithm passes")
	}
}
