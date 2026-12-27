// Package validation holds the semantic checks shared by the webhooks and the reconcilers. The CRD schemas already reject most
// mistakes; the reconcilers repeat every check because webhooks are optional and schemas can be bypassed by old objects.
//
// Messages never echo URLs, prompts or card contents: they end up in conditions, events and logs.
package validation

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

var (
	spec          = field.NewPath("spec")
	pathRE        = regexp.MustCompile(`^/[A-Za-z0-9_./-]*$`)
	sizeRE        = regexp.MustCompile(`^[0-9]{2,5}x[0-9]{2,5}$`)
	adapterRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]*$`)
	headerRE      = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	repositoryRE  = regexp.MustCompile(`^(([A-Za-z0-9.-]+|\[[0-9A-Fa-f:]+\])(:[0-9]+)?/)?` + imagePath + `(/` + imagePath + `)*$`)
	tagRE         = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]{0,127}|sha256:[a-f0-9]{64})$`)
	originRE      = regexp.MustCompile(`^(\*|https?://[^\s/]+)$`)
	cronFieldRE   = regexp.MustCompile(`^[0-9A-Za-z*?,/-]+$`)
	cronMacros    = []string{"@yearly", "@annually", "@monthly", "@weekly", "@daily", "@midnight", "@hourly"}
	reservedHeads = []string{"authorization", "content-type", "content-length", "host", "connection", "transfer-encoding", "accept", "accept-encoding", "cookie"}
)

// imagePath is one part of the path of an image name.
const imagePath = `[a-z0-9]+((\.|__?|-+)[a-z0-9]+)*`

func enum[T ~string](p *field.Path, v T, allowed ...T) field.ErrorList {
	if slices.Contains(allowed, v) {
		return nil
	}
	return field.ErrorList{field.NotSupported(p, v, allowed)}
}

func between[T int32 | float64](p *field.Path, v, lo, hi T) field.ErrorList {
	if v >= lo && v <= hi {
		return nil
	}
	return field.ErrorList{field.Invalid(p, v, fmt.Sprintf("must be between %v and %v", lo, hi))}
}

func objectName(p *field.Path, name string) field.ErrorList {
	if name == "" {
		return field.ErrorList{field.Required(p, "")}
	}
	if len(k8svalidation.IsDNS1123Subdomain(name)) > 0 {
		return field.ErrorList{field.Invalid(p, name, "must be the name of a Kubernetes object")}
	}
	return nil
}

func secretKey(p *field.Path, name, key string) field.ErrorList {
	errs := objectName(p.Child("name"), name)
	if key == "" {
		errs = append(errs, field.Required(p.Child("key"), ""))
	} else if len(k8svalidation.IsConfigMapKey(key)) > 0 {
		errs = append(errs, field.Invalid(p.Child("key"), key, "must be a key of a Secret"))
	}
	return errs
}

func optionalSecretKey(p *field.Path, r *v1alpha1.OptionalSecretKeyRef) field.ErrorList {
	if r == nil || (r.Name == "" && r.Key == "") {
		return nil
	}
	return secretKey(p, r.Name, r.Key)
}

func tiers(p *field.Path, l []v1alpha1.Tier) (errs field.ErrorList) {
	for i, t := range l {
		errs = append(errs, tier(p.Index(i), t)...)
	}
	return errs
}

func tier(p *field.Path, t v1alpha1.Tier) field.ErrorList {
	return enum(p, t, v1alpha1.TierS, v1alpha1.TierBase, v1alpha1.TierXL, v1alpha1.TierXXL)
}

func nonBlank(p *field.Path, l []string) (errs field.ErrorList) {
	for i, s := range l {
		if strings.TrimSpace(s) == "" {
			errs = append(errs, field.Required(p.Index(i), "must not be blank"))
		}
	}
	return errs
}

