package controller

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

const (
	// maxConfigBytes is the most data the API server accepts in a ConfigMap.
	maxConfigBytes = 1 << 20

	retryConflict    = 500 * time.Millisecond // somebody else wrote first, or the cache is behind
	retryTerminating = 5 * time.Second
	retryNotOwned    = time.Minute      // objects of others are not watched
	retryMissingCRD  = 10 * time.Minute // neither are CRDs
)

// TopologyGatewayReconciler renders the configuration of a gateway and keeps its Deployment, Service and the rest of its
// objects in the desired state. The data plane reloads the configuration by itself: only a change of a Secret or of the shape
// of the pods rolls them.
type TopologyGatewayReconciler struct {
	client.Client
	// Live reads from the API server. Secrets are only ever read through it.
	Live   client.Reader
	Events events.EventRecorder
	// DefaultImage replaces the image of the gateways that do not choose one. Optional.
	DefaultImage string

	ready readySet
	// noCRD remembers the gateways that were told that the ServiceMonitor CRD is missing.
	noCRD sync.Map
	// last holds the published part of each gateway: it outlives a ConfigMap that somebody edits or deletes.
	last sync.Map
	// budgets are the decisions of the budget controller. Optional.
	budgets *budgetStore
}

// published is what must survive an invalid policy or a budget that cannot be evaluated. It is never modified.
type published struct {
	gateway types.UID
	policy  config.Policy
	teams   []config.Team
}

// +kubebuilder:rbac:groups=topology.theunixroot.dev,resources=topologygateways;inferencebackends;loraadapters;domains;factualcards;guardpolicies;teampolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=topology.theunixroot.dev,resources=topologygateways/status;inferencebackends/status;loraadapters/status;domains/status;factualcards/status;guardpolicies/status;teampolicies/status,verbs=patch
// +kubebuilder:rbac:groups=topology.theunixroot.dev,resources=topologygateways/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps;services;serviceaccounts;persistentvolumeclaims,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;create;update;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile implements reconcile.Reconciler.
func (r *TopologyGatewayReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	live := &v1alpha1.TopologyGateway{}
	if err := r.Get(ctx, req.NamespacedName, live); err != nil {
		if apierrors.IsNotFound(err) {
			r.ready.set(req.NamespacedName, false)
			r.noCRD.Delete(req.NamespacedName)
			r.last.Delete(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if live.DeletionTimestamp != nil { // owner references take care of the children
		r.ready.set(req.NamespacedName, false)
		return ctrl.Result{}, nil
	}
	before := live.DeepCopy()
	gw := live.DeepCopy()
	validation.DefaultTopologyGateway(gw)

	run := gatewayRun{r: r, gw: gw, n: namesFor(gw.Name), st: &live.Status}
	err := run.converge(ctx)
	if isConflict(err) {
		return ctrl.Result{RequeueAfter: retryConflict}, nil
	}
	if apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
		return ctrl.Result{}, nil
	}
	if isTransient(err) { // says nothing about the gateway: keep the status
		return ctrl.Result{}, err
	}
	live.Status.ObservedGeneration = live.Generation
	if !equality.Semantic.DeepEqual(before.Status, live.Status) {
		if perr := patchStatus(ctx, r.Client, before, live); perr != nil {
			if isConflict(perr) {
				return ctrl.Result{RequeueAfter: retryConflict}, nil
			}
			return ctrl.Result{}, errors.Join(err, client.IgnoreNotFound(perr))
		}
		r.announce(before, live)
	}
	r.ready.set(req.NamespacedName, apimeta.IsStatusConditionTrue(live.Status.Conditions, v1alpha1.ConditionReady))
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: run.requeue}, nil
}

// gatewayRun is one reconciliation.
type gatewayRun struct {
	r  *TopologyGatewayReconciler
	gw *v1alpha1.TopologyGateway // defaults filled
	n  names
	st *v1alpha1.TopologyGatewayStatus

	issues  []Issue
	errs    []error
	requeue time.Duration

	published bool   // the pods get the rendered configuration
	noPods    string // why the gateway may not run pods, and the way out
}

func (g *gatewayRun) condition(kind string, ok bool, reason, message string) {
	setCondition(&g.st.Conditions, g.gw.Generation, kind, ok, reason, message)
}

func (g *gatewayRun) retryIn(d time.Duration) {
	if g.requeue == 0 || d < g.requeue {
		g.requeue = d
	}
}

// failed records what happened to a child. One broken child never stops the others.
func (g *gatewayRun) failed(err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errNotOwned):
		g.issues = append(g.issues, Issue{"NameConflict", err.Error()})
		g.retryIn(retryNotOwned)
	case errors.Is(err, errTerminating):
		g.issues = append(g.issues, Issue{"Terminating", err.Error()})
		g.retryIn(retryTerminating)
	default:
		g.issues = append(g.issues, Issue{"ChildError", err.Error()})
		g.errs = append(g.errs, err)
	}
	return true
}

