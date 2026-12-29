package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/gateway"
)

// mount lays the volume of the gateway container out in a directory, from the live objects, the way the kubelet does.
func (w *world) mount(d *appsv1.Deployment) string {
	w.Helper()
	c, dir := d.Spec.Template.Spec.Containers[0], w.TempDir()
	i := slices.IndexFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == "/etc/topology" })
	if i < 0 {
		w.Fatalf("no volume at /etc/topology: %+v", c.VolumeMounts)
	}
	v := slices.IndexFunc(d.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == c.VolumeMounts[i].Name })
	for _, src := range d.Spec.Template.Spec.Volumes[v].Projected.Sources {
		var items []corev1.KeyToPath
		data := map[string][]byte{}
		switch {
		case src.ConfigMap != nil:
			cm := &corev1.ConfigMap{}
			w.mustGet(src.ConfigMap.Name, cm)
			for k, s := range cm.Data {
				data[k] = []byte(s)
			}
			items = src.ConfigMap.Items
		case src.Secret != nil:
			s := &corev1.Secret{}
			w.mustGet(src.Secret.Name, s)
			data, items = s.Data, src.Secret.Items
		default:
			w.Fatalf("unexpected source %+v", src)
		}
		for _, it := range items {
			p := filepath.Join(dir, it.Path)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				w.Fatal(err)
			}
			if err := os.WriteFile(p, data[it.Key], 0o600); err != nil {
				w.Fatal(err)
			}
		}
	}
	return dir
}

// The two planes only share gateway.yaml and the layout of a volume. This runs the real data plane on what the operator made of
// the full sample.
func TestControlPlaneAndDataPlaneAgree(t *testing.T) {
	w := newWorld(t)
	var mu sync.Mutex
	auth := map[string]string{} // by path
	up := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte("12345678Z")) {
			t.Error("personal data reached the upstream")
		}
		mu.Lock()
		auth[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = io.WriteString(rw, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"for [PII:ES_DNI_1]"},"finish_reason":"stop"}]}`)
		case "/v1/systemone":
			_, _ = io.WriteString(rw, `{"answers":{"a":{"type":"noul","noul":0.9}}}`)
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()

	raw, err := os.ReadFile("../../config/samples/02-full-system0-system1-system2.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "  baseURL: ") {
			lines[i] = "  baseURL: " + up.URL + "/v1"
		}
	}
	for dec := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.Join(lines, "\n")), 4096); ; {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(u.Object) > 0 {
			w.create(u)
		}
	}
	w.status("full-system", v1alpha1.ConditionBackendsSynced, true, "")
	w.status("full-system", v1alpha1.ConditionPolicySynced, true, "") // until the policy arrives, the default one is in force
	hash := w.config("full-system", func(c *config.GatewayConfig) bool {
		return len(c.Backends) == 5 && len(c.Domains) == 2 && len(c.Cards) == 2 && len(c.LoRAs) == 1
	}).Hash

	// Both the gateway and the batch store start from the volume of their own Deployment.
	for _, name := range []string{"full-system-batch-store", "full-system"} {
		d := w.deployment(name)
		if args := d.Spec.Template.Spec.Containers[0].Args; !slices.Contains(args, "--config=/etc/topology/gateway.yaml") || !slices.Contains(args, "--secrets-dir=/etc/topology/secrets") {
			t.Fatalf("%s: args %v", name, args)
		}
		dir := w.mount(d)
		l, err := config.Load(filepath.Join(dir, "gateway.yaml"), filepath.Join(dir, "secrets"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if l.Hash != hash || len(l.Missing) > 0 {
			t.Errorf("%s: hash %s, want %s; missing secrets %v", name, l.Hash, hash, l.Missing)
		}
		s, err := gateway.New(gateway.Options{ConfigPath: filepath.Join(dir, "gateway.yaml"), SecretsDir: filepath.Join(dir, "secrets"), Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if name != "full-system" {
			continue
		}
		data, admin := httptest.NewServer(s.DataHandler()), httptest.NewServer(s.AdminHandler())
		defer data.Close()
		defer admin.Close()
		call := func(method, url, key, body string) (*http.Response, string) {
			t.Helper()
			req, _ := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			b, _ := io.ReadAll(res.Body)
			return res, string(b)
		}
		if res, body := call("GET", admin.URL+"/readyz", "", ""); res.StatusCode != 200 {
			t.Errorf("readyz: %d %s", res.StatusCode, body)
		}
		res, body := call("GET", admin.URL+"/api/v1/status", "replace-me-admin-key", "")
		var st struct {
			ConfigHash string   `json:"configHash"`
			Degraded   []string `json:"degraded"`
		}
		if err := json.Unmarshal([]byte(body), &st); err != nil || res.StatusCode != 200 || st.ConfigHash != hash || slices.ContainsFunc(st.Degraded, func(s string) bool { return s != "centroids_not_ready" }) {
			t.Errorf("status: %d %s", res.StatusCode, body)
		}
		const chat = `{"model":"topology-xl","messages":[{"role":"user","content":"refund for the invoice of 12345678Z"}]}`
		if res, _ := call("POST", data.URL+"/v1/chat/completions", "wrong", chat); res.StatusCode != 401 {
			t.Errorf("wrong key: %d", res.StatusCode)
		}
		res, body = call("POST", data.URL+"/v1/chat/completions", "replace-me-client-key", chat)
		if res.StatusCode != 200 || !strings.Contains(body, "for 12345678Z") || res.Header.Get("X-Topology-Config-Hash") != hash || res.Header.Get("X-Topology-Domain") != "customer-support" {
			t.Errorf("chat: %d %v %s", res.StatusCode, res.Header, body)
		}
		if res, body := call("POST", data.URL+"/v1/systemone", "replace-me-client-key", `{"state":"x","questions":{"a":{"type":"noul","instructions":"y"}}}`); res.StatusCode != 200 {
			t.Errorf("systemone: %d %s", res.StatusCode, body)
		}
		mu.Lock()
		if auth["/v1/chat/completions"] != "Bearer replace-me-frontier-token" || auth["/v1/systemone"] != "Bearer replace-me-decisions-token" {
			t.Errorf("credentials by path: %v", auth)
		}
		mu.Unlock()
	}
	w.noLeak("replace-me-frontier-token", "replace-me-images-token", "replace-me-decisions-token", "replace-me-client-key", "replace-me-admin-key")
}