// InferenceBackend checks a backend whose defaults are filled.
func InferenceBackend(b *v1alpha1.InferenceBackend) (errs field.ErrorList) {
	s := &b.Spec
	if u, err := url.Parse(s.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		errs = append(errs, field.Invalid(spec.Child("baseURL"), field.OmitValueType{}, "must be an http(s) URL without credentials, query or fragment"))
	}
	auth := spec.Child("auth")
	errs = append(errs, enum(auth.Child("mode"), s.Auth.Mode, v1alpha1.AuthModeSecret, v1alpha1.AuthModePassthrough, v1alpha1.AuthModeNone)...)
	if s.Auth.Mode == v1alpha1.AuthModeSecret {
		if r := s.Auth.TokenSecretRef; r == nil {
			errs = append(errs, field.Required(auth.Child("tokenSecretRef"), "required when auth.mode is secret"))
		} else {
			errs = append(errs, secretKey(auth.Child("tokenSecretRef"), r.Name, r.Key)...)
		}
	}
	errs = append(errs, tier(spec.Child("tier"), s.Tier)...)
	errs = append(errs, enum(spec.Child("protocol"), s.Protocol, v1alpha1.ProtocolOpenAI, v1alpha1.ProtocolAnthropic)...)
	caps := spec.Child("capabilities")
	if len(s.Capabilities) == 0 {
		errs = append(errs, field.Required(caps, "at least one capability is required"))
	}
	for i, c := range s.Capabilities {
		errs = append(errs, enum(caps.Index(i), c, v1alpha1.CapabilityChat, v1alpha1.CapabilityVision, v1alpha1.CapabilityDiffusion,
			v1alpha1.CapabilityEmbeddings, v1alpha1.CapabilityDecision, v1alpha1.CapabilityBatch,
			v1alpha1.CapabilityResponses, v1alpha1.CapabilityMessages)...)
		if s.Protocol == v1alpha1.ProtocolAnthropic && c != v1alpha1.CapabilityMessages && c != v1alpha1.CapabilityVision {
			errs = append(errs, field.Invalid(caps.Index(i), c, "a backend with protocol anthropic only serves messages and vision"))
		}
		if slices.Contains(s.Capabilities[:i], c) {
			errs = append(errs, field.Duplicate(caps.Index(i), c))
		}
	}
	if d := s.Decision; d != nil {
		p := spec.Child("decision")
		errs = append(errs, enum(p.Child("endpoint"), d.Endpoint, "/systemone", "/decisions")...)
		errs = append(errs, between(p.Child("timeoutSeconds"), d.TimeoutSeconds, 1, 600)...)
	}
	if d := s.Diffusion; d != nil {
		p := spec.Child("diffusion")
		errs = append(errs, endpoint(p.Child("endpoint"), d.Endpoint)...)
		if !sizeRE.MatchString(d.DefaultSize) {
			errs = append(errs, field.Invalid(p.Child("defaultSize"), d.DefaultSize, "must look like 1024x1024"))
		}
		errs = append(errs, between(p.Child("maxSteps"), d.MaxSteps, 1, 500)...)
	}
	if x := s.Batch; x != nil {
		p := spec.Child("batch")
		errs = append(errs, enum(p.Child("mode"), x.Mode, v1alpha1.BatchModeProvider, v1alpha1.BatchModeOffpeak, v1alpha1.BatchModeBoth)...)
		errs = append(errs, endpoint(p.Child("providerEndpoint"), x.ProviderEndpoint)...)
		if _, err := config.ParseWindow(x.WindowUTC); err != nil {
			errs = append(errs, field.Invalid(p.Child("windowUTC"), x.WindowUTC, "must be HH:MM-HH:MM"))
		}
		errs = append(errs, between(p.Child("maxConcurrency"), x.MaxConcurrency, 1, 1024)...)
		errs = append(errs, between(p.Child("retentionHours"), x.RetentionHours, 1, 8760)...)
		if x.DiscountFactor != nil {
			errs = append(errs, between(p.Child("discountFactor"), *x.DiscountFactor, 0, 1)...)
		}
	}
	price := spec.Child("pricing")
	for _, x := range []struct {
		name string
		v    float64
	}{{"inputPer1M", s.Pricing.InputPer1M}, {"cachedPer1M", s.Pricing.CachedPer1M}, {"outputPer1M", s.Pricing.OutputPer1M},
		{"decisionPer1KCalls", s.Pricing.DecisionPer1KCalls}} {
		if x.v < 0 {
			errs = append(errs, field.Invalid(price.Child(x.name), x.v, "must not be negative"))
		}
	}
	errs = append(errs, between(spec.Child("timeoutSeconds"), s.TimeoutSeconds, 1, 3600)...)
	cb := spec.Child("circuitBreaker")
	errs = append(errs, between(cb.Child("failureThreshold"), s.CircuitBreaker.FailureThreshold, 1, 1000)...)
	return append(errs, between(cb.Child("openDurationSeconds"), s.CircuitBreaker.OpenDurationSeconds, 1, 3600)...)
}

func endpoint(p *field.Path, v string) field.ErrorList {
	if !pathRE.MatchString(v) || strings.HasPrefix(v, "//") || slices.Contains(strings.Split(v, "/"), "..") {
		return field.ErrorList{field.Invalid(p, v, "must be an absolute path without ..")}
	}
	return nil
}

