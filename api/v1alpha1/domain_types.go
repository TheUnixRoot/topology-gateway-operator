package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Subdomain is the second routing level of a Domain.
type Subdomain struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Description string `json:"description,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	Keywords []string `json:"keywords,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	// +optional
	Examples []string `json:"examples,omitempty"`
	// LoRAAdapterRef overrides the adapter of the domain.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	LoRAAdapterRef string `json:"loraAdapterRef,omitempty"`
	// SystemPrompt is appended to the one of the domain.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`
}

// DomainSpec describes an area of expertise the gateway routes to.
type DomainSpec struct {
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// Description feeds the centroid of the domain in semantic mode.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Description string `json:"description"`
	// Keywords drive the lexical router.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	Keywords []string `json:"keywords,omitempty"`
	// Examples of requests, averaged into the centroid in semantic mode.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	// +optional
	Examples []string `json:"examples,omitempty"`
	// PreferredTier is the lowest tier used for this domain in automatic mode.
	// +optional
	PreferredTier Tier `json:"preferredTier,omitempty"`
	// LoRAAdapterRef is the name of a LoRAAdapter in the same namespace.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	LoRAAdapterRef string `json:"loraAdapterRef,omitempty"`
	// SystemPrompt added to requests of this domain.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	SystemPrompt string `json:"systemPrompt,omitempty"`
	// Subdomains refine the domain.
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	// +optional
	Subdomains []Subdomain `json:"subdomains,omitempty"`
}

// DomainStatus is the observed state of a Domain.
type DomainStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Domain is a declarative routing target with its prompt, tier and adapter.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=dom,categories=topology
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Tier",type=string,JSONPath=`.spec.preferredTier`
// +kubebuilder:printcolumn:name="LoRA",type=string,JSONPath=`.spec.loraAdapterRef`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Domain struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DomainSpec   `json:"spec"`
	Status DomainStatus `json:"status,omitempty"`
}

// DomainList is a list of Domain.
// +kubebuilder:object:root=true
type DomainList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Domain `json:"items"`
}