// synced sets the conditions that describe the published configuration.
func (g *gatewayRun) synced(out *Rendered) {
	if len(out.BackendIssues) > 0 {
		g.condition(v1alpha1.ConditionBackendsSynced, false, out.BackendIssues[0].Reason, joinIssues(out.BackendIssues))
	} else {
		g.condition(v1alpha1.ConditionBackendsSynced, true, "Synced", fmt.Sprintf("%d backends in use", len(out.Config.Backends)))
	}
	switch {
	case len(out.PolicyIssues) > 0:
		g.condition(v1alpha1.ConditionPolicySynced, false, out.PolicyIssues[0].Reason, joinIssues(out.PolicyIssues))
	case g.gw.Spec.PolicyRef == "":
		g.condition(v1alpha1.ConditionPolicySynced, true, "DefaultPolicy", "no policyRef: the fail-closed defaults apply")
	default:
		g.condition(v1alpha1.ConditionPolicySynced, true, "Synced", fmt.Sprintf("GuardPolicy %q applies", g.gw.Spec.PolicyRef))
	}
}

// notPublished sets the same conditions for a configuration the pods did not get.
func (g *gatewayRun) notPublished() {
	const reason = "ConfigNotPublished"
	g.condition(v1alpha1.ConditionBackendsSynced, false, reason, "changes wait, see Degraded: the pods keep the backends of the last published configuration")
	g.condition(v1alpha1.ConditionPolicySynced, false, reason, "changes wait, see Degraded: the pods keep the policy of the last published configuration")
}