// InferenceBackendWarnings reports settings that are legal but rarely intended.
func InferenceBackendWarnings(b *v1alpha1.InferenceBackend) (w []string) {
	s := &b.Spec
	if s.Auth.Mode != v1alpha1.AuthModeSecret && s.Auth.TokenSecretRef != nil {
		w = append(w, "spec.auth.tokenSecretRef is ignored unless auth.mode is secret")
	}
	if u, err := url.Parse(s.BaseURL); err == nil && u.Scheme == "http" && s.Auth.Mode != v1alpha1.AuthModeNone && !s.Local {
		w = append(w, "spec.baseURL uses plain http: credentials and prompts travel unencrypted")
	}
	vision := s.Models.Vision + s.Models.Chat
	if s.Protocol == v1alpha1.ProtocolAnthropic {
		vision += s.Models.Messages
	}
	for _, x := range []struct {
		c     v1alpha1.Capability
		model string
	}{{v1alpha1.CapabilityChat, s.Models.Chat}, {v1alpha1.CapabilityVision, vision}, {v1alpha1.CapabilityDiffusion, s.Models.Diffusion},
		{v1alpha1.CapabilityEmbeddings, s.Models.Embeddings}, {v1alpha1.CapabilityDecision, s.Models.Decision},
		{v1alpha1.CapabilityResponses, s.Models.Responses + s.Models.Chat}, {v1alpha1.CapabilityMessages, s.Models.Messages + s.Models.Chat}} {
		if x.model == "" && slices.Contains(s.Capabilities, x.c) {
			w = append(w, fmt.Sprintf("spec.models.%s is empty although the backend has that capability", x.c))
		}
	}
	return w
}

// LoRAAdapter checks an adapter whose defaults are filled.
func LoRAAdapter(l *v1alpha1.LoRAAdapter) (errs field.ErrorList) {
	s := &l.Spec
	errs = append(errs, objectName(spec.Child("backendRef"), s.BackendRef)...)
	if !adapterRE.MatchString(s.AdapterName) {
		errs = append(errs, field.Invalid(spec.Child("adapterName"), s.AdapterName, "must start with a letter or digit and only hold letters, digits and _.:/@-"))
	}
	errs = append(errs, enum(spec.Child("injectionMode"), s.InjectionMode, v1alpha1.LoRAInjectionHeader, v1alpha1.LoRAInjectionModelName)...)
	if s.InjectionMode == v1alpha1.LoRAInjectionHeader {
		p := spec.Child("headerName")
		if !headerRE.MatchString(s.HeaderName) {
			errs = append(errs, field.Invalid(p, s.HeaderName, "must be an HTTP header name"))
		} else if slices.Contains(reservedHeads, strings.ToLower(s.HeaderName)) {
			errs = append(errs, field.Invalid(p, s.HeaderName, "this header belongs to the gateway"))
		}
	}
	return append(errs, enum(spec.Child("fallbackPolicy"), s.FallbackPolicy, v1alpha1.LoRAFallbackBaseModel, v1alpha1.LoRAFallbackFail)...)
}

// Domain checks a domain whose defaults are filled.
func Domain(d *v1alpha1.Domain) (errs field.ErrorList) {
	s := &d.Spec
	if strings.TrimSpace(s.Description) == "" {
		errs = append(errs, field.Required(spec.Child("description"), "must not be blank"))
	}
	if s.PreferredTier != "" {
		errs = append(errs, tier(spec.Child("preferredTier"), s.PreferredTier)...)
	}
	if s.LoRAAdapterRef != "" {
		errs = append(errs, objectName(spec.Child("loraAdapterRef"), s.LoRAAdapterRef)...)
	}
	errs = append(errs, nonBlank(spec.Child("keywords"), s.Keywords)...)
	errs = append(errs, nonBlank(spec.Child("examples"), s.Examples)...)
	seen := map[string]bool{}
	for i := range s.Subdomains {
		x, p := &s.Subdomains[i], spec.Child("subdomains").Index(i)
		if len(k8svalidation.IsDNS1123Label(x.Name)) > 0 {
			errs = append(errs, field.Invalid(p.Child("name"), x.Name, "must be a DNS label"))
		}
		if seen[x.Name] {
			errs = append(errs, field.Duplicate(p.Child("name"), x.Name))
		}
		seen[x.Name] = true
		if x.LoRAAdapterRef != "" {
			errs = append(errs, objectName(p.Child("loraAdapterRef"), x.LoRAAdapterRef)...)
		}
		errs = append(errs, nonBlank(p.Child("keywords"), x.Keywords)...)
		errs = append(errs, nonBlank(p.Child("examples"), x.Examples)...)
	}
	return errs
}

