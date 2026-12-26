package controller

import (
	"regexp"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

func TestChildName(t *testing.T) {
	dns1035 := regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	long := strings.Repeat("a", 100)
	for _, tc := range []struct{ owner, suffix, want string }{
		{"demo", "", "demo"},
		{"demo", "-config", "demo-config"},
		{"a.b.c", "-config", "a-b-c-config"},
		{"1gw", "", "gw-1gw"},
		{strings.Repeat("a", 63), "", strings.Repeat("a", 63)},
		{long, "", ""},
		{long + ".b", "-batch-store", ""},
		{strings.Repeat("9.", 60) + "z", "-batch-drain", ""},
		{strings.Repeat("a", 41) + "-----------------------------b", "-batch-store", ""},
	} {
		for _, limit := range []int{maxLabel, maxCronJob} {
			got := childName(tc.owner, tc.suffix, limit)
			if len(got) > limit || !dns1035.MatchString(got) || !strings.HasSuffix(got, tc.suffix) {
				t.Errorf("childName(%q, %q, %d) = %q", tc.owner, tc.suffix, limit, got)
			}
			if limit == maxLabel && tc.want != "" && got != tc.want {
				t.Errorf("childName(%q, %q) = %q, want %q", tc.owner, tc.suffix, got, tc.want)
			}
		}
	}
	if childName(long, "", maxLabel) == childName(long+"a", "", maxLabel) {
		t.Error("two long names collide")
	}
	if n := namesFor("default"); n.ServiceAccount == "default" {
		t.Error("the ServiceAccount of a gateway called default collides with the one of the namespace")
	}
}

func testBackend(name string, caps ...v1alpha1.Capability) *v1alpha1.InferenceBackend {
	if len(caps) == 0 {
		caps = []v1alpha1.Capability{v1alpha1.CapabilityChat}
	}
	return &v1alpha1.InferenceBackend{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.InferenceBackendSpec{BaseURL: "https://api.example.com/v1/",
		Capabilities: caps, Models: v1alpha1.BackendModels{Chat: "m"}, Auth: v1alpha1.BackendAuth{Mode: v1alpha1.AuthModeSecret,
			TokenSecretRef: &v1alpha1.SecretKeyRef{Name: name + "-token", Key: "token"}}}}
}

func testLoRA(name, backend string) *v1alpha1.LoRAAdapter {
	return &v1alpha1.LoRAAdapter{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"team": name}},
		Spec: v1alpha1.LoRAAdapterSpec{BackendRef: backend, AdapterName: name + "-v1"}}
}

func testDomain(name, lora string) v1alpha1.Domain {
	return v1alpha1.Domain{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"team": name}},
		Spec: v1alpha1.DomainSpec{Description: "about " + name, LoRAAdapterRef: lora}}
}

func testCard(name string) v1alpha1.FactualCard {
	return v1alpha1.FactualCard{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"team": name}},
		Spec: v1alpha1.FactualCardSpec{Scope: v1alpha1.CardScope{Domains: []string{"*"}}, Content: "fact " + name}}
}

func testGateway(backends ...string) *v1alpha1.TopologyGateway {
	g := &v1alpha1.TopologyGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	for _, b := range backends {
		g.Spec.Backends = append(g.Spec.Backends, v1alpha1.GatewayBackendRef{Name: b})
	}
	return g
}

func inputs(g *v1alpha1.TopologyGateway, backends ...*v1alpha1.InferenceBackend) Inputs {
	in := Inputs{Gateway: g, Backends: map[string]*v1alpha1.InferenceBackend{}, LoRAs: map[string]*v1alpha1.LoRAAdapter{},
		SecretProblem: func(v1alpha1.SecretKeyRef) string { return "" }}
	for _, b := range backends {
		in.Backends[b.Name] = b
	}
	return in
}

func reasons(l ...[]Issue) string {
	var out []string
	for _, x := range l {
		for _, i := range x {
			out = append(out, i.Reason)
		}
	}
	return strings.Join(out, ",")
}

func joined[T any](l []T, name func(*T) string) string {
	var out []string
	for i := range l {
		out = append(out, name(&l[i]))
	}
	return strings.Join(out, ",")
}

