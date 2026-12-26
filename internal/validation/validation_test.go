package validation

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

func p[T any](v T) *T { return &v }

// run applies each change to a fresh valid object and compares the paths of the errors.
func run[T any](t *testing.T, fresh func() *T, fill func(*T), check func(*T) field.ErrorList, cases []tc[T]) {
	t.Helper()
	o := fresh()
	fill(o)
	if errs := check(o); len(errs) > 0 {
		t.Fatalf("the base object is invalid: %v", errs)
	}
	for _, c := range cases {
		o := fresh()
		fill(o)
		c.change(o)
		var got []string
		for _, e := range check(o) {
			got = append(got, e.Field)
			if strings.Contains(e.Error(), "hunter2") {
				t.Errorf("%s: the message repeats the value: %v", c.name, e)
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: errors in %q, want %q", c.name, s, c.want)
		}
	}
}

type tc[T any] struct {
	name   string
	change func(*T)
	want   string
}

func backend() *v1alpha1.InferenceBackend {
	return &v1alpha1.InferenceBackend{Spec: v1alpha1.InferenceBackendSpec{BaseURL: "https://api.example.com/v1", Capabilities: []v1alpha1.Capability{"chat"},
		Models: v1alpha1.BackendModels{Chat: "m"}, Auth: v1alpha1.BackendAuth{TokenSecretRef: &v1alpha1.SecretKeyRef{Name: "s", Key: "k"}},
		Decision: &v1alpha1.BackendDecision{}, Diffusion: &v1alpha1.BackendDiffusion{}, Batch: &v1alpha1.BackendBatch{}}}
}

func TestInferenceBackend(t *testing.T) {
	type B = v1alpha1.InferenceBackend
	run(t, backend, DefaultInferenceBackend, InferenceBackend, []tc[B]{
		{"scheme", func(b *B) { b.Spec.BaseURL = "ftp://x/hunter2" }, "spec.baseURL"},
		{"credentials", func(b *B) { b.Spec.BaseURL = "https://a:hunter2@x" }, "spec.baseURL"},
		{"query", func(b *B) { b.Spec.BaseURL = "https://x/v1?key=hunter2" }, "spec.baseURL"},
		{"empty query", func(b *B) { b.Spec.BaseURL = "https://x/v1?" }, "spec.baseURL"},
		{"port without host", func(b *B) { b.Spec.BaseURL = "https://:80" }, "spec.baseURL"},
		{"no reference", func(b *B) { b.Spec.Auth.TokenSecretRef = nil }, "spec.auth.tokenSecretRef"},
		{"no reference needed", func(b *B) { b.Spec.Auth = v1alpha1.BackendAuth{Mode: "none"} }, ""},
		{"odd reference", func(b *B) { b.Spec.Auth.TokenSecretRef = &v1alpha1.SecretKeyRef{Name: "A/b", Key: ".."} }, "spec.auth.tokenSecretRef.name spec.auth.tokenSecretRef.key"},
		{"no capabilities", func(b *B) { b.Spec.Capabilities = nil }, "spec.capabilities"},
		{"capabilities", func(b *B) { b.Spec.Capabilities = []v1alpha1.Capability{"chat", "fly", "chat"} }, "spec.capabilities[1] spec.capabilities[2]"},
		{"tier", func(b *B) { b.Spec.Tier = "xs" }, "spec.tier"},
		{"window", func(b *B) { b.Spec.Batch.WindowUTC = "25:00-01:00" }, "spec.batch.windowUTC"},
		{"path", func(b *B) { b.Spec.Diffusion.Endpoint = "/a/../b" }, "spec.diffusion.endpoint"},
		{"other host", func(b *B) { b.Spec.Batch.ProviderEndpoint = "//evil/batches" }, "spec.batch.providerEndpoint"},
		{"price", func(b *B) { b.Spec.Pricing.OutputPer1M = -1 }, "spec.pricing.outputPer1M"},
		{"timeout", func(b *B) { b.Spec.TimeoutSeconds = 0 }, "spec.timeoutSeconds"},
	})
	b := backend()
	DefaultInferenceBackend(b)
	if w := InferenceBackendWarnings(b); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
	b.Spec.BaseURL, b.Spec.Capabilities = "http://x/v1", append(b.Spec.Capabilities, "embeddings")
	if w := InferenceBackendWarnings(b); len(w) != 2 {
		t.Errorf("warnings: %v", w)
	}
}

func TestLoRAAdapter(t *testing.T) {
	type L = v1alpha1.LoRAAdapter
	run(t, func() *L { return &L{Spec: v1alpha1.LoRAAdapterSpec{BackendRef: "b", AdapterName: "org/a@1"}} }, DefaultLoRAAdapter, LoRAAdapter, []tc[L]{
		{"backend", func(l *L) { l.Spec.BackendRef = "" }, "spec.backendRef"},
		{"adapter", func(l *L) { l.Spec.AdapterName = "a\r\nX: y" }, "spec.adapterName"},
		{"stolen header", func(l *L) { l.Spec.HeaderName = "AUTHORIZATION" }, "spec.headerName"},
		{"unused header", func(l *L) { l.Spec.HeaderName, l.Spec.InjectionMode = "a b", "model-name" }, ""},
		{"enums", func(l *L) { l.Spec.InjectionMode, l.Spec.FallbackPolicy = "body", "maybe" }, "spec.injectionMode spec.fallbackPolicy"},
	})
}

func TestDomain(t *testing.T) {
	type D = v1alpha1.Domain
	run(t, func() *D { return &D{Spec: v1alpha1.DomainSpec{Description: "d"}} }, DefaultDomain, Domain, []tc[D]{
		{"blank", func(d *D) { d.Spec.Description, d.Spec.Keywords = "\t", []string{"a", " "} }, "spec.description spec.keywords[1]"},
		{"tier", func(d *D) { d.Spec.PreferredTier = "huge" }, "spec.preferredTier"},
		{"subdomains", func(d *D) {
			d.Spec.Subdomains = []v1alpha1.Subdomain{{Name: "a"}, {Name: "a"}, {Name: "B/c", LoRAAdapterRef: "No!"}}
		}, "spec.subdomains[1].name spec.subdomains[2].name spec.subdomains[2].loraAdapterRef"},
	})
}

func TestFactualCard(t *testing.T) {
	type C = v1alpha1.FactualCard
	run(t, func() *C {
		return &C{Spec: v1alpha1.FactualCardSpec{Scope: v1alpha1.CardScope{Domains: []string{"*"}}, Content: "hunter2"}}
	}, DefaultFactualCard, FactualCard, []tc[C]{
		{"domains", func(c *C) { c.Spec.Scope.Domains = nil }, "spec.scope.domains"},
		{"keyword", func(c *C) { c.Spec.Trigger.Mode = "keyword" }, "spec.trigger.keywords"},
		{"semantic", func(c *C) { c.Spec.Trigger.Mode = "semantic" }, "spec.trigger.examples"},
		{"hybrid", func(c *C) { c.Spec.Trigger.Mode = "hybrid" }, "spec.trigger.keywords"},
		{"hybrid with examples", func(c *C) { c.Spec.Trigger.Mode, c.Spec.Trigger.Examples = "hybrid", []string{"x"} }, ""},
		{"score", func(c *C) { c.Spec.Trigger.MinScore = p(1.01) }, "spec.trigger.minScore"},
		{"scope", func(c *C) {
			c.Spec.Scope.Tiers, c.Spec.Scope.ExecutionModes = []v1alpha1.Tier{"q"}, []v1alpha1.ExecutionMode{"q"}
		}, "spec.scope.tiers[0] spec.scope.executionModes[0]"},
		{"placement", func(c *C) { c.Spec.Placement.Slot, c.Spec.Placement.MaxTokenBudget = "top", -1 }, "spec.placement.slot spec.placement.maxTokenBudget"},
		{"content", func(c *C) { c.Spec.Content = " \n" }, "spec.content"},
	})
}

func TestGuardPolicy(t *testing.T) {
	type G = v1alpha1.GuardPolicy
	rule := func(term string) func(*G) {
		return func(g *G) { g.Spec.Art9.ExtraRules = []v1alpha1.Art9Rule{{Category: "HEALTH", Term: term, Weight: 1}} }
	}
	run(t, func() *G { return &G{} }, DefaultGuardPolicy, GuardPolicy, []tc[G]{
		{"mode", func(g *G) { g.Spec.FailMode = "open" }, "spec.failMode"},
		{"threshold", func(g *G) { g.Spec.Art9.Threshold = p(-0.1) }, "spec.art9.threshold"},
		{"category", func(g *G) { g.Spec.Art9.DisabledCategories = []v1alpha1.Art9Category{"AGE"} }, "spec.art9.disabledCategories[0]"},
		{"eight words", rule("a b c d e f g h"), ""},
		{"nine words", rule("a b c d e f g h i"), "spec.art9.extraRules[0].term"},
		{"no words", rule("!!"), "spec.art9.extraRules[0].term"},
		{"ordinal indicators", rule("ªº"), "spec.art9.extraRules[0].term"},
		{"long term", rule(strings.Repeat("a", 129)), "spec.art9.extraRules[0].term"},
		{"limits", func(g *G) { g.Spec.FinOps.MaxReqCostUSD, g.Spec.LoopGuard.WindowSeconds = p(-1.0), 0 }, "spec.finops.maxReqCostUSD spec.loopGuard.windowSeconds"},
	})
	g := &G{}
	DefaultGuardPolicy(g)
	if w := GuardPolicyWarnings(g); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
}

func gateway() *v1alpha1.TopologyGateway {
	return &v1alpha1.TopologyGateway{Spec: v1alpha1.TopologyGatewaySpec{Backends: []v1alpha1.GatewayBackendRef{{Name: "b"}}}}
}

func TestTopologyGateway(t *testing.T) {
	type G = v1alpha1.TopologyGateway
	off := func(change func(*v1alpha1.OffpeakBatch)) func(*G) {
		return func(g *G) { change(&g.Spec.Endpoints.Batch.Offpeak) }
	}
	schedule := func(s string) func(*G) { return off(func(o *v1alpha1.OffpeakBatch) { o.Schedule = s }) }
	const sched = "spec.endpoints.batch.offpeak.schedule"
	run(t, gateway, DefaultTopologyGateway, TopologyGateway, []tc[G]{
		{"no backends", func(g *G) { g.Spec.Backends = nil }, "spec.backends"},
		{"backends", func(g *G) { g.Spec.Backends = append(g.Spec.Backends, v1alpha1.GatewayBackendRef{Name: "b"}) }, "spec.backends[1].name"},
		{"image", func(g *G) { g.Spec.Image.Repository, g.Spec.Image.Tag = "a@b", "x/y" }, "spec.image.repository spec.image.tag"},
		{"digest", func(g *G) { g.Spec.Image.Tag = "sha256:" + strings.Repeat("0a", 32) }, ""},
		{"short digest", func(g *G) { g.Spec.Image.Tag = "sha256:0123" }, "spec.image.tag"},
		{"two tags", func(g *G) { g.Spec.Image.Tag = "v1:2" }, "spec.image.tag"},
		{"registry with port", func(g *G) {
			g.Spec.Image.Repository, g.Spec.Image.Tag = "localhost:5000/my_team/gateway--x", "V1.2_rc-3"
		}, ""},
		{"registry address", func(g *G) { g.Spec.Image.Repository = "[2001:db8::1]:5000/gateway" }, ""},
		{"short name", func(g *G) { g.Spec.Image.Repository = "gateway" }, ""},
		{"tag in the repository", func(g *G) { g.Spec.Image.Repository = "ghcr.io/acme/gateway:v1.2" }, "spec.image.repository"},
		{"tag after a port", func(g *G) { g.Spec.Image.Repository = "localhost:5000/gateway:v1" }, "spec.image.repository"},
		{"URL as repository", func(g *G) { g.Spec.Image.Repository = "https://ghcr.io/acme/gateway" }, "spec.image.repository"},
		{"upper case path", func(g *G) { g.Spec.Image.Repository = "ghcr.io/Acme/gateway" }, "spec.image.repository"},
		{"selector", func(g *G) {
			g.Spec.DomainSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Near"}}}
		}, "spec.domainSelector.matchExpressions[0].operator"},
		{"auth", func(g *G) { g.Spec.GatewayAuth.Enabled = true }, "spec.gatewayAuth.apiKeySecretRef"},
		{"half a reference", func(g *G) { g.Spec.AdminAPI.AuthSecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "a"} }, "spec.adminAPI.authSecretRef.key"},
		{"origins", func(g *G) { g.Spec.AdminAPI.CORSOrigins = []string{"*", "https://a.example", "https://a.example/path"} }, "spec.adminAPI.corsOrigins[2]"},
		{"ports", func(g *G) { g.Spec.Service.AdminPort = 8080 }, "spec.service.adminPort"},
		{"scale", func(g *G) { g.Spec.Autoscaling.MinReplicas = 11 }, "spec.autoscaling.minReplicas"},
		{"storage", off(func(o *v1alpha1.OffpeakBatch) { o.StorageSize = "0" }), "spec.endpoints.batch.offpeak.storageSize"},
		{"macro", schedule("@hourly"), ""},
		{"ranges", schedule("*/5 0-8 1,15 JAN-MAR MON"), ""},
		{"unknown macro", schedule("@noon"), sched},
		{"four fields", schedule("0 0 * *"), sched},
		{"zone", schedule("TZ=UTC 0 0 * * *"), sched},
		{"shell", schedule("0 0 * * $(id)"), sched},
	})
}

