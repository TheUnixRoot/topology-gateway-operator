package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/telemetry"
)

// limits are what the team of a caller, its budget included, leaves of the gateway. The zero value limits nothing.
type limits struct {
	maxTier   string // "" = no limit
	localOnly bool   // because of the budget. turn.localOnly is about privacy
	degraded  bool   // the budget is what set one of the others
}

const teamRetry = 10 * time.Minute // when a stored task of a team without budget is tried again

type identityKey struct{}

func identityOf(ctx context.Context) *auth.Identity {
	id, _ := ctx.Value(identityKey{}).(*auth.Identity)
	return id
}

// clientToken is the credential of the client for the gateway. Clients of the Anthropic API send it in x-api-key.
func clientToken(r *http.Request) (string, bool) {
	if tok, ok := bearerToken(r); ok {
		return tok, true
	}
	if k := strings.TrimSpace(r.Header.Get("X-Api-Key")); k != "" && (strings.HasPrefix(r.URL.Path, messagesPath) || r.URL.Path == "/v1/models") {
		return k, true
	}
	return "", false
}

// authenticate returns the user of a request, or nil for the holder of a gateway key and for an open gateway.
func (s *Server) authenticate(sn *snapshot, r *http.Request) (*auth.Identity, *oai.Error) {
	if !sn.cfg.Auth.Required {
		return nil, nil
	}
	refused := &oai.Error{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "unauthorized", Message: "Missing or invalid API key."}
	tok, ok := clientToken(r)
	o := sn.cfg.Auth.OIDC
	if ok && (o == nil || o.AllowAPIKeyFallback) && validKey(tok, sn.loaded.GatewayKeys) {
		return nil, nil
	}
	if o == nil {
		return nil, refused
	}
	if !ok {
		s.metrics.OIDC(auth.ResultMissing)
		refused.Message = "Missing token. Sign in with your identity provider and send its token as a bearer token."
		return nil, refused
	}
	id, err := sn.verifier.Verify(r.Context(), tok)
	if err == nil {
		s.metrics.OIDC(auth.ResultOK)
		if _, ok := auth.TeamFor(sn.cfg.Teams, id); !ok {
			return nil, errNoTeam(id)
		}
		return id, nil
	}
	var e *auth.Error
	if !errors.As(err, &e) {
		e = &auth.Error{Result: auth.ResultMalformed, Message: "Invalid token."}
	}
	s.metrics.OIDC(e.Result)
	if e.Result == auth.ResultKeysUnavailable {
		return nil, &oai.Error{Status: http.StatusServiceUnavailable, Type: "service_unavailable", Code: "identity_provider_unavailable",
			Message: "The keys of the identity provider are not available.", Extra: map[string]any{"retry_after": 5}}
	}
	refused.Message, refused.Extra = e.Message, map[string]any{"reason": e.Result}
	return nil, refused
}

func errNoTeam(id *auth.Identity) *oai.Error {
	msg := "No team policy of this gateway applies to you."
	if id != nil && id.GroupsUnknown {
		msg = "Your token does not hold your groups in a form that this gateway can read, or leaves them out because there are too many. The identity provider must be told to write the groups that matter to this gateway as a list of names."
	}
	return &oai.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "team_required", Message: msg}
}

// begin starts the turn of a request and applies what its team may do at all. spends is false for calls that only look after
// something that was paid before. The caller answers with the error.
func (s *Server) begin(r *http.Request, ep guard.Endpoint, capability string, spends bool) (*turn, *oai.Error) {
	t := s.newTurn(ep, capability)
	t.dialect = dialectOf(ep)
	t.id = identityOf(r.Context())
	e := t.admit(ep, spends)
	if e != nil {
		dropBody(r)
	}
	return t, e
}

func (t *turn) admit(ep guard.Endpoint, spends bool) *oai.Error {
	team, ok := auth.TeamFor(t.sn.cfg.Teams, t.id)
	if !ok {
		return errNoTeam(t.id) // the policies changed since the token was checked
	}
	t.join(team)
	if e := t.mayUse(ep); e != nil {
		return e
	}
	if !spends {
		t.limits = limits{}
		if team != nil {
			t.limits.maxTier = team.MaxTier
		}
		return nil
	}
	return t.checkBudget()
}

// join sets the limits of a team.
func (t *turn) join(team *config.Team) {
	if t.team = team; team == nil {
		return
	}
	t.ev.Team = team.Name
	t.limits.maxTier = team.MaxTier
	if b := team.Budget; b != nil {
		switch b.Action {
		case config.ActionDowngrade:
			if m := t.limits.maxTier; m == "" || config.TierRank(b.MaxTier) < config.TierRank(m) {
				t.limits.maxTier, t.limits.degraded = b.MaxTier, true
			}
		case config.ActionLocalOnly:
			t.limits.localOnly, t.limits.degraded = true, true
		}
	}
}

