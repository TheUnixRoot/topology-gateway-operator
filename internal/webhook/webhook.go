// Package webhook serves the optional admission webhooks. They repeat what the reconcilers check, so that mistakes are refused when
// an object is written instead of being reported in its status later.
package webhook

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-inferencebackend,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=inferencebackends,verbs=create;update,versions=v1alpha1,name=minferencebackend.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-inferencebackend,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=inferencebackends,verbs=create;update,versions=v1alpha1,name=vinferencebackend.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-loraadapter,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=loraadapters,verbs=create;update,versions=v1alpha1,name=mloraadapter.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-loraadapter,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=loraadapters,verbs=create;update,versions=v1alpha1,name=vloraadapter.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-domain,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=domains,verbs=create;update,versions=v1alpha1,name=mdomain.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-domain,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=domains,verbs=create;update,versions=v1alpha1,name=vdomain.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-factualcard,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=factualcards,verbs=create;update,versions=v1alpha1,name=mfactualcard.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-factualcard,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=factualcards,verbs=create;update,versions=v1alpha1,name=vfactualcard.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-guardpolicy,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=guardpolicies,verbs=create;update,versions=v1alpha1,name=mguardpolicy.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-guardpolicy,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=guardpolicies,verbs=create;update,versions=v1alpha1,name=vguardpolicy.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-teampolicy,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=teampolicies,verbs=create;update,versions=v1alpha1,name=mteampolicy.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-teampolicy,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=teampolicies,verbs=create;update,versions=v1alpha1,name=vteampolicy.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-topology-theunixroot-dev-v1alpha1-topologygateway,mutating=true,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=topologygateways,verbs=create;update,versions=v1alpha1,name=mtopologygateway.topology.theunixroot.dev,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-topology-theunixroot-dev-v1alpha1-topologygateway,mutating=false,failurePolicy=fail,sideEffects=None,groups=topology.theunixroot.dev,resources=topologygateways,verbs=create;update,versions=v1alpha1,name=vtopologygateway.topology.theunixroot.dev,admissionReviewVersions=v1

// hook defaults and validates one kind.
type hook[T client.Object] struct {
	kind         string
	spec         func(T) any
	fill         func(T)
	check        func(T) field.ErrorList
	warn         func(T) []string        // optional
	warnOnUpdate func(old, o T) []string // optional
}

// Default implements admission.Defaulter.
func (h hook[T]) Default(_ context.Context, o T) error {
	h.fill(o)
	return nil
}

func (h hook[T]) validate(o T) (w admission.Warnings, err error) {
	if h.warn != nil {
		w = h.warn(o)
	}
	if errs := h.check(o); len(errs) > 0 {
		err = apierrors.NewInvalid(v1alpha1.GroupVersion.WithKind(h.kind).GroupKind(), o.GetName(), errs)
	}
	return w, err
}

// ValidateCreate implements admission.Validator.
func (h hook[T]) ValidateCreate(_ context.Context, o T) (admission.Warnings, error) {
	return h.validate(o)
}

// ValidateUpdate implements admission.Validator. Writes that leave the spec alone always pass: labels, finalizers and deletion
// must keep working on objects that are older than a rule.
func (h hook[T]) ValidateUpdate(_ context.Context, old, o T) (admission.Warnings, error) {
	if o.GetDeletionTimestamp() != nil || equality.Semantic.DeepEqual(h.spec(old), h.spec(o)) {
		return nil, nil
	}
	w, err := h.validate(o)
	if h.warnOnUpdate != nil {
		w = append(w, h.warnOnUpdate(old, o)...)
	}
	return w, err
}

// ValidateDelete implements admission.Validator.
func (h hook[T]) ValidateDelete(context.Context, T) (admission.Warnings, error) { return nil, nil }

func (h hook[T]) register(mgr ctrl.Manager, o T) error {
	return ctrl.NewWebhookManagedBy(mgr, o).WithDefaulter(h).WithValidator(h).Complete()
}

var (
	backendHook = hook[*v1alpha1.InferenceBackend]{kind: "InferenceBackend", spec: func(o *v1alpha1.InferenceBackend) any { return o.Spec },
		fill: validation.DefaultInferenceBackend, check: validation.InferenceBackend, warn: validation.InferenceBackendWarnings}
	loraHook = hook[*v1alpha1.LoRAAdapter]{kind: "LoRAAdapter", spec: func(o *v1alpha1.LoRAAdapter) any { return o.Spec },
		fill: validation.DefaultLoRAAdapter, check: validation.LoRAAdapter}
	domainHook = hook[*v1alpha1.Domain]{kind: "Domain", spec: func(o *v1alpha1.Domain) any { return o.Spec },
		fill: validation.DefaultDomain, check: validation.Domain}
	cardHook = hook[*v1alpha1.FactualCard]{kind: "FactualCard", spec: func(o *v1alpha1.FactualCard) any { return o.Spec },
		fill: validation.DefaultFactualCard, check: validation.FactualCard}
	policyHook = hook[*v1alpha1.GuardPolicy]{kind: "GuardPolicy", spec: func(o *v1alpha1.GuardPolicy) any { return o.Spec },
		fill: validation.DefaultGuardPolicy, check: validation.GuardPolicy, warn: validation.GuardPolicyWarnings}
	teamHook = hook[*v1alpha1.TeamPolicy]{kind: "TeamPolicy", spec: func(o *v1alpha1.TeamPolicy) any { return o.Spec },
		fill: validation.DefaultTeamPolicy, check: validation.TeamPolicy}
	gatewayHook = hook[*v1alpha1.TopologyGateway]{kind: "TopologyGateway", spec: func(o *v1alpha1.TopologyGateway) any { return o.Spec },
		fill: validation.DefaultTopologyGateway, check: validation.TopologyGateway, warn: validation.TopologyGatewayWarnings,
		warnOnUpdate: validation.TopologyGatewayUpdateWarnings}
)

// Setup registers the webhooks of every kind.
func Setup(mgr ctrl.Manager) error {
	return errors.Join(
		backendHook.register(mgr, &v1alpha1.InferenceBackend{}),
		loraHook.register(mgr, &v1alpha1.LoRAAdapter{}),
		domainHook.register(mgr, &v1alpha1.Domain{}),
		cardHook.register(mgr, &v1alpha1.FactualCard{}),
		policyHook.register(mgr, &v1alpha1.GuardPolicy{}),
		teamHook.register(mgr, &v1alpha1.TeamPolicy{}),
		gatewayHook.register(mgr, &v1alpha1.TopologyGateway{}),
	)
}
