package controller

import (
	"encoding/json"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

// Issue is one reason why a gateway runs with less than what its spec asks for.
type Issue struct{ Reason, Message string }

func issuef(reason, format string, a ...any) Issue {
	return Issue{Reason: reason, Message: fmt.Sprintf(format, a...)}
}

// Inputs of Render: the gateway and the objects of its namespace. Secrets are represented by what is wrong with them, never by
// their content.
type Inputs struct {
	Gateway  *v1alpha1.TopologyGateway
	Backends map[string]*v1alpha1.InferenceBackend
	LoRAs    map[string]*v1alpha1.LoRAAdapter
	Domains  []v1alpha1.Domain
	Cards    []v1alpha1.FactualCard
	Policy   *v1alpha1.GuardPolicy // nil when it does not exist
	Teams    []v1alpha1.TeamPolicy
	// LastPolicy is the published policy, or nil. Only needed when Policy cannot be used.
	LastPolicy *config.Policy
	// LastTeams are the published teams. Only needed for invalid policies and for budgets without a decision.
	LastTeams []config.Team
	// Budgets are the decisions of the budget controller by team, and BudgetProblem says why it could not make new ones, or "".
	Budgets       map[string]config.TeamBudget
	BudgetProblem string
	// SecretProblem describes why a referenced key cannot be used, or returns "".
	SecretProblem func(v1alpha1.SecretKeyRef) string
}

// Rendered is the outcome of Render.
type Rendered struct {
	Config config.GatewayConfig
	// Issues by origin. The configuration is usable whatever they say: what is broken was left out of it.
	BackendIssues, PolicyIssues, OtherIssues []Issue
}

// Render builds gateway.yaml from the custom resources. It is pure and never fails: broken objects are left out and reported,
// and a policy that cannot be used never loosens the published one. Domains, cards, adapters and teams outside the selectors and
// disabled objects are ignored.
func Render(in Inputs) Rendered {
	gw := in.Gateway.DeepCopy()
	validation.DefaultTopologyGateway(gw)
	s := &gw.Spec
	r := Rendered{Config: config.Default()}
	c := &r.Config
	c.Name, c.Namespace = gw.Name, gw.Namespace
	c.Backends = []config.Backend{}

	for _, ref := range s.Backends {
		b, reason := in.Backends[ref.Name], ""
		if b == nil {
			r.BackendIssues = append(r.BackendIssues, issuef("BackendNotFound", "InferenceBackend %q not found", ref.Name))
			continue
		}
		b = b.DeepCopy()
		validation.DefaultInferenceBackend(b)
		if errs := validation.InferenceBackend(b); len(errs) > 0 {
			r.BackendIssues = append(r.BackendIssues, issuef("BackendInvalid", "InferenceBackend %q is invalid: %v", ref.Name, errs.ToAggregate()))
			continue
		}
		if b.Spec.Auth.Mode == v1alpha1.AuthModeSecret {
			reason = in.SecretProblem(*b.Spec.Auth.TokenSecretRef)
		}
		if reason != "" {
			r.BackendIssues = append(r.BackendIssues, issuef("BackendSecretMissing", "InferenceBackend %q: %s", ref.Name, reason))
			continue
		}
		c.Backends = append(c.Backends, backendConfig(b, int(*ref.Priority)))
	}

	loras := loraSet{in: in, cfg: c, problems: map[string]string{}}
	other := func(i Issue) { r.OtherIssues = append(r.OtherIssues, i) }
	if s.LoRASelector != nil {
		for _, name := range sortedKeys(in.LoRAs) {
			l := in.LoRAs[name]
			if !selects(s.LoRASelector, l.Labels) || !enabled(l.Spec.Enabled) {
				continue
			}
			if p := loras.use(name); p != "" {
				other(issuef("LoRAUnavailable", "%s", p))
			}
		}
	}
	for i := range in.Domains {
		d := in.Domains[i].DeepCopy()
		if !enabled(d.Spec.Enabled) || !selects(s.DomainSelector, d.Labels) {
			continue
		}
		validation.DefaultDomain(d)
		if errs := validation.Domain(d); len(errs) > 0 {
			other(issuef("DomainInvalid", "Domain %q is invalid: %v", d.Name, errs.ToAggregate()))
			continue
		}
		lora := func(where, name string) string {
			if name == "" {
				return ""
			}
			if p := loras.use(name); p != "" {
				other(issuef("LoRAUnavailable", "Domain %q runs without its adapter: %s", where, p))
				return ""
			}
			return name
		}
		x := config.Domain{Name: d.Name, Description: d.Spec.Description, Keywords: d.Spec.Keywords, Examples: d.Spec.Examples,
			PreferredTier: string(d.Spec.PreferredTier), LoRA: lora(d.Name, d.Spec.LoRAAdapterRef), SystemPrompt: d.Spec.SystemPrompt}
		for _, sub := range d.Spec.Subdomains {
			x.Subdomains = append(x.Subdomains, config.Subdomain{Name: sub.Name, Description: sub.Description, Keywords: sub.Keywords,
				Examples: sub.Examples, LoRA: lora(d.Name+"/"+sub.Name, sub.LoRAAdapterRef), SystemPrompt: sub.SystemPrompt})
		}
		c.Domains = append(c.Domains, x)
	}
	for i := range in.Cards {
		k := in.Cards[i].DeepCopy()
		if !enabled(k.Spec.Enabled) || !selects(s.FactualCardSelector, k.Labels) {
			continue
		}
		validation.DefaultFactualCard(k)
		if errs := validation.FactualCard(k); len(errs) > 0 {
			other(issuef("CardInvalid", "FactualCard %q is invalid: %v", k.Name, errs.ToAggregate()))
			continue
		}
		c.Cards = append(c.Cards, cardConfig(k))
	}

	if s.PolicyRef != "" {
		p, errs := usablePolicy(in.Policy)
		switch {
		case in.Policy == nil:
			c.Policy = tighten(in.LastPolicy, nil)
			r.PolicyIssues = append(r.PolicyIssues, issuef("PolicyNotFound", "GuardPolicy %q not found: %s", s.PolicyRef,
				inForce(c.Policy, "the last published policy")))
		case len(errs) > 0:
			c.Policy = tighten(in.LastPolicy, p.Art9.ExtraRules)
			r.PolicyIssues = append(r.PolicyIssues, issuef("PolicyInvalid", "GuardPolicy %q is invalid, %s: %v", s.PolicyRef,
				inForce(c.Policy, "the last published policy and by the extraRules of this one that are valid"), errs.ToAggregate()))
		default:
			c.Policy = p
		}
	}

	c.Routing = config.Routing{Mode: string(s.Routing.Mode), EmbeddingBackend: s.Routing.EmbeddingBackendRef, VSREnabled: *s.Routing.VSREnabled,
		HybridMargin: *s.Routing.HybridMargin, SessionPinningTTL: int(*s.Routing.SessionPinningTTLSeconds), CacheMaxEntries: int(*s.Routing.CacheMaxEntries),
		DefaultDomain: s.Routing.DefaultDomain, SystemIdentityPrompt: s.Routing.SystemIdentityPrompt, MaxCardTokensPerRequest: int(*s.Routing.MaxCardTokensPerRequest)}
	c.Endpoints = config.Endpoints{Chat: *s.Endpoints.Chat, SystemOne: *s.Endpoints.SystemOne, Images: *s.Endpoints.Images,
		Responses: *s.Endpoints.Responses, Messages: *s.Endpoints.Messages, Batch: config.BatchService{Enabled: s.Endpoints.Batch.Enabled}}
	if batchStoreEnabled(gw) {
		c.Endpoints.Batch.StoreURL = batchStoreURL(namesFor(gw.Name), gw.Namespace)
	}
	oidc := oidcEnabled(gw)
	c.Auth.Required = s.GatewayAuth.Enabled || oidc
	c.Metrics.IncludeUserLabel = s.Metrics.IncludeUserLabel
	if oidc {
		r.renderOIDC(gw)
	}
	if ref := s.GatewayAuth.APIKeySecretRef; ref.IsSet() && c.Auth.Required {
		if p := in.SecretProblem(v1alpha1.SecretKeyRef(*ref)); p != "" {
			what := "every request is refused until it exists"
			if oidc {
				what = "only tokens of the identity provider open the gateway, and the batch store refuses every request, until it exists"
			}
			other(issuef("GatewayKeysMissing", "gatewayAuth: %s; %s", p, what))
		}
	} else if s.GatewayAuth.Enabled && !oidc {
		other(issuef("GatewayKeysMissing", "gatewayAuth: no Secret is referenced; every request is refused until it exists"))
	}
	r.renderTeams(gw, in)
	c.Admin = config.Admin{CORSOrigins: s.AdminAPI.CORSOrigins}
	if ref := s.AdminAPI.AuthSecretRef; ref.IsSet() {
		c.Admin.AuthRequired = true
		if p := in.SecretProblem(v1alpha1.SecretKeyRef(*ref)); p != "" {
			other(issuef("AdminKeyMissing", "adminAPI: %s; the admin API refuses every request until it exists", p))
		}
	}
	c.Normalize()
	if (s.Routing.Mode == v1alpha1.RoutingModeSemantic || (s.Routing.Mode != v1alpha1.RoutingModeLexical && s.Routing.EmbeddingBackendRef != "")) && c.EmbeddingBackend() == nil {
		other(issuef("EmbeddingsUnavailable", "no usable embeddings backend: the gateway routes lexically"))
	}
	for _, name := range c.ForeignPassthrough() {
		other(issuef("PassthroughOrigin", "InferenceBackend %q never gets the credential of the client: its origin (scheme, host and port) is not the one of the first passthrough backend", name))
	}
	return r
}

// loraSet adds adapters to the configuration on first use.
type loraSet struct {
	in       Inputs
	cfg      *config.GatewayConfig
	problems map[string]string // by name; "" = in the configuration
}

// use returns why the adapter cannot be used, or "".
func (s loraSet) use(name string) string {
	p, seen := s.problems[name]
	if seen {
		return p
	}
	defer func() { s.problems[name] = p }()
	l := s.in.LoRAs[name]
	if l == nil {
		p = fmt.Sprintf("LoRAAdapter %q not found", name)
		return p
	}
	l = l.DeepCopy()
	validation.DefaultLoRAAdapter(l)
	if !*l.Spec.Enabled {
		p = fmt.Sprintf("LoRAAdapter %q is disabled", name)
	} else if errs := validation.LoRAAdapter(l); len(errs) > 0 {
		p = fmt.Sprintf("LoRAAdapter %q is invalid: %v", name, errs.ToAggregate())
	} else if s.cfg.Backend(l.Spec.BackendRef) == nil {
		p = fmt.Sprintf("LoRAAdapter %q needs InferenceBackend %q, which this gateway does not use", name, l.Spec.BackendRef)
	} else {
		x := config.LoRA{Name: l.Name, Backend: l.Spec.BackendRef, AdapterName: l.Spec.AdapterName, InjectionMode: string(l.Spec.InjectionMode),
			Version: l.Spec.Version, Fallback: string(l.Spec.FallbackPolicy)}
		if l.Spec.InjectionMode == v1alpha1.LoRAInjectionHeader {
			x.HeaderName = l.Spec.HeaderName
		}
		s.cfg.LoRAs = append(s.cfg.LoRAs, x)
	}
	return p
}

func backendConfig(b *v1alpha1.InferenceBackend, priority int) config.Backend {
	s := &b.Spec
	x := config.Backend{Name: b.Name, BaseURL: s.BaseURL, Auth: string(s.Auth.Mode), Local: s.Local, Tier: string(s.Tier), Priority: priority,
		Capabilities:   toStrings(s.Capabilities),
		Models:         config.Models(s.Models),
		Pricing:        config.Pricing(s.Pricing),
		TimeoutSeconds: int(s.TimeoutSeconds),
		Breaker:        config.Breaker{FailureThreshold: int(s.CircuitBreaker.FailureThreshold), OpenDurationSeconds: int(s.CircuitBreaker.OpenDurationSeconds)}}
	if s.Auth.Mode == v1alpha1.AuthModeSecret {
		x.TokenFile = b.Name
	}
	if s.Protocol == v1alpha1.ProtocolAnthropic { // the default stays out, so that nothing changes for the other backends
		x.Protocol = config.ProtocolAnthropic
	}
	if d := s.Decision; d != nil {
		x.Decision = config.Decision{Endpoint: d.Endpoint, TimeoutSeconds: int(d.TimeoutSeconds)}
	}
	if d := s.Diffusion; d != nil {
		x.Diffusion = config.Diffusion{Endpoint: d.Endpoint, DefaultSize: d.DefaultSize, MaxSteps: int(d.MaxSteps)}
	}
	if d := s.Batch; d != nil {
		x.Batch = config.Batch{Mode: string(d.Mode), ProviderEndpoint: d.ProviderEndpoint, WindowUTC: d.WindowUTC,
			MaxConcurrency: int(d.MaxConcurrency), RetentionHours: int(d.RetentionHours), DiscountFactor: d.DiscountFactor}
	}
	return x
}

func cardConfig(k *v1alpha1.FactualCard) config.Card {
	s := &k.Spec
	return config.Card{Name: k.Name, Domains: s.Scope.Domains, Subdomains: s.Scope.Subdomains, Tiers: toStrings(s.Scope.Tiers),
		ExecutionModes: toStrings(s.Scope.ExecutionModes), Trigger: string(s.Trigger.Mode), Keywords: s.Trigger.Keywords, Examples: s.Trigger.Examples,
		MinScore: *s.Trigger.MinScore, Slot: string(s.Placement.Slot), Priority: int(*s.Placement.Priority), MaxTokens: int(s.Placement.MaxTokenBudget),
		Content: s.Content}
}

// usablePolicy converts a policy. With errors the data plane must not get it: only some of its rules can be good.
func usablePolicy(p *v1alpha1.GuardPolicy) (config.Policy, field.ErrorList) {
	if p == nil {
		return config.Policy{}, nil
	}
	p = p.DeepCopy()
	validation.DefaultGuardPolicy(p)
	x, errs := policyConfig(p), validation.GuardPolicy(p)
	if len(errs) == 0 { // the data plane has the last word
		if _, err := guard.NewEngine(x); err != nil {
			errs = append(errs, field.Invalid(field.NewPath("spec"), field.OmitValueType{}, err.Error()))
		}
	}
	return x, errs
}

// tighten returns the fail-closed defaults, made stricter field by field by the last published policy and by more rules: text
// that was refused must not start to leave because a policy broke or went away. It is stable: tightening its own result
// changes nothing.
func tighten(last *config.Policy, rules []config.Art9Rule) config.Policy {
	p := config.DefaultPolicy() // no other value of the fields that are not set below is stricter
	if last != nil {
		p.Name = last.Name
		p.PII.Rehydrate = last.PII.Rehydrate
		p.Art9.Threshold = max(0, min(p.Art9.Threshold, last.Art9.Threshold))
		p.FinOps.MaxReqCostUSD = lowerCap(p.FinOps.MaxReqCostUSD, last.FinOps.MaxReqCostUSD)
		p.LoopGuard.MaxToolRepeats = lowerCap(p.LoopGuard.MaxToolRepeats, last.LoopGuard.MaxToolRepeats)
		p.LoopGuard.MaxIdenticalRequests = lowerCap(p.LoopGuard.MaxIdenticalRequests, last.LoopGuard.MaxIdenticalRequests)
		p.LoopGuard.WindowSeconds = max(p.LoopGuard.WindowSeconds, last.LoopGuard.WindowSeconds)
		rules = slices.Concat(last.Art9.ExtraRules, rules)
	}
	seen := map[config.Art9Rule]bool{}
	for _, r := range rules {
		if !seen[r] && r.Valid() {
			p.Art9.ExtraRules = append(p.Art9.ExtraRules, r)
		}
		seen[r] = true
	}
	// One rule that the detector refuses must not take the others with it.
	if _, err := guard.NewEngine(p); err != nil {
		p.Art9.ExtraRules = slices.DeleteFunc(p.Art9.ExtraRules, func(r config.Art9Rule) bool {
			_, err := guard.NewEngine(config.Policy{Art9: config.Art9Policy{DisabledCategories: config.Art9Categories, ExtraRules: []config.Art9Rule{r}}})
			return err != nil
		})
	}
	return p
}

// lowerCap returns the stricter of a cap and another one that may be 0, which means none.
func lowerCap[T int | float64](limit, other T) T {
	if other <= 0 {
		return limit
	}
	return min(limit, other)
}

// inForce describes the result of tighten.
func inForce(p config.Policy, by string) string {
	if policyHash(p) == policyHash(config.DefaultPolicy()) {
		return "the fail-closed defaults apply"
	}
	return "the fail-closed defaults apply, tightened by " + by
}

// policyConfig converts a policy whose defaults are filled.
func policyConfig(p *v1alpha1.GuardPolicy) config.Policy {
	s := &p.Spec
	x := config.Policy{Name: p.Name, FailMode: string(s.FailMode),
		PII: config.PIIPolicy{Redact: *s.PII.Redact, Rehydrate: *s.PII.RehydrateResponse, SkipForLocalBackends: s.PII.SkipForLocalBackends},
		Art9: config.Art9Policy{Block: *s.Art9.Block, Threshold: *s.Art9.Threshold, AllowOnLocalBackends: s.Art9.AllowOnLocalBackends,
			DisabledCategories: toStrings(s.Art9.DisabledCategories)},
		FinOps: config.FinOps{MaxReqCostUSD: *s.FinOps.MaxReqCostUSD},
		LoopGuard: config.LoopGuard{MaxToolRepeats: int(*s.LoopGuard.MaxToolRepeats), MaxIdenticalRequests: int(*s.LoopGuard.MaxIdenticalRequests),
			WindowSeconds: int(s.LoopGuard.WindowSeconds), DetectTextStreamLoops: *s.LoopGuard.DetectTextStreamLoops}}
	for _, e := range s.Art9.ExtraRules {
		x.Art9.ExtraRules = append(x.Art9.ExtraRules, config.Art9Rule{Category: string(e.Category), Term: e.Term, Weight: e.Weight})
	}
	return x
}

// policyHash identifies the effective policy, whatever its name.
func policyHash(p config.Policy) string {
	p.Name = ""
	b, _ := json.Marshal(p) // plain data: cannot fail
	return config.Hash(b)
}

func batchStoreEnabled(gw *v1alpha1.TopologyGateway) bool {
	return gw.Spec.Endpoints.Batch.Enabled && gw.Spec.Endpoints.Batch.Offpeak.Enabled
}

func oidcEnabled(gw *v1alpha1.TopologyGateway) bool {
	return gw.Spec.GatewayAuth.OIDC != nil && gw.Spec.GatewayAuth.OIDC.Enabled
}

func enabled(p *bool) bool { return p == nil || *p }

// selects reports whether a selector picks an object. Nil and empty selectors pick everything, invalid ones nothing.
func selects(sel *metav1.LabelSelector, l map[string]string) bool {
	if sel == nil {
		return true
	}
	x, err := metav1.LabelSelectorAsSelector(sel)
	return err == nil && x.Matches(labels.Set(l))
}

func toStrings[T ~string](l []T) []string {
	if len(l) == 0 {
		return nil
	}
	out := make([]string, len(l))
	for i, v := range l {
		out[i] = string(v)
	}
	return out
}
