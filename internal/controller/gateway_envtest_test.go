package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

func TestQuickstart(t *testing.T) {
	w := newWorld(t)
	w.quickstart()
	g := w.status("gw", v1alpha1.ConditionReady, false, "Progressing")
	w.available("gw")
	g = w.status("gw", v1alpha1.ConditionReady, true, "Available")
	for _, c := range []struct {
		name string
		want bool
	}{{v1alpha1.ConditionBackendsSynced, true}, {v1alpha1.ConditionPolicySynced, true}, {v1alpha1.ConditionDegraded, false}} {
		if err := hasCondition(g.Status.Conditions, g.Generation, c.name, c.want, ""); err != nil {
			t.Error(err)
		}
	}
	if apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionBatchStoreReady) != nil {
		t.Error("BatchStoreReady without a batch store")
	}
	st := g.Status
	if st.ReadyReplicas != 2 || st.DesiredReplicas != 2 || st.ResolvedBackends != 1 || st.RoutingMode != "lexical" || st.ObservedGeneration != g.Generation ||
		st.Endpoint != "http://gw."+w.ns+".svc:8080" || st.AdminEndpoint != "http://gw."+w.ns+".svc:9090" {
		t.Errorf("status: %+v", st)
	}

	l := w.config("gw", nil)
	if b := l.Config.Backend("main"); b == nil || b.Auth != config.AuthSecret || b.TokenFile != "main" || b.BaseURL != "https://api.example.com/v1" {
		t.Errorf("backend: %+v", b)
	}
	d := w.deployment("gw")
	pod := d.Spec.Template.Spec
	c := pod.Containers[0]
	if want := []string{"serve", "--config=/etc/topology/gateway.yaml", "--secrets-dir=/etc/topology/secrets", "--listen=:8080", "--admin-listen=:9090"}; !slices.Equal(c.Args, want) {
		t.Errorf("args: %v", c.Args)
	}
	if len(c.VolumeMounts) != 2 || c.VolumeMounts[0].MountPath != "/etc/topology" || !c.VolumeMounts[0].ReadOnly {
		t.Errorf("mounts: %+v", c.VolumeMounts)
	}
	src := pod.Volumes[0].Projected.Sources
	if len(src) != 2 || src[0].ConfigMap.Name != "gw-config" || src[0].ConfigMap.Items[0].Path != "gateway.yaml" || src[1].Secret.Name != "main-token" ||
		src[1].Secret.Items[0].Key != "token" || src[1].Secret.Items[0].Path != "secrets/main" || !*src[1].Secret.Optional {
		t.Errorf("sources: %+v", src)
	}
	sc, psc := c.SecurityContext, pod.SecurityContext
	if *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem || sc.Capabilities.Drop[0] != "ALL" || !*psc.RunAsNonRoot || *psc.RunAsUser != 65532 ||
		*psc.FSGroup != 65532 || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || *pod.AutomountServiceAccountToken {
		t.Errorf("the pod is not hardened: %+v %+v", sc, psc)
	}
	if s := d.Spec.Strategy.RollingUpdate; s.MaxUnavailable.IntValue() != 0 || s.MaxSurge.IntValue() != 1 || *pod.TerminationGracePeriodSeconds != 60 {
		t.Errorf("rollout: %+v", s)
	}
	if c.LivenessProbe.HTTPGet.Path != "/healthz" || c.ReadinessProbe.HTTPGet.Path != "/readyz" || c.StartupProbe == nil || c.Resources.Requests.Cpu().IsZero() {
		t.Errorf("probes or resources: %+v", c)
	}
	sa := &corev1.ServiceAccount{}
	w.mustGet("gw-gateway", sa)
	if *sa.AutomountServiceAccountToken || pod.ServiceAccountName != sa.Name {
		t.Error("the ServiceAccount mounts a token or is not used")
	}
	w.mustGet("gw", &policyv1.PodDisruptionBudget{})
	svc := &corev1.Service{}
	w.mustGet("gw", svc)
	if !maps.Equal(svc.Spec.Selector, d.Spec.Selector.MatchLabels) {
		t.Errorf("the Service selects %v, the Deployment %v", svc.Spec.Selector, d.Spec.Selector.MatchLabels)
	}
	w.event("gw", "Ready")
	w.noLeak(token)
	for name := range w.versions() {
		if strings.Contains(name, "batch") || strings.HasPrefix(name, "CronJob/") || strings.HasPrefix(name, "PersistentVolumeClaim/") ||
			strings.HasPrefix(name, "HorizontalPodAutoscaler/") || strings.HasPrefix(name, "NetworkPolicy/") {
			t.Errorf("unexpected %s", name)
		}
	}
	for _, o := range []client.Object{sa, svc, d} {
		if !metav1.IsControlledBy(o, g) {
			t.Errorf("%T has no owner", o)
		}
	}
}

