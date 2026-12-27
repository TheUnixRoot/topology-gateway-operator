// Package samples checks that the sample manifests are valid and complete.
package samples

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"k8s.io/kube-openapi/pkg/validation/strfmt"
	"k8s.io/kube-openapi/pkg/validation/validate"
	"sigs.k8s.io/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

const (
	quickstart = "01-quickstart-url-token.yaml"
	fullSystem = "02-full-system0-system1-system2.yaml"
	enterprise = "03-enterprise-sso-teams-budgets.yaml"
)

type manifest struct {
	secrets  map[string]corev1.Secret
	backends map[string]v1alpha1.InferenceBackend
	loras    map[string]v1alpha1.LoRAAdapter
	domains  map[string]v1alpha1.Domain
	cards    map[string]v1alpha1.FactualCard
	policies map[string]v1alpha1.GuardPolicy
	teams    map[string]v1alpha1.TeamPolicy
	gateways []v1alpha1.TopologyGateway
	count    int
}

func strict[T any](t *testing.T, doc []byte) T {
	t.Helper()
	var v T
	if err := yaml.UnmarshalStrict(doc, &v); err != nil {
		t.Fatalf("%v in\n%s", err, doc)
	}
	return v
}

// load decodes a sample strictly: an unknown field or a duplicated name fails the test.
func load(t *testing.T, file string) manifest {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m := manifest{map[string]corev1.Secret{}, map[string]v1alpha1.InferenceBackend{}, map[string]v1alpha1.LoRAAdapter{}, map[string]v1alpha1.Domain{},
		map[string]v1alpha1.FactualCard{}, map[string]v1alpha1.GuardPolicy{}, map[string]v1alpha1.TeamPolicy{}, nil, 0}
	seen := map[string]bool{}
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			return m
		}
		if err != nil {
			t.Fatal(err)
		}
		var head struct {
			APIVersion, Kind string
			Metadata         struct{ Name, Namespace string }
		}
		if err := yaml.Unmarshal(doc, &head); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		id, name := head.Kind+"/"+head.Metadata.Name, head.Metadata.Name
		if name == "" || seen[id] || head.Metadata.Namespace != "" {
			t.Fatalf("%s: empty or duplicated name, or a fixed namespace", id)
		}
		seen[id] = true
		m.count++
		if want := v1alpha1.GroupVersion.String(); head.Kind != "Secret" && head.APIVersion != want {
			t.Fatalf("%s: apiVersion %q, want %q", id, head.APIVersion, want)
		}
		switch head.Kind {
		case "Secret":
			m.secrets[name] = strict[corev1.Secret](t, doc)
		case "InferenceBackend":
			m.backends[name] = strict[v1alpha1.InferenceBackend](t, doc)
		case "LoRAAdapter":
			m.loras[name] = strict[v1alpha1.LoRAAdapter](t, doc)
		case "Domain":
			m.domains[name] = strict[v1alpha1.Domain](t, doc)
		case "FactualCard":
			m.cards[name] = strict[v1alpha1.FactualCard](t, doc)
		case "GuardPolicy":
			m.policies[name] = strict[v1alpha1.GuardPolicy](t, doc)
		case "TeamPolicy":
			m.teams[name] = strict[v1alpha1.TeamPolicy](t, doc)
		case "TopologyGateway":
			m.gateways = append(m.gateways, strict[v1alpha1.TopologyGateway](t, doc))
		default:
			t.Fatalf("unexpected kind %s", id)
		}
	}
}