// FactualCard checks a card whose defaults are filled.
func FactualCard(c *v1alpha1.FactualCard) (errs field.ErrorList) {
	s := &c.Spec
	scope, trig, place := spec.Child("scope"), spec.Child("trigger"), spec.Child("placement")
	if len(s.Scope.Domains) == 0 {
		errs = append(errs, field.Required(scope.Child("domains"), `list the domains, or "*"`))
	}
	for i, d := range s.Scope.Domains {
		if d != "*" {
			errs = append(errs, objectName(scope.Child("domains").Index(i), d)...)
		}
	}
	errs = append(errs, nonBlank(scope.Child("subdomains"), s.Scope.Subdomains)...)
	errs = append(errs, tiers(scope.Child("tiers"), s.Scope.Tiers)...)
	for i, m := range s.Scope.ExecutionModes {
		errs = append(errs, enum(scope.Child("executionModes").Index(i), m, v1alpha1.ExecutionModeLive, v1alpha1.ExecutionModeBatch)...)
	}
	errs = append(errs, enum(trig.Child("mode"), s.Trigger.Mode, v1alpha1.TriggerAlways, v1alpha1.TriggerKeyword, v1alpha1.TriggerSemantic, v1alpha1.TriggerHybrid)...)
	kw, ex := len(s.Trigger.Keywords) > 0, len(s.Trigger.Examples) > 0
	switch s.Trigger.Mode {
	case v1alpha1.TriggerKeyword:
		if !kw {
			errs = append(errs, field.Required(trig.Child("keywords"), "required when trigger.mode is keyword"))
		}
	case v1alpha1.TriggerSemantic:
		if !ex {
			errs = append(errs, field.Required(trig.Child("examples"), "required when trigger.mode is semantic"))
		}
	case v1alpha1.TriggerHybrid:
		if !kw && !ex {
			errs = append(errs, field.Required(trig.Child("keywords"), "keywords or examples are required when trigger.mode is hybrid"))
		}
	}
	errs = append(errs, nonBlank(trig.Child("keywords"), s.Trigger.Keywords)...)
	errs = append(errs, nonBlank(trig.Child("examples"), s.Trigger.Examples)...)
	if s.Trigger.MinScore != nil {
		errs = append(errs, between(trig.Child("minScore"), *s.Trigger.MinScore, 0, 1)...)
	}
	errs = append(errs, enum(place.Child("slot"), s.Placement.Slot, v1alpha1.SlotSystemPrefix, v1alpha1.SlotSystemSuffix, v1alpha1.SlotUserContext)...)
	errs = append(errs, between(place.Child("maxTokenBudget"), s.Placement.MaxTokenBudget, 1, 100000)...)
	if strings.TrimSpace(s.Content) == "" {
		errs = append(errs, field.Required(spec.Child("content"), "must not be blank"))
	}
	return errs
}

// GuardPolicy checks a policy whose defaults are filled.
func GuardPolicy(p *v1alpha1.GuardPolicy) (errs field.ErrorList) {
	s := &p.Spec
	errs = append(errs, enum(spec.Child("failMode"), s.FailMode, v1alpha1.FailModeClosed, v1alpha1.FailModeAudit)...)
	art9 := spec.Child("art9")
	if s.Art9.Threshold != nil {
		errs = append(errs, between(art9.Child("threshold"), *s.Art9.Threshold, 0, 1)...)
	}
	category := func(p *field.Path, c v1alpha1.Art9Category) {
		errs = append(errs, enum(p, string(c), config.Art9Categories...)...)
	}
	for i, c := range s.Art9.DisabledCategories {
		category(art9.Child("disabledCategories").Index(i), c)
	}
	for i, r := range s.Art9.ExtraRules {
		x := art9.Child("extraRules").Index(i)
		category(x.Child("category"), r.Category)
		if !config.ValidArt9Term(r.Term) {
			errs = append(errs, field.Invalid(x.Child("term"), field.OmitValueType{}, fmt.Sprintf("must have 1 to %d words with letters or digits, in up to 128 characters", config.MaxArt9TermWords)))
		}
		errs = append(errs, between(x.Child("weight"), r.Weight, 0, 1)...)
	}
	if v := s.FinOps.MaxReqCostUSD; v != nil && *v < 0 {
		errs = append(errs, field.Invalid(spec.Child("finops", "maxReqCostUSD"), *v, "must not be negative"))
	}
	lg := spec.Child("loopGuard")
	if v := s.LoopGuard.MaxToolRepeats; v != nil {
		errs = append(errs, between(lg.Child("maxToolRepeats"), *v, 0, 1000)...)
	}
	if v := s.LoopGuard.MaxIdenticalRequests; v != nil {
		errs = append(errs, between(lg.Child("maxIdenticalRequests"), *v, 0, 100000)...)
	}
	return append(errs, between(lg.Child("windowSeconds"), s.LoopGuard.WindowSeconds, 1, 86400)...)
}