func TestSchemaRejections(t *testing.T) {
	w := newWorld(t)
	secretless := testBackend("x")
	secretless.Spec.Auth.TokenSecretRef = nil
	url, capless := testBackend("x"), testBackend("x")
	url.Spec.BaseURL, capless.Spec.Capabilities = "https://user:pw@host/v1", []v1alpha1.Capability{}
	score := testCard("x")
	score.Spec.Trigger = v1alpha1.CardTrigger{Mode: v1alpha1.TriggerSemantic, Examples: []string{"x"}, MinScore: ptr(1.5)}
	authless, scale := testGateway("b"), testGateway("b")
	authless.Spec.GatewayAuth.Enabled = true
	scale.Spec.Autoscaling = v1alpha1.GatewayAutoscaling{MinReplicas: 5, MaxReplicas: 2}
	empty := testGateway()
	empty.Spec.Backends = []v1alpha1.GatewayBackendRef{}
	for name, tc := range map[string]struct {
		o    client.Object
		want string
	}{
		"baseURL":                       {url, "spec.baseURL"},
		"empty capabilities":            {capless, "spec.capabilities"},
		"secret without reference":      {secretless, "tokenSecretRef is required"},
		"minScore":                      {&score, "spec.trigger.minScore"},
		"no backends":                   {empty, "spec.backends"},
		"gatewayAuth without reference": {authless, "apiKeySecretRef is required"},
		"minReplicas over maxReplicas":  {scale, "minReplicas must not exceed maxReplicas"},
	} {
		tc.o.SetNamespace(w.ns)
		if err := k8s.Create(w.ctx, tc.o); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The Go defaults must equal the ones of the CRDs.
func TestDefaultsMatchTheSchemas(t *testing.T) {
	w := newWorld(t)
	b := testBackend("x", v1alpha1.CapabilityChat)
	b.Spec.Auth.Mode = ""
	b.Spec.Decision, b.Spec.Diffusion, b.Spec.Batch = &v1alpha1.BackendDecision{}, &v1alpha1.BackendDiffusion{}, &v1alpha1.BackendBatch{}
	d, k := testDomain("x", ""), testCard("x")
	for _, tc := range []struct {
		o    client.Object
		fill func(client.Object)
		spec func(client.Object) any
	}{
		{b, func(o client.Object) { validation.DefaultInferenceBackend(o.(*v1alpha1.InferenceBackend)) }, func(o client.Object) any { return o.(*v1alpha1.InferenceBackend).Spec }},
		{testLoRA("x", "b"), func(o client.Object) { validation.DefaultLoRAAdapter(o.(*v1alpha1.LoRAAdapter)) }, func(o client.Object) any { return o.(*v1alpha1.LoRAAdapter).Spec }},
		{&d, func(o client.Object) { validation.DefaultDomain(o.(*v1alpha1.Domain)) }, func(o client.Object) any { return o.(*v1alpha1.Domain).Spec }},
		{&k, func(o client.Object) { validation.DefaultFactualCard(o.(*v1alpha1.FactualCard)) }, func(o client.Object) any { return o.(*v1alpha1.FactualCard).Spec }},
		{&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, func(o client.Object) { validation.DefaultGuardPolicy(o.(*v1alpha1.GuardPolicy)) }, func(o client.Object) any { return o.(*v1alpha1.GuardPolicy).Spec }},
		{testGateway("x"), func(o client.Object) { validation.DefaultTopologyGateway(o.(*v1alpha1.TopologyGateway)) }, func(o client.Object) any { return o.(*v1alpha1.TopologyGateway).Spec }},
	} {
		local := tc.o.DeepCopyObject().(client.Object)
		tc.fill(local)
		w.create(tc.o)
		if want, got := fmt.Sprint(toJSON(t, tc.spec(tc.o))), fmt.Sprint(toJSON(t, tc.spec(local))); got != want {
			t.Errorf("%T: schema gives\n%s\nGo gives\n%s", tc.o, want, got)
		}
	}
}

func toJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ptr(struct {
		Spec any `json:"spec"`
	}{v}))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestHotReloadAndSecretRollout(t *testing.T) {
	w := newWorld(t)
	d, k, p := testDomain("billing", "tuned"), testCard("facts"), &v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "strict"}}
	w.create(testLoRA("tuned", "main"), &d, &k, p)
	w.quickstart(func(g *v1alpha1.TopologyGateway) { g.Spec.PolicyRef = "strict" })
	hash := w.config("gw", func(c *config.GatewayConfig) bool {
		return len(c.Domains) == 1 && len(c.Cards) == 1 && len(c.LoRAs) == 1 && c.Policy.Name == "strict" && c.Domains[0].LoRA == "tuned"
	}).Hash
	w.available("gw")
	g := w.status("gw", v1alpha1.ConditionReady, true, "Available")
	if g.Status.ResolvedCards != 1 || g.Status.ResolvedDomains != 1 || g.Status.ResolvedLoRAs != 1 {
		t.Errorf("counts: %+v", g.Status)
	}
	before := w.deployment("gw")

	for _, step := range []struct {
		name  string
		edit  func()
		check func(*config.GatewayConfig) bool
	}{
		{"card", func() {
			update(w, "facts", &v1alpha1.FactualCard{}, func(o *v1alpha1.FactualCard) { o.Spec.Content = "new fact" })
		}, func(c *config.GatewayConfig) bool { return c.Cards[0].Content == "new fact" }},
		{"domain", func() {
			update(w, "billing", &v1alpha1.Domain{}, func(o *v1alpha1.Domain) { o.Spec.Keywords = []string{"invoice"} })
		}, func(c *config.GatewayConfig) bool { return len(c.Domains[0].Keywords) == 1 }},
		{"adapter", func() {
			update(w, "tuned", &v1alpha1.LoRAAdapter{}, func(o *v1alpha1.LoRAAdapter) { o.Spec.AdapterName = "tuned-v2" })
		}, func(c *config.GatewayConfig) bool { return c.LoRAs[0].AdapterName == "tuned-v2" }},
		{"policy", func() {
			update(w, "strict", &v1alpha1.GuardPolicy{}, func(o *v1alpha1.GuardPolicy) { o.Spec.FinOps.MaxReqCostUSD = ptr(0.25) })
		}, func(c *config.GatewayConfig) bool { return c.Policy.FinOps.MaxReqCostUSD == 0.25 }},
	} {
		step.edit()
		next := w.config("gw", step.check).Hash
		if next == hash {
			t.Errorf("%s: the hash did not change", step.name)
		}
		hash = next
	}
	if after := w.deployment("gw"); after.Generation != before.Generation || !equality.Semantic.DeepEqual(after.Spec, before.Spec) {
		t.Error("a configuration change touched the Deployment")
	}

	const rotated = "tok-rotated-91b7"
	update(w, "main-token", &corev1.Secret{}, func(s *corev1.Secret) { s.Data["token"] = []byte(rotated) })
	old := before.Spec.Template.Annotations[annotationSecretHash]
	w.eventually("the pods roll", func() error {
		a := w.deployment("gw").Spec.Template.Annotations[annotationSecretHash]
		if a == "" || a == old {
			return fmt.Errorf("secret-hash = %q", a)
		}
		if s := w.gateway("gw").Status.SecretHash; s != a {
			return fmt.Errorf("status %q, annotation %q", s, a)
		}
		return nil
	})
	if l := w.config("gw", nil); l.Hash != hash {
		t.Error("rotating a token changed the configuration")
	}
	w.event("gw", "SecretRollout")
	w.noLeak(token, rotated)
}

