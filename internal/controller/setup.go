// Package controller is the control plane: it resolves the custom resources of a namespace into one gateway.yaml per
// TopologyGateway and runs the stateless data plane that reads it.
package controller

import (
	"context"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
)

// Field indexes of the cache.
const (
	indexSecret  = "secretRefs"
	indexToken   = "prometheusTokenRef"
	indexBackend = "backendRefs"
	indexPolicy  = "policyRef"
	indexLoRA    = "loraRefs"
)

// Options of Setup.
type Options struct {
	// DefaultGatewayImage replaces the image of the gateways that do not choose one.
	DefaultGatewayImage string
	// Workers per controller. Defaults to 4.
	Workers int
}

// NewScheme returns a scheme with every type the operator handles.
func NewScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(v1alpha1.AddToScheme(s))
	return s
}

// CacheOptions restricts the cache to the given namespaces (none = all) and, for the kinds the operator creates, to its own
// objects. Secrets are cached as metadata only.
func CacheOptions(namespaces []string) cache.Options {
	o := cache.Options{DefaultTransform: cache.TransformStripManagedFields(), ByObject: map[client.Object]cache.ByObject{}}
	own := cache.ByObject{Label: labels.SelectorFromSet(labels.Set{labelManagedBy: managedBy})}
	for _, x := range ownedKinds() {
		o.ByObject[x] = own
	}
	if len(namespaces) > 0 {
		o.DefaultNamespaces = map[string]cache.Config{}
		for _, n := range namespaces {
			o.DefaultNamespaces[n] = cache.Config{}
		}
	}
	return o
}

// ClientOptions keeps Secrets out of the cache even when code reads them through the default client by mistake.
func ClientOptions() client.Options {
	return client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}}
}

func ownedKinds() []client.Object {
	return []client.Object{&corev1.ServiceAccount{}, &corev1.ConfigMap{}, &corev1.Service{}, &corev1.PersistentVolumeClaim{}, &appsv1.Deployment{},
		&policyv1.PodDisruptionBudget{}, &autoscalingv2.HorizontalPodAutoscaler{}, &networkingv1.NetworkPolicy{}, &batchv1.CronJob{}}
}