// GuardPolicyWarnings reports settings that weaken the fail-closed defaults.
func GuardPolicyWarnings(p *v1alpha1.GuardPolicy) (w []string) {
	s := &p.Spec
	if s.PII.Redact != nil && !*s.PII.Redact {
		w = append(w, "spec.pii.redact is false: personal data reaches the backends unredacted")
	}
	if s.FailMode == v1alpha1.FailModeAudit {
		w = append(w, "spec.failMode is audit: violations are recorded but not blocked")
	}
	return w
}

// TopologyGateway checks a gateway whose defaults are filled. References to objects that do not exist are not errors: they are
// reported in the status, because objects may be created in any order.
func TopologyGateway(g *v1alpha1.TopologyGateway) (errs field.ErrorList) {
	s := &g.Spec
	if s.Replicas != nil {
		errs = append(errs, between(spec.Child("replicas"), *s.Replicas, 0, 50)...)
	}
	img := spec.Child("image")
	if !repositoryRE.MatchString(s.Image.Repository) {
		errs = append(errs, field.Invalid(img.Child("repository"), s.Image.Repository, "must be an image name without tag or digest"))
	}
	if !tagRE.MatchString(s.Image.Tag) {
		errs = append(errs, field.Invalid(img.Child("tag"), s.Image.Tag, "must be a tag, or a digest such as sha256: and 64 hexadecimal digits"))
	}
	bp := spec.Child("backends")
	if len(s.Backends) == 0 {
		errs = append(errs, field.Required(bp, "at least one backend is required"))
	}
	seen := map[string]bool{}
	for i, b := range s.Backends {
		errs = append(errs, objectName(bp.Index(i).Child("name"), b.Name)...)
		if seen[b.Name] {
			errs = append(errs, field.Duplicate(bp.Index(i).Child("name"), b.Name))
		}
		seen[b.Name] = true
		if b.Priority != nil && *b.Priority < 0 {
			errs = append(errs, field.Invalid(bp.Index(i).Child("priority"), *b.Priority, "must not be negative"))
		}
	}
	if s.PolicyRef != "" {
		errs = append(errs, objectName(spec.Child("policyRef"), s.PolicyRef)...)
	}
	for _, x := range []struct {
		name string
		sel  *metav1.LabelSelector
	}{{"domainSelector", s.DomainSelector}, {"factualCardSelector", s.FactualCardSelector}, {"loraSelector", s.LoRASelector},
		{"teamPolicySelector", s.TeamPolicySelector}} {
		errs = append(errs, metav1validation.ValidateLabelSelector(x.sel, metav1validation.LabelSelectorValidationOptions{}, spec.Child(x.name))...)
	}
	r, rp := &s.Routing, spec.Child("routing")
	errs = append(errs, enum(rp.Child("mode"), r.Mode, v1alpha1.RoutingModeAuto, v1alpha1.RoutingModeSemantic, v1alpha1.RoutingModeLexical)...)
	if r.HybridMargin != nil {
		errs = append(errs, between(rp.Child("hybridMargin"), *r.HybridMargin, 0, 1)...)
	}
	for _, x := range []struct {
		name string
		v    *int32
	}{{"sessionPinningTTLSeconds", r.SessionPinningTTLSeconds}, {"cacheMaxEntries", r.CacheMaxEntries}, {"maxCardTokensPerRequest", r.MaxCardTokensPerRequest}} {
		if x.v != nil && *x.v < 0 {
			errs = append(errs, field.Invalid(rp.Child(x.name), *x.v, "must not be negative"))
		}
	}
	off, op := &s.Endpoints.Batch.Offpeak, spec.Child("endpoints", "batch", "offpeak")
	if msg := checkSchedule(off.Schedule); msg != "" {
		errs = append(errs, field.Invalid(op.Child("schedule"), off.Schedule, msg))
	}
	if q, err := resource.ParseQuantity(off.StorageSize); err != nil || q.Sign() <= 0 {
		errs = append(errs, field.Invalid(op.Child("storageSize"), off.StorageSize, "must be a positive quantity such as 2Gi"))
	}
	if off.StorageClassName != "" {
		errs = append(errs, objectName(op.Child("storageClassName"), off.StorageClassName)...)
	}
	ap := spec.Child("gatewayAuth", "apiKeySecretRef")
	errs = append(errs, optionalSecretKey(ap, s.GatewayAuth.APIKeySecretRef)...)
	if !s.GatewayAuth.APIKeySecretRef.IsSet() {
		o := s.GatewayAuth.OIDC
		oidc := o != nil && o.Enabled
		switch {
		case oidc && o.AllowAPIKeyFallback:
			errs = append(errs, field.Required(ap, "required when oidc.allowAPIKeyFallback is true"))
		case oidc && s.Endpoints.Batch.Enabled && off.Enabled:
			errs = append(errs, field.Required(ap, "required for the off-peak store when oidc.enabled is true"))
		case s.GatewayAuth.Enabled && !oidc && (s.GatewayAuth.APIKeySecretRef == nil || s.GatewayAuth.APIKeySecretRef.Name == ""):
			errs = append(errs, field.Required(ap, "required when gatewayAuth.enabled is true"))
		}
	}
	errs = append(errs, oidcAuth(spec.Child("gatewayAuth", "oidc"), s.GatewayAuth.OIDC)...)
	errs = append(errs, budgets(spec.Child("budgets"), s.Budgets)...)
	errs = append(errs, optionalSecretKey(spec.Child("adminAPI", "authSecretRef"), s.AdminAPI.AuthSecretRef)...)
	for i, o := range s.AdminAPI.CORSOrigins {
		if !originRE.MatchString(o) {
			errs = append(errs, field.Invalid(spec.Child("adminAPI", "corsOrigins").Index(i), o, `must be an origin such as https://example.com, or "*"`))
		}
	}
	svc := spec.Child("service")
	errs = append(errs, between(svc.Child("port"), s.Service.Port, 1, 65535)...)
	errs = append(errs, between(svc.Child("adminPort"), s.Service.AdminPort, 1, 65535)...)
	if s.Service.Port == s.Service.AdminPort {
		errs = append(errs, field.Invalid(svc.Child("adminPort"), s.Service.AdminPort, "must differ from service.port"))
	}
	as := spec.Child("autoscaling")
	errs = append(errs, between(as.Child("minReplicas"), s.Autoscaling.MinReplicas, 1, 50)...)
	errs = append(errs, between(as.Child("maxReplicas"), s.Autoscaling.MaxReplicas, 1, 500)...)
	if s.Autoscaling.MinReplicas > s.Autoscaling.MaxReplicas {
		errs = append(errs, field.Invalid(as.Child("minReplicas"), s.Autoscaling.MinReplicas, "must not exceed maxReplicas"))
	}
	if v := s.PDB.MinAvailable; v != nil && *v < 0 {
		errs = append(errs, field.Invalid(spec.Child("pdb", "minAvailable"), *v, "must not be negative"))
	}
	return errs
}