// endpointNames are the names of the endpoints in a team policy.
var endpointNames = map[guard.Endpoint]string{guard.EndpointChat: "chat", guard.EndpointResponses: "responses", guard.EndpointMessages: "messages",
	guard.EndpointSystemOne: "systemOne", guard.EndpointImages: "images", guard.EndpointBatches: "batch", guard.EndpointBatchTask: "batch"}

func (t *turn) mayUse(ep guard.Endpoint) *oai.Error {
	if t.team == nil || len(t.team.AllowedEndpoints) == 0 || slices.Contains(t.team.AllowedEndpoints, endpointNames[ep]) {
		return nil
	}
	return &oai.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "endpoint_not_allowed",
		Message: fmt.Sprintf("Your team %q may not use this endpoint.", t.team.Name), Extra: map[string]any{"team": t.team.Name, "endpoint": endpointNames[ep]}}
}

// checkBudget refuses the request of a team without budget, and counts it when it goes on with less.
func (t *turn) checkBudget() *oai.Error {
	if t.team == nil || t.team.Budget == nil {
		return nil
	}
	if t.team.Budget.Action == config.ActionBlock {
		return t.overBudget("limit_reached")
	}
	if t.limits.degraded {
		t.srv.metrics.Budget(t.team.Name, t.team.Budget.Action)
	}
	return nil
}

func (t *turn) overBudget(reason string) *oai.Error {
	b := t.team.Budget
	t.ev.Type, t.ev.Rule = "block", "team_budget"
	if !t.stored { // it waits, and nobody gets the 429 that an alert reads out of this number
		t.srv.metrics.Budget(t.team.Name, config.ActionBlock)
	}
	msg := fmt.Sprintf("The budget of your team %q for the last %s is used up.", t.team.Name, b.Window)
	if b.Window == "" { // the operator blocks the members of a policy that was never valid
		msg, reason = fmt.Sprintf("The policy of your team %q is invalid. Ask the administrator of the gateway to correct it.", t.team.Name), "policy_invalid"
	}
	return &oai.Error{Status: http.StatusTooManyRequests, Type: errPolicy, Code: "budget_exceeded", Message: msg,
		Extra: map[string]any{"team": t.team.Name, "window": b.Window, "limit_usd": b.LimitUSD, "state": b.State, "reason": reason}}
}

// restricts tells whether a tier limit keeps anything away from a team. The highest tier does not.
func restricts(tier string) bool { return tier != "" && tier != config.Tiers[len(config.Tiers)-1] }

// overTier refuses what the tier limit of the team rules out. Only when the policy alone would allow it, the budget is the reason.
func (t *turn) overTier(msg string) *oai.Error {
	if !restricts(t.team.MaxTier) {
		return t.overBudget("no_backend_within_budget")
	}
	return &oai.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "tier_not_allowed", Message: msg,
		Extra: map[string]any{"team": t.team.Name, "max_tier": t.limits.maxTier}}
}

// checkTools refuses the tools that run at the provider with a model that the client names: it may be above the tier of the team. Such a
// tool often needs its model, so the gateway does not just remove it.
func (t *turn) checkTools(body map[string]any) *oai.Error {
	if t.team == nil || !restricts(t.limits.maxTier) || !namesModel(body) {
		return nil
	}
	return t.overTier(fmt.Sprintf("A tool or plugin of the request names a model for the provider to run, and your team %q is limited to tier %q. Leave it out.", t.team.Name, t.limits.maxTier))
}

// namesModel looks where the three APIs define tools. The Responses API can also define some between the messages.
func namesModel(body map[string]any) bool {
	if toolsNameModel(body["tools"]) {
		return true
	}
	plugins, _ := body["plugins"].([]any)
	for _, x := range plugins {
		if p, _ := x.(map[string]any); hasModel(p) {
			return true
		}
	}
	input, _ := body["input"].([]any)
	return slices.ContainsFunc(input, func(x any) bool {
		it, _ := x.(map[string]any)
		return toolsNameModel(it["tools"])
	})
}

// toolsNameModel leaves the tools of the client alone, where a parameter may be called model too. Those of the Anthropic API need no type.
func toolsNameModel(v any) bool {
	l, _ := v.([]any)
	return slices.ContainsFunc(l, func(x any) bool {
		tool, _ := x.(map[string]any)
		switch tool["type"] {
		case nil, "function", "custom":
			return false
		}
		p, _ := tool["parameters"].(map[string]any)
		return hasModel(tool) || hasModel(p) || toolsNameModel(tool["tools"]) // of a namespace
	})
}

// hasModel looks for "model" and "models", also at the end of a longer name such as "analysis_models".
func hasModel(m map[string]any) bool {
	for k, v := range m {
		if k = strings.TrimSuffix(k, "s"); v != nil && (k == "model" || strings.HasSuffix(k, "_model")) {
			return true
		}
	}
	return false
}