func TestRender(t *testing.T) {
	sel := func(team string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{"team": team}}
	}
	for _, tc := range []struct {
		name                          string
		setup                         func(*Inputs)
		backends, loras, domains      string
		cards, issues                 string
		check                         func(*testing.T, *config.GatewayConfig)
		backendIssues, wantPolicyName string
	}{
		{name: "minimal", backends: "b"},
		{name: "missing backend", setup: func(in *Inputs) {
			in.Gateway.Spec.Backends = append(in.Gateway.Spec.Backends, v1alpha1.GatewayBackendRef{Name: "gone"})
		}, backends: "b", backendIssues: "BackendNotFound"},
		{name: "invalid backend", setup: func(in *Inputs) { in.Backends["b"].Spec.BaseURL = "ftp://user:hunter2@x" }, backendIssues: "BackendInvalid"},
		{name: "secret missing", setup: func(in *Inputs) {
			in.SecretProblem = func(v1alpha1.SecretKeyRef) string { return "Secret not found" }
		}, backendIssues: "BackendSecretMissing"},
		{name: "everything is selected without selectors", setup: func(in *Inputs) {
			in.Domains = []v1alpha1.Domain{testDomain("y", ""), testDomain("x", "")}
			in.Cards = []v1alpha1.FactualCard{testCard("k2"), testCard("k1")}
			in.LoRAs["l"] = testLoRA("l", "b")
			in.Gateway.Spec.DomainSelector = &metav1.LabelSelector{}
		}, backends: "b", domains: "x,y", cards: "k1,k2"},
		{name: "selectors", setup: func(in *Inputs) {
			in.Domains = []v1alpha1.Domain{testDomain("x", ""), testDomain("y", "")}
			in.Cards = []v1alpha1.FactualCard{testCard("k1"), testCard("k2")}
			in.LoRAs["l1"], in.LoRAs["l2"] = testLoRA("l1", "b"), testLoRA("l2", "b")
			in.Gateway.Spec.DomainSelector, in.Gateway.Spec.FactualCardSelector, in.Gateway.Spec.LoRASelector = sel("x"), sel("k2"), sel("l1")
		}, backends: "b", domains: "x", cards: "k2", loras: "l1"},
		{name: "disabled objects", setup: func(in *Inputs) {
			d, k, l := testDomain("x", "l"), testCard("k"), testLoRA("l", "b")
			d.Spec.Enabled, k.Spec.Enabled, l.Spec.Enabled = ptr(false), ptr(false), ptr(false)
			in.Domains, in.Cards, in.LoRAs["l"] = []v1alpha1.Domain{d}, []v1alpha1.FactualCard{k}, l
			in.Gateway.Spec.LoRASelector = &metav1.LabelSelector{}
		}, backends: "b"},
		{name: "adapters come with their domains", setup: func(in *Inputs) {
			d := testDomain("x", "l1")
			d.Spec.Subdomains = []v1alpha1.Subdomain{{Name: "s", LoRAAdapterRef: "l2"}, {Name: "t", LoRAAdapterRef: "l1"}}
			in.Domains = []v1alpha1.Domain{d}
			in.LoRAs["l1"], in.LoRAs["l2"], in.LoRAs["unused"] = testLoRA("l1", "b"), testLoRA("l2", "b"), testLoRA("unused", "b")
		}, backends: "b", domains: "x", loras: "l1,l2", check: func(t *testing.T, c *config.GatewayConfig) {
			if d := c.Domain("x"); d.LoRA != "l1" || d.Subdomain("s").LoRA != "l2" || d.Subdomain("t").LoRA != "l1" {
				t.Errorf("adapters: %+v", d)
			}
		}},
		{name: "broken adapters leave the domain", setup: func(in *Inputs) {
			off := testLoRA("off", "b")
			off.Spec.Enabled = ptr(false)
			in.LoRAs["off"], in.LoRAs["elsewhere"] = off, testLoRA("elsewhere", "other")
			in.Domains = []v1alpha1.Domain{testDomain("x", "gone"), testDomain("y", "off"), testDomain("z", "elsewhere")}
		}, backends: "b", domains: "x,y,z", issues: "LoRAUnavailable,LoRAUnavailable,LoRAUnavailable", check: func(t *testing.T, c *config.GatewayConfig) {
			for _, d := range c.Domains {
				if d.LoRA != "" {
					t.Errorf("domain %s keeps adapter %s", d.Name, d.LoRA)
				}
			}
		}},
		{name: "invalid objects", setup: func(in *Inputs) {
			d, k := testDomain("x", ""), testCard("k")
			d.Spec.Description, k.Spec.Trigger.Mode = " ", v1alpha1.TriggerKeyword
			in.Domains, in.Cards = []v1alpha1.Domain{d, testDomain("ok", "")}, []v1alpha1.FactualCard{k}
		}, backends: "b", domains: "ok", issues: "DomainInvalid,CardInvalid"},
		{name: "keys missing", setup: func(in *Inputs) {
			in.SecretProblem = func(r v1alpha1.SecretKeyRef) string {
				if r.Name == "keys" {
					return "Secret not found"
				}
				return ""
			}
			in.Gateway.Spec.GatewayAuth = v1alpha1.GatewayAuth{Enabled: true, APIKeySecretRef: &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "a"}}
			in.Gateway.Spec.AdminAPI.AuthSecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "b"}
		}, backends: "b", issues: "GatewayKeysMissing,AdminKeyMissing", check: func(t *testing.T, c *config.GatewayConfig) {
			if !c.Auth.Required || !c.Admin.AuthRequired {
				t.Error("a missing Secret must not open the gateway")
			}
		}},
		{name: "passthrough to two origins", setup: func(in *Inputs) {
			in.Gateway.Spec.Backends = append(in.Gateway.Spec.Backends, v1alpha1.GatewayBackendRef{Name: "a", Priority: ptr(int32(9))})
			in.Backends["a"] = testBackend("a")
			for _, b := range in.Backends {
				b.Spec.Auth = v1alpha1.BackendAuth{Mode: v1alpha1.AuthModePassthrough}
			}
			in.Backends["a"].Spec.BaseURL = "https://other.example.com/v1"
		}, backends: "b,a", issues: "PassthroughOrigin"},
		{name: "embeddings", setup: func(in *Inputs) {
			in.Backends["b"].Spec.Capabilities = append(in.Backends["b"].Spec.Capabilities, v1alpha1.CapabilityEmbeddings)
			in.Gateway.Spec.Routing.EmbeddingBackendRef = "other"
		}, backends: "b", issues: "EmbeddingsUnavailable"},
		{name: "batch store", setup: func(in *Inputs) {
			in.Gateway.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
		}, backends: "b", check: func(t *testing.T, c *config.GatewayConfig) {
			if c.Endpoints.Batch.StoreURL != "http://gw-batch-store.ns.svc:8080" {
				t.Errorf("storeURL = %q", c.Endpoints.Batch.StoreURL)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inputs(testGateway("b"), testBackend("b"))
			if tc.setup != nil {
				tc.setup(&in)
			}
			before := in.Gateway.DeepCopy()
			out := Render(in)
			raw, err := config.Marshal(&out.Config)
			if err != nil {
				t.Fatal(err)
			}
			l, err := config.LoadBytes(raw, "")
			if err != nil {
				t.Fatalf("the data plane refuses the configuration: %v\n%s", err, raw)
			}
			c := l.Config
			if got := joined(c.Backends, func(x *config.Backend) string { return x.Name }); got != tc.backends {
				t.Errorf("backends = %q, want %q", got, tc.backends)
			}
			if got := joined(c.LoRAs, func(x *config.LoRA) string { return x.Name }); got != tc.loras {
				t.Errorf("loras = %q, want %q", got, tc.loras)
			}
			if got := joined(c.Domains, func(x *config.Domain) string { return x.Name }); got != tc.domains {
				t.Errorf("domains = %q, want %q", got, tc.domains)
			}
			if got := joined(c.Cards, func(x *config.Card) string { return x.Name }); got != tc.cards {
				t.Errorf("cards = %q, want %q", got, tc.cards)
			}
			if got := reasons(out.BackendIssues); got != tc.backendIssues {
				t.Errorf("backend issues = %q, want %q", got, tc.backendIssues)
			}
			if got := reasons(out.PolicyIssues, out.OtherIssues); got != tc.issues {
				t.Errorf("issues = %q, want %q", got, tc.issues)
			}
			for _, i := range out.BackendIssues {
				if strings.Contains(i.Message, "hunter2") {
					t.Errorf("credentials in a message: %s", i.Message)
				}
			}
			if tc.check != nil {
				tc.check(t, c)
			}
			if len(before.Spec.Backends) != len(in.Gateway.Spec.Backends) || in.Gateway.Spec.Replicas != nil {
				t.Error("Render changed its input")
			}
			again := Render(in)
			if raw2, _ := config.Marshal(&again.Config); string(raw2) != string(raw) {
				t.Error("two renders differ")
			}
		})
	}
}