func (g *gatewayRun) converge(ctx context.Context) error {
	gw, st := g.gw, g.st
	// kept reports why nothing can be published. The pods go on spending, so the last good configuration still gets the budgets.
	kept := func(reason, msg string) (err error) {
		if budgetsEnabled(gw) {
			if err = g.keepConfig(ctx, &corev1.ConfigMap{ObjectMeta: meta(g.n.Config)}, true); errors.Is(err, errNotOwned) {
				err = nil // whose objects these are only counts when the spec can be applied
			}
		}
		if len(g.issues) > 0 {
			msg += "; " + joinIssues(g.issues)
		}
		g.condition(v1alpha1.ConditionDegraded, true, reason, "the last good state is kept: "+msg)
		g.notPublished()
		return err
	}
	if errs := validation.TopologyGateway(gw); len(errs) > 0 {
		msg := errs.ToAggregate().Error()
		g.condition(v1alpha1.ConditionReady, false, "InvalidSpec", msg)
		return kept("InvalidSpec", msg)
	}
	unread := func(err error) error { return errors.Join(err, kept("ReadError", err.Error())) }
	in, err := g.r.gather(ctx, gw)
	if err != nil {
		return unread(err)
	}
	files := secretFiles(gw, in.Backends)
	secrets, err := readSecrets(ctx, g.r.Live, gw, files)
	if err != nil {
		return unread(err)
	}
	in.SecretProblem = secrets.problem
	out := Render(in)
	cfg := &out.Config
	st.SecretHash = secrets.digest
	st.ResolvedBackends, st.ResolvedDomains = int32(len(cfg.Backends)), int32(len(cfg.Domains))
	st.ResolvedCards, st.ResolvedLoRAs = int32(len(cfg.Cards)), int32(len(cfg.LoRAs))
	st.ResolvedTeams = int32(len(cfg.Teams))
	st.RoutingMode = config.RoutingLexical
	if cfg.EmbeddingBackend() != nil {
		st.RoutingMode = config.RoutingSemantic
	}

	g.issues = append(append(append(g.issues, out.BackendIssues...), out.PolicyIssues...), out.OtherIssues...)

	deployment, service := g.children(ctx, cfg, gatewayPod{image: image(gw, g.r.DefaultImage), secretHash: secrets.digest, files: files})
	for _, err := range g.errs { // retry at once without publishing a half-truth
		if isConflict(err) || isTransient(err) || apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			return err
		}
	}
	st.Endpoint, st.AdminEndpoint = "", "" // never the address of a Service of somebody else
	if service {
		st.Endpoint = fmt.Sprintf("http://%s.%s.svc:%d", g.n.Gateway, gw.Namespace, gw.Spec.Service.Port)
		st.AdminEndpoint = fmt.Sprintf("http://%s.%s.svc:%d", g.n.Gateway, gw.Namespace, gw.Spec.Service.AdminPort)
	}
	// Only now, and once: a condition that goes back and forth gets a new transition time, and that write starts the next run.
	if g.published {
		g.synced(&out)
	} else {
		g.notPublished()
	}
	g.rollout(deployment)
	g.readiness(deployment, service)
	if len(g.issues) > 0 {
		g.condition(v1alpha1.ConditionDegraded, true, g.issues[0].Reason, joinIssues(g.issues))
	} else {
		g.condition(v1alpha1.ConditionDegraded, false, "AsExpected", "")
	}
	return errors.Join(g.errs...)
}

// rollout reports a Deployment that gave up. The old pods can go on serving for ever, with an old image or a rotated token.
func (g *gatewayRun) rollout(d *appsv1.Deployment) {
	if d == nil || d.Status.ObservedGeneration < d.Generation {
		return
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse {
			g.issues = append(g.issues, issuef("RolloutStuck", "Deployment %q cannot finish its rollout, so its pods may run an old image or old Secrets: %s", d.Name, c.Message))
		}
	}
}

func (g *gatewayRun) readiness(d *appsv1.Deployment, service bool) {
	ready := func(ok bool, reason, format string, a ...any) {
		g.condition(v1alpha1.ConditionReady, ok, reason, fmt.Sprintf(format, a...))
	}
	if d == nil {
		g.st.ReadyReplicas, g.st.DesiredReplicas = 0, 0
		ready(false, "DeploymentUnavailable", "%s", cmp.Or(g.noPods, "the Deployment could not be written"))
		return
	}
	desired := int32(1)
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	g.st.ReadyReplicas, g.st.DesiredReplicas = d.Status.ReadyReplicas, desired
	switch {
	case !service:
		ready(false, "ServiceUnavailable", "the Service could not be written")
	case g.st.ResolvedBackends == 0:
		ready(false, "NoUsableBackends", "none of the backends of the gateway can be used")
	case desired == 0:
		ready(true, "ScaledToZero", "the gateway is scaled to zero replicas")
	case d.Status.ObservedGeneration >= d.Generation && d.Status.AvailableReplicas >= desired:
		ready(true, "Available", "%d replicas available", desired)
	default:
		ready(false, "Progressing", "waiting for %d available replicas", desired)
	}
}