// Setup registers the indexes and every controller.
func Setup(mgr ctrl.Manager, o Options) error {
	ctx, fi, c := context.Background(), mgr.GetFieldIndexer(), mgr.GetClient()
	for _, x := range []struct {
		obj   client.Object
		field string
		get   client.IndexerFunc
	}{
		{&v1alpha1.InferenceBackend{}, indexSecret, func(o client.Object) []string {
			if r := tokenRef(o.(*v1alpha1.InferenceBackend)); r != nil {
				return []string{r.Name}
			}
			return nil
		}},
		{&v1alpha1.LoRAAdapter{}, indexBackend, func(o client.Object) []string { return []string{o.(*v1alpha1.LoRAAdapter).Spec.BackendRef} }},
		{&v1alpha1.Domain{}, indexLoRA, func(o client.Object) []string { return loraRefs(o.(*v1alpha1.Domain)) }},
		{&v1alpha1.TopologyGateway{}, indexBackend, func(o client.Object) (l []string) {
			for _, b := range o.(*v1alpha1.TopologyGateway).Spec.Backends {
				l = append(l, b.Name)
			}
			return l
		}},
		{&v1alpha1.TopologyGateway{}, indexPolicy, func(o client.Object) []string { return []string{o.(*v1alpha1.TopologyGateway).Spec.PolicyRef} }},
		{&v1alpha1.TopologyGateway{}, indexSecret, func(o client.Object) (l []string) {
			s := &o.(*v1alpha1.TopologyGateway).Spec
			for _, r := range []*v1alpha1.OptionalSecretKeyRef{s.GatewayAuth.APIKeySecretRef, s.AdminAPI.AuthSecretRef} {
				if r.IsSet() {
					l = append(l, r.Name)
				}
			}
			return l
		}},
		// Apart from the other Secrets of a gateway: this one never reaches the pods, so its change must not reconcile them.
		{&v1alpha1.TopologyGateway{}, indexToken, func(o client.Object) []string {
			if b := o.(*v1alpha1.TopologyGateway).Spec.Budgets; b != nil && b.AuthSecretRef.IsSet() {
				return []string{b.AuthSecretRef.Name}
			}
			return nil
		}},
	} {
		if err := fi.IndexField(ctx, x.obj, x.field, x.get); err != nil {
			return err
		}
	}

	if o.Workers <= 0 {
		o.Workers = 4
	}
	opts := controller.Options{MaxConcurrentReconciles: o.Workers}
	m := mapper{c}
	// The objects a controller is For have no predicate on purpose: seeing its own status writes come back is what heals a
	// status computed from a cache that was behind.
	specOnly := builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}))
	to := handler.EnqueueRequestsFromMapFunc
	r := &TopologyGatewayReconciler{Client: c, Live: mgr.GetAPIReader(), Events: mgr.GetEventRecorder(managedBy), DefaultImage: o.DefaultGatewayImage,
		budgets: &budgetStore{}}
	budgets := newBudgetReconciler(r)
	if err := ctrl.NewControllerManagedBy(mgr).Named("budget").For(&v1alpha1.TopologyGateway{}, specOnly).
		Watches(&v1alpha1.TeamPolicy{}, to(m.teamToGateways), specOnly).
		WatchesMetadata(&corev1.Secret{}, to(m.tokenToGateways)).
		WithOptions(controller.Options{MaxConcurrentReconciles: budgetWorkers}).Complete(counted("budget", budgets)); err != nil {
		return err
	}
	for _, b := range []struct {
		name string
		r    reconcile.Reconciler
		b    *builder.Builder
	}{
		{"inferencebackend", newBackendReconciler(c, mgr.GetAPIReader()), ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.InferenceBackend{}).
			WatchesMetadata(&corev1.Secret{}, to(m.secretToBackends))},
		{"loraadapter", newLoRAReconciler(c), ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.LoRAAdapter{}).
			Watches(&v1alpha1.InferenceBackend{}, to(m.backendToLoRAs), specOnly)},
		{"domain", newDomainReconciler(c), ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.Domain{}).
			Watches(&v1alpha1.LoRAAdapter{}, to(m.loraToDomains), specOnly)},
		{"factualcard", newCardReconciler(c), ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.FactualCard{})},
		{"guardpolicy", newPolicyReconciler(c), ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.GuardPolicy{})},
		{"teampolicy", newTeamReconciler(c, r.budgets), ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.TeamPolicy{}).
			Watches(&v1alpha1.TopologyGateway{}, to(m.gatewayToTeams), specOnly).
			WatchesRawSource(source.Channel(budgets.teams, &handler.EnqueueRequestForObject{}))},
	} {
		if err := b.b.Named(b.name).WithOptions(opts).Complete(counted(b.name, b.r)); err != nil {
			return err
		}
	}

	b := ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.TopologyGateway{}).
		Watches(&v1alpha1.InferenceBackend{}, to(m.backendToGateways), specOnly).
		Watches(&v1alpha1.GuardPolicy{}, to(m.policyToGateways), specOnly).
		Watches(&v1alpha1.Domain{}, to(m.domainToGateways), specOnly).
		Watches(&v1alpha1.FactualCard{}, to(m.cardToGateways), specOnly).
		Watches(&v1alpha1.LoRAAdapter{}, to(m.loraToGateways), specOnly).
		Watches(&v1alpha1.TeamPolicy{}, to(m.teamToGateways), specOnly).
		WatchesRawSource(source.Channel(budgets.gateways, &handler.EnqueueRequestForObject{})).
		WatchesMetadata(&corev1.Secret{}, to(m.secretToGateways))
	for _, x := range ownedKinds() {
		if _, ok := x.(*autoscalingv2.HorizontalPodAutoscaler); ok { // its status changes every few seconds
			b = b.Owns(x, builder.WithPredicates(predicate.Funcs{UpdateFunc: autoscalerChanged}))
			continue
		}
		b = b.Owns(x)
	}
	return b.Named("topologygateway").WithOptions(opts).Complete(counted("topologygateway", r))
}

func autoscalerChanged(e event.UpdateEvent) bool {
	a, ok1 := e.ObjectOld.(*autoscalingv2.HorizontalPodAutoscaler)
	b, ok2 := e.ObjectNew.(*autoscalingv2.HorizontalPodAutoscaler)
	return !ok1 || !ok2 || !equality.Semantic.DeepEqual(a.Spec, b.Spec) || !equality.Semantic.DeepEqual(a.Labels, b.Labels) ||
		!equality.Semantic.DeepEqual(a.OwnerReferences, b.OwnerReferences)
}

// loraRefs lists the adapters of a domain and its subdomains, once each.
func loraRefs(d *v1alpha1.Domain) (l []string) {
	add := func(name string) {
		if name != "" && !slices.Contains(l, name) {
			l = append(l, name)
		}
	}
	add(d.Spec.LoRAAdapterRef)
	for _, s := range d.Spec.Subdomains {
		add(s.LoRAAdapterRef)
	}
	return l
}

// mapper finds the objects that use a changed one. Updates are mapped twice, with the old and with the new labels.
type mapper struct{ client.Client }

func requests(set map[types.NamespacedName]struct{}) []reconcile.Request {
	l := make([]reconcile.Request, 0, len(set))
	for k := range set {
		l = append(l, reconcile.Request{NamespacedName: k})
	}
	return l
}