// checkReferences fails for every name that points at nothing.
func (m manifest) checkReferences(t *testing.T) {
	t.Helper()
	secretKey := func(who, name, key string) {
		if v := m.secrets[name].StringData[key]; v == "" {
			t.Errorf("%s: no key %q in Secret %q", who, key, name)
		}
	}
	for n, s := range m.secrets {
		for k, v := range s.StringData {
			if !strings.HasPrefix(v, "replace-me") {
				t.Errorf("Secret %s: %s is not a placeholder", n, k)
			}
		}
	}
	for n, b := range m.backends {
		if b.Spec.Auth.Mode == "" || b.Spec.Auth.Mode == v1alpha1.AuthModeSecret {
			if b.Spec.Auth.TokenSecretRef == nil {
				t.Errorf("backend %s: no token", n)
				continue
			}
			secretKey("backend "+n, b.Spec.Auth.TokenSecretRef.Name, b.Spec.Auth.TokenSecretRef.Key)
		}
		models := map[v1alpha1.Capability]string{v1alpha1.CapabilityChat: b.Spec.Models.Chat, v1alpha1.CapabilityVision: b.Spec.Models.Vision,
			v1alpha1.CapabilityDiffusion: b.Spec.Models.Diffusion, v1alpha1.CapabilityEmbeddings: b.Spec.Models.Embeddings,
			v1alpha1.CapabilityDecision: b.Spec.Models.Decision, v1alpha1.CapabilityBatch: "-",
			v1alpha1.CapabilityResponses: b.Spec.Models.Responses + b.Spec.Models.Chat, v1alpha1.CapabilityMessages: b.Spec.Models.Messages + b.Spec.Models.Chat}
		for _, c := range b.Spec.Capabilities {
			if models[c] == "" {
				t.Errorf("backend %s: no model for %s", n, c)
			}
		}
	}
	for n, l := range m.loras {
		if _, ok := m.backends[l.Spec.BackendRef]; !ok {
			t.Errorf("lora %s: unknown backend %q", n, l.Spec.BackendRef)
		}
	}
	subdomains := map[string]bool{}
	lora := func(who, ref string) {
		if _, ok := m.loras[ref]; ref != "" && !ok {
			t.Errorf("%s: unknown lora %q", who, ref)
		}
	}
	for n, d := range m.domains {
		lora("domain "+n, d.Spec.LoRAAdapterRef)
		for _, s := range d.Spec.Subdomains {
			subdomains[n+"/"+s.Name] = true
			lora("subdomain "+n+"/"+s.Name, s.LoRAAdapterRef)
		}
	}
	for n, c := range m.cards {
		for _, d := range c.Spec.Scope.Domains {
			if _, ok := m.domains[d]; d != "*" && !ok {
				t.Errorf("card %s: unknown domain %q", n, d)
			}
			for _, s := range c.Spec.Scope.Subdomains {
				if d != "*" && !subdomains[d+"/"+s] {
					t.Errorf("card %s: unknown subdomain %q", n, d+"/"+s)
				}
			}
		}
	}
	for _, g := range m.gateways {
		used := map[string]bool{}
		for _, b := range g.Spec.Backends {
			if _, ok := m.backends[b.Name]; !ok || used[b.Name] {
				t.Errorf("gateway %s: unknown or repeated backend %q", g.Name, b.Name)
			}
			used[b.Name] = true
		}
		if len(used) != len(m.backends) {
			t.Errorf("gateway %s uses %d of %d backends", g.Name, len(used), len(m.backends))
		}
		if _, ok := m.policies[g.Spec.PolicyRef]; g.Spec.PolicyRef != "" && !ok {
			t.Errorf("gateway %s: unknown policy %q", g.Name, g.Spec.PolicyRef)
		}
		if e := g.Spec.Routing.EmbeddingBackendRef; e != "" && (!used[e] || !slices.Contains(m.backends[e].Spec.Capabilities, v1alpha1.CapabilityEmbeddings)) {
			t.Errorf("gateway %s: %q does not serve embeddings", g.Name, e)
		}
		if a := g.Spec.GatewayAuth; a.Enabled && a.APIKeySecretRef != nil { // single sign-on needs no key
			secretKey("gatewayAuth", a.APIKeySecretRef.Name, a.APIKeySecretRef.Key)
		}
		if a := g.Spec.AdminAPI.AuthSecretRef; a.IsSet() {
			secretKey("adminAPI", a.Name, a.Key)
		}
	}
}

func TestQuickstart(t *testing.T) {
	m := load(t, quickstart)
	m.checkReferences(t)
	if m.count != 3 || len(m.secrets) != 1 || len(m.backends) != 1 || len(m.gateways) != 1 {
		t.Errorf("want exactly one Secret, one InferenceBackend and one TopologyGateway, got %d objects", m.count)
	}
	raw, err := os.ReadFile(quickstart)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(raw, []byte("\n")); n >= 35 {
		t.Errorf("%d lines, the quickstart must stay under 35", n)
	}
}

func TestFullSystem(t *testing.T) {
	m := load(t, fullSystem)
	m.checkReferences(t)
	if len(m.gateways) != 1 || len(m.loras) == 0 || len(m.policies) != 1 {
		t.Fatalf("%d gateways, %d adapters, %d policies", len(m.gateways), len(m.loras), len(m.policies))
	}
	covered, chatTiers, local := map[v1alpha1.Capability]bool{}, map[v1alpha1.Tier]bool{}, false
	for _, b := range m.backends {
		for _, c := range b.Spec.Capabilities {
			covered[c] = true
			if c == v1alpha1.CapabilityChat {
				chatTiers[b.Spec.Tier] = true
				local = local || b.Spec.Local
			}
		}
	}
	for _, c := range []v1alpha1.Capability{"chat", "vision", "diffusion", "embeddings", "decision", "batch"} {
		if !covered[c] {
			t.Errorf("no backend shows the %s capability", c)
		}
	}
	if len(chatTiers) < 2 || !local {
		t.Errorf("chat tiers %v, local %v: failover and Art. 9 need both", chatTiers, local)
	}
	subdomains, slots := 0, map[v1alpha1.CardSlot]bool{}
	for _, d := range m.domains {
		subdomains += len(d.Spec.Subdomains)
	}
	for _, c := range m.cards {
		slots[c.Spec.Placement.Slot] = true
	}
	if subdomains < 2 || len(m.cards) != 2 || !slots[v1alpha1.SlotSystemPrefix] || !slots[v1alpha1.SlotSystemSuffix] {
		t.Errorf("%d subdomains, %d cards in slots %v", subdomains, len(m.cards), slots)
	}
	g := m.gateways[0].Spec
	p := m.policies[g.PolicyRef].Spec
	if !p.Art9.AllowOnLocalBackends || p.FailMode != v1alpha1.FailModeClosed || !*p.Art9.Block || !*p.PII.Redact {
		t.Error("the policy must be closed and allow Art. 9 data on local backends only")
	}
	if !*g.Endpoints.SystemOne || !g.Endpoints.Batch.Enabled || !g.Endpoints.Batch.Offpeak.Enabled {
		t.Error("systemOne and batch.offpeak must be enabled")
	}
}