func TestBatchStore(t *testing.T) {
	w := newWorld(t)
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "expandable-" + w.ns}, Provisioner: "example.com/none", AllowVolumeExpansion: ptr(true)}
	if err := k8s.Create(w.ctx, class); err != nil {
		t.Fatal(err)
	}
	const key = "gateway-key-cafe"
	w.secret("keys", key)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true, StorageSize: "1Gi", StorageClassName: class.Name}}
		g.Spec.GatewayAuth = v1alpha1.GatewayAuth{Enabled: true, APIKeySecretRef: &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "token"}}
		g.Spec.NetworkPolicy = v1alpha1.GatewayNetworkPolicy{Enabled: true, AllowExternalEgress: ptr(false)}
	})
	w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "Progressing")
	l := w.config("gw", nil)
	if l.Config.Endpoints.Batch.StoreURL != "http://gw-batch-store."+w.ns+".svc:8080" || !l.Config.Auth.Required {
		t.Errorf("endpoints: %+v", l.Config.Endpoints)
	}
	d := w.deployment("gw-batch-store")
	c := d.Spec.Template.Spec.Containers[0]
	if *d.Spec.Replicas != 1 || d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType ||
		!slices.Equal(c.Args, []string{"batch-store", "--config=/etc/topology/gateway.yaml", "--secrets-dir=/etc/topology/secrets", "--db=/data/tasks.db", "--listen=:8080"}) {
		t.Errorf("store: %+v", d.Spec)
	}
	if d.Spec.Template.Annotations[annotationSecretHash] != w.gateway("gw").Status.SecretHash {
		t.Error("the store does not follow the Secrets")
	}
	cron, svc := &batchv1.CronJob{}, &corev1.Service{}
	w.mustGet("gw-batch-drain", cron)
	w.mustGet("gw-batch-store", svc)
	args := cron.Spec.JobTemplate.Spec.Template.Spec.Containers[0].Args
	if cron.Spec.ConcurrencyPolicy != batchv1.ForbidConcurrent || cron.Spec.Schedule != "30 0 * * *" ||
		!slices.Equal(args, []string{"batch-drain", "--url=http://gw-batch-store:8080", "--key-file=/etc/topology/secrets/_gateway-api-keys", "--wait=false"}) {
		t.Errorf("drain: %v %+v", args, cron.Spec)
	}
	if svc.Spec.Ports[0].Port != 8080 || maps.Equal(svc.Spec.Selector, w.deployment("gw").Spec.Selector.MatchLabels) {
		t.Errorf("service: %+v", svc.Spec)
	}
	np := &networkingv1.NetworkPolicy{}
	w.mustGet("gw-batch-store", np)
	if len(np.Spec.Ingress) != 1 || len(np.Spec.Ingress[0].From) != 2 {
		t.Errorf("anybody reaches the store: %+v", np.Spec)
	}
	w.mustGet("gw", np)
	if len(np.Spec.Egress) != 2 || len(np.Spec.Egress[0].To) != 1 {
		t.Errorf("external egress is open: %+v", np.Spec)
	}
	w.available("gw-batch-store")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, true, "Available")
	w.available("gw")
	w.converged("gw")
	w.noLeak(token, key)

	// Volumes grow once they are bound and never shrink.
	size := func(want string) func() error {
		return func() error {
			pvc := &corev1.PersistentVolumeClaim{}
			w.mustGet("gw-batch-store", pvc)
			if q := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; q.String() != want {
				return fmt.Errorf("size = %s", q.String())
			}
			return nil
		}
	}
	resize := func(s string) {
		update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Endpoints.Batch.Offpeak.StorageSize = s })
	}
	pvc := &corev1.PersistentVolumeClaim{}
	update(w, "gw-batch-store", pvc, func(o *corev1.PersistentVolumeClaim) { o.Spec.VolumeName = "pv-" + w.ns })
	pvc.Status.Phase = corev1.ClaimBound
	pvc.Status.Capacity = pvc.Spec.Resources.Requests
	if err := k8s.Status().Update(w.ctx, pvc); err != nil {
		t.Fatal(err)
	}
	resize("3Gi")
	w.eventually("the volume grows", size("3Gi"))
	resize("2Gi")
	w.eventually("the status explains the size", func() error {
		c := apimeta.FindStatusCondition(w.gateway("gw").Status.Conditions, v1alpha1.ConditionBatchStoreReady)
		if c == nil || !strings.Contains(c.Message, "never shrink") {
			return fmt.Errorf("%+v", c)
		}
		return nil
	})
	if err := size("3Gi")(); err != nil {
		t.Error(err)
	}

	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Endpoints.Batch.Offpeak.Enabled = false })
	w.gone("gw-batch-drain", &batchv1.CronJob{})
	w.gone("gw-batch-store", &appsv1.Deployment{})
	w.gone("gw-batch-store", &corev1.Service{})
	w.gone("gw-batch-store", &networkingv1.NetworkPolicy{})
	w.gone("gw-batch-store", &corev1.PersistentVolumeClaim{})
	w.config("gw", func(c *config.GatewayConfig) bool {
		return c.Endpoints.Batch.StoreURL == "" && c.Endpoints.Batch.Enabled
	})
	w.eventually("the condition goes away", func() error {
		if apimeta.FindStatusCondition(w.gateway("gw").Status.Conditions, v1alpha1.ConditionBatchStoreReady) != nil {
			return errors.New("BatchStoreReady is still there")
		}
		return nil
	})
	w.mustGet("gw", &appsv1.Deployment{})

	// Enabling it again while the old volume is still going away waits instead of failing.
	if err := w.get("gw-batch-store", pvc); err == nil && pvc.DeletionTimestamp != nil {
		update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Endpoints.Batch.Offpeak.Enabled = true })
		w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "Terminating")
	}
}

func TestDegradationAndRecovery(t *testing.T) {
	w := newWorld(t)
	w.secret("spare-token", token)
	w.create(testBackend("spare"))
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Backends = append(g.Spec.Backends, v1alpha1.GatewayBackendRef{Name: "spare", Priority: ptr(int32(5))})
		g.Spec.PolicyRef = "later"
	})
	w.available("gw")
	g := w.status("gw", v1alpha1.ConditionPolicySynced, false, "PolicyNotFound")
	if policyHash(w.config("gw", nil).Config.Policy) != policyHash(config.DefaultPolicy()) {
		t.Error("a missing policy does not fail closed")
	}
	w.status("gw", v1alpha1.ConditionDegraded, true, "PolicyNotFound")
	w.create(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "later"}})
	w.status("gw", v1alpha1.ConditionPolicySynced, true, "Synced")
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
	w.event("gw", "Recovered")

	only := func(names string) func(*config.GatewayConfig) bool {
		return func(c *config.GatewayConfig) bool {
			return joined(c.Backends, func(b *config.Backend) string { return b.Name }) == names
		}
	}
	w.config("gw", only("main,spare"))

	// A deleted Secret takes one backend out; the other one keeps the gateway ready.
	w.delete(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "main-token"}})
	w.config("gw", only("spare"))
	w.available("gw")
	g = w.status("gw", v1alpha1.ConditionBackendsSynced, false, "BackendSecretMissing")
	if c := apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionBackendsSynced); !strings.Contains(c.Message, `"main"`) || !strings.Contains(c.Message, `"main-token"`) {
		t.Errorf("message: %s", c.Message)
	}
	w.status("gw", v1alpha1.ConditionDegraded, true, "BackendSecretMissing")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	w.event("gw", "BackendSecretMissing")
	if src := w.deployment("gw").Spec.Template.Spec.Volumes[0].Projected.Sources; len(src) != 3 {
		t.Errorf("a missing Secret changed the volumes: %+v", src)
	}
	w.eventually("the backend says why", func() error {
		b := &v1alpha1.InferenceBackend{}
		w.mustGet("main", b)
		return errors.Join(hasCondition(b.Status.Conditions, b.Generation, v1alpha1.ConditionSecretResolved, false, "SecretNotFound"),
			hasCondition(b.Status.Conditions, b.Generation, v1alpha1.ConditionReady, false, "ReferenceNotResolved"))
	})
	w.secret("main-token", token)
	w.config("gw", only("main,spare"))
	w.status("gw", v1alpha1.ConditionBackendsSynced, true, "Synced")
	w.status("gw", v1alpha1.ConditionDegraded, false, "")

	// The same with the backend itself, then with both.
	w.delete(testBackend("main"))
	w.config("gw", only("spare"))
	w.status("gw", v1alpha1.ConditionBackendsSynced, false, "BackendNotFound")
	w.delete(testBackend("spare"))
	w.config("gw", only(""))
	w.status("gw", v1alpha1.ConditionReady, false, "NoUsableBackends")
	w.create(testBackend("main"), testBackend("spare"))
	w.config("gw", only("main,spare"))
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	n := 0
	for _, e := range w.events("gw") {
		if e.Reason == "BackendSecretMissing" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d events for one transition", n)
	}
	w.noLeak(token)
}

// converged waits until nothing moves and then checks that five more reconciliations write nothing at all.
func (w *world) converged(gateway string) {
	w.Helper()
	var last map[string]string
	still := 0
	w.eventually("nothing moves", func() error {
		v := w.versions()
		if !maps.Equal(v, last) {
			last, still = v, 0
			return errors.New("still moving")
		}
		if still++; still < 12 {
			return errors.New("still moving")
		}
		return nil
	})
	r := w.reconciler()
	for range 5 {
		if res, err := r.Reconcile(w.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: w.ns, Name: gateway}}); err != nil || res.RequeueAfter == retryConflict {
			w.Fatalf("reconcile: %+v %v", res, err)
		}
	}
	for name, v := range w.versions() {
		if last[name] != v {
			w.Errorf("%s changed from version %q to %q", name, last[name], v)
		}
	}
}

