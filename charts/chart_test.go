// Package charts checks the Helm chart against the manifests generated from the code.
package charts

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/budget"
)

const chart = "topology-gateway-operator"

// Most kinds need such a name, and "helm template" does not check it.
var subdomainName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

func read(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// generated reads a file written by "make manifests" and skips the test while it does not exist.
func generated(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not generated yet", path)
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// grants flattens rules into one line per group, resource, name and verb, so that the grouping does not matter.
func grants(rules []rbacv1.PolicyRule) map[string]bool {
	out := map[string]bool{}
	for _, r := range rules {
		names := r.ResourceNames
		if len(names) == 0 {
			names = []string{""}
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, n := range names {
					for _, v := range r.Verbs {
						out[fmt.Sprintf("%s/%s[%s] %s", g, res, n, v)] = true
					}
				}
			}
		}
		for _, u := range r.NonResourceURLs {
			for _, v := range r.Verbs {
				out[u+" "+v] = true
			}
		}
	}
	return out
}

func missing(a, b map[string]bool) (out []string) {
	for k := range a {
		if !b[k] {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func role(t *testing.T, raw []byte) []rbacv1.PolicyRule {
	t.Helper()
	var r rbacv1.ClusterRole
	if err := yaml.UnmarshalStrict(raw, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Rules) == 0 {
		t.Fatal("no rules")
	}
	return r.Rules
}

func TestRoleMatchesGeneratedRole(t *testing.T) {
	want := grants(role(t, generated(t, "../config/rbac/role.yaml")))
	got := grants(role(t, read(t, filepath.Join(chart, "files/role.yaml"))))
	if m := missing(want, got); len(m) > 0 {
		t.Errorf("the chart lacks (cp config/rbac/role.yaml charts/%s/files/role.yaml): %q", chart, m)
	}
	if m := missing(got, want); len(m) > 0 {
		t.Errorf("the chart grants more than config/rbac/role.yaml: %q", m)
	}
}

func TestRoleIsLeastPrivilege(t *testing.T) {
	for _, r := range role(t, read(t, filepath.Join(chart, "files/role.yaml"))) {
		for _, l := range [][]string{r.APIGroups, r.Resources, r.Verbs} {
			if slices.Contains(l, "*") {
				t.Errorf("wildcard in %+v", r)
			}
		}
		if slices.Contains(r.Resources, "secrets") {
			for _, v := range r.Verbs {
				if v != "get" && v != "list" && v != "watch" {
					t.Errorf("secrets must be read-only, found %q", v)
				}
			}
		}
		for _, v := range r.Verbs {
			if v == "escalate" || v == "bind" || v == "impersonate" || v == "deletecollection" {
				t.Errorf("verb %q", v)
			}
		}
	}
}

func documents(t *testing.T, raw []byte) (out []map[string]any) {
	t.Helper()
	for _, d := range strings.Split("\n"+string(raw), "\n---") {
		var m map[string]any
		if err := yaml.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("%v in\n%s", err, d)
		}
		if len(m) > 0 {
			out = append(out, m)
		}
	}
	return out
}

func TestWebhooksMatchGeneratedWebhooks(t *testing.T) {
	want := documents(t, generated(t, "../config/webhook/manifests.yaml"))
	if got := documents(t, read(t, filepath.Join(chart, "files/webhooks.yaml"))); !reflect.DeepEqual(got, want) {
		t.Errorf("run: cp config/webhook/manifests.yaml charts/%s/files/webhooks.yaml", chart)
	}
}

func TestCRDsMatchGeneratedCRDs(t *testing.T) {
	want, err := filepath.Glob("../config/crd/bases/*.yaml")
	if err != nil || len(want) == 0 {
		t.Fatalf("no CRDs: %v", err)
	}
	got, _ := filepath.Glob(filepath.Join(chart, "crds/*.yaml"))
	if len(got) != len(want) {
		t.Errorf("%d CRDs in the chart, %d generated", len(got), len(want))
	}
	for _, f := range want {
		if !bytes.Equal(read(t, f), read(t, filepath.Join(chart, "crds", filepath.Base(f)))) {
			t.Errorf("%s differs, run: make manifests", filepath.Base(f))
		}
	}
}

// helm renders the chart. The tests that need it are skipped where helm is not installed.
func helm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	bin, err := filepath.Abs("../bin/helm")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); err != nil {
		if bin, err = exec.LookPath("helm"); err != nil {
			t.Skip("helm is not installed (make helm)")
		}
	}
	out, err := exec.Command(bin, append([]string{"template", "rel", chart, "--namespace", "sys"}, args...)...).CombinedOutput()
	return string(out), err
}

func object[T any](t *testing.T, docs []map[string]any, kind string) (out []T) {
	t.Helper()
	for _, d := range docs {
		if d["kind"] != kind {
			continue
		}
		raw, err := yaml.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var v T
		if err := yaml.UnmarshalStrict(raw, &v); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		out = append(out, v)
	}
	return out
}

func TestRender(t *testing.T) {
	// The kinds every value set must render, in order.
	base := []string{"ServiceAccount", "Service", "Deployment"}
	leader := []string{"Role", "RoleBinding"}
	for _, tc := range []struct {
		name string
		args []string
		want []string // kinds beyond base
		flag []string
	}{
		{"defaults", nil, append([]string{"ClusterRole", "ClusterRoleBinding"}, leader...),
			[]string{"--leader-elect=true", "--metrics-bind-address=:8080", "--health-probe-bind-address=:8081", "--enable-webhooks=false",
				"--default-gateway-image=ghcr.io/theunixroot/topology-gateway:latest"}},
		{"namespaces", []string{"--set", "watchNamespaces={team-a,team-b}"}, []string{"Role", "RoleBinding", "Role", "RoleBinding", "Role", "RoleBinding"},
			[]string{"--watch-namespace=team-a,team-b"}},
		{"cert-manager", []string{"--set", "webhook.enabled=true,watchNamespaces={team-a}"},
			[]string{"Service", "Issuer", "Certificate", "MutatingWebhookConfiguration", "ValidatingWebhookConfiguration", "Role", "RoleBinding", "Role", "RoleBinding"}, []string{"--enable-webhooks=true"}},
		{"own certificate", []string{"--set", "webhook.enabled=true,webhook.certManager.enabled=false,webhook.existingSecret=tls,webhook.caBundle=QUJD"},
			append([]string{"Service", "MutatingWebhookConfiguration", "ValidatingWebhookConfiguration", "ClusterRole", "ClusterRoleBinding"}, leader...), nil},
		{"monitoring, digests, no leader election", []string{"--set", "metrics.serviceMonitor.enabled=true,leaderElection.enabled=false,gatewayImage.digest=sha256:" + strings.Repeat("a", 64)},
			[]string{"ServiceMonitor", "ClusterRole", "ClusterRoleBinding"},
			[]string{"--leader-elect=false", "--default-gateway-image=ghcr.io/theunixroot/topology-gateway@sha256:" + strings.Repeat("a", 64)}},
		{"labels cannot break the selector", []string{"--set-json", `commonLabels={"app.kubernetes.io/name":"x","team":"a"}`, "--set-json", `podLabels={"app.kubernetes.io/instance":"y"}`},
			append([]string{"ClusterRole", "ClusterRoleBinding"}, leader...), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := helm(t, tc.args...)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			docs := documents(t, []byte(out))
			var kinds []string
			for _, d := range docs {
				kinds = append(kinds, d["kind"].(string))
				if name := d["metadata"].(map[string]any)["name"].(string); !subdomainName.MatchString(name) || len(name) > 253 {
					t.Errorf("%s: invalid name %q", d["kind"], name)
				}
			}
			want := append(slices.Clone(base), tc.want...)
			slices.Sort(kinds)
			slices.Sort(want)
			if !slices.Equal(kinds, want) {
				t.Errorf("kinds %q, want %q", kinds, want)
			}

			d := object[appsv1.Deployment](t, docs, "Deployment")[0]
			pod := d.Spec.Template
			for k, v := range d.Spec.Selector.MatchLabels {
				if pod.Labels[k] != v {
					t.Errorf("label %s=%q does not match the selector %q", k, pod.Labels[k], v)
				}
			}
			c := pod.Spec.Containers[0]
			for _, f := range tc.flag {
				if !slices.Contains(c.Args, f) {
					t.Errorf("no %s in %q", f, c.Args)
				}
			}
			sc := c.SecurityContext
			if !*pod.Spec.SecurityContext.RunAsNonRoot || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem || sc.Capabilities.Drop[0] != "ALL" ||
				pod.Spec.SecurityContext.SeccompProfile.Type != "RuntimeDefault" {
				t.Error("the pod is not hardened")
			}
			if len(pod.Spec.Volumes) != len(c.VolumeMounts) || (len(c.VolumeMounts) == 1) != slices.Contains(c.Args, "--enable-webhooks=true") {
				t.Errorf("volumes %v, mounts %v", pod.Spec.Volumes, c.VolumeMounts)
			}

			// Outside the leader-election Role every rule comes from files/role.yaml, unchanged.
			rules := grants(role(t, read(t, filepath.Join(chart, "files/role.yaml"))))
			var full int
			for _, r := range append(object[rbacv1.ClusterRole](t, docs, "ClusterRole"), object[rbacv1.ClusterRole](t, docs, "Role")...) {
				if strings.HasSuffix(r.Name, "-leader-election") {
					if r.Namespace != "sys" {
						t.Errorf("leader election in %q", r.Namespace)
					}
					continue
				}
				full++
				if got := grants(r.Rules); !reflect.DeepEqual(got, rules) {
					t.Errorf("%s: rules differ: %q %q", r.Name, missing(rules, got), missing(got, rules))
				}
			}
			if full == 0 {
				t.Error("no operator role")
			}
		})
	}
}