// children writes every object of the gateway. It returns its Deployment, or nil, and whether it has its Service.
func (g *gatewayRun) children(ctx context.Context, cfg *config.GatewayConfig, pod gatewayPod) (deployment *appsv1.Deployment, service bool) {
	r, gw, n, s := g.r, g.gw, g.n, &g.gw.Spec
	log := ctrl.LoggerFrom(ctx)

	_, err := apply(ctx, r, gw, &corev1.ServiceAccount{ObjectMeta: meta(n.ServiceAccount)}, mutateServiceAccount(gw))
	usable := !g.failed(err)
	store, storeBad := &corev1.Service{ObjectMeta: meta(n.BatchStore)}, false
	if batchStoreEnabled(gw) { // before the configuration that sends the tasks to it
		_, err = apply(ctx, r, gw, store, mutateService(corev1.ServiceTypeClusterIP,
			childLabels(gw.Name, componentBatchStore), selectorLabels(gw.Name, componentBatchStore), servicePort{"http", dataPort}, servicePort{"metrics", adminPort}))
		storeBad = g.failed(err)
		if !owned(gw, store) { // no task and no key for whoever has or gets the name
			cfg.Endpoints.Batch.StoreURL = ""
			g.failed(remove(ctx, r, gw, &batchv1.CronJob{ObjectMeta: meta(n.BatchDrain)}))
		}
	}
	cm := &corev1.ConfigMap{ObjectMeta: meta(n.Config)}
	if raw, hash := g.marshal(cfg); raw != nil {
		var changed bool
		changed, err = apply(ctx, r, gw, cm, mutateConfigMap(gw, raw, hash))
		if !g.failed(err) {
			g.published = true
			g.st.ConfigHash = hash
			r.last.Store(client.ObjectKeyFromObject(gw), &published{gw.UID, cfg.Policy, cfg.Teams})
		}
		if changed {
			configUpdates.Inc()
			log.Info("configuration written", "hash", hash)
		}
	} else {
		err = g.keepConfig(ctx, cm, owned(gw, store))
		g.failed(err)
	}
	if errors.Is(err, errNotOwned) { // the pods load it by its name: our keys would go wherever it says
		for _, name := range []string{n.Gateway, n.BatchStore} {
			g.failed(remove(ctx, r, gw, &appsv1.Deployment{ObjectMeta: meta(name)}))
		}
		g.noPods = fmt.Sprintf("ConfigMap %q does not belong to this gateway (no owner reference to it). For security the gateway runs no pods, because they would send your tokens to the backends that this ConfigMap names. Make sure that nobody else needs it, then recover with: kubectl delete configmap %s -n %s", n.Config, n.Config, gw.Namespace)
		g.issues = append([]Issue{{"NameConflict", g.noPods}}, g.issues...) // first, so that no list of other issues cuts it off
	}
	usable = usable && owned(gw, cm)

	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta(n.Gateway)}
	hpaExists := false
	if s.Autoscaling.Enabled {
		hpaExists = r.Get(ctx, types.NamespacedName{Namespace: gw.Namespace, Name: n.Gateway}, &autoscalingv2.HorizontalPodAutoscaler{}) == nil
	} else {
		g.failed(remove(ctx, r, gw, hpa)) // before the Deployment, so that they never fight over the replicas
	}

	// Pods never start with the ServiceAccount or the configuration of somebody else.
	if usable {
		d, previous := &appsv1.Deployment{ObjectMeta: meta(n.Gateway)}, ""
		mutate := mutateDeployment(gw, n, pod, hpaExists)
		_, err = apply(ctx, r, gw, d, func(o *appsv1.Deployment) {
			previous = o.Spec.Template.Annotations[annotationSecretHash]
			mutate(o)
		})
		if !g.failed(err) {
			deployment = d
			if previous != "" && previous != pod.secretHash {
				secretRollouts.Inc()
				r.Events.Eventf(gw, nil, corev1.EventTypeNormal, "SecretRollout", "Rollout", "rolling the pods because a referenced Secret changed")
			}
		}
	}

	labels, sel := childLabels(gw.Name, componentGateway), selectorLabels(gw.Name, componentGateway)
	_, err = apply(ctx, r, gw, &corev1.Service{ObjectMeta: meta(n.Gateway)}, mutateService(s.Service.Type, labels, sel,
		servicePort{"http", s.Service.Port}, servicePort{"admin", s.Service.AdminPort}))
	service = !g.failed(err)
	if s.Autoscaling.Enabled {
		_, err = apply(ctx, r, gw, hpa, mutateHPA(gw, n))
		g.failed(err)
	}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: meta(n.Gateway)}
	if *s.PDB.Enabled {
		_, err = apply(ctx, r, gw, pdb, mutatePDB(gw))
	} else {
		err = remove(ctx, r, gw, pdb)
	}
	g.failed(err)
	np := &networkingv1.NetworkPolicy{ObjectMeta: meta(n.Gateway)}
	if s.NetworkPolicy.Enabled {
		_, err = apply(ctx, r, gw, np, mutateNetworkPolicy(gw, componentGateway, nil, dataPort, adminPort))
	} else {
		err = remove(ctx, r, gw, np)
	}
	g.failed(err)
	g.serviceMonitor(ctx)
	if batchStoreEnabled(gw) {
		if usable {
			g.batchStore(ctx, pod, owned(gw, store), storeBad)
		} else {
			g.condition(v1alpha1.ConditionBatchStoreReady, false, "ChildError", "the ServiceAccount or the configuration of the store could not be written")
		}
	} else {
		apimeta.RemoveStatusCondition(&g.st.Conditions, v1alpha1.ConditionBatchStoreReady)
		g.removeBatchStore(ctx)
	}
	return deployment, service
}