func TestDriftAndIdempotence(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.NetworkPolicy.Enabled = true
		g.Spec.Service.Type = corev1.ServiceTypeNodePort
		g.Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: quantity("0.5"), corev1.ResourceMemory: quantity("512Mi")}
	})
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	w.converged("gw")
	svc := &corev1.Service{}
	w.mustGet("gw", svc)
	nodePort := svc.Spec.Ports[0].NodePort
	if nodePort == 0 {
		t.Fatal("no node port")
	}

	update(w, "gw", &appsv1.Deployment{}, func(d *appsv1.Deployment) {
		d.Spec.Replicas = ptr(int32(7))
		d.Spec.Template.Spec.Containers[0].Image = "evil/image:latest"
		d.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = "now"
		d.Labels["foreign"] = "kept"
	})
	update(w, "gw", svc, func(s *corev1.Service) {
		s.Spec.Ports[0].Port = 1234
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Name: "extra", Port: 99})
	})
	update(w, "gw-config", &corev1.ConfigMap{}, func(c *corev1.ConfigMap) { c.Data[configKey] = "broken" })
	w.eventually("drift heals", func() error {
		d := w.deployment("gw")
		if img := d.Spec.Template.Spec.Containers[0].Image; *d.Spec.Replicas != 2 || !strings.HasPrefix(img, "ghcr.io/theunixroot/topology-gateway:") {
			return fmt.Errorf("deployment: %d replicas of %s", *d.Spec.Replicas, img)
		}
		if d.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] != "now" || d.Labels["foreign"] != "kept" {
			t.Fatal("fields of somebody else were removed")
		}
		w.mustGet("gw", svc)
		if len(svc.Spec.Ports) != 2 || svc.Spec.Ports[0].Port != 8080 || svc.Spec.Ports[0].NodePort != nodePort {
			return fmt.Errorf("ports: %+v", svc.Spec.Ports)
		}
		cm := &corev1.ConfigMap{}
		w.mustGet("gw-config", cm)
		if cm.Data[configKey] == "broken" {
			return errors.New("the configuration is still broken")
		}
		return nil
	})

	// An object without the labels the cache selects by is found again.
	update(w, "gw", &policyv1.PodDisruptionBudget{}, func(p *policyv1.PodDisruptionBudget) { p.Labels = nil })
	w.eventually("the labels come back", func() error {
		p := &policyv1.PodDisruptionBudget{}
		w.mustGet("gw", p)
		if p.Labels[labelManagedBy] != managedBy {
			return errors.New("no labels")
		}
		return nil
	})
	w.delete(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gw"}})
	w.eventually("a deleted Service comes back", func() error { return w.get("gw", &corev1.Service{}) })
	w.available("gw")
	w.converged("gw")

	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) {
		g.Spec.Service = v1alpha1.GatewayService{Type: corev1.ServiceTypeClusterIP, Port: 80, AdminPort: 81}
		g.Spec.NetworkPolicy.Enabled, g.Spec.PDB.Enabled, g.Spec.Metrics.Enabled = false, ptr(false), ptr(false)
	})
	w.gone("gw", &networkingv1.NetworkPolicy{})
	w.gone("gw", &policyv1.PodDisruptionBudget{})
	w.eventually("the Service follows the spec", func() error {
		w.mustGet("gw", svc)
		if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.Ports[0].Port != 80 || svc.Spec.Ports[1].Port != 81 || svc.Spec.Ports[0].NodePort != 0 {
			return fmt.Errorf("%+v", svc.Spec)
		}
		if a := w.deployment("gw").Spec.Template.Annotations; a["prometheus.io/scrape"] != "" {
			return fmt.Errorf("annotations: %v", a)
		}
		return nil
	})
}

func TestAwkwardNames(t *testing.T) {
	w := newWorld(t)
	w.secret("main-token", token)
	w.create(testBackend("main"))
	for _, name := range []string{strings.Repeat("n", 63), strings.Repeat("long-name.", 9) + "0123456789", "a.dotted.name", "9lives", "default"} {
		g := testGateway("main")
		g.Name = name
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
		g.Spec.Autoscaling.Enabled, g.Spec.NetworkPolicy.Enabled = true, true
		w.create(g)
		n := namesFor(name)
		w.config(name, nil)
		w.available(n.Gateway)
		w.available(n.BatchStore)
		w.status(name, v1alpha1.ConditionReady, true, "Available")
		w.status(name, v1alpha1.ConditionBatchStoreReady, true, "Available")
		w.status(name, v1alpha1.ConditionDegraded, false, "")
		w.mustGet(n.BatchDrain, &batchv1.CronJob{})
	}

	// "a-dotted-name" maps to the objects of "a.dotted.name": the second gateway must not steal them.
	before := w.deployment("a-dotted-name")
	g := testGateway("main")
	g.Name = "a-dotted-name"
	w.create(g)
	w.status(g.Name, v1alpha1.ConditionDegraded, true, "NameConflict")
	if after := w.deployment("a-dotted-name"); after.ResourceVersion != before.ResourceVersion {
		t.Error("the Deployment of another gateway was changed")
	}
	w.delete(g)
	w.eventually("the gateway goes away", func() error {
		if err := w.get(g.Name, &v1alpha1.TopologyGateway{}); !apierrors.IsNotFound(err) {
			return fmt.Errorf("still there: %v", err)
		}
		return nil
	})
	w.mustGet("a-dotted-name", &corev1.Service{})
}

func TestForeignObjectsAreNotTouched(t *testing.T) {
	w := newWorld(t)
	w.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gw-config"}, Data: map[string]string{"mine": "yes"}})
	w.quickstart()
	w.status("gw", v1alpha1.ConditionDegraded, true, "NameConflict")
	w.status("gw", v1alpha1.ConditionReady, false, "DeploymentUnavailable")
	cm := &corev1.ConfigMap{}
	w.mustGet("gw-config", cm)
	if len(cm.Data) != 1 || len(cm.OwnerReferences) != 0 {
		t.Errorf("a foreign ConfigMap was changed: %+v", cm)
	}
	if err := w.get("gw", &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("pods would start with a foreign configuration: %v", err)
	}
}

// disown makes a child the object of somebody else.
func disown[T client.Object](w *world, name string, o T) {
	w.Helper()
	update(w, name, o, func(o T) { o.SetOwnerReferences(nil) })
}

// full lets the API server refuse every new object like o, which it does before it looks at the name.
func (w *world) full(resource corev1.ResourceName, o client.Object) {
	w.Helper()
	none := corev1.ResourceList{resource: quantity("0")}
	q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "full"}, Spec: corev1.ResourceQuotaSpec{Hard: none}}
	w.create(q)
	q.Status = corev1.ResourceQuotaStatus{Hard: none, Used: none}
	if err := k8s.Status().Update(w.ctx, q); err != nil {
		w.Fatal(err)
	}
	w.eventually("the quota refuses", func() error {
		probe := o.DeepCopyObject().(client.Object)
		probe.SetNamespace(w.ns)
		if err := k8s.Create(w.ctx, probe, client.DryRunAll); !apierrors.IsForbidden(err) {
			return fmt.Errorf("not yet: %v", err)
		}
		return nil
	})
}

// Pods load the ConfigMap by its name, also those that already run: with one of somebody else our keys go to the backends in it.
func TestPodsNeverRunWithAForeignConfiguration(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
	})
	w.available("gw")
	w.available("gw-batch-store")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, true, "Available")
	disown(w, "gw-config", &corev1.ConfigMap{})
	w.gone("gw", &appsv1.Deployment{})
	w.gone("gw-batch-store", &appsv1.Deployment{})
	w.status("gw", v1alpha1.ConditionDegraded, true, "NameConflict")
	w.status("gw", v1alpha1.ConditionReady, false, "DeploymentUnavailable")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "ChildError")

	// The conditions and the events say why, and the exact way out, which works.
	recovery := "kubectl delete configmap gw-config -n " + w.ns
	explained := func(what, text string) {
		t.Helper()
		if !strings.Contains(text, "For security the gateway runs no pods") || !strings.Contains(text, recovery) {
			t.Errorf("%s does not explain the recovery: %s", what, text)
		}
	}
	for _, c := range w.gateway("gw").Status.Conditions {
		if c.Type == v1alpha1.ConditionDegraded || c.Type == v1alpha1.ConditionReady {
			explained(c.Type, c.Message)
		}
	}
	for _, reason := range []string{"NameConflict", "NotReady"} {
		w.event("gw", reason)
		for _, e := range w.events("gw") {
			if e.Reason == reason {
				explained("event "+reason, e.Note)
			}
		}
	}
	w.delete(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gw-config"}})
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Labels = map[string]string{"wake": "up"} }) // objects of others are not watched
	w.available("gw")
	w.available("gw-batch-store")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	w.status("gw", v1alpha1.ConditionDegraded, false, "AsExpected")
}

