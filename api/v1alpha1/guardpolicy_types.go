package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// FailMode of the guard.
// +kubebuilder:validation:Enum=closed;audit
type FailMode string

const (
	// FailModeClosed blocks what violates the policy.
	FailModeClosed FailMode = "closed"
	// FailModeAudit only records violations. PII is still redacted.
	FailModeAudit FailMode = "audit"
)

// Art9Category is a special category of personal data (GDPR Art. 9).
// +kubebuilder:validation:Enum=BIOMETRIC_GENETIC;HEALTH;POLITICAL;RELIGION;SEXUAL_ORIENTATION;UNION
type Art9Category string

// PIIPolicy configures redaction of direct identifiers.
type PIIPolicy struct {
	// Redact replaces PII by [PII:TYPE_N] markers before anything leaves the gateway.
	// +kubebuilder:default=true
	// +optional
	Redact *bool `json:"redact,omitempty"`
	// RehydrateResponse restores the original values in JSON answers, SSE streams and tool calls.
	// +kubebuilder:default=true
	// +optional
	RehydrateResponse *bool `json:"rehydrateResponse,omitempty"`
	// SkipForLocalBackends sends the original text to backends marked local. Routing still sees redacted text only.
	// +optional
	SkipForLocalBackends bool `json:"skipForLocalBackends,omitempty"`
}

// Art9Rule adds a term to the special-category lexicon.
type Art9Rule struct {
	Category Art9Category `json:"category"`
	// Term is matched case- and accent-insensitively, as whole words. Up to 8 words.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=128
	Term string `json:"term"`
	// Weight is the score of a match.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	Weight float64 `json:"weight"`
}

// Art9Policy configures the GDPR Art. 9 detector.
type Art9Policy struct {
	// Block refuses special-category data with HTTP 451.
	// +kubebuilder:default=true
	// +optional
	Block *bool `json:"block,omitempty"`
	// Threshold is the score from which a request counts as Art. 9 data.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +kubebuilder:default=0.7
	// +optional
	Threshold *float64 `json:"threshold,omitempty"`
	// AllowOnLocalBackends serves the request with local backends only instead of refusing it.
	// +optional
	AllowOnLocalBackends bool `json:"allowOnLocalBackends,omitempty"`
	// DisabledCategories are ignored by the detector.
	// +kubebuilder:validation:MaxItems=6
	// +listType=set
	// +optional
	DisabledCategories []Art9Category `json:"disabledCategories,omitempty"`
	// ExtraRules extend the embedded lexicon.
	// +kubebuilder:validation:MaxItems=1024
	// +optional
	ExtraRules []Art9Rule `json:"extraRules,omitempty"`
}

// FinOpsPolicy caps spending.
type FinOpsPolicy struct {
	// MaxReqCostUSD is the worst-case cost allowed for one request. 0 disables the cap.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	MaxReqCostUSD *float64 `json:"maxReqCostUSD,omitempty"`
}

// LoopGuardPolicy stops runaway agents.
type LoopGuardPolicy struct {
	// MaxToolRepeats is how often a conversation may repeat a tool call with the same arguments without making any call that is new.
	// 0 disables the check.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=5
	// +optional
	MaxToolRepeats *int32 `json:"maxToolRepeats,omitempty"`
	// MaxIdenticalRequests is how often the same body may be sent inside the window. 0 disables the check.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100000
	// +kubebuilder:default=5
	// +optional
	MaxIdenticalRequests *int32 `json:"maxIdenticalRequests,omitempty"`
	// WindowSeconds of the identical-request counter.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=86400
	// +kubebuilder:default=60
	// +optional
	WindowSeconds int32 `json:"windowSeconds,omitempty"`
	// DetectTextStreamLoops cuts streams whose text degenerates into repetition.
	// +kubebuilder:default=true
	// +optional
	DetectTextStreamLoops *bool `json:"detectTextStreamLoops,omitempty"`
}

// GuardPolicySpec configures privacy and FinOps enforcement.
type GuardPolicySpec struct {
	// +kubebuilder:default=closed
	// +optional
	FailMode FailMode `json:"failMode,omitempty"`
	// +kubebuilder:default={}
	// +optional
	PII PIIPolicy `json:"pii,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Art9 Art9Policy `json:"art9,omitempty"`
	// +kubebuilder:default={}
	// +optional
	FinOps FinOpsPolicy `json:"finops,omitempty"`
	// +kubebuilder:default={}
	// +optional
	LoopGuard LoopGuardPolicy `json:"loopGuard,omitempty"`
}

// GuardPolicyStatus is the observed state of a GuardPolicy.
type GuardPolicyStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// PolicyHash changes when the effective policy changes.
	// +optional
	PolicyHash string `json:"policyHash,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// GuardPolicy is the privacy and FinOps policy of one or more gateways.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=guardpolicies,shortName=gp,categories=topology
// +kubebuilder:printcolumn:name="FailMode",type=string,JSONPath=`.spec.failMode`
// +kubebuilder:printcolumn:name="Redact",type=boolean,JSONPath=`.spec.pii.redact`
// +kubebuilder:printcolumn:name="Art9Block",type=boolean,JSONPath=`.spec.art9.block`
// +kubebuilder:printcolumn:name="MaxCostUSD",type=number,JSONPath=`.spec.finops.maxReqCostUSD`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GuardPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GuardPolicySpec   `json:"spec"`
	Status GuardPolicyStatus `json:"status,omitempty"`
}

// GuardPolicyList is a list of GuardPolicy.
// +kubebuilder:object:root=true
type GuardPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GuardPolicy `json:"items"`
}