// Every generated webhook must be rendered with the Service of the release, and only for the watched namespaces.
func TestRenderedWebhooks(t *testing.T) {
	out, err := helm(t, "--set", "webhook.enabled=true,webhook.failurePolicy=Ignore,watchNamespaces={team-a}")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	docs := documents(t, []byte(out))
	got := map[string]string{}
	for _, kind := range []string{"MutatingWebhookConfiguration", "ValidatingWebhookConfiguration"} {
		for _, c := range object[admissionv1.ValidatingWebhookConfiguration](t, rename(docs, kind), "Webhooks") {
			if c.Annotations["cert-manager.io/inject-ca-from"] != "sys/rel-topology-gateway-operator-webhook" {
				t.Errorf("%s: annotations %v", kind, c.Annotations)
			}
			for _, w := range c.Webhooks {
				got[w.Name] = *w.ClientConfig.Service.Path
				if s := w.ClientConfig.Service; s.Name != "rel-topology-gateway-operator-webhook" || s.Namespace != "sys" || *w.FailurePolicy != "Ignore" ||
					w.NamespaceSelector.MatchExpressions[0].Values[0] != "team-a" || len(w.Rules) != 1 {
					t.Errorf("%s is wrong: %+v", w.Name, w)
				}
			}
		}
	}
	want := map[string]string{}
	for _, d := range rename(documents(t, read(t, filepath.Join(chart, "files/webhooks.yaml"))), "") {
		for _, c := range object[admissionv1.ValidatingWebhookConfiguration](t, []map[string]any{d}, "Webhooks") {
			for _, w := range c.Webhooks {
				want[w.Name] = *w.ClientConfig.Service.Path
			}
		}
	}
	if len(want) == 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("webhooks %v, want %v", got, want)
	}
}