// marshal returns nil when the configuration cannot be published. The last good ConfigMap then stays.
func (g *gatewayRun) marshal(cfg *config.GatewayConfig) ([]byte, string) {
	raw, err := config.Marshal(cfg)
	if err != nil {
		g.issues = append(g.issues, issuef("ConfigInvalid", "the last good configuration is kept: %v", err))
		return nil, ""
	}
	if len(raw) > maxConfigBytes {
		g.issues = append(g.issues, issuef("ConfigTooLarge", "the last good configuration is kept: gateway.yaml needs %d bytes and a ConfigMap holds %d; use fewer or smaller cards and prompts", len(raw), maxConfigBytes))
		return nil, ""
	}
	return raw, config.Hash(raw)
}

// keepConfig reads the last good ConfigMap, which the pods keep serving. It only takes the address of the store out of it when
// the Service there does not belong to the gateway, and brings the budgets up to date: a mistake elsewhere must not let a team
// spend without limit, nor keep it blocked.
func (g *gatewayRun) keepConfig(ctx context.Context, cm *corev1.ConfigMap, store bool) error {
	cm.Namespace = g.gw.Namespace
	if err := g.r.Live.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !owned(g.gw, cm) {
		return fmt.Errorf("ConfigMap %q: %w", cm.Name, errNotOwned)
	}
	old := []byte(cm.Data[configKey])
	raw := old
	if last, err := config.Parse(old); err == nil {
		if !store && last.Endpoints.Batch.StoreURL != "" {
			last.Endpoints.Batch.StoreURL = ""
			if raw, err = config.Marshal(last); err != nil {
				return err
			}
		}
		decided := false
		if g.decide(last.Teams) {
			b, err := config.Marshal(last)
			if err != nil {
				return err
			}
			if decided = len(b) <= maxConfigBytes; decided {
				raw = b
			} else {
				g.issues = append(g.issues, issuef("ConfigTooLarge", "the budgets are not enforced as evaluated, because the decisions do not fit into the ConfigMap either: every team keeps the last published one"))
			}
		}
		if !bytes.Equal(raw, old) {
			mutateConfigMap(g.gw, raw, config.Hash(raw))(cm)
			if err := g.r.Update(ctx, cm); err != nil {
				return err
			}
			configUpdates.Inc()
		}
		if decided {
			g.r.last.Store(client.ObjectKeyFromObject(g.gw), &published{g.gw.UID, last.Policy, last.Teams})
		}
	}
	g.st.ConfigHash = config.Hash(raw)
	return nil
}

// decide replaces the budgets of published teams with the last decisions, and reports whether that changed any.
func (g *gatewayRun) decide(teams []config.Team) (changed bool) {
	if !budgetsEnabled(g.gw) {
		return false
	}
	budgets, _ := g.r.budgets.published(client.ObjectKeyFromObject(g.gw), g.gw.UID)
	for i := range teams {
		t := &teams[i]
		if d, ok := budgets[t.Name]; ok && !isBlockedTeam(t) && (t.Budget == nil || *t.Budget != d) {
			t.Budget, changed = &d, true
		}
	}
	return changed
}

