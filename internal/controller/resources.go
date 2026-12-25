package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

// statusReconciler publishes the conditions of a kind that has no children. evaluate fills the status of the object it gets.
type statusReconciler[T client.Object] struct {
	client.Client
	new      func() T
	status   func(T) any // pointer to the status
	evaluate func(context.Context, T) error
}

func (r *statusReconciler[T]) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	o := r.new()
	if err := r.Get(ctx, req.NamespacedName, o); err != nil || o.GetDeletionTimestamp() != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := o.DeepCopyObject().(T)
	if err := r.evaluate(ctx, o); err != nil {
		return ctrl.Result{}, err
	}
	if equality.Semantic.DeepEqual(r.status(before), r.status(o)) {
		return ctrl.Result{}, nil
	}
	err := patchStatus(ctx, r.Client, before, o)
	if isConflict(err) {
		return ctrl.Result{RequeueAfter: retryConflict}, nil
	}
	return ctrl.Result{}, client.IgnoreNotFound(err)
}

// readyFrom sets the Ready condition of an object from its specification and its references.
func readyFrom(l *[]metav1.Condition, generation int64, on bool, errs field.ErrorList, reference string) {
	switch {
	case len(errs) > 0:
		setCondition(l, generation, v1alpha1.ConditionReady, false, "InvalidSpec", errs.ToAggregate().Error())
	case !on:
		setCondition(l, generation, v1alpha1.ConditionReady, false, "Disabled", "spec.enabled is false")
	case reference != "":
		setCondition(l, generation, v1alpha1.ConditionReady, false, "ReferenceNotResolved", reference)
	default:
		setCondition(l, generation, v1alpha1.ConditionReady, true, "Accepted", "")
	}
}

func validFrom(l *[]metav1.Condition, generation int64, errs field.ErrorList) {
	if len(errs) > 0 {
		setCondition(l, generation, v1alpha1.ConditionValid, false, "InvalidSpec", errs.ToAggregate().Error())
		return
	}
	setCondition(l, generation, v1alpha1.ConditionValid, true, "Valid", "")
}

func newBackendReconciler(c client.Client, live client.Reader) *statusReconciler[*v1alpha1.InferenceBackend] {
	return &statusReconciler[*v1alpha1.InferenceBackend]{Client: c,
		new:    func() *v1alpha1.InferenceBackend { return &v1alpha1.InferenceBackend{} },
		status: func(o *v1alpha1.InferenceBackend) any { return &o.Status },
		evaluate: func(ctx context.Context, o *v1alpha1.InferenceBackend) error {
			b, st := o.DeepCopy(), &o.Status
			validation.DefaultInferenceBackend(b)
			problem := ""
			switch ref := tokenRef(b); {
			case b.Spec.Auth.Mode != v1alpha1.AuthModeSecret:
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionSecretResolved, true, "NotRequired", fmt.Sprintf("auth.mode is %s", b.Spec.Auth.Mode))
			case ref == nil:
				problem = "the Secret reference is not usable"
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionSecretResolved, false, "InvalidReference", problem)
			default:
				s, err := readSecret(ctx, live, o.Namespace, ref.Name)
				if err != nil {
					return err
				}
				if problem = secretProblem(s, *ref); problem == "" {
					setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionSecretResolved, true, "Resolved", "")
				} else if s == nil {
					setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionSecretResolved, false, "SecretNotFound", problem)
				} else {
					setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionSecretResolved, false, "KeyMissing", problem)
				}
			}
			readyFrom(&st.Conditions, o.Generation, true, validation.InferenceBackend(b), problem)
			st.ObservedGeneration = o.Generation
			return nil
		}}
}