func TestRenderPolicy(t *testing.T) {
	in := inputs(testGateway("b"), testBackend("b"))
	def := policyHash(config.DefaultPolicy())
	if out := Render(in); policyHash(out.Config.Policy) != def || len(out.PolicyIssues) != 0 {
		t.Errorf("no policyRef: %+v", out)
	}
	in.Gateway.Spec.PolicyRef = "p"
	if out := Render(in); policyHash(out.Config.Policy) != def || reasons(out.PolicyIssues) != "PolicyNotFound" {
		t.Errorf("missing policy: %+v %v", out.Config.Policy, out.PolicyIssues)
	}
	in.Policy = &v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	if out := Render(in); policyHash(out.Config.Policy) != def || out.Config.Policy.Name != "p" || len(out.PolicyIssues) != 0 {
		t.Errorf("an empty policy must equal the defaults: %+v", out.Config.Policy)
	}
	in.Policy.Spec = v1alpha1.GuardPolicySpec{FailMode: v1alpha1.FailModeAudit, PII: v1alpha1.PIIPolicy{Redact: ptr(false)},
		Art9:      v1alpha1.Art9Policy{Threshold: ptr(0.0), Block: ptr(false), ExtraRules: []v1alpha1.Art9Rule{{Category: "HEALTH", Term: "acme syndrome", Weight: 1}}},
		FinOps:    v1alpha1.FinOpsPolicy{MaxReqCostUSD: ptr(0.0)},
		LoopGuard: v1alpha1.LoopGuardPolicy{MaxToolRepeats: ptr(int32(0)), DetectTextStreamLoops: ptr(false)}}
	out := Render(in)
	raw, err := config.Marshal(&out.Config)
	if err != nil {
		t.Fatal(err)
	}
	c, err := config.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := c.Policy
	if p.FailMode != "audit" || p.PII.Redact || p.Art9.Block || p.Art9.Threshold != 0 || p.FinOps.MaxReqCostUSD != 0 || p.LoopGuard.MaxToolRepeats != 0 ||
		p.LoopGuard.DetectTextStreamLoops || !p.PII.Rehydrate || p.LoopGuard.MaxIdenticalRequests != 5 || len(p.Art9.ExtraRules) != 1 {
		t.Errorf("explicit zero values were lost: %+v", p)
	}
	in.Policy.Spec.Art9.ExtraRules[0].Category = "NOPE"
	if out := Render(in); policyHash(out.Config.Policy) != def || reasons(out.PolicyIssues) != "PolicyInvalid" {
		t.Errorf("an invalid policy must fall back to the closed defaults: %+v %v", out.Config.Policy, out.PolicyIssues)
	}
}

