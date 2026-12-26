package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	"github.com/go-logr/logr"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

const (
	envtestAssets = "../../bin/envtest/k8s/1.38.0-linux-amd64"
	token         = "tok-5e0c2f7a-do-not-leak"
	waitFor       = 15 * time.Second
)

// k8s is the client of a cluster administrator, nil when no control plane can run. mgr runs as a user that only has the
// permissions of config/rbac/role.yaml, so every test also proves that they are enough.
var (
	k8s client.Client
	mgr ctrl.Manager
)

func TestMain(m *testing.M) { os.Exit(runSuite(m)) }

func runSuite(m *testing.M) int {
	log.SetLogger(logr.Discard())
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets, _ = filepath.Abs(envtestAssets)
	}
	if _, err := os.Stat(filepath.Join(assets, "kube-apiserver")); err != nil {
		fmt.Fprintln(os.Stderr, "no control plane binaries: the envtest suite is skipped")
		return m.Run()
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "envtest:", err)
		return 1
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets, CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	defer func() { _ = env.Stop() }()
	cfg, err := env.Start()
	if err != nil {
		return fail(err)
	}
	if k8s, err = client.New(cfg, client.Options{Scheme: NewScheme()}); err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := grantRole(ctx); err != nil {
		cancel()
		return fail(err)
	}
	user, err := env.AddUser(envtest.User{Name: "operator", Groups: []string{"system:authenticated"}}, cfg)
	if err != nil {
		cancel()
		return fail(err)
	}
	mgr, err = ctrl.NewManager(user.Config(), ctrl.Options{Scheme: NewScheme(), Cache: CacheOptions(nil), Client: ClientOptions(),
		Metrics: metricsserver.Options{BindAddress: "0"}})
	if err == nil {
		err = Setup(mgr, Options{})
	}
	if err != nil {
		cancel()
		return fail(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	code := m.Run()
	cancel()
	if err := <-done; err != nil {
		return fail(err)
	}
	return code
}

func grantRole(ctx context.Context) error {
	raw, err := os.ReadFile("../../config/rbac/role.yaml")
	if err != nil {
		return err
	}
	role := &rbacv1.ClusterRole{}
	if err := yaml.UnmarshalStrict(raw, role); err != nil {
		return err
	}
	if err := k8s.Create(ctx, role); err != nil {
		return err
	}
	return k8s.Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "operator"},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "operator"}}})
}

// world is one test: a namespace and helpers that fail the test.
type world struct {
	*testing.T
	ctx context.Context
	ns  string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	if k8s == nil {
		t.Skip("no control plane binaries")
	}
	t.Parallel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-"}}
	if err := k8s.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	return &world{t, t.Context(), ns.Name}
}

func (w *world) create(objs ...client.Object) {
	w.Helper()
	for _, o := range objs {
		o.SetNamespace(w.ns)
		if err := k8s.Create(w.ctx, o); err != nil {
			w.Fatalf("creating %T %s: %v", o, o.GetName(), err)
		}
	}
}

func (w *world) get(name string, o client.Object) error {
	return k8s.Get(w.ctx, types.NamespacedName{Namespace: w.ns, Name: name}, o)
}

func (w *world) mustGet(name string, o client.Object) {
	w.Helper()
	if err := w.get(name, o); err != nil {
		w.Fatalf("reading %T %s: %v", o, name, err)
	}
}

func (w *world) delete(o client.Object) {
	w.Helper()
	o.SetNamespace(w.ns)
	if err := k8s.Delete(w.ctx, o); err != nil {
		w.Fatal(err)
	}
}

// eventually polls until check returns nil.
func (w *world) eventually(what string, check func() error) {
	w.Helper()
	deadline := time.Now().Add(waitFor)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			w.Fatalf("%s: %v", what, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// update changes an object, retrying conflicts.
func update[T client.Object](w *world, name string, o T, change func(T)) {
	w.Helper()
	w.eventually("updating "+name, func() error {
		if err := w.get(name, o); err != nil {
			return err
		}
		change(o)
		err := k8s.Update(w.ctx, o)
		if err != nil && !apierrors.IsConflict(err) {
			w.Fatalf("updating %s: %v", name, err)
		}
		return err
	})
}

// gone waits until an object no longer exists or is being deleted (no controller removes the protection of claims here).
func (w *world) gone(name string, o client.Object) {
	w.Helper()
	w.eventually(fmt.Sprintf("%T %s is deleted", o, name), func() error {
		err := w.get(name, o)
		if apierrors.IsNotFound(err) || (err == nil && o.GetDeletionTimestamp() != nil) {
			return nil
		}
		return fmt.Errorf("still there: %v", err)
	})
}

func (w *world) secret(name, value string) {
	w.Helper()
	w.create(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, StringData: map[string]string{"token": value}})
}

func (w *world) gateway(name string) *v1alpha1.TopologyGateway {
	w.Helper()
	g := &v1alpha1.TopologyGateway{}
	w.mustGet(name, g)
	return g
}

// status waits until a condition of a gateway has a status and a reason, for the current generation, and returns the gateway.
func (w *world) status(gateway, condition string, want bool, reason string) *v1alpha1.TopologyGateway {
	w.Helper()
	g := &v1alpha1.TopologyGateway{}
	w.eventually(fmt.Sprintf("%s=%v (%s)", condition, want, reason), func() error {
		if err := w.get(gateway, g); err != nil {
			return err
		}
		return hasCondition(g.Status.Conditions, g.Generation, condition, want, reason)
	})
	return g
}

func hasCondition(l []metav1.Condition, generation int64, condition string, want bool, reason string) error {
	c := apimeta.FindStatusCondition(l, condition)
	if c == nil || c.ObservedGeneration != generation || (c.Status == metav1.ConditionTrue) != want || (reason != "" && c.Reason != reason) {
		return fmt.Errorf("conditions: %+v", l)
	}
	return nil
}

// available plays the Deployment controller, which envtest does not run.
func (w *world) available(name string) {
	w.Helper()
	w.eventually("patching the status of "+name, func() error {
		d := &appsv1.Deployment{}
		if err := w.get(name, d); err != nil {
			return err
		}
		n := *d.Spec.Replicas
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n}
		return k8s.Status().Update(w.ctx, d)
	})
}