func TestQuotaDoesNotHideAForeignConfiguration(t *testing.T) {
	w := newWorld(t)
	w.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gw-config"}, Data: map[string]string{"mine": "yes"}})
	w.full(corev1.ResourceConfigMaps, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "probe"}})
	w.quickstart()
	w.status("gw", v1alpha1.ConditionDegraded, true, "NameConflict")
	if err := w.get("gw", &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("pods would start with a foreign configuration: %v", err)
	}
}

func TestReplicasAndAutoscaling(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) { g.Spec.Replicas = ptr(int32(0)) })
	g := w.status("gw", v1alpha1.ConditionReady, true, "ScaledToZero")
	if g.Status.DesiredReplicas != 0 || *w.deployment("gw").Spec.Replicas != 0 {
		t.Errorf("status: %+v", g.Status)
	}
	replicas := func(want int32) func() error {
		return func() error {
			if n := *w.deployment("gw").Spec.Replicas; n != want {
				return fmt.Errorf("%d replicas", n)
			}
			return nil
		}
	}
	update(w, "gw", g, func(g *v1alpha1.TopologyGateway) {
		g.Spec.Autoscaling = v1alpha1.GatewayAutoscaling{Enabled: true, MinReplicas: 3, MaxReplicas: 6, TargetCPUUtilizationPercentage: 50}
	})
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	w.eventually("the autoscaler exists", func() error { return w.get("gw", hpa) })
	if *hpa.Spec.MinReplicas != 3 || hpa.Spec.MaxReplicas != 6 || *hpa.Spec.Metrics[0].Resource.Target.AverageUtilization != 50 || hpa.Spec.ScaleTargetRef.Name != "gw" {
		t.Errorf("autoscaler: %+v", hpa.Spec)
	}
	w.eventually("zero is left behind", replicas(3))
	update(w, "gw", &appsv1.Deployment{}, func(d *appsv1.Deployment) { d.Spec.Replicas = ptr(int32(5)) }) // what the autoscaler does
	w.available("gw")
	w.eventually("the status follows the autoscaler", func() error {
		if s := w.gateway("gw").Status; s.DesiredReplicas != 5 {
			return fmt.Errorf("%+v", s)
		}
		return nil
	})
	w.converged("gw")
	if err := replicas(5)(); err != nil {
		t.Errorf("the operator fights the autoscaler: %v", err)
	}
	update(w, "gw", g, func(g *v1alpha1.TopologyGateway) { g.Spec.Autoscaling.Enabled, g.Spec.Replicas = false, ptr(int32(1)) })
	w.gone("gw", &autoscalingv2.HorizontalPodAutoscaler{})
	w.eventually("the operator owns the replicas again", replicas(1))
}

func TestMissingGatewayKeysFailClosed(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.GatewayAuth = v1alpha1.GatewayAuth{Enabled: true, APIKeySecretRef: &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "token"}}
		g.Spec.AdminAPI.AuthSecretRef = &v1alpha1.OptionalSecretKeyRef{Name: "admin", Key: "token"}
	})
	g := w.status("gw", v1alpha1.ConditionDegraded, true, "GatewayKeysMissing")
	if c := apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDegraded); !strings.Contains(c.Message, "refused") || !strings.Contains(c.Message, "adminAPI") {
		t.Errorf("message: %s", c.Message)
	}
	if l := w.config("gw", nil); !l.Config.Auth.Required || !l.Config.Admin.AuthRequired || len(l.GatewayKeys) != 0 {
		t.Error("the gateway is open")
	}
	if n := len(w.deployment("gw").Spec.Template.Spec.Volumes[0].Projected.Sources); n != 4 {
		t.Errorf("%d volume sources", n)
	}
	w.secret("keys", "k1")
	w.secret("admin", "k2")
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
}

func TestConfigTooLargeKeepsTheLastGoodOne(t *testing.T) {
	w := newWorld(t)
	w.quickstart()
	hash := w.config("gw", nil).Hash
	for i := range 17 {
		k := testCard(fmt.Sprintf("big-%d", i))
		k.Spec.Content = strings.Repeat("x", 65536)
		w.create(&k)
	}
	w.status("gw", v1alpha1.ConditionDegraded, true, "ConfigTooLarge")
	w.eventually("the status counts every card", func() error { // 16 of them are too many already
		if n := w.gateway("gw").Status.ResolvedCards; n != 17 {
			return fmt.Errorf("%d cards", n)
		}
		return nil
	})
	if n := len(w.config("gw", nil).Config.Cards); n > 15 {
		t.Errorf("%d cards published", n)
	}
	w.delete(ptr(testCard("big-0")))
	w.delete(ptr(testCard("big-1")))
	w.config("gw", func(c *config.GatewayConfig) bool { return len(c.Cards) == 15 })
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
	if w.gateway("gw").Status.ConfigHash == hash {
		t.Error("the hash did not change")
	}
}

// The status of a gateway that cannot publish its configuration says since when, and does not wake the controller for ever.
func TestUnpublishedConfigurationSettles(t *testing.T) {
	for reason, stop := range map[string]func(*world){
		"ConfigTooLarge": func(w *world) {
			for i := range 17 {
				k := testCard(fmt.Sprintf("big-%d", i))
				k.Spec.Content = strings.Repeat("x", 65536)
				w.create(&k)
			}
			w.eventually("every card counts", func() error {
				if n := w.gateway("gw").Status.ResolvedCards; n != 17 {
					return fmt.Errorf("%d cards", n)
				}
				return nil
			})
		},
		"NameConflict": func(w *world) { disown(w, "gw-config", &corev1.ConfigMap{}) },
	} {
		t.Run(reason, func(t *testing.T) {
			w := newWorld(t)
			w.quickstart()
			w.config("gw", nil)
			stop(w)
			w.status("gw", v1alpha1.ConditionDegraded, true, reason)
			w.converged("gw")
			before := w.versions()
			time.Sleep(1100 * time.Millisecond) // transition times hold whole seconds
			if _, err := w.reconciler().Reconcile(w.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: w.ns, Name: "gw"}}); err != nil {
				t.Fatal(err)
			}
			if after := w.versions(); !maps.Equal(before, after) {
				t.Errorf("nothing changed, but something was written:\n%v\n%v", before, after)
			}
		})
	}
}