// A policy that breaks or goes away must not loosen what the pods already enforce.
func TestBrokenPolicyNeverLoosens(t *testing.T) {
	rule := func(term string) config.Art9Rule { return config.Art9Rule{Category: "HEALTH", Term: term, Weight: 0.6} }
	strict := config.DefaultPolicy()
	strict.Name, strict.PII.Rehydrate, strict.Art9.Threshold, strict.FinOps.MaxReqCostUSD = "strict", false, 0.3, 0.1
	strict.LoopGuard = config.LoopGuard{MaxToolRepeats: 2, MaxIdenticalRequests: 3, WindowSeconds: 600, DetectTextStreamLoops: true}
	strict.Art9.ExtraRules = []config.Art9Rule{rule("code zeta")}
	loose := config.Policy{Name: "loose", FailMode: "audit", PII: config.PIIPolicy{Rehydrate: true, SkipForLocalBackends: true},
		Art9: config.Art9Policy{Threshold: 1, AllowOnLocalBackends: true, DisabledCategories: []string{"HEALTH"}}, LoopGuard: config.LoopGuard{WindowSeconds: 1}}
	old := strict // written by a release that accepted more
	old.Art9.Threshold, old.Art9.ExtraRules = -1, []config.Art9Rule{rule("ªº"), rule("code zeta"), rule("--"), {Category: "NOPE", Term: "x", Weight: 1}}
	oldWant := strict
	oldWant.Art9.Threshold = 0
	added := strict
	added.Art9.ExtraRules = []config.Art9Rule{rule("code zeta"), rule("code eta")}
	fresh := config.DefaultPolicy()
	fresh.Art9.ExtraRules = []config.Art9Rule{rule("code eta")}

	broken := &v1alpha1.GuardPolicy{Spec: v1alpha1.GuardPolicySpec{FailMode: v1alpha1.FailModeAudit, Art9: v1alpha1.Art9Policy{Block: ptr(false), Threshold: ptr(1.0),
		ExtraRules: []v1alpha1.Art9Rule{{Category: "HEALTH", Term: "code eta", Weight: 0.6}, {Category: "HEALTH", Term: "--", Weight: 1}}}}}
	const plain, tightened = "the fail-closed defaults apply", "the fail-closed defaults apply, tightened by the last published policy"
	for _, tc := range []struct {
		name    string
		policy  *v1alpha1.GuardPolicy
		last    *config.Policy
		want    config.Policy
		message string
	}{
		{"nothing was published", nil, nil, config.DefaultPolicy(), plain},
		{"missing", nil, &strict, strict, tightened},
		{"missing after a loose one", nil, &loose, config.DefaultPolicy(), plain},
		{"missing after an old release", nil, &old, oldWant, tightened},
		{"invalid", broken, &strict, added, tightened},
		{"invalid from the start", broken, nil, fresh, tightened},
	} {
		in := inputs(testGateway("b"), testBackend("b"))
		in.Gateway.Spec.PolicyRef, in.Policy, in.LastPolicy = "p", tc.policy, tc.last
		for range 2 { // the second time on top of its own result, like the next reconciliation
			out := Render(in)
			if policyHash(out.Config.Policy) != policyHash(tc.want) {
				t.Errorf("%s: published %+v, want %+v", tc.name, out.Config.Policy, tc.want)
			}
			if m := joinIssues(out.PolicyIssues); !strings.Contains(m, tc.message) || (tc.message == plain && strings.Contains(m, "tightened")) {
				t.Errorf("%s: message %q", tc.name, m)
			}
			if _, err := guard.NewEngine(out.Config.Policy); err != nil {
				t.Errorf("%s: the data plane refuses the policy: %v", tc.name, err)
			}
			in.LastPolicy = &out.Config.Policy
		}
	}
}