func (g *gatewayRun) serviceMonitor(ctx context.Context) {
	key := client.ObjectKeyFromObject(g.gw)
	want := *g.gw.Spec.Metrics.Enabled && g.gw.Spec.Metrics.ServiceMonitor
	o := newServiceMonitor(g.n.Gateway)
	var err error
	if want {
		_, err = apply(ctx, g.r, g.gw, o, mutateServiceMonitor(g.gw))
	} else {
		err = remove(ctx, g.r, g.gw, o)
	}
	if !apimeta.IsNoMatchError(err) {
		g.r.noCRD.Delete(key)
		g.failed(err)
		return
	}
	if want {
		if _, told := g.r.noCRD.LoadOrStore(key, struct{}{}); !told {
			g.r.Events.Eventf(g.gw, nil, corev1.EventTypeWarning, "ServiceMonitorUnavailable", "Monitor", "spec.metrics.serviceMonitor is set but the ServiceMonitor CRD is not installed")
		}
		g.retryIn(retryMissingCRD)
	}
}

// batchStore writes the off-peak task store next to its Service: volume, Deployment and the CronJob that drains it. drain tells
// that the Service belongs to the gateway, bad that it failed.
func (g *gatewayRun) batchStore(ctx context.Context, pod gatewayPod, drain, bad bool) {
	r, gw, n := g.r, g.gw, g.n
	state := func(ok bool, reason, message string) {
		g.condition(v1alpha1.ConditionBatchStoreReady, ok, reason, message)
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: meta(n.BatchStore)}
	if _, err := apply(ctx, r, gw, pvc, mutatePVC(gw)); err != nil {
		if errors.Is(err, errTerminating) { // deleted, or disabled and enabled again: wait for the old volume to go
			state(false, "Terminating", err.Error())
			// A claim stays as long as a pod uses it.
			g.failed(remove(ctx, r, gw, &appsv1.Deployment{ObjectMeta: meta(n.BatchStore)}))
			g.retryIn(retryTerminating)
			return
		}
		bad = g.failed(err) || bad
		if errors.Is(err, errNotOwned) {
			state(false, "NameConflict", err.Error())
			return
		}
		if !owned(gw, pvc) { // the store would keep its tasks on the volume of whoever gets the name
			state(false, "ChildError", err.Error())
			return
		}
	}
	d := &appsv1.Deployment{ObjectMeta: meta(n.BatchStore)}
	_, err := apply(ctx, r, gw, d, mutateBatchStore(gw, n, pod))
	bad = g.failed(err) || bad
	g.rollout(d)
	if drain {
		_, err = apply(ctx, r, gw, &batchv1.CronJob{ObjectMeta: meta(n.BatchDrain)}, mutateBatchDrain(gw, n, pod))
		bad = g.failed(err) || bad
	}
	// The policies of a pod add up: only its clients reach the store, and Prometheus, which can run anywhere, reaches the metrics.
	np, scrape := &networkingv1.NetworkPolicy{ObjectMeta: meta(n.BatchStore)}, &networkingv1.NetworkPolicy{ObjectMeta: meta(n.BatchMetrics)}
	if gw.Spec.NetworkPolicy.Enabled {
		var clients []networkingv1.NetworkPolicyPeer
		for _, c := range []string{componentGateway, componentBatchDrain} {
			clients = append(clients, networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: selectorLabels(gw.Name, c)}})
		}
		_, err = apply(ctx, r, gw, np, mutateNetworkPolicy(gw, componentBatchStore, clients, dataPort))
		g.failed(err)
		_, err = apply(ctx, r, gw, scrape, mutateNetworkPolicy(gw, componentBatchStore, nil, adminPort))
	} else {
		g.failed(remove(ctx, r, gw, np))
		err = remove(ctx, r, gw, scrape)
	}
	g.failed(err)

	note := ""
	if have, want := pvc.Spec.Resources.Requests[corev1.ResourceStorage], gw.Spec.Endpoints.Batch.Offpeak.StorageSize; !have.IsZero() {
		switch c := have.Cmp(quantity(want)); {
		case c > 0:
			note = fmt.Sprintf("; the volume keeps its %s because volumes never shrink", have.String())
		case c < 0:
			note = fmt.Sprintf("; the volume grows to %s once it is bound", want)
		}
	}
	switch {
	case bad:
		state(false, "ChildError", "an object of the store could not be written")
	case d.Status.ObservedGeneration >= d.Generation && d.Status.AvailableReplicas >= 1:
		state(true, "Available", "the store accepts tasks"+note)
	default:
		state(false, "Progressing", "waiting for the store to become available"+note)
	}
}

