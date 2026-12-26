package v1alpha1

// Condition types shared by the resources of this group.
const (
	ConditionReady           = "Ready"
	ConditionSecretResolved  = "SecretResolved"
	ConditionBackendResolved = "BackendResolved"
	ConditionLoRAResolved    = "LoRAResolved"
	ConditionValid           = "Valid"
	ConditionBackendsSynced  = "BackendsSynced"
	ConditionPolicySynced    = "PolicySynced"
	ConditionBatchStoreReady = "BatchStoreReady"
	ConditionDegraded        = "Degraded"
	ConditionBudgetEvaluated = "BudgetEvaluated"
)

// Tier is a rung of the model ladder, from cheapest to most capable.
// +kubebuilder:validation:Enum=s;base;xl;xxl
type Tier string

const (
	TierS    Tier = "s"
	TierBase Tier = "base"
	TierXL   Tier = "xl"
	TierXXL  Tier = "xxl"
)

// SecretKeyRef selects one key of a Secret in the same namespace.
type SecretKeyRef struct {
	// Name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Key inside the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`
}

// OptionalSecretKeyRef selects one key of a Secret; an empty name means "not configured".
// +kubebuilder:validation:XValidation:rule="(!has(self.name) || size(self.name) == 0) == (!has(self.key) || size(self.key) == 0)",message="name and key must be set together"
type OptionalSecretKeyRef struct {
	// Name of the Secret.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`
	// Key inside the Secret.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]*$`
	Key string `json:"key,omitempty"`
}

// IsSet reports whether the reference points at a Secret.
func (r *OptionalSecretKeyRef) IsSet() bool { return r != nil && r.Name != "" && r.Key != "" }
