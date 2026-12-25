package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ExecutionMode of a request.
// +kubebuilder:validation:Enum=live;batch
type ExecutionMode string

const (
	ExecutionModeLive  ExecutionMode = "live"
	ExecutionModeBatch ExecutionMode = "batch"
)

// TriggerMode says when a card fires.
// +kubebuilder:validation:Enum=always;keyword;semantic;hybrid
type TriggerMode string

const (
	TriggerAlways   TriggerMode = "always"
	TriggerKeyword  TriggerMode = "keyword"
	TriggerSemantic TriggerMode = "semantic"
	TriggerHybrid   TriggerMode = "hybrid"
)

// CardSlot is the place of a card in the prompt.
// +kubebuilder:validation:Enum=system-prefix;system-suffix;user-context
type CardSlot string

const (
	SlotSystemPrefix CardSlot = "system-prefix"
	SlotSystemSuffix CardSlot = "system-suffix"
	SlotUserContext  CardSlot = "user-context"
)

// CardScope restricts where a card applies.
type CardScope struct {
	// Domains the card applies to, or ["*"] for all of them.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	Domains []string `json:"domains"`
	// Subdomains the card applies to. Empty means all.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	Subdomains []string `json:"subdomains,omitempty"`
	// Tiers the card applies to. Empty means all.
	// +kubebuilder:validation:MaxItems=4
	// +optional
	Tiers []Tier `json:"tiers,omitempty"`
	// ExecutionModes the card applies to. Empty means both.
	// +kubebuilder:validation:MaxItems=2
	// +optional
	ExecutionModes []ExecutionMode `json:"executionModes,omitempty"`
}

// CardTrigger decides whether a card in scope is injected. It only ever sees text that was already redacted.
// +kubebuilder:validation:XValidation:rule="self.mode != 'keyword' || (has(self.keywords) && size(self.keywords) > 0)",message="keywords are required when trigger.mode is keyword"
// +kubebuilder:validation:XValidation:rule="self.mode != 'semantic' || (has(self.examples) && size(self.examples) > 0)",message="examples are required when trigger.mode is semantic"
// +kubebuilder:validation:XValidation:rule="self.mode != 'hybrid' || (has(self.keywords) && size(self.keywords) > 0) || (has(self.examples) && size(self.examples) > 0)",message="keywords or examples are required when trigger.mode is hybrid"
type CardTrigger struct {
	// +kubebuilder:default=always
	// +optional
	Mode TriggerMode `json:"mode,omitempty"`
	// Keywords for the keyword and hybrid modes.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	Keywords []string `json:"keywords,omitempty"`
	// Examples used to compute the vector of the card when an embeddings backend is available.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	// +optional
	Examples []string `json:"examples,omitempty"`
	// MinScore is the cosine similarity that fires the semantic and hybrid modes.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +kubebuilder:default=0.72
	// +optional
	MinScore *float64 `json:"minScore,omitempty"`
}

// CardPlacement says where the card goes and how much room it may take.
type CardPlacement struct {
	// +kubebuilder:default=system-suffix
	// +optional
	Slot CardSlot `json:"slot,omitempty"`
	// Priority orders cards, lowest first; ties are broken by name.
	// +kubebuilder:default=100
	// +optional
	Priority *int32 `json:"priority,omitempty"`
	// MaxTokenBudget caps the estimated tokens of this card; longer content is cut at a word boundary.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	// +kubebuilder:default=350
	// +optional
	MaxTokenBudget int32 `json:"maxTokenBudget,omitempty"`
}

// FactualCardSpec is a self-describing piece of verified context.
type FactualCardSpec struct {
	// +kubebuilder:default=true
	// +optional
	Enabled *bool     `json:"enabled,omitempty"`
	Scope   CardScope `json:"scope"`
	// +kubebuilder:default={mode: always}
	// +optional
	Trigger CardTrigger `json:"trigger,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Placement CardPlacement `json:"placement,omitempty"`
	// Content injected in the prompt, verbatim.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Content string `json:"content"`
}

// FactualCardStatus is the observed state of a FactualCard.
type FactualCardStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// ContentHash is the SHA-256 of the content.
	// +optional
	ContentHash string `json:"contentHash,omitempty"`
	// EstimatedTokens of the content, before any cut.
	// +optional
	EstimatedTokens int32 `json:"estimatedTokens,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// FactualCard injects verified facts into the requests it describes itself as relevant for.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=card,categories=topology
// +kubebuilder:printcolumn:name="Enabled",type=boolean,JSONPath=`.spec.enabled`
// +kubebuilder:printcolumn:name="Trigger",type=string,JSONPath=`.spec.trigger.mode`
// +kubebuilder:printcolumn:name="Slot",type=string,JSONPath=`.spec.placement.slot`
// +kubebuilder:printcolumn:name="Priority",type=integer,JSONPath=`.spec.placement.priority`
// +kubebuilder:printcolumn:name="Tokens",type=integer,JSONPath=`.status.estimatedTokens`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type FactualCard struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FactualCardSpec   `json:"spec"`
	Status FactualCardStatus `json:"status,omitempty"`
}

// FactualCardList is a list of FactualCard.
// +kubebuilder:object:root=true
type FactualCardList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FactualCard `json:"items"`
}
