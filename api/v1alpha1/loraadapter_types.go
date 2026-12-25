package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// LoRAInjectionMode says how the adapter is selected on the upstream request.
// +kubebuilder:validation:Enum=header;model-name
type LoRAInjectionMode string

const (
	LoRAInjectionHeader    LoRAInjectionMode = "header"
	LoRAInjectionModelName LoRAInjectionMode = "model-name"
)

// LoRAFallbackPolicy says what happens when the backend rejects the adapter.
// +kubebuilder:validation:Enum=base-model;fail
type LoRAFallbackPolicy string

const (
	LoRAFallbackBaseModel LoRAFallbackPolicy = "base-model"
	LoRAFallbackFail      LoRAFallbackPolicy = "fail"
)

// LoRAAdapterSpec describes an adapter served by one backend.
type LoRAAdapterSpec struct {
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// BackendRef is the name of an InferenceBackend in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	BackendRef string `json:"backendRef"`
	// AdapterName as known by the backend.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_.:/@-]*$`
	AdapterName string `json:"adapterName"`
	// InjectionMode: "header" sends headerName, "model-name" replaces the model id.
	// +kubebuilder:default=header
	// +optional
	InjectionMode LoRAInjectionMode `json:"injectionMode,omitempty"`
	// HeaderName used when injectionMode is "header".
	// +kubebuilder:default=X-LoRA-Adapter
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9-]+$`
	// +kubebuilder:validation:MaxLength=128
	// +optional
	HeaderName string `json:"headerName,omitempty"`
	// Version is informative and shown by the admin API.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Version string `json:"version,omitempty"`
	// FallbackPolicy when the backend answers 400 or 404 to the adapter.
	// +kubebuilder:default=base-model
	// +optional
	FallbackPolicy LoRAFallbackPolicy `json:"fallbackPolicy,omitempty"`
}

// LoRAAdapterStatus is the observed state of a LoRAAdapter.
type LoRAAdapterStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// LoRAAdapter is a fine-tuned adapter that domains can ask for.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=loraadapters,shortName=lora,categories=topology
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Backend",type=string,JSONPath=`.spec.backendRef`
// +kubebuilder:printcolumn:name="Adapter",type=string,JSONPath=`.spec.adapterName`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type LoRAAdapter struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   LoRAAdapterSpec   `json:"spec"`
	Status LoRAAdapterStatus `json:"status,omitempty"`
}

// LoRAAdapterList is a list of LoRAAdapter.
// +kubebuilder:object:root=true
type LoRAAdapterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LoRAAdapter `json:"items"`
}
