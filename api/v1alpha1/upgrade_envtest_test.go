package v1alpha1_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// The upgrade guide must work where Helm installed the CRDs: a server-side apply conflicts with the fields that Helm owns.
func TestTheGuideUpgradesTheCRDsOfHelm(t *testing.T) {
	kubectl := filepath.Join(os.Getenv("KUBEBUILDER_ASSETS"), "kubectl")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	const root = "../.."
	guide, err := os.ReadFile(root + "/docs/enterprise.md")
	if err != nil {
		t.Fatal(err)
	}
	_, upgrade, _ := strings.Cut(string(guide), "## Upgrade from v0.1")
	command := regexp.MustCompile(`(?m)^kubectl (apply .*crds.*)$`).FindStringSubmatch(upgrade)
	if command == nil {
		t.Fatal("the guide has no command for the CRDs")
	}
	env := &envtest.Environment{}
	t.Cleanup(func() { _ = env.Stop() })
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	s := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}

	// The kind as an older chart installed it: without the field that is new.
	const newField = "budgets"
	raw, err := os.ReadFile(root + "/charts/topology-gateway-operator/crds/topology.theunixroot.dev_topologygateways.yaml")
	if err != nil {
		t.Fatal(err)
	}
	spec := func(crd *apiextensionsv1.CustomResourceDefinition) map[string]apiextensionsv1.JSONSchemaProps {
		return crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(raw, crd); err != nil {
		t.Fatal(err)
	}
	delete(spec(crd), newField)
	if err := c.Create(context.Background(), crd, client.FieldOwner("helm")); err != nil {
		t.Fatal(err)
	}

	user, err := env.AddUser(envtest.User{Name: "admin", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, err := user.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(file, kubeconfig, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(kubectl, strings.Fields(command[1])...)
	cmd.Dir, cmd.Env = root, append(os.Environ(), "KUBECONFIG="+file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("kubectl %s: %v\n%s", command[1], err, out)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(crd), crd); err != nil {
		t.Fatal(err)
	}
	if _, ok := spec(crd)[newField]; !ok {
		t.Errorf("the CRD still lacks spec.%s", newField)
	}
}