// list returns the objects of a namespace, optionally those whose index holds a value. The cache cannot fail once it is synced,
// and controllers only start then.
func (m mapper) list(ctx context.Context, l client.ObjectList, namespace string, index ...string) {
	opts := []client.ListOption{client.InNamespace(namespace), client.UnsafeDisableDeepCopy}
	if len(index) == 2 {
		opts = append(opts, client.MatchingFields{index[0]: index[1]})
	}
	if err := m.List(ctx, l, opts...); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing the users of a changed object")
	}
}

func (m mapper) gateways(ctx context.Context, set map[types.NamespacedName]struct{}, namespace string, keep func(*v1alpha1.TopologyGateway) bool, index ...string) {
	var l v1alpha1.TopologyGatewayList
	m.list(ctx, &l, namespace, index...)
	for i := range l.Items {
		if keep == nil || keep(&l.Items[i]) {
			set[client.ObjectKeyFromObject(&l.Items[i])] = struct{}{}
		}
	}
}

func (m mapper) secretToBackends(ctx context.Context, o client.Object) []reconcile.Request {
	var l v1alpha1.InferenceBackendList
	m.list(ctx, &l, o.GetNamespace(), indexSecret, o.GetName())
	set := map[types.NamespacedName]struct{}{}
	for i := range l.Items {
		set[client.ObjectKeyFromObject(&l.Items[i])] = struct{}{}
	}
	return requests(set)
}

func (m mapper) backendToLoRAs(ctx context.Context, o client.Object) []reconcile.Request {
	var l v1alpha1.LoRAAdapterList
	m.list(ctx, &l, o.GetNamespace(), indexBackend, o.GetName())
	set := map[types.NamespacedName]struct{}{}
	for i := range l.Items {
		set[client.ObjectKeyFromObject(&l.Items[i])] = struct{}{}
	}
	return requests(set)
}

func (m mapper) loraToDomains(ctx context.Context, o client.Object) []reconcile.Request {
	var l v1alpha1.DomainList
	m.list(ctx, &l, o.GetNamespace(), indexLoRA, o.GetName())
	set := map[types.NamespacedName]struct{}{}
	for i := range l.Items {
		set[client.ObjectKeyFromObject(&l.Items[i])] = struct{}{}
	}
	return requests(set)
}

func (m mapper) secretToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), nil, indexSecret, o.GetName())
	for _, b := range m.secretToBackends(ctx, o) {
		m.gateways(ctx, set, b.Namespace, nil, indexBackend, b.Name)
	}
	return requests(set)
}

func (m mapper) backendToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), nil, indexBackend, o.GetName())
	return requests(set)
}

func (m mapper) policyToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), nil, indexPolicy, o.GetName())
	return requests(set)
}

func (m mapper) domainToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), func(g *v1alpha1.TopologyGateway) bool { return selects(g.Spec.DomainSelector, o.GetLabels()) })
	return requests(set)
}

func (m mapper) cardToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), func(g *v1alpha1.TopologyGateway) bool { return selects(g.Spec.FactualCardSelector, o.GetLabels()) })
	return requests(set)
}

// loraToGateways: a gateway uses an adapter when its loraSelector picks it or when one of its domains names it.
func (m mapper) loraToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	var domains v1alpha1.DomainList
	m.list(ctx, &domains, o.GetNamespace(), indexLoRA, o.GetName())
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), func(g *v1alpha1.TopologyGateway) bool {
		return (g.Spec.LoRASelector != nil && selects(g.Spec.LoRASelector, o.GetLabels())) ||
			slices.ContainsFunc(domains.Items, func(d v1alpha1.Domain) bool { return selects(g.Spec.DomainSelector, d.Labels) })
	})
	return requests(set)
}

func (m mapper) teamToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), func(g *v1alpha1.TopologyGateway) bool { return selects(g.Spec.TeamPolicySelector, o.GetLabels()) })
	return requests(set)
}

func (m mapper) tokenToGateways(ctx context.Context, o client.Object) []reconcile.Request {
	set := map[types.NamespacedName]struct{}{}
	m.gateways(ctx, set, o.GetNamespace(), nil, indexToken, o.GetName())
	return requests(set)
}

// gatewayToTeams returns every policy of the namespace: the selector of a gateway that is gone or changed is not known.
func (m mapper) gatewayToTeams(ctx context.Context, o client.Object) []reconcile.Request {
	var l v1alpha1.TeamPolicyList
	m.list(ctx, &l, o.GetNamespace())
	set := map[types.NamespacedName]struct{}{}
	for i := range l.Items {
		set[client.ObjectKeyFromObject(&l.Items[i])] = struct{}{}
	}
	return requests(set)
}