// Nobody may believe that a tighter policy is active while the pods keep the old one.
func TestUnpublishedPolicyIsNotReportedAsApplied(t *testing.T) {
	for name, tc := range map[string]struct {
		reason string
		stop   func(*world)
	}{
		"too large": {"ConfigTooLarge", func(w *world) {
			for i := range 17 {
				k := testCard(fmt.Sprintf("big-%d", i))
				k.Spec.Content = strings.Repeat("x", 65536)
				w.create(&k)
			}
		}},
		"invalid gateway": {"InvalidSpec", func(w *world) {
			update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Service.AdminPort = g.Spec.Service.Port })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.create(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Spec: v1alpha1.GuardPolicySpec{Art9: v1alpha1.Art9Policy{Block: ptr(false)}}})
			w.quickstart(func(g *v1alpha1.TopologyGateway) { g.Spec.PolicyRef = "p" })
			w.config("gw", func(c *config.GatewayConfig) bool { return !c.Policy.Art9.Block })
			tc.stop(w)
			w.status("gw", v1alpha1.ConditionDegraded, true, tc.reason)
			update(w, "p", &v1alpha1.GuardPolicy{}, func(p *v1alpha1.GuardPolicy) { p.Spec.Art9.Block = ptr(true) })
			w.status("gw", v1alpha1.ConditionPolicySynced, false, "ConfigNotPublished")
			w.status("gw", v1alpha1.ConditionBackendsSynced, false, "ConfigNotPublished")
			if w.config("gw", nil).Config.Policy.Art9.Block {
				t.Error("setup: the policy was published")
			}
		})
	}
}

// Text that was refused stays refused when the policy breaks, when it goes away and when another one that does not exist takes
// its place, over reconciliations and restarts of the operator.
func TestBrokenPolicyKeepsBlocking(t *testing.T) {
	w := newWorld(t)
	w.create(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "strict"}, Spec: v1alpha1.GuardPolicySpec{Art9: v1alpha1.Art9Policy{
		Threshold: ptr(0.3), ExtraRules: []v1alpha1.Art9Rule{{Category: "HEALTH", Term: "code zeta", Weight: 0.6}}}}})
	w.quickstart(func(g *v1alpha1.TopologyGateway) { g.Spec.PolicyRef = "strict" })
	blocked := func(when string) {
		t.Helper()
		for range 3 { // a reconciler that has just started knows nothing
			w.eventually("reconciling", func() error {
				_, err := w.reconciler().Reconcile(w.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: w.ns, Name: "gw"}})
				return err
			})
		}
		p := w.config("gw", nil).Config.Policy
		e, err := guard.NewEngine(p)
		if err != nil {
			t.Fatal(err)
		}
		if !e.Inspect(map[string]any{"messages": []any{map[string]any{"role": "user", "content": "The patient file says code zeta"}}}, guard.EndpointChat).Art9 {
			t.Errorf("%s: Art. 9 text that was refused now leaves: %+v", when, p.Art9)
		}
	}
	w.config("gw", func(c *config.GatewayConfig) bool { return c.Policy.Name == "strict" })
	blocked("valid policy")
	// The schema accepts a term of punctuation, the operator does not.
	update(w, "strict", &v1alpha1.GuardPolicy{}, func(p *v1alpha1.GuardPolicy) {
		p.Spec.Art9.ExtraRules = append(p.Spec.Art9.ExtraRules, v1alpha1.Art9Rule{Category: "HEALTH", Term: "--", Weight: 1})
	})
	g := w.status("gw", v1alpha1.ConditionPolicySynced, false, "PolicyInvalid")
	if c := apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionPolicySynced); !strings.Contains(c.Message, "tightened by the last published policy") {
		t.Errorf("message: %s", c.Message)
	}
	blocked("invalid policy")
	w.delete(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "strict"}})
	w.status("gw", v1alpha1.ConditionPolicySynced, false, "PolicyNotFound")
	blocked("deleted policy")
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.PolicyRef = "renamed" })
	w.status("gw", v1alpha1.ConditionPolicySynced, false, "PolicyNotFound")
	blocked("renamed policy")
	// A policy that can be used decides alone again.
	w.create(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "renamed"}})
	w.config("gw", func(c *config.GatewayConfig) bool { return policyHash(c.Policy) == policyHash(config.DefaultPolicy()) })
	w.status("gw", v1alpha1.ConditionPolicySynced, true, "Synced")
}

// The ConfigMap is not the only memory of the last good policy.
func TestLastPolicyOutlivesTheConfigMap(t *testing.T) {
	w := newWorld(t)
	w.create(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "strict"}, Spec: v1alpha1.GuardPolicySpec{Art9: v1alpha1.Art9Policy{
		Threshold: ptr(0.3), ExtraRules: []v1alpha1.Art9Rule{{Category: "HEALTH", Term: "code zeta", Weight: 0.6}}}}})
	w.quickstart(func(g *v1alpha1.TopologyGateway) { g.Spec.PolicyRef = "strict" })
	w.config("gw", func(c *config.GatewayConfig) bool { return c.Policy.Name == "strict" })
	w.delete(&v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "strict"}})
	w.status("gw", v1alpha1.ConditionPolicySynced, false, "PolicyNotFound")
	want := w.config("gw", nil)
	if p := want.Config.Policy.Art9; p.Threshold != 0.3 || len(p.ExtraRules) != 1 {
		t.Fatalf("setup: %+v", p)
	}
	for how, change := range map[string]func(*corev1.ConfigMap){
		"edited": func(cm *corev1.ConfigMap) {
			update(w, cm.Name, cm, func(cm *corev1.ConfigMap) { cm.Data = map[string]string{configKey: "{}"} })
		},
		"deleted": func(cm *corev1.ConfigMap) { w.delete(cm) },
	} {
		cm := &corev1.ConfigMap{}
		w.mustGet("gw-config", cm)
		change(cm)
		w.eventually(how+" ConfigMap", func() error {
			now := &corev1.ConfigMap{}
			if err := w.get("gw-config", now); err != nil {
				return err
			}
			if h := config.Hash([]byte(now.Data[configKey])); h != want.Hash {
				return fmt.Errorf("not the last good policy: %s", now.Data[configKey])
			}
			return nil
		})
	}
}

// Quotes of Windows-1252 read as Latin-1 are control characters. One of them in one card must not stop every update.
func TestOddCharacterDoesNotFreezeTheConfiguration(t *testing.T) {
	w := newWorld(t)
	k := testCard("pasted")
	k.Spec.Content = "say \u0093hello\u0094"
	w.create(&k)
	w.quickstart()
	w.config("gw", func(c *config.GatewayConfig) bool { return len(c.Cards) == 1 && c.Cards[0].Content == k.Spec.Content })
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
}

func TestReadyNeedsTheService(t *testing.T) {
	w := newWorld(t)
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gw"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "somebody-else"},
		Ports: []corev1.ServicePort{{Port: 8080}}}}
	w.create(foreign)
	w.quickstart()
	w.available("gw")
	w.status("gw", v1alpha1.ConditionDegraded, true, "NameConflict")
	g := w.status("gw", v1alpha1.ConditionReady, false, "ServiceUnavailable")
	if g.Status.Endpoint != "" || g.Status.AdminEndpoint != "" {
		t.Errorf("the status names the Service of somebody else: %s %s", g.Status.Endpoint, g.Status.AdminEndpoint)
	}
	w.delete(foreign)
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Labels = map[string]string{"wake": "up"} }) // objects of others are not watched
	if g = w.status("gw", v1alpha1.ConditionReady, true, "Available"); g.Status.Endpoint == "" || g.Status.AdminEndpoint == "" {
		t.Errorf("no endpoints: %+v", g.Status)
	}
}

