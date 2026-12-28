// Package v1alpha1 contains the API types of the topology.theunixroot.dev group.
// +kubebuilder:object:generate=true
// +groupName=topology.theunixroot.dev
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion identifies this API group and version.
	GroupVersion = schema.GroupVersion{Group: "topology.theunixroot.dev", Version: "v1alpha1"}

	// SchemeBuilder collects the functions that register the types of this package.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme registers the types of this package in a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&InferenceBackend{}, &InferenceBackendList{},
		&LoRAAdapter{}, &LoRAAdapterList{},
		&Domain{}, &DomainList{},
		&FactualCard{}, &FactualCardList{},
		&GuardPolicy{}, &GuardPolicyList{},
		&TopologyGateway{}, &TopologyGatewayList{},
		&TeamPolicy{}, &TeamPolicyList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