// The three judges of a term agree: the operator, the configuration and the detector.
func TestEveryAcceptedTermLoadsInTheDataPlane(t *testing.T) {
	check := func(term string) {
		p := &v1alpha1.GuardPolicy{Spec: v1alpha1.GuardPolicySpec{Art9: v1alpha1.Art9Policy{ExtraRules: []v1alpha1.Art9Rule{{Category: "HEALTH", Term: term, Weight: 1}}}}}
		validation.DefaultGuardPolicy(p)
		x := policyConfig(p)
		x.Art9.DisabledCategories = config.Art9Categories // keeps the lexicon small
		_, err := guard.NewEngine(x)
		if accepted := len(validation.GuardPolicy(p)) == 0; accepted != x.Art9.ExtraRules[0].Valid() || (accepted && err != nil) {
			t.Errorf("%q: accepted by the operator %v, by the configuration %v, by the detector: %v", term, accepted, x.Art9.ExtraRules[0].Valid(), err)
		}
	}
	for r := rune(0x21); r < 0x250; r++ {
		check(string([]rune{r, r}))
	}
	for _, s := range []string{"ªº", "1.ª", "Ａ", "日本", "\u0301\u0301", "\u200b\u200b", strings.Repeat("a", 129), "a b c d e f g h i"} {
		check(s)
	}
}