func TestStuckRolloutIsReported(t *testing.T) {
	w := newWorld(t)
	w.quickstart()
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Image.Tag = "does-not-exist" })
	w.eventually("what the Deployment controller reports for an image that cannot be pulled", func() error {
		d := w.deployment("gw")
		if !strings.HasSuffix(d.Spec.Template.Spec.Containers[0].Image, ":does-not-exist") {
			return errors.New("old image")
		}
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 3, UpdatedReplicas: 1, ReadyReplicas: 2, AvailableReplicas: 2, UnavailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}}
		return k8s.Status().Update(w.ctx, d)
	})
	w.status("gw", v1alpha1.ConditionDegraded, true, "RolloutStuck")
	w.status("gw", v1alpha1.ConditionReady, true, "Available") // the old pods still serve
	w.event("gw", "RolloutStuck")
	w.available("gw")
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
}

// Tasks hold redacted prompts and the drain sends a key of the gateway: neither may go to a Service that is not its own.
func TestStoreOfSomebodyElseGetsNothing(t *testing.T) {
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "gw-batch-store"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}}}
	for name, tc := range map[string]struct {
		before, after func(*world)
		reason        string
	}{
		"taken from the start": {func(w *world) { w.create(service.DeepCopy()) }, nil, "NameConflict"},
		"taken later":          {nil, func(w *world) { disown(w, "gw-batch-store", &corev1.Service{}) }, "NameConflict"},
		"taken while the configuration is too large": {nil, func(w *world) {
			for i := range 17 {
				k := testCard(fmt.Sprintf("big-%d", i))
				k.Spec.Content = strings.Repeat("x", 65536)
				w.create(&k)
			}
			w.status("gw", v1alpha1.ConditionDegraded, true, "ConfigTooLarge")
			disown(w, "gw-batch-store", &corev1.Service{})
		}, "ConfigTooLarge"},
		"taken together with the configuration": {nil, func(w *world) {
			disown(w, "gw-config", &corev1.ConfigMap{})
			w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "ChildError")
			disown(w, "gw-batch-store", &corev1.Service{})
		}, "NameConflict"},
		// Anybody can take the name before the next try.
		"still free": {func(w *world) { w.full(corev1.ResourceServices, service) }, nil, "ChildError"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.secret("keys", "k1")
			if tc.before != nil {
				tc.before(w)
			}
			w.quickstart(func(g *v1alpha1.TopologyGateway) {
				g.Spec.GatewayAuth = v1alpha1.GatewayAuth{Enabled: true, APIKeySecretRef: &v1alpha1.OptionalSecretKeyRef{Name: "keys", Key: "token"}}
				g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
			})
			if tc.after != nil {
				w.eventually("the drain exists", func() error { return w.get("gw-batch-drain", &batchv1.CronJob{}) })
				tc.after(w)
			}
			w.status("gw", v1alpha1.ConditionDegraded, true, tc.reason)
			w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "ChildError")
			w.gone("gw-batch-drain", &batchv1.CronJob{})
			if err := w.get("gw", &appsv1.Deployment{}); apierrors.IsNotFound(err) {
				return // no pod reads the configuration
			}
			w.config("gw", func(c *config.GatewayConfig) bool {
				return c.Endpoints.Batch.StoreURL == "" && c.Endpoints.Batch.Enabled
			})
		})
	}
}

func TestStoreWaitsForItsOwnVolume(t *testing.T) {
	w := newWorld(t)
	w.full(corev1.ResourcePersistentVolumeClaims, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "probe"}, Spec: corev1.PersistentVolumeClaimSpec{
		AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: quantity("1Gi")}}}})
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
	})
	w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "ChildError")
	if err := w.get("gw-batch-store", &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("the store would start with the volume of whoever takes the name: %v", err)
	}
}

// kubernetes.io/pvc-protection keeps a deleted claim while a pod uses it.
func TestDeletedStoreVolumeRecovers(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true}}
	})
	w.available("gw-batch-store")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, true, "Available")
	pvc := &corev1.PersistentVolumeClaim{}
	w.mustGet("gw-batch-store", pvc)
	old := pvc.UID
	w.delete(pvc)
	w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "Terminating")
	w.gone("gw-batch-store", &appsv1.Deployment{})
	// No pod is left, so the control plane lets go of the claim.
	update(w, "gw-batch-store", pvc, func(o *corev1.PersistentVolumeClaim) { o.Finalizers = nil })
	w.eventually("a new store on a new volume", func() error {
		if err := w.get("gw-batch-store", pvc); err != nil || pvc.UID == old {
			return fmt.Errorf("claim: %v", err)
		}
		return w.get("gw-batch-store", &appsv1.Deployment{})
	})
}

func TestInvalidSpecKeepsTheLastGoodState(t *testing.T) {
	w := newWorld(t)
	w.quickstart()
	hash := w.config("gw", nil).Hash
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Service.AdminPort = g.Spec.Service.Port })
	w.status("gw", v1alpha1.ConditionReady, false, "InvalidSpec")
	g := w.status("gw", v1alpha1.ConditionDegraded, true, "InvalidSpec")
	if g.Status.ConfigHash != hash {
		t.Error("the configuration changed")
	}
	svc := &corev1.Service{}
	w.mustGet("gw", svc)
	if len(svc.Spec.Ports) != 2 || svc.Spec.Ports[1].Port != 9090 {
		t.Errorf("ports: %+v", svc.Spec.Ports)
	}
}

func TestSelectorsAndUsers(t *testing.T) {
	w := newWorld(t)
	x, y, k := testDomain("x", "l"), testDomain("y", ""), testCard("x")
	w.create(&x, &y, &k)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.DomainSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}
		g.Spec.FactualCardSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}}
	})
	w.config("gw", func(c *config.GatewayConfig) bool {
		return len(c.Domains) == 1 && len(c.Cards) == 1 && c.Domains[0].LoRA == ""
	})
	w.status("gw", v1alpha1.ConditionDegraded, true, "LoRAUnavailable")
	w.create(testLoRA("l", "main"))
	w.config("gw", func(c *config.GatewayConfig) bool { return len(c.LoRAs) == 1 && c.Domains[0].LoRA == "l" })
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
	// Labels that stop matching take the object out: the event is mapped with the old labels too.
	update(w, "x", &v1alpha1.FactualCard{}, func(o *v1alpha1.FactualCard) { o.Labels = nil })
	w.config("gw", func(c *config.GatewayConfig) bool { return len(c.Cards) == 0 })
	update(w, "y", &v1alpha1.Domain{}, func(o *v1alpha1.Domain) { o.Labels["team"] = "x" })
	w.config("gw", func(c *config.GatewayConfig) bool { return len(c.Domains) == 2 })

	reqs := func(o client.Object, f func(mapper, client.Object) int) int {
		o.SetNamespace(w.ns)
		return f(mapper{mgr.GetClient()}, o)
	}
	if n := reqs(testLoRA("unused", "main"), func(m mapper, o client.Object) int { return len(m.loraToGateways(w.ctx, o)) }); n != 0 {
		t.Errorf("an unused adapter wakes %d gateways", n)
	}
	if n := reqs(ptr(testDomain("z", "")), func(m mapper, o client.Object) int { return len(m.domainToGateways(w.ctx, o)) }); n != 0 {
		t.Errorf("a domain that is not selected wakes %d gateways", n)
	}
	if n := reqs(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}, func(m mapper, o client.Object) int { return len(m.secretToGateways(w.ctx, o)) }); n != 0 {
		t.Errorf("an unrelated Secret wakes %d gateways", n)
	}
	if n := reqs(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "main-token"}}, func(m mapper, o client.Object) int { return len(m.secretToGateways(w.ctx, o)) }); n != 1 {
		t.Errorf("the token wakes %d gateways", n)
	}
}

