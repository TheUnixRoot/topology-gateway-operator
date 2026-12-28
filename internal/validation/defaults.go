package validation

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

// Data-plane image of a gateway that does not choose one.
const (
	DefaultImageRepository = "ghcr.io/theunixroot/topology-gateway"
	DefaultImageTag        = "latest"
)

func def[T comparable](p *T, v T) {
	var zero T
	if *p == zero {
		*p = v
	}
}

func defp[T any](p **T, v T) {
	if *p == nil {
		*p = &v
	}
}

// The Default functions fill the same values as the CRD schemas, so that code never meets a nil pointer whatever the origin of
// the object.

// DefaultInferenceBackend fills the optional fields of a backend.
func DefaultInferenceBackend(b *v1alpha1.InferenceBackend) {
	s := &b.Spec
	def(&s.Auth.Mode, v1alpha1.AuthModeSecret)
	def(&s.Protocol, v1alpha1.ProtocolOpenAI)
	def(&s.Tier, v1alpha1.TierBase)
	def(&s.TimeoutSeconds, 60)
	def(&s.CircuitBreaker.FailureThreshold, 3)
	def(&s.CircuitBreaker.OpenDurationSeconds, 30)
	if d := s.Decision; d != nil {
		def(&d.Endpoint, "/systemone")
		def(&d.TimeoutSeconds, 10)
	}
	if d := s.Diffusion; d != nil {
		def(&d.Endpoint, "/images/generations")
		def(&d.DefaultSize, "1024x1024")
		def(&d.MaxSteps, 28)
	}
	if x := s.Batch; x != nil {
		def(&x.Mode, v1alpha1.BatchModeOffpeak)
		def(&x.ProviderEndpoint, "/batches")
		def(&x.WindowUTC, "00:30-08:30")
		def(&x.MaxConcurrency, 8)
		def(&x.RetentionHours, 72)
		defp(&x.DiscountFactor, 0.5)
	}
}

// DefaultLoRAAdapter fills the optional fields of an adapter.
func DefaultLoRAAdapter(l *v1alpha1.LoRAAdapter) {
	defp(&l.Spec.Enabled, true)
	def(&l.Spec.InjectionMode, v1alpha1.LoRAInjectionHeader)
	def(&l.Spec.HeaderName, "X-LoRA-Adapter")
	def(&l.Spec.FallbackPolicy, v1alpha1.LoRAFallbackBaseModel)
}

// DefaultDomain fills the optional fields of a domain.
func DefaultDomain(d *v1alpha1.Domain) { defp(&d.Spec.Enabled, true) }

// DefaultFactualCard fills the optional fields of a card.
func DefaultFactualCard(c *v1alpha1.FactualCard) {
	s := &c.Spec
	defp(&s.Enabled, true)
	def(&s.Trigger.Mode, v1alpha1.TriggerAlways)
	defp(&s.Trigger.MinScore, 0.72)
	def(&s.Placement.Slot, v1alpha1.SlotSystemSuffix)
	defp(&s.Placement.Priority, 100)
	def(&s.Placement.MaxTokenBudget, 350)
}

// DefaultGuardPolicy fills the optional fields of a policy.
func DefaultGuardPolicy(p *v1alpha1.GuardPolicy) {
	s := &p.Spec
	def(&s.FailMode, v1alpha1.FailModeClosed)
	defp(&s.PII.Redact, true)
	defp(&s.PII.RehydrateResponse, true)
	defp(&s.Art9.Block, true)
	defp(&s.Art9.Threshold, 0.7)
	defp(&s.FinOps.MaxReqCostUSD, 1)
	defp(&s.LoopGuard.MaxToolRepeats, 5)
	defp(&s.LoopGuard.MaxIdenticalRequests, 5)
	def(&s.LoopGuard.WindowSeconds, 60)
	defp(&s.LoopGuard.DetectTextStreamLoops, true)
}

// DefaultTeamPolicy fills the optional fields of a team policy.
func DefaultTeamPolicy(t *v1alpha1.TeamPolicy) {
	s := &t.Spec
	defp(&s.Enabled, true)
	defp(&s.Priority, 100)
	if b := s.Budget; b != nil {
		def(&b.Window, "24h")
		def(&b.SoftThresholdPct, 80)
		def(&b.SoftAction, v1alpha1.SoftActionDowngrade)
		def(&b.SoftMaxTier, v1alpha1.TierBase)
		def(&b.HardThresholdPct, 100)
		def(&b.HardAction, v1alpha1.HardActionBlock)
	}
}

// DefaultTopologyGateway fills the optional fields of a gateway.
func DefaultTopologyGateway(g *v1alpha1.TopologyGateway) {
	s := &g.Spec
	defp(&s.Replicas, 2)
	def(&s.Image.Repository, DefaultImageRepository)
	def(&s.Image.Tag, DefaultImageTag)
	def(&s.Image.PullPolicy, corev1.PullIfNotPresent)
	for i := range s.Backends {
		defp(&s.Backends[i].Priority, 1)
	}
	r := &s.Routing
	def(&r.Mode, v1alpha1.RoutingModeAuto)
	defp(&r.VSREnabled, true)
	defp(&r.HybridMargin, 0.06)
	defp(&r.SessionPinningTTLSeconds, 1800)
	defp(&r.CacheMaxEntries, 2048)
	def(&r.DefaultDomain, "general")
	defp(&r.MaxCardTokensPerRequest, 1200)
	e := &s.Endpoints
	defp(&e.Chat, true)
	defp(&e.SystemOne, true)
	defp(&e.Images, true)
	defp(&e.Responses, true)
	defp(&e.Messages, true)
	def(&e.Batch.Offpeak.Schedule, "30 0 * * *")
	def(&e.Batch.Offpeak.StorageSize, "2Gi")
	if o := s.GatewayAuth.OIDC; o != nil {
		if len(o.AllowedAlgorithms) == 0 {
			o.AllowedAlgorithms = []v1alpha1.JWTAlgorithm{"RS256", "ES256", "EdDSA"}
		}
		def(&o.UsernameClaim, "email")
		def(&o.GroupsClaim, "groups")
		def(&o.JWKSRefreshSeconds, 300)
		defp(&o.ClockSkewSeconds, 30)
	}
	if b := s.Budgets; b != nil {
		def(&b.EvaluationIntervalSeconds, 30)
		def(&b.OnMetricsUnavailable, v1alpha1.MetricsKeepLast)
	}
	def(&s.Service.Type, corev1.ServiceTypeClusterIP)
	def(&s.Service.Port, 8080)
	def(&s.Service.AdminPort, 9090)
	def(&s.Autoscaling.MinReplicas, 2)
	def(&s.Autoscaling.MaxReplicas, 10)
	def(&s.Autoscaling.TargetCPUUtilizationPercentage, 75)
	defp(&s.PDB.Enabled, true)
	defp(&s.PDB.MinAvailable, 1)
	defp(&s.NetworkPolicy.AllowExternalEgress, true)
	defp(&s.Metrics.Enabled, true)
}
