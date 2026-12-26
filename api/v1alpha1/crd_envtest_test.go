package v1alpha1_test

import (
	"context"
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

// The generated CRDs must install unchanged: an API server refuses a default that breaks a CEL rule of its own schema.
func TestCRDsInstallAndDefault(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	t.Cleanup(func() { _ = env.Stop() })
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(env.CRDs); n != 7 {
		t.Errorf("%d CRDs, want 7", n)
	}
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	raw := func(kind, name string, spec map[string]any) error {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetAPIVersion(v1alpha1.GroupVersion.String())
		u.SetKind(kind)
		u.SetNamespace("default")
		u.SetName(name)
		return c.Create(ctx, u)
	}
	gateway := func(k string, v any) map[string]any {
		return map[string]any{"backends": []any{map[string]any{"name": "main"}}, k: v}
	}
	gw := &v1alpha1.TopologyGateway{ObjectMeta: metav1.ObjectMeta{Name: "minimal", Namespace: "default"}}
	if err := raw("TopologyGateway", "minimal", gateway("routing", map[string]any{})); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(gw), gw); err != nil {
		t.Fatal(err)
	}
	if a := gw.Spec.Autoscaling; a.MinReplicas == 0 || a.MinReplicas > a.MaxReplicas {
		t.Errorf("autoscaling defaults: %+v", a)
	}
	backend := func(auth map[string]any) map[string]any {
		m := map[string]any{"baseURL": "https://api.example.com/v1", "capabilities": []any{"chat"}, "models": map[string]any{"chat": "m"}}
		if auth != nil {
			m["auth"] = auth
		}
		return m
	}
	for name, tc := range map[string]struct {
		kind string
		spec map[string]any
		want string // part of the rejection, "" = accepted
	}{
		"no-auth":      {"InferenceBackend", backend(nil), "spec.auth"},
		"empty-auth":   {"InferenceBackend", backend(map[string]any{}), "tokenSecretRef is required"},
		"anonymous":    {"InferenceBackend", backend(map[string]any{"mode": "none"}), ""},
		"with-secret":  {"InferenceBackend", backend(map[string]any{"tokenSecretRef": map[string]any{"name": "s", "key": "token"}}), ""},
		"min-over-max": {"TopologyGateway", gateway("autoscaling", map[string]any{"minReplicas": int64(9), "maxReplicas": int64(3)}), "minReplicas must not exceed"},
		"open-auth":    {"TopologyGateway", gateway("gatewayAuth", map[string]any{"enabled": true}), "apiKeySecretRef is required"},
	} {
		err := raw(tc.kind, name, tc.spec)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