func TestStatusOfTheOtherKinds(t *testing.T) {
	w := newWorld(t)
	k, d := testCard("k"), testDomain("d", "l")
	k.Spec.Content = "12345678"
	blank := testCard("blank")
	blank.Spec.Content = "  "
	p := &v1alpha1.GuardPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p"}}
	l := testLoRA("l", "main")
	w.create(&k, &blank, &d, p, l)
	check := func(name string, o client.Object, conditions func() []metav1.Condition, kind string, want bool, reason string) {
		t.Helper()
		w.eventually(fmt.Sprintf("%T %s: %s=%v", o, name, kind, want), func() error {
			w.mustGet(name, o)
			return hasCondition(conditions(), o.GetGeneration(), kind, want, reason)
		})
	}
	cards, domains, loras, policies := func() []metav1.Condition { return k.Status.Conditions }, func() []metav1.Condition { return d.Status.Conditions },
		func() []metav1.Condition { return l.Status.Conditions }, func() []metav1.Condition { return p.Status.Conditions }
	check("k", &k, cards, v1alpha1.ConditionValid, true, "Valid")
	check("k", &k, cards, v1alpha1.ConditionReady, true, "Accepted")
	if k.Status.EstimatedTokens != 2 || len(k.Status.ContentHash) != 64 || k.Status.ObservedGeneration != k.Generation {
		t.Errorf("card: %+v", k.Status)
	}
	check("blank", &blank, func() []metav1.Condition { return blank.Status.Conditions }, v1alpha1.ConditionValid, false, "InvalidSpec")
	check("p", p, policies, v1alpha1.ConditionReady, true, "Accepted")
	hash := p.Status.PolicyHash
	if hash != policyHash(config.DefaultPolicy()) {
		t.Errorf("policyHash = %q", hash)
	}
	update(w, "p", p, func(p *v1alpha1.GuardPolicy) { p.Spec.Art9.Threshold = ptr(0.1) })
	w.eventually("the policy hash follows", func() error {
		w.mustGet("p", p)
		if p.Status.PolicyHash == hash {
			return errors.New("same hash")
		}
		return nil
	})

	check("l", l, loras, v1alpha1.ConditionBackendResolved, false, "BackendNotFound")
	check("d", &d, domains, v1alpha1.ConditionLoRAResolved, true, "Resolved")
	w.create(testBackend("main"))
	check("l", l, loras, v1alpha1.ConditionReady, true, "Accepted")
	update(w, "l", l, func(l *v1alpha1.LoRAAdapter) { l.Spec.Enabled = ptr(false) })
	check("l", l, loras, v1alpha1.ConditionReady, false, "Disabled")
	check("d", &d, domains, v1alpha1.ConditionLoRAResolved, false, "LoRADisabled")
	check("d", &d, domains, v1alpha1.ConditionReady, false, "ReferenceNotResolved")
	w.delete(testLoRA("l", ""))
	check("d", &d, domains, v1alpha1.ConditionLoRAResolved, false, "LoRANotFound")
}

func TestServiceMonitor(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) { g.Spec.Metrics.ServiceMonitor = true })
	// The client remembers a kind for ever: with -count=2 the CRD is only missing the first time.
	if _, err := mgr.GetRESTMapper().RESTMapping(serviceMonitorGVK.GroupKind()); err != nil {
		w.event("gw", "ServiceMonitorUnavailable")
		w.status("gw", v1alpha1.ConditionDegraded, false, "")
	}
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "servicemonitors.monitoring.coreos.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: serviceMonitorGVK.Group, Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "servicemonitors", Singular: "servicemonitor", Kind: serviceMonitorGVK.Kind, ListKind: "ServiceMonitorList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr(true)}}}}}}
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: raw}
	u.SetGroupVersionKind(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"))
	unstructured.RemoveNestedField(u.Object, "status")
	if err := k8s.Create(w.ctx, u); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.ctx = context.Background() // the one of the test is over
		if err := k8s.Delete(w.ctx, u); err != nil {
			t.Fatal(err)
		}
		w.eventually("the CRD is gone", func() error {
			if err := k8s.Get(w.ctx, client.ObjectKeyFromObject(u), u); !apierrors.IsNotFound(err) {
				return fmt.Errorf("still there: %v", err)
			}
			return nil
		})
	})
	sm := newServiceMonitor("gw")
	w.eventually("the ServiceMonitor exists", func() error {
		if _, err := w.reconciler().Reconcile(w.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: w.ns, Name: "gw"}}); err != nil {
			return err
		}
		return w.get("gw", sm)
	})
	if eps, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints"); len(eps) != 1 {
		t.Errorf("endpoints: %v", eps)
	}
	version := sm.GetResourceVersion()
	w.converged("gw")
	w.mustGet("gw", sm)
	if sm.GetResourceVersion() != version {
		t.Error("the ServiceMonitor is written again and again")
	}
	update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Metrics.ServiceMonitor = false })
	w.gone("gw", newServiceMonitor("gw"))
}

// brokenReader fails every read of a Secret.
type brokenReader struct {
	client.Reader
	err error
}

func (r brokenReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func TestUnreadableSecretsChangeNothing(t *testing.T) {
	w := newWorld(t)
	w.quickstart()
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	w.converged("gw")
	before := w.versions()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: w.ns, Name: "gw"}}
	r := w.reconciler()
	for _, err := range []error{errors.New("connection refused"), apierrors.NewServiceUnavailable("overloaded")} {
		r.Live = brokenReader{err: err}
		if _, got := r.Reconcile(w.ctx, req); !errors.Is(got, err) {
			t.Errorf("error = %v, want %v", got, err)
		}
	}
	if after := w.versions(); !maps.Equal(before, after) {
		t.Errorf("an outage of the API server changed something:\n%v\n%v", before, after)
	}
	r.Live = brokenReader{err: apierrors.NewForbidden(corev1.Resource("secrets"), "main-token", errors.New("no"))}
	if _, err := r.Reconcile(w.ctx, req); !apierrors.IsForbidden(err) {
		t.Errorf("error = %v", err)
	}
	w.event("gw", "ReadError")
	for name, v := range w.versions() {
		if before[name] != v && !strings.HasPrefix(name, "TopologyGateway/") {
			t.Errorf("%s changed", name)
		}
	}
}

func TestOneBrokenChildDoesNotStopTheOthers(t *testing.T) {
	w := newWorld(t)
	w.quickstart(func(g *v1alpha1.TopologyGateway) {
		g.Spec.Endpoints.Batch = v1alpha1.BatchEndpoints{Enabled: true, Offpeak: v1alpha1.OffpeakBatch{Enabled: true, Schedule: "99 99 * * *"}}
	})
	g := w.status("gw", v1alpha1.ConditionDegraded, true, "ChildError")
	if c := apimeta.FindStatusCondition(g.Status.Conditions, v1alpha1.ConditionDegraded); !strings.Contains(c.Message, "CronJob") {
		t.Errorf("message: %s", c.Message)
	}
	w.available("gw")
	w.status("gw", v1alpha1.ConditionReady, true, "Available")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, false, "ChildError")
	update(w, "gw", g, func(g *v1alpha1.TopologyGateway) { g.Spec.Endpoints.Batch.Offpeak.Schedule = "@daily" })
	w.available("gw-batch-store")
	w.status("gw", v1alpha1.ConditionDegraded, false, "")
	w.status("gw", v1alpha1.ConditionBatchStoreReady, true, "Available")

	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range families {
		seen[f.GetName()] = true
	}
	for _, name := range []string{"topology_operator_reconcile_total", "topology_operator_gateways_ready", "topology_operator_config_updates_total", "topology_operator_secret_rollouts_total"} {
		if !seen[name] {
			t.Errorf("metric %s is missing", name)
		}
	}
}