func plainURL(p *field.Path, v string, query bool) field.ErrorList {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		(!query && (u.RawQuery != "" || u.ForceQuery)) {
		return field.ErrorList{field.Invalid(p, field.OmitValueType{}, "must be an http(s) URL without credentials, query or fragment")}
	}
	return nil
}

func oidcAuth(p *field.Path, o *v1alpha1.OIDCAuth) (errs field.ErrorList) {
	if o == nil {
		return nil
	}
	for i, a := range o.AllowedAlgorithms {
		errs = append(errs, enum(p.Child("allowedAlgorithms").Index(i), string(a), config.JWTAlgorithms...)...)
	}
	errs = append(errs, between(p.Child("jwksRefreshSeconds"), o.JWKSRefreshSeconds, 30, 86400)...)
	if o.ClockSkewSeconds != nil {
		errs = append(errs, between(p.Child("clockSkewSeconds"), *o.ClockSkewSeconds, 0, 300)...)
	}
	if !o.Enabled {
		return errs
	}
	if o.IssuerURL == "" {
		errs = append(errs, field.Required(p.Child("issuerURL"), "required when oidc.enabled is true"))
	} else {
		errs = append(errs, plainURL(p.Child("issuerURL"), o.IssuerURL, false)...)
	}
	if o.JWKSURL != "" {
		errs = append(errs, plainURL(p.Child("jwksURL"), o.JWKSURL, true)...)
	}
	if strings.TrimSpace(o.Audience) == "" {
		errs = append(errs, field.Required(p.Child("audience"), "required when oidc.enabled is true"))
	}
	return errs
}

