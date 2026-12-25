package main

import (
	"bytes"
	"context"
	"os"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/router"
)

type hashEmbedder struct{}

func (hashEmbedder) Model() string { return "mock" }
func (hashEmbedder) Local() bool   { return true }
func (hashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		for _, x := range embed(t) {
			out[i] = append(out[i], float32(x))
		}
	}
	return out, nil
}

// The requests of scripts/e2e-kind.sh must reach the domains of the full sample with the vectors of this mock, and also by
// keywords while the centroids are not ready. Without this test a change of an example only shows up in the cluster.
func TestSampleRoutesWithMockEmbeddings(t *testing.T) {
	raw, err := os.ReadFile("../../config/samples/02-full-system0-system1-system2.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	for _, doc := range bytes.Split(raw, []byte("\n---\n")) {
		var d v1alpha1.Domain
		if err := yaml.Unmarshal(doc, &d); err != nil || d.Kind != "Domain" {
			continue
		}
		out := config.Domain{Name: d.Name, Description: d.Spec.Description, Keywords: d.Spec.Keywords, Examples: d.Spec.Examples}
		for _, s := range d.Spec.Subdomains {
			out.Subdomains = append(out.Subdomains, config.Subdomain{Name: s.Name, Description: s.Description, Keywords: s.Keywords, Examples: s.Examples})
		}
		cfg.Domains = append(cfg.Domains, out)
	}
	if len(cfg.Domains) != 2 {
		t.Fatalf("%d domains", len(cfg.Domains))
	}
	r := router.New(&cfg, hashEmbedder{}, router.NewState(), router.Options{})
	if err := r.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ text, domain, sub string }{
		{"I was charged twice on my invoice and I want a refund. My ID is [PII:ES_DNI_NIE_1].", "customer-support", "billing"},
		{"Where is my parcel? The tracking of the carrier says that the delivery is late.", "customer-support", "shipping"},
		{"Why is the pod of my Kubernetes deployment in CrashLoopBackOff?", "platform-engineering", ""},
	} {
		for mode, local := range map[string]*router.Router{"semantic": r, "lexical": router.New(&cfg, nil, router.NewState(), router.Options{})} {
			d := local.Route(context.Background(), router.Query{TenantID: "t", ConversationKey: mode + tc.text, Text: tc.text})
			if d.Mode != mode || d.Domain != tc.domain || d.Subdomain != tc.sub {
				t.Errorf("%s: %q routed to %s/%s (%s, score %.2f, margin %.2f)", mode, tc.text, d.Domain, d.Subdomain, d.Mode, d.Score, d.Margin)
			}
			t.Logf("%s %s/%s score %.2f margin %.2f hybrid %v", d.Mode, d.Domain, d.Subdomain, d.Score, d.Margin, d.Hybrid)
		}
	}
}