func TestEnterprise(t *testing.T) {
	m := load(t, enterprise)
	m.checkReferences(t)
	if len(m.gateways) != 1 || len(m.teams) != 3 || len(m.backends) != 2 {
		t.Fatalf("%d gateways, %d teams, %d backends", len(m.gateways), len(m.teams), len(m.backends))
	}
	protocols := map[v1alpha1.BackendProtocol]v1alpha1.InferenceBackend{}
	for n, b := range m.backends {
		protocols[b.Spec.Protocol] = b
		if b.Spec.Pricing.InputPer1M <= 0 || b.Spec.Pricing.OutputPer1M <= 0 {
			t.Errorf("backend %s has no price: its requests never use a budget", n)
		}
		validation.DefaultInferenceBackend(&b)
		if errs, w := validation.InferenceBackend(&b), validation.InferenceBackendWarnings(&b); len(errs)+len(w) > 0 {
			t.Errorf("backend %s: %v %v", n, errs, w)
		}
	}
	base, ok := protocols[v1alpha1.ProtocolOpenAI]
	if _, native := protocols[v1alpha1.ProtocolAnthropic]; !native || !ok || !slices.Contains(base.Spec.Capabilities, v1alpha1.CapabilityMessages) {
		t.Error("want an anthropic backend, and an openai one that takes over /v1/messages after a downgrade")
	}

	g := m.gateways[0]
	validation.DefaultTopologyGateway(&g)
	if errs, w := validation.TopologyGateway(&g), validation.TopologyGatewayWarnings(&g); len(errs)+len(w) > 0 {
		t.Errorf("gateway: %v %v", errs, w)
	}
	if o := g.Spec.GatewayAuth.OIDC; o == nil || !o.Enabled || g.Spec.Budgets == nil || !g.Spec.Budgets.Enabled {
		t.Error("oidc and budgets must be enabled")
	}
	sel, err := metav1.LabelSelectorAsSelector(g.Spec.TeamPolicySelector)
	if err != nil {
		t.Fatal(err)
	}
	defaults := 0
	for n, p := range m.teams {
		validation.DefaultTeamPolicy(&p)
		if errs := validation.TeamPolicy(&p); len(errs) > 0 {
			t.Errorf("team %s: %v", n, errs)
		}
		if !sel.Matches(labels.Set(p.Labels)) {
			t.Errorf("the gateway does not select team %s", n)
		}
		if p.Spec.Budget == nil || !p.Spec.Budget.Enabled {
			t.Errorf("team %s has no budget", n)
		}
		if p.Spec.Match.Default {
			defaults++
		}
	}
	if defaults != 1 {
		t.Errorf("%d default teams", defaults)
	}
}

// Fields with a pattern or an enum in the CRD are only checked by the API server; this catches them earlier.
func TestSamplesMatchTheCRDs(t *testing.T) {
	for _, name := range []string{"inferencebackends", "loraadapters", "domains", "factualcards", "guardpolicies", "teampolicies", "topologygateways"} {
		raw, err := os.ReadFile("../crd/bases/topology.theunixroot.dev_" + name + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		crd := strict[apiextensionsv1.CustomResourceDefinition](t, raw)
		check := validator(t, crd)
		for _, file := range []string{quickstart, fullSystem, enterprise} {
			sample, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range bytes.Split(sample, []byte("\n---\n")) {
				var obj map[string]any
				if err := yaml.Unmarshal(doc, &obj); err != nil {
					t.Fatal(err)
				}
				if obj["kind"] == crd.Spec.Names.Kind {
					check(t, file, obj)
				}
			}
		}
	}
}

func validator(t *testing.T, crd apiextensionsv1.CustomResourceDefinition) func(*testing.T, string, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(crd.Spec.Versions[0].Schema.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	var schema spec.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	v := validate.NewSchemaValidator(&schema, nil, "", strfmt.Default)
	return func(t *testing.T, file string, obj map[string]any) {
		t.Helper()
		for _, err := range v.Validate(obj).Errors {
			t.Errorf("%s: %s: %v", file, crd.Spec.Names.Kind, err)
		}
	}
}
