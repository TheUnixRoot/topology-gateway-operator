package controller

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/budget"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

// checkedTeam is a TeamPolicy with its defaults filled, and what is wrong with it.
type checkedTeam struct {
	*v1alpha1.TeamPolicy
	errs field.ErrorList
}

func checkTeam(t *v1alpha1.TeamPolicy) checkedTeam {
	t = t.DeepCopy()
	validation.DefaultTeamPolicy(t)
	return checkedTeam{t, validation.TeamPolicy(t)}
}

// selectTeams returns the policies that apply to a gateway. Disabled ones do not.
func selectTeams(gw *v1alpha1.TopologyGateway, policies []v1alpha1.TeamPolicy) (l []checkedTeam) {
	for i := range policies {
		if t := &policies[i]; enabled(t.Spec.Enabled) && selects(gw.Spec.TeamPolicySelector, t.Labels) {
			l = append(l, checkTeam(t))
		}
	}
	return l
}

func budgetsEnabled(gw *v1alpha1.TopologyGateway) bool {
	return gw.Spec.Budgets != nil && gw.Spec.Budgets.Enabled
}

// budget returns the budget to evaluate, or nil. An error in another part of the policy does not suspend it.
func (t checkedTeam) budget() *v1alpha1.TeamBudget {
	b := t.Spec.Budget
	if b == nil || !b.Enabled || slices.ContainsFunc(t.errs, func(e *field.Error) bool { return strings.HasPrefix(e.Field, "spec.budget") }) {
		return nil
	}
	return b
}

func teamConfig(t *v1alpha1.TeamPolicy) config.Team {
	s := &t.Spec
	return config.Team{Name: t.Name, Priority: int(*s.Priority), Groups: s.Match.OIDCGroups, Subjects: s.Match.OIDCSubjects, Default: s.Match.Default,
		MaxTier: string(s.Access.MaxTier), AllowedDomains: s.Access.AllowedDomains, AllowedEndpoints: toStrings(s.Access.AllowedEndpoints),
		MaxReqCostUSD: s.Access.MaxReqCostUSD}
}

// blockedTeam refuses the members of a policy that is invalid and was never published. Leaving it out would give them the access
// of another policy, often the default one, that its author did not mean for them. Its budget has no window, unlike a real one.
func blockedTeam(t *v1alpha1.TeamPolicy) config.Team {
	x := config.Team{Name: t.Name, Priority: int(*t.Spec.Priority), Default: t.Spec.Match.Default,
		Budget: &config.TeamBudget{State: config.BudgetHard, Action: config.ActionBlock}}
	for _, m := range []struct {
		from []string
		to   *[]string
	}{{t.Spec.Match.OIDCGroups, &x.Groups}, {t.Spec.Match.OIDCSubjects, &x.Subjects}} {
		for _, v := range m.from {
			if strings.TrimSpace(v) != "" {
				*m.to = append(*m.to, v)
			}
		}
	}
	return x
}

func isBlockedTeam(t *config.Team) bool { return t.Budget != nil && t.Budget.Window == "" }

func findTeam(l []config.Team, name string) *config.Team {
	if i := slices.IndexFunc(l, func(t config.Team) bool { return t.Name == name }); i >= 0 {
		return &l[i]
	}
	return nil
}

// lastBudget returns the published decision about a team, or nil.
func lastBudget(l []config.Team, name string) *config.TeamBudget {
	if t := findTeam(l, name); t != nil && !isBlockedTeam(t) {
		return t.Budget
	}
	return nil
}

// renderTeams adds the teams to the configuration. A policy that cannot be used never moves its members to another one: its last
// published version stays in force, and without one its members are refused.
func (r *Rendered) renderTeams(gw *v1alpha1.TopologyGateway, in Inputs) {
	c := &r.Config
	other := func(i Issue) { r.OtherIssues = append(r.OtherIssues, i) }
	known := func(domain string) bool { return c.Domain(domain) != nil || domain == gw.Spec.Routing.DefaultDomain }
	for _, t := range selectTeams(gw, in.Teams) {
		x := teamConfig(t.TeamPolicy)
		if len(t.errs) > 0 {
			what := "its last published version stays in force"
			if last := findTeam(in.LastTeams, t.Name); last != nil && !isBlockedTeam(last) {
				x = *last
				if !budgetsEnabled(gw) {
					x.Budget = nil
				}
			} else {
				x, what = blockedTeam(t.TeamPolicy), "its members are refused until it is valid"
			}
			other(issuef("TeamPolicyInvalid", "TeamPolicy %q is invalid, %s: %v", t.Name, what, t.errs.ToAggregate()))
		}
		if b := t.budget(); b != nil && budgetsEnabled(gw) && !isBlockedTeam(&x) {
			d, ok := in.Budgets[t.Name]
			if last := lastBudget(in.LastTeams, t.Name); !ok && last != nil {
				d = *last // also after a restart: nobody gets released before the first evaluation
			} else if !ok {
				// Nothing is known yet, which takes no longer than one query. onMetricsUnavailable is not meant for that.
				d = budget.WithoutMetrics(b, nil, v1alpha1.MetricsKeepLast)
			}
			x.Budget = &d
		}
		for _, d := range x.AllowedDomains {
			if !known(d) {
				other(issuef("TeamDomainNotFound", "TeamPolicy %q allows Domain %q, which this gateway does not use", t.Name, d))
			}
		}
		c.Teams = append(c.Teams, x)
	}
	if in.BudgetProblem != "" {
		other(issuef("BudgetMetricsUnavailable", "budgets: %s; onMetricsUnavailable is %s", in.BudgetProblem, gw.Spec.Budgets.OnMetricsUnavailable))
	}
}

// renderOIDC converts the settings of the identity provider.
func (r *Rendered) renderOIDC(gw *v1alpha1.TopologyGateway) {
	o := gw.Spec.GatewayAuth.OIDC
	x := &config.OIDC{IssuerURL: o.IssuerURL, JWKSURL: o.JWKSURL, Audience: o.Audience, AllowedAlgorithms: toStrings(o.AllowedAlgorithms),
		UsernameClaim: o.UsernameClaim, GroupsClaim: o.GroupsClaim, JWKSRefreshSeconds: int(o.JWKSRefreshSeconds),
		ClockSkewSeconds: int(*o.ClockSkewSeconds), AllowAPIKeyFallback: o.AllowAPIKeyFallback}
	r.Config.Auth.OIDC = x
	if host := validation.UnreachableIssuer(gw); host != "" {
		r.OtherIssues = append(r.OtherIssues, issuef("IssuerOutsideTheCluster", "networkPolicy.allowExternalEgress is false, so the pods cannot read the keys of the identity provider at %q unless it runs in this cluster, and refuse every token", host))
	}
}