func TestTopologyGatewayWarnings(t *testing.T) {
	g := gateway()
	DefaultTopologyGateway(g)
	if w := TopologyGatewayWarnings(g); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
	g.Spec.Routing.EmbeddingBackendRef, g.Spec.Service.Type, g.Spec.Replicas = "other", corev1.ServiceTypeLoadBalancer, p(int32(1))
	g.Spec.Endpoints.Batch.Offpeak.Enabled = true
	if w := TopologyGatewayWarnings(g); len(w) != 5 {
		t.Errorf("warnings: %v", w)
	}
	old := gateway()
	DefaultTopologyGateway(old)
	old.Spec.Endpoints.Batch.Enabled, old.Spec.Endpoints.Batch.Offpeak.Enabled = true, true
	next := old.DeepCopy()
	if w := TopologyGatewayUpdateWarnings(old, next); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
	next.Spec.Endpoints.Batch.Offpeak.StorageSize, next.Spec.Endpoints.Batch.Offpeak.StorageClassName = "1Gi", "fast"
	if w := TopologyGatewayUpdateWarnings(old, next); len(w) != 2 {
		t.Errorf("warnings: %v", w)
	}
	next.Spec.Endpoints.Batch.Enabled = false
	if w := TopologyGatewayUpdateWarnings(old, next); len(w) != 1 {
		t.Errorf("warnings: %v", w)
	}
}