// config waits for a published configuration that satisfies check. It must be the one the status names.
func (w *world) config(gateway string, check func(*config.GatewayConfig) bool) *config.Loaded {
	w.Helper()
	var l *config.Loaded
	w.eventually("the configuration", func() error {
		cm, g := &corev1.ConfigMap{}, w.gateway(gateway)
		if err := w.get(namesFor(gateway).Config, cm); err != nil {
			return err
		}
		var err error
		if l, err = config.LoadBytes([]byte(cm.Data[configKey]), ""); err != nil {
			w.Fatalf("the data plane refuses the configuration: %v", err)
		}
		if g.Status.ConfigHash != l.Hash || cm.Annotations[annotationConfigHash] != l.Hash {
			return fmt.Errorf("hash of the status %s, of the annotation %s, of the content %s", g.Status.ConfigHash, cm.Annotations[annotationConfigHash], l.Hash)
		}
		if check != nil && !check(l.Config) {
			return fmt.Errorf("not yet: %s", cm.Data[configKey])
		}
		return nil
	})
	return l
}

func (w *world) deployment(name string) *appsv1.Deployment {
	w.Helper()
	d := &appsv1.Deployment{}
	w.mustGet(name, d)
	return d
}

func (w *world) events(gateway string) []eventsv1.Event {
	w.Helper()
	var l eventsv1.EventList
	if err := k8s.List(w.ctx, &l, client.InNamespace(w.ns)); err != nil {
		w.Fatal(err)
	}
	var out []eventsv1.Event
	for _, e := range l.Items {
		if e.Regarding.Name == gateway && e.Regarding.Kind == "TopologyGateway" {
			out = append(out, e)
		}
	}
	return out
}

func (w *world) event(gateway, reason string) {
	w.Helper()
	w.eventually("event "+reason, func() error {
		var seen []string
		for _, e := range w.events(gateway) {
			if e.Reason == reason {
				return nil
			}
			seen = append(seen, e.Reason)
		}
		return fmt.Errorf("events: %v", seen)
	})
}

// noLeak fails when a secret value shows up in anything but a Secret.
func (w *world) noLeak(values ...string) {
	w.Helper()
	w.scan(func(kind string, raw string) {
		for _, v := range values {
			for _, x := range []string{v, base64.StdEncoding.EncodeToString([]byte(v)), config.Hash([]byte(v))} {
				if strings.Contains(raw, x) {
					w.Errorf("a secret leaks in a %s", kind)
				}
			}
		}
	})
}

func (w *world) scan(see func(kind, raw string)) {
	w.Helper()
	lists := map[string]client.ObjectList{"TopologyGateway": &v1alpha1.TopologyGatewayList{}, "InferenceBackend": &v1alpha1.InferenceBackendList{}, "Event": &eventsv1.EventList{}}
	for _, o := range ownedKinds() {
		gvk, err := k8s.GroupVersionKindFor(o)
		if err != nil {
			w.Fatal(err)
		}
		l, err := k8s.Scheme().New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err != nil {
			w.Fatal(err)
		}
		lists[gvk.Kind] = l.(client.ObjectList)
	}
	for kind, l := range lists {
		if err := k8s.List(w.ctx, l, client.InNamespace(w.ns)); err != nil {
			w.Fatal(err)
		}
		raw, err := json.Marshal(l)
		if err != nil {
			w.Fatal(err)
		}
		see(kind, string(raw))
	}
}

// versions maps every child and custom resource of the namespace to its resourceVersion.
func (w *world) versions() map[string]string {
	w.Helper()
	out := map[string]string{}
	w.scan(func(kind, raw string) {
		if kind == "Event" {
			return
		}
		var l struct {
			Items []struct{ Metadata metav1.ObjectMeta }
		}
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			w.Fatal(err)
		}
		for _, i := range l.Items {
			out[kind+"/"+i.Metadata.Name] = i.Metadata.ResourceVersion
		}
	})
	return out
}

// reconciler is a second instance next to the one of the manager, for forced runs.
func (w *world) reconciler() *TopologyGatewayReconciler {
	return &TopologyGatewayReconciler{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Events: mgr.GetEventRecorder(managedBy)}
}

func (w *world) quickstart(mutate ...func(*v1alpha1.TopologyGateway)) {
	w.Helper()
	b, g := testBackend("main"), testGateway("main")
	w.secret("main-token", token)
	for _, m := range mutate {
		m(g)
	}
	w.create(b)
	// The operator can see the gateway first and change the Deployment once more, after available has played its controller.
	w.eventually("the operator sees the backend", func() error {
		return mgr.GetClient().Get(w.ctx, client.ObjectKeyFromObject(b), &v1alpha1.InferenceBackend{})
	})
	w.create(g)
}