// rename gives the documents of a kind (or all of them) a common kind: both webhook configurations have the same fields here.
func rename(docs []map[string]any, kind string) (out []map[string]any) {
	for _, d := range docs {
		if kind == "" || d["kind"] == kind {
			c := maps.Clone(d)
			c["kind"] = "Webhooks"
			out = append(out, c)
		}
	}
	return out
}

// rules is the part of a PrometheusRule that matters here.
type rules struct {
	Metadata struct{ Labels map[string]string }
	Spec     struct {
		Groups []struct {
			Name, Interval string
			Rules          []struct {
				Record, Alert, Expr, For string
				Labels, Annotations      map[string]string
			}
		}
	}
}

func prometheusRules(t *testing.T, set string) rules {
	t.Helper()
	out, err := helm(t, "--set", "metrics.prometheusRule.enabled=true,metrics.prometheusRule.labels.release=kps"+set)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, d := range documents(t, []byte(out)) {
		if d["kind"] == "PrometheusRule" {
			raw, err := yaml.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			var r rules
			if err := yaml.Unmarshal(raw, &r); err != nil {
				t.Fatal(err)
			}
			return r
		}
	}
	t.Fatal("no PrometheusRule")
	return rules{}
}

func TestPrometheusRule(t *testing.T) {
	r := prometheusRules(t, "")
	if len(r.Spec.Groups) != 2 || r.Metadata.Labels["release"] != "kps" || r.Metadata.Labels["app.kubernetes.io/name"] != chart {
		t.Fatalf("%+v", r)
	}
	// The operator asks for exactly this series, and its samples only add up when each covers one hour.
	hourly := r.Spec.Groups[0].Rules[0]
	if len(r.Spec.Groups[0].Rules) != 1 || hourly.Record != budget.Rule || r.Spec.Groups[0].Interval != "1m" ||
		hourly.Expr != "sum by (gateway, namespace, team) (increase("+budget.Metric+"[1h]))" {
		t.Errorf("recording rule: %+v", r.Spec.Groups[0])
	}
	// No rule may wait for a metric that nobody exports.
	source := string(read(t, "../internal/telemetry/metrics.go")) + string(read(t, "../internal/controller/metrics.go"))
	names := regexp.MustCompile(`topology_(gateway|operator)_([a-z_]+)`)
	seen := map[string]bool{}
	for _, a := range r.Spec.Groups[1].Rules {
		if a.Alert == "" || seen[a.Alert] || a.For == "" || a.Annotations["summary"] == "" || a.Annotations["description"] == "" ||
			!slices.Contains([]string{"info", "warning", "critical"}, a.Labels["severity"]) {
			t.Errorf("incomplete or repeated alert: %+v", a)
		}
		seen[a.Alert] = true
		used := names.FindAllStringSubmatch(a.Expr, -1)
		if len(used) == 0 {
			t.Errorf("%s uses no metric of ours: %s", a.Alert, a.Expr)
		}
		for _, m := range used {
			if !strings.Contains(source, `"`+m[2]+`"`) && !strings.Contains(source, `"`+m[0]+`"`) {
				t.Errorf("%s: nobody exports %s", a.Alert, m[0])
			}
		}
	}
	for _, want := range []string{"BudgetSoftThreshold", "BudgetHardThreshold", "BudgetBlocksRequests", "BudgetsNotEvaluated", "BudgetMetricsUnavailable", "OIDCKeysUnavailable", "OIDCTokensRefused"} {
		if !seen["TopologyGateway"+want] {
			t.Errorf("no alert %s", want)
		}
	}

	r = prometheusRules(t, ",metrics.prometheusRule.alerts=false,metrics.prometheusRule.interval=30s")
	if len(r.Spec.Groups) != 1 || r.Spec.Groups[0].Interval != "30s" || r.Spec.Groups[0].Rules[0].Record != budget.Rule {
		t.Errorf("without alerts: %+v", r.Spec.Groups)
	}
	if out, err := helm(t); err != nil || strings.Contains(out, "PrometheusRule") {
		t.Errorf("the rules are not opt-in: %v", err)
	}
}

func TestRejectedValues(t *testing.T) {
	for _, tc := range []struct{ set, want string }{
		{"webook.enabled=true", "webook"},
		{"image.pullPolicy=Sometimes", "pullPolicy"},
		{"image.digest=sha256:abc", "digest"},
		{"watchNamespaces={Bad_Name}", "watchNamespaces"},
		{"webhook.enabled=true,webhook.certManager.enabled=false,webhook.existingSecret=x", "caBundle"},
		{"webhook.enabled=true,webhook.certManager.enabled=false,webhook.caBundle=QUJD", "existingSecret"},
		{"serviceAccount.create=false", "serviceAccount.name"},
		{"metrics.serviceMonitor.enabled=true,metrics.service.enabled=false", "metrics.service.enabled"},
		{"metrics.prometheusRule.interval=5m", "interval"},
		{"metrics.prometheusRule.alert=true", "alert"},
	} {
		if out, err := helm(t, "--set", tc.set); err == nil || !strings.Contains(out, tc.want) {
			t.Errorf("%s: err %v, output lacks %q:\n%.400s", tc.set, err, tc.want, out)
		}
	}
}