// UnreachableIssuer returns the host with the keys of the identity provider when the NetworkPolicy only lets the pods reach the cluster
// and that host looks like one outside, or "". Rules match addresses and not names, so the operator cannot open the way to one host:
// opening it to all would break the promise of allowExternalEgress.
func UnreachableIssuer(g *v1alpha1.TopologyGateway) string {
	o, n := g.Spec.GatewayAuth.OIDC, &g.Spec.NetworkPolicy
	if o == nil || !o.Enabled || !n.Enabled || n.AllowExternalEgress == nil || *n.AllowExternalEgress {
		return ""
	}
	v := o.JWKSURL
	if v == "" {
		v = o.IssuerURL
	}
	u, err := url.Parse(v)
	if err != nil {
		return ""
	}
	h := strings.TrimSuffix(u.Hostname(), ".")
	if !strings.Contains(h, ".") || strings.HasSuffix(h, ".svc") || strings.Contains(h, ".svc.") {
		return ""
	}
	return h
}

func budgets(p *field.Path, b *v1alpha1.GatewayBudgets) (errs field.ErrorList) {
	if b == nil {
		return nil
	}
	errs = append(errs, between(p.Child("evaluationIntervalSeconds"), b.EvaluationIntervalSeconds, 5, 3600)...)
	errs = append(errs, enum(p.Child("onMetricsUnavailable"), b.OnMetricsUnavailable, v1alpha1.MetricsKeepLast, v1alpha1.MetricsAllow, v1alpha1.MetricsDegradeToLocal)...)
	errs = append(errs, optionalSecretKey(p.Child("authSecretRef"), b.AuthSecretRef)...)
	if !b.Enabled {
		return errs
	}
	if b.PrometheusURL == "" {
		return append(errs, field.Required(p.Child("prometheusURL"), "required when budgets.enabled is true"))
	}
	return append(errs, plainURL(p.Child("prometheusURL"), b.PrometheusURL, false)...)
}

// TeamPolicy checks a team policy whose defaults are filled.
func TeamPolicy(t *v1alpha1.TeamPolicy) (errs field.ErrorList) {
	s := &t.Spec
	m := spec.Child("match")
	if !s.Match.Default && len(s.Match.OIDCGroups) == 0 && len(s.Match.OIDCSubjects) == 0 {
		errs = append(errs, field.Required(m, "set oidcGroups, oidcSubjects or default"))
	}
	errs = append(errs, nonBlank(m.Child("oidcGroups"), s.Match.OIDCGroups)...)
	errs = append(errs, nonBlank(m.Child("oidcSubjects"), s.Match.OIDCSubjects)...)
	if v := s.Priority; v != nil {
		errs = append(errs, between(spec.Child("priority"), *v, 0, 1000000)...)
	}
	a := spec.Child("access")
	if s.Access.MaxTier != "" {
		errs = append(errs, tier(a.Child("maxTier"), s.Access.MaxTier)...)
	}
	for i, d := range s.Access.AllowedDomains {
		errs = append(errs, objectName(a.Child("allowedDomains").Index(i), d)...)
	}
	for i, e := range s.Access.AllowedEndpoints {
		errs = append(errs, enum(a.Child("allowedEndpoints").Index(i), string(e), config.EndpointNames...)...)
	}
	if v := s.Access.MaxReqCostUSD; v != nil && !(*v >= 0) {
		errs = append(errs, field.Invalid(a.Child("maxReqCostUSD"), *v, "must not be negative"))
	}
	b := s.Budget
	if b == nil {
		return errs
	}
	p := spec.Child("budget")
	errs = append(errs, enum(p.Child("window"), b.Window, "24h", "7d", "30d")...)
	if b.Enabled && !(b.LimitUSD > 0) {
		errs = append(errs, field.Invalid(p.Child("limitUSD"), b.LimitUSD, "must be greater than 0 when budget.enabled is true"))
	}
	errs = append(errs, between(p.Child("softThresholdPct"), b.SoftThresholdPct, 1, 99)...)
	errs = append(errs, between(p.Child("hardThresholdPct"), b.HardThresholdPct, 1, 1000)...)
	if b.HardThresholdPct < b.SoftThresholdPct {
		errs = append(errs, field.Invalid(p.Child("hardThresholdPct"), b.HardThresholdPct, "must not be lower than softThresholdPct"))
	}
	errs = append(errs, enum(p.Child("softAction"), b.SoftAction, v1alpha1.SoftActionDowngrade, v1alpha1.SoftActionLocalOnly, v1alpha1.SoftActionAlertOnly)...)
	errs = append(errs, enum(p.Child("hardAction"), b.HardAction, v1alpha1.HardActionBlock, v1alpha1.HardActionLocalOnly)...)
	return append(errs, tier(p.Child("softMaxTier"), b.SoftMaxTier)...)
}