func TestSecretFiles(t *testing.T) {
	g := testGateway("b", "a", "open", "broken", "gone")
	open, broken := testBackend("open"), testBackend("broken")
	open.Spec.Auth = v1alpha1.BackendAuth{Mode: v1alpha1.AuthModeNone}
	broken.Spec.Auth.TokenSecretRef.Name = "Not/A/Name"
	g.Spec.GatewayAuth = v1alpha1.GatewayAuth{Enabled: true, APIKeySecretRef: &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "k"}}
	g.Spec.AdminAPI.AuthSecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "admin", Key: "k"}
	in := inputs(g, testBackend("b"), testBackend("a"), open, broken)
	if got := joined(secretFiles(g, in.Backends), func(f *secretFile) string { return f.File }); got != "_admin-api-key,_gateway-api-keys,a,b" {
		t.Errorf("files = %s", got)
	}
}

func TestImage(t *testing.T) {
	for _, tc := range []struct{ repo, tag, operator, want string }{
		{"", "", "", "ghcr.io/theunixroot/topology-gateway:latest"},
		{"", "", "registry.local/gw:dev", "registry.local/gw:dev"},
		{"", "v1", "registry.local/gw:dev", "ghcr.io/theunixroot/topology-gateway:v1"},
		{"r/x", "sha256:abc", "", "r/x@sha256:abc"},
		{"r/x", "v2", "registry.local/gw:dev", "r/x:v2"},
	} {
		g := testGateway("b")
		g.Spec.Image.Repository, g.Spec.Image.Tag = tc.repo, tc.tag
		validation.DefaultTopologyGateway(g)
		if got := image(g, tc.operator); got != tc.want {
			t.Errorf("image(%q, %q, %q) = %q, want %q", tc.repo, tc.tag, tc.operator, got, tc.want)
		}
	}
}

func TestResources(t *testing.T) {
	r := resources(corev1.ResourceRequirements{})
	if r.Requests.Cpu().String() != "100m" || r.Requests.Memory().String() != "128Mi" || len(r.Limits) != 0 {
		t.Errorf("defaults: %v", r)
	}
	r = resources(corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")},
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}})
	if r.Requests.Cpu().String() != "50m" || r.Requests.Memory().String() != "1Gi" {
		t.Errorf("requests above the limits, or overwritten: %v", r)
	}
}

func TestReplicas(t *testing.T) {
	existing := metav1.Unix(1, 0)
	for _, tc := range []struct {
		name                string
		autoscaling, hasHPA bool
		live                *int32
		want                int32
		spec, minimum       int32
	}{
		{name: "owned", live: ptr(int32(9)), spec: 3, want: 3},
		{name: "new with autoscaling", autoscaling: true, spec: 3, minimum: 4, want: 4},
		{name: "autoscaler decides", autoscaling: true, hasHPA: true, live: ptr(int32(9)), spec: 3, minimum: 4, want: 9},
		{name: "leaves zero", autoscaling: true, live: ptr(int32(0)), spec: 0, minimum: 4, want: 4},
		{name: "paused autoscaler", autoscaling: true, hasHPA: true, live: ptr(int32(0)), spec: 3, minimum: 4, want: 0},
	} {
		g := testGateway("b")
		g.Spec.Replicas, g.Spec.Autoscaling.Enabled, g.Spec.Autoscaling.MinReplicas = ptr(tc.spec), tc.autoscaling, tc.minimum
		validation.DefaultTopologyGateway(g)
		d := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: tc.live}}
		if tc.live != nil {
			d.CreationTimestamp = existing
		}
		mutateDeployment(g, namesFor("gw"), gatewayPod{}, tc.hasHPA)(d)
		if *d.Spec.Replicas != tc.want {
			t.Errorf("%s: replicas = %d, want %d", tc.name, *d.Spec.Replicas, tc.want)
		}
	}
}

func TestJoinIssues(t *testing.T) {
	var l []Issue
	for range 14 {
		l = append(l, Issue{"R", "x"})
	}
	if s := joinIssues(l); !strings.HasSuffix(s, "; and 4 more") {
		t.Errorf("joinIssues = %q", s)
	}
	if s := cut("ñññññ", 8); s != "ññ..." {
		t.Errorf("cut = %q", s)
	}
}