func (t *turn) maxCost() float64 {
	if t.team != nil && t.team.MaxReqCostUSD != nil {
		return *t.team.MaxReqCostUSD
	}
	return t.sn.cfg.Policy.FinOps.MaxReqCostUSD
}

// permits tells whether the tier of a backend is within the limits.
func (t *turn) permits(b *config.Backend) bool {
	return t.limits.maxTier == "" || config.TierRank(b.Tier) <= config.TierRank(t.limits.maxTier)
}

// unreachable explains that the limits of the team, and nothing else, leave no backend.
func (t *turn) unreachable() *oai.Error {
	if t.team == nil || t.limits == (limits{}) || len(t.within(t.limits)) > 0 || len(t.within(limits{})) == 0 {
		return nil
	}
	if t.limits.degraded && len(t.within(limits{maxTier: t.team.MaxTier})) > 0 {
		return t.overBudget("no_backend_within_budget")
	}
	return &oai.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "tier_not_allowed",
		Message: fmt.Sprintf("No backend for this request is within the tier limit %q of your team %q.", t.limits.maxTier, t.team.Name),
		Extra:   map[string]any{"team": t.team.Name, "max_tier": t.limits.maxTier}}
}

// within lists the candidates under some limits, whatever they cost.
func (t *turn) within(l limits) []*config.Backend {
	x := *t
	x.limits = l
	r := x.requirement()
	r.Allow = func(b *config.Backend) bool { return x.permits(b) && (t.allow == nil || t.allow(b)) }
	return t.sn.client.Candidates(r)
}

func (t *turn) allowedDomains() []string {
	if t.team == nil {
		return nil
	}
	return t.team.AllowedDomains
}

// checkDomain refuses the domains that the team may not use. A second domain only lends its prompt and cards, so it is left out.
func (t *turn) checkDomain() *oai.Error {
	if t.team == nil || len(t.team.AllowedDomains) == 0 {
		return nil
	}
	if d := t.route.Secondary; d != "" && !slices.Contains(t.team.AllowedDomains, d) {
		t.route.Secondary = ""
	}
	if slices.Contains(t.team.AllowedDomains, t.route.Domain) {
		return nil
	}
	return &oai.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "domain_not_allowed",
		Message: fmt.Sprintf("The request belongs to the domain %q, which your team %q may not use.", t.route.Domain, t.team.Name),
		Extra:   map[string]any{"team": t.team.Name, "domain": t.route.Domain}}
}

// cost labels what this turn spends at a backend.
func (t *turn) cost(b *config.Backend) telemetry.Cost {
	c := telemetry.Cost{Gateway: t.sn.cfg.Name, Namespace: t.sn.cfg.Namespace, Tier: b.Tier, Backend: b.Name}
	if t.team != nil {
		c.Team = t.team.Name
	}
	if t.id != nil {
		c.User = t.id.User
	}
	return c
}

// publishTeams creates the cost series of every team, so that the first request already counts in PromQL.
func (s *Server) publishTeams(cfg *config.GatewayConfig) {
	s.metrics.UserLabel(cfg.Metrics.IncludeUserLabel)
	s.metrics.Teams(cfg.Teams)
	for i := range cfg.Teams {
		for j := range cfg.Backends {
			b := &cfg.Backends[j]
			s.metrics.CostUSD(telemetry.Cost{Gateway: cfg.Name, Namespace: cfg.Namespace, Team: cfg.Teams[i].Name, Tier: b.Tier, Backend: b.Name}, 0)
		}
	}
}

// adminTeams shows the policies and the budgets as the operator published them. Subjects can be personal data, so only their number is shown.
func (s *Server) adminTeams(_ context.Context, sn *snapshot) any {
	items := []any{}
	for i := range sn.cfg.Teams {
		t := &sn.cfg.Teams[i]
		x := map[string]any{"name": t.Name, "priority": t.Priority,
			"match":  map[string]any{"oidcGroups": list(t.Groups), "oidcSubjects": len(t.Subjects), "default": t.Default},
			"access": map[string]any{"maxTier": t.MaxTier, "allowedDomains": list(t.AllowedDomains), "allowedEndpoints": list(t.AllowedEndpoints), "maxReqCostUSD": t.MaxReqCostUSD}, "budget": nil}
		if b := t.Budget; b != nil {
			x["budget"] = map[string]any{"state": b.State, "action": b.Action, "maxTier": b.MaxTier, "window": b.Window, "limitUSD": b.LimitUSD, "spendUSD": b.SpendUSD, "utilizationPct": b.UtilizationPct}
		}
		items = append(items, x)
	}
	return map[string]any{"oidc": sn.cfg.Auth.OIDC != nil, "items": items}
}