// TopologyGatewayWarnings reports settings that are legal but rarely intended.
func TopologyGatewayWarnings(g *v1alpha1.TopologyGateway) (w []string) {
	s := &g.Spec
	if ref := s.Routing.EmbeddingBackendRef; ref != "" && !slices.ContainsFunc(s.Backends, func(b v1alpha1.GatewayBackendRef) bool { return b.Name == ref }) {
		w = append(w, "spec.routing.embeddingBackendRef is not one of spec.backends: the gateway will route lexically")
	}
	oidc := s.GatewayAuth.OIDC != nil && s.GatewayAuth.OIDC.Enabled
	if o := s.GatewayAuth.OIDC; oidc {
		if strings.HasPrefix(o.IssuerURL, "http://") || strings.HasPrefix(o.JWKSURL, "http://") {
			w = append(w, "spec.gatewayAuth.oidc uses plain http: whoever controls the network can replace the keys and sign any token")
		}
		if s.GatewayAuth.APIKeySecretRef.IsSet() && !o.AllowAPIKeyFallback {
			w = append(w, "spec.gatewayAuth.apiKeySecretRef does not open the gateway while oidc.allowAPIKeyFallback is false")
		}
	}
	if h := UnreachableIssuer(g); h != "" {
		w = append(w, fmt.Sprintf("spec.networkPolicy.allowExternalEgress is false: the pods cannot read the keys of the identity provider at %q unless it runs in this cluster", h))
	}
	if b := s.Budgets; b != nil && b.Enabled && b.AuthSecretRef.IsSet() && strings.HasPrefix(b.PrometheusURL, "http://") {
		w = append(w, "spec.budgets.prometheusURL uses plain http: the token travels unencrypted")
	}
	if !s.GatewayAuth.Enabled && !oidc && s.Service.Type != corev1.ServiceTypeClusterIP {
		w = append(w, "spec.gatewayAuth is disabled on a Service reachable from outside the cluster")
	}
	if !s.AdminAPI.AuthSecretRef.IsSet() && s.Service.Type != corev1.ServiceTypeClusterIP {
		w = append(w, "spec.adminAPI.authSecretRef is not set on a Service reachable from outside the cluster")
	}
	n := int32(0)
	if s.Replicas != nil {
		n = *s.Replicas
	}
	if s.Autoscaling.Enabled {
		n = s.Autoscaling.MinReplicas
	}
	if n > 0 && s.PDB.Enabled != nil && *s.PDB.Enabled && s.PDB.MinAvailable != nil && *s.PDB.MinAvailable >= n {
		w = append(w, "spec.pdb.minAvailable is not lower than the number of replicas: node drains will block")
	}
	if s.Endpoints.Batch.Offpeak.Enabled && !s.Endpoints.Batch.Enabled {
		w = append(w, "spec.endpoints.batch.offpeak has no effect while spec.endpoints.batch.enabled is false")
	}
	return w
}

// TopologyGatewayUpdateWarnings reports changes that will not have the effect they suggest.
func TopologyGatewayUpdateWarnings(old, g *v1alpha1.TopologyGateway) (w []string) {
	a, b := &old.Spec.Endpoints.Batch, &g.Spec.Endpoints.Batch
	wasOn, isOn := a.Enabled && a.Offpeak.Enabled, b.Enabled && b.Offpeak.Enabled
	if wasOn && !isOn {
		w = append(w, "disabling the off-peak store deletes its volume and every stored task")
	}
	if !wasOn || !isOn {
		return w
	}
	x, err1 := resource.ParseQuantity(a.Offpeak.StorageSize)
	y, err2 := resource.ParseQuantity(b.Offpeak.StorageSize)
	if err1 == nil && err2 == nil && y.Cmp(x) < 0 {
		w = append(w, "spec.endpoints.batch.offpeak.storageSize shrinks: volumes never shrink, the current size stays")
	}
	if a.Offpeak.StorageClassName != b.Offpeak.StorageClassName {
		w = append(w, "spec.endpoints.batch.offpeak.storageClassName only applies to new volumes")
	}
	return w
}

// checkSchedule catches the usual mistakes; the API server has the last word when the CronJob is written.
func checkSchedule(s string) string {
	switch {
	case strings.Contains(s, "TZ"):
		return "must not set a time zone, schedules are UTC"
	case strings.HasPrefix(s, "@"):
		if slices.Contains(cronMacros, s) || strings.HasPrefix(s, "@every ") {
			return ""
		}
		return "unknown macro"
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return "must have 5 fields"
	}
	for _, x := range f {
		if !cronFieldRE.MatchString(x) {
			return "must be a cron expression"
		}
	}
	return ""
}

// SecretKeyRef checks a reference to a key of a Secret.
func SecretKeyRef(r *v1alpha1.SecretKeyRef) field.ErrorList {
	return secretKey(field.NewPath("secretKeyRef"), r.Name, r.Key)
}
