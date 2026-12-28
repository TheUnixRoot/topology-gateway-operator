// Package bench_test checks the files that no program of this repository reads: the setup of the comparison and the recipes for LiteLLM.
package bench_test

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"k8s.io/kube-openapi/pkg/validation/strfmt"
	"k8s.io/kube-openapi/pkg/validation/validate"
	"sigs.k8s.io/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func read(t *testing.T, file string) string {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func strict[T any](t *testing.T, doc string) *T {
	t.Helper()
	v := new(T)
	if err := yaml.UnmarshalStrict([]byte(doc), v); err != nil {
		t.Fatalf("%v in\n%s", err, doc)
	}
	return v
}

// matches checks a resource against the schema of its CRD.
func matches(t *testing.T, plural, doc string) {
	t.Helper()
	crd := strict[apiextensionsv1.CustomResourceDefinition](t, read(t, "../config/crd/bases/topology.theunixroot.dev_"+plural+".yaml"))
	raw, err := json.Marshal(crd.Spec.Versions[0].Schema.OpenAPIV3Schema)
	if err != nil {
		t.Fatal(err)
	}
	var schema spec.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for _, err := range validate.NewSchemaValidator(&schema, nil, "", strfmt.Default).Validate(*strict[map[string]any](t, doc)).Errors {
		t.Errorf("%v in\n%s", err, doc)
	}
}

type litellm struct {
	Models []struct {
		Name   string `json:"model_name"`
		Params struct {
			Base string `json:"api_base"`
		} `json:"litellm_params"`
	} `json:"model_list"`
}

func TestBothProxiesHaveTheSameUpstream(t *testing.T) {
	gw, err := config.Parse([]byte(read(t, "topology-config.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	var l litellm
	if err := yaml.Unmarshal([]byte(read(t, "litellm-config.yaml")), &l); err != nil {
		t.Fatal(err)
	}
	if len(l.Models) != 1 || l.Models[0].Name != "topology-auto" { // the default of --model
		t.Fatalf("models = %+v", l.Models)
	}
	for _, b := range gw.Backends {
		if b.BaseURL != l.Models[0].Params.Base {
			t.Errorf("%s talks to %s, LiteLLM to %s", b.Name, b.BaseURL, l.Models[0].Params.Base)
		}
	}
	var compose struct {
		Services map[string]struct {
			Image string `json:"image"`
			CPUs  string `json:"cpus"`
			Mem   string `json:"mem_limit"`
		} `json:"services"`
	}
	if err := yaml.Unmarshal([]byte(read(t, "docker-compose.bench.yml")), &compose); err != nil {
		t.Fatal(err)
	}
	a, b := compose.Services["topology"], compose.Services["litellm"]
	if a.CPUs == "" || a.CPUs != b.CPUs || a.Mem == "" || a.Mem != b.Mem {
		t.Errorf("different limits: %+v and %+v", a, b)
	}
	if !regexp.MustCompile(`^ghcr\.io/berriai/litellm:v[\d.]+@sha256:[0-9a-f]{64}$`).MatchString(b.Image) {
		t.Errorf("the image is not pinned: %s", b.Image)
	}
}

func TestCoexistenceRecipes(t *testing.T) {
	names, refs, gateways := map[string]bool{}, []string{}, 0
	for _, block := range regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(read(t, "../docs/litellm-coexistence.md"), -1) {
		for doc := range strings.SplitSeq(block[1], "\n---\n") {
			switch {
			case strings.Contains(doc, "kind: InferenceBackend\n"):
				b := strict[v1alpha1.InferenceBackend](t, doc)
				names[b.Name] = true
				matches(t, "inferencebackends", doc)
				if b.Spec.Local {
					t.Errorf("%s: LiteLLM is not inside the trust boundary", b.Name)
				}
			case strings.Contains(doc, "kind: TopologyGateway\n"):
				g := strict[v1alpha1.TopologyGateway](t, doc)
				gateways++
				matches(t, "topologygateways", doc)
				for _, r := range g.Spec.Backends {
					refs = append(refs, r.Name)
				}
			default:
				var l litellm
				if err := yaml.Unmarshal([]byte(doc), &l); err != nil || len(l.Models) == 0 {
					t.Errorf("neither a resource nor a configuration of LiteLLM: %v\n%s", err, doc)
				}
			}
		}
	}
	if gateways != 2 || len(names) != 2 {
		t.Errorf("%d gateways, backends %v", gateways, names)
	}
	for _, r := range refs {
		if r != "provider" && !names[r] {
			t.Errorf("no backend %s", r)
		}
	}
}