func newLoRAReconciler(c client.Client) *statusReconciler[*v1alpha1.LoRAAdapter] {
	return &statusReconciler[*v1alpha1.LoRAAdapter]{Client: c,
		new:    func() *v1alpha1.LoRAAdapter { return &v1alpha1.LoRAAdapter{} },
		status: func(o *v1alpha1.LoRAAdapter) any { return &o.Status },
		evaluate: func(ctx context.Context, o *v1alpha1.LoRAAdapter) error {
			l, st, problem := o.DeepCopy(), &o.Status, ""
			validation.DefaultLoRAAdapter(l)
			err := c.Get(ctx, types.NamespacedName{Namespace: o.Namespace, Name: l.Spec.BackendRef}, &v1alpha1.InferenceBackend{})
			switch {
			case err == nil:
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionBackendResolved, true, "Resolved", "")
			case apierrors.IsNotFound(err):
				problem = fmt.Sprintf("InferenceBackend %q not found", l.Spec.BackendRef)
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionBackendResolved, false, "BackendNotFound", problem)
			default:
				return err
			}
			readyFrom(&st.Conditions, o.Generation, *l.Spec.Enabled, validation.LoRAAdapter(l), problem)
			st.ObservedGeneration = o.Generation
			return nil
		}}
}

func newDomainReconciler(c client.Client) *statusReconciler[*v1alpha1.Domain] {
	return &statusReconciler[*v1alpha1.Domain]{Client: c,
		new:    func() *v1alpha1.Domain { return &v1alpha1.Domain{} },
		status: func(o *v1alpha1.Domain) any { return &o.Status },
		evaluate: func(ctx context.Context, o *v1alpha1.Domain) error {
			d, st, problem, reason := o.DeepCopy(), &o.Status, "", ""
			validation.DefaultDomain(d)
			refs := loraRefs(d)
			for _, name := range refs {
				l := &v1alpha1.LoRAAdapter{}
				if err := c.Get(ctx, types.NamespacedName{Namespace: o.Namespace, Name: name}, l); apierrors.IsNotFound(err) {
					problem, reason = fmt.Sprintf("LoRAAdapter %q not found", name), "LoRANotFound"
				} else if err != nil {
					return err
				} else if !enabled(l.Spec.Enabled) {
					problem, reason = fmt.Sprintf("LoRAAdapter %q is disabled", name), "LoRADisabled"
				}
				if problem != "" {
					break
				}
			}
			switch {
			case problem != "":
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionLoRAResolved, false, reason, problem)
			case len(refs) == 0:
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionLoRAResolved, true, "NotRequired", "no adapter is referenced")
			default:
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionLoRAResolved, true, "Resolved", "")
			}
			readyFrom(&st.Conditions, o.Generation, *d.Spec.Enabled, validation.Domain(d), problem)
			st.ObservedGeneration = o.Generation
			return nil
		}}
}

func newCardReconciler(c client.Client) *statusReconciler[*v1alpha1.FactualCard] {
	return &statusReconciler[*v1alpha1.FactualCard]{Client: c,
		new:    func() *v1alpha1.FactualCard { return &v1alpha1.FactualCard{} },
		status: func(o *v1alpha1.FactualCard) any { return &o.Status },
		evaluate: func(_ context.Context, o *v1alpha1.FactualCard) error {
			k, st := o.DeepCopy(), &o.Status
			validation.DefaultFactualCard(k)
			errs, sum := validation.FactualCard(k), sha256.Sum256([]byte(k.Spec.Content))
			validFrom(&st.Conditions, o.Generation, errs)
			readyFrom(&st.Conditions, o.Generation, *k.Spec.Enabled, errs, "")
			st.ContentHash = hex.EncodeToString(sum[:])
			st.EstimatedTokens = int32(min(oai.EstimateTokens(k.Spec.Content), math.MaxInt32))
			st.ObservedGeneration = o.Generation
			return nil
		}}
}

func newPolicyReconciler(c client.Client) *statusReconciler[*v1alpha1.GuardPolicy] {
	return &statusReconciler[*v1alpha1.GuardPolicy]{Client: c,
		new:    func() *v1alpha1.GuardPolicy { return &v1alpha1.GuardPolicy{} },
		status: func(o *v1alpha1.GuardPolicy) any { return &o.Status },
		evaluate: func(_ context.Context, o *v1alpha1.GuardPolicy) error {
			p, st := o.DeepCopy(), &o.Status
			validation.DefaultGuardPolicy(p)
			errs := validation.GuardPolicy(p)
			validFrom(&st.Conditions, o.Generation, errs)
			readyFrom(&st.Conditions, o.Generation, true, errs, "")
			st.PolicyHash = ""
			if len(errs) == 0 {
				st.PolicyHash = policyHash(policyConfig(p))
			}
			st.ObservedGeneration = o.Generation
			return nil
		}}
}