// removeBatchStore deletes the store in the order that lets nothing fail on the way: first what calls it, last its volume. THE
// STORED TASKS GO AWAY WITH THE VOLUME.
func (g *gatewayRun) removeBatchStore(ctx context.Context) {
	for _, o := range []client.Object{
		&batchv1.CronJob{ObjectMeta: meta(g.n.BatchDrain)},
		&appsv1.Deployment{ObjectMeta: meta(g.n.BatchStore)},
		&corev1.Service{ObjectMeta: meta(g.n.BatchStore)},
		&networkingv1.NetworkPolicy{ObjectMeta: meta(g.n.BatchStore)},
		&networkingv1.NetworkPolicy{ObjectMeta: meta(g.n.BatchMetrics)},
		&corev1.PersistentVolumeClaim{ObjectMeta: meta(g.n.BatchStore)},
	} {
		if g.failed(remove(ctx, g.r, g.gw, o)) {
			return
		}
	}
}

// gather reads the custom resources a gateway may use.
func (r *TopologyGatewayReconciler) gather(ctx context.Context, gw *v1alpha1.TopologyGateway) (Inputs, error) {
	in := Inputs{Gateway: gw, Backends: map[string]*v1alpha1.InferenceBackend{}, LoRAs: map[string]*v1alpha1.LoRAAdapter{}}
	for _, ref := range gw.Spec.Backends {
		b := &v1alpha1.InferenceBackend{}
		switch err := r.Get(ctx, types.NamespacedName{Namespace: gw.Namespace, Name: ref.Name}, b); {
		case err == nil && b.DeletionTimestamp == nil:
			in.Backends[ref.Name] = b
		case client.IgnoreNotFound(err) != nil:
			return in, err
		}
	}
	if gw.Spec.PolicyRef != "" {
		p := &v1alpha1.GuardPolicy{}
		switch err := r.Get(ctx, types.NamespacedName{Namespace: gw.Namespace, Name: gw.Spec.PolicyRef}, p); {
		case err == nil:
			in.Policy = p
		case client.IgnoreNotFound(err) != nil:
			return in, err
		}
		if _, errs := usablePolicy(in.Policy); in.Policy == nil || len(errs) > 0 {
			last, err := r.lastPublished(ctx, gw)
			if err != nil {
				return in, err
			}
			if last != nil {
				in.LastPolicy = &last.policy
			}
		}
	}
	var loras v1alpha1.LoRAAdapterList
	var domains v1alpha1.DomainList
	var cards v1alpha1.FactualCardList
	var teams v1alpha1.TeamPolicyList
	for _, l := range []client.ObjectList{&loras, &domains, &cards, &teams} {
		if err := r.List(ctx, l, client.InNamespace(gw.Namespace), client.UnsafeDisableDeepCopy); err != nil { // Render copies what it uses
			return in, err
		}
	}
	for i := range loras.Items {
		in.LoRAs[loras.Items[i].Name] = &loras.Items[i]
	}
	// The order of the cache is random. The status lists the issues in this one, and a new text would cause the next reconciliation.
	slices.SortFunc(domains.Items, func(a, b v1alpha1.Domain) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(cards.Items, func(a, b v1alpha1.FactualCard) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(teams.Items, func(a, b v1alpha1.TeamPolicy) int { return strings.Compare(a.Name, b.Name) })
	in.Domains, in.Cards, in.Teams = domains.Items, cards.Items, teams.Items
	if len(in.Teams) > 0 {
		last, err := r.lastPublished(ctx, gw)
		if err != nil {
			return in, err
		}
		if last != nil {
			in.LastTeams = last.teams
		}
	}
	if budgetsEnabled(gw) {
		in.Budgets, in.BudgetProblem = r.budgets.published(client.ObjectKeyFromObject(gw), gw.UID)
	}
	return in, nil
}

// lastPublished returns the policy and the teams that the pods of a gateway run with, or nil. An operator that has just started
// finds them in the ConfigMap. It asks the API server: a cache that is behind could bring back a weaker policy than the last one.
func (r *TopologyGatewayReconciler) lastPublished(ctx context.Context, gw *v1alpha1.TopologyGateway) (*published, error) {
	if p, ok := r.last.Load(client.ObjectKeyFromObject(gw)); ok && p.(*published).gateway == gw.UID {
		return p.(*published), nil
	}
	cm := &corev1.ConfigMap{}
	err := r.Live.Get(ctx, types.NamespacedName{Namespace: gw.Namespace, Name: namesFor(gw.Name).Config}, cm)
	if err != nil || !metav1.IsControlledBy(cm, gw) {
		return nil, client.IgnoreNotFound(err)
	}
	// Only these parts count, each on its own, also when this release would refuse the document of an older one.
	raw := []byte(cm.Data[configKey])
	last := struct {
		Policy config.Policy `json:"policy"`
	}{config.DefaultPolicy()}
	if yaml.Unmarshal(raw, &last) != nil {
		return nil, nil // somebody broke it
	}
	var teams struct {
		Teams []config.Team `json:"teams"`
	}
	if yaml.Unmarshal(raw, &teams) != nil {
		teams.Teams = nil
	}
	return &published{gw.UID, last.Policy, teams.Teams}, nil
}

// announce emits one Event per transition: a gateway that degrades or degrades further, recovers, becomes ready or stops being so.
func (r *TopologyGatewayReconciler) announce(before, after *v1alpha1.TopologyGateway) {
	emit := func(kind, reason, action, message string) {
		r.Events.Eventf(after, nil, kind, reason, action, "%s", cut(message, 1000))
	}
	get := func(g *v1alpha1.TopologyGateway, t string) metav1.Condition {
		if c := apimeta.FindStatusCondition(g.Status.Conditions, t); c != nil {
			return *c
		}
		return metav1.Condition{}
	}
	old, now := get(before, v1alpha1.ConditionDegraded), get(after, v1alpha1.ConditionDegraded)
	switch {
	case now.Status == metav1.ConditionTrue && (old.Status != now.Status || old.Reason != now.Reason || old.Message != now.Message):
		emit(corev1.EventTypeWarning, now.Reason, "Degrade", now.Message)
	case now.Status == metav1.ConditionFalse && old.Status == metav1.ConditionTrue:
		emit(corev1.EventTypeNormal, "Recovered", "Recover", "everything the spec asks for is in use again")
	}
	old, now = get(before, v1alpha1.ConditionReady), get(after, v1alpha1.ConditionReady)
	switch {
	case now.Status == metav1.ConditionTrue && old.Status != metav1.ConditionTrue:
		emit(corev1.EventTypeNormal, "Ready", "Serve", now.Message)
	case now.Status == metav1.ConditionFalse && old.Status == metav1.ConditionTrue:
		emit(corev1.EventTypeWarning, "NotReady", "Serve", now.Message)
	}
}

const maxListedIssues = 10

func joinIssues(l []Issue) string {
	var b strings.Builder
	for i, x := range l {
		if i == maxListedIssues {
			fmt.Fprintf(&b, "; and %d more", len(l)-i)
			break
		}
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(cut(x.Message, 1000))
	}
	return b.String()
}

// cut shortens s to at most n bytes without splitting a rune.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	n -= len("...")
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}
