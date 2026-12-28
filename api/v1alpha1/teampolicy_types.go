package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// TeamEndpoint is an API of the gateway that a team can be allowed to use.
// +kubebuilder:validation:Enum=chat;responses;messages;systemOne;images;batch
type TeamEndpoint string

// TeamMatch selects the members of a team by the claims of their token.
// +kubebuilder:validation:XValidation:rule="(has(self.default) && self.default) || (has(self.oidcGroups) && size(self.oidcGroups) > 0) || (has(self.oidcSubjects) && size(self.oidcSubjects) > 0)",message="set oidcGroups, oidcSubjects or default"
type TeamMatch struct {
	// OIDCGroups: a user in any of these groups is a member.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	// +listType=set
	// +optional
	OIDCGroups []string `json:"oidcGroups,omitempty"`
	// OIDCSubjects are "sub" claims. Names and e-mail addresses do not count: users can change them at some providers.
	// +kubebuilder:validation:MaxItems=1024
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	// +listType=set
	// +optional
	OIDCSubjects []string `json:"oidcSubjects,omitempty"`
	// Default applies the policy to the callers that no other policy matches, those with an API key included. When a gateway has
	// policies but no default, OIDC users that match none are refused with 403.
	// +optional
	Default bool `json:"default,omitempty"`
}

// TeamAccess limits what a team can use.
type TeamAccess struct {
	// MaxTier is the most capable tier of backends that the team reaches. Omitted means no limit.
	// +optional
	MaxTier Tier `json:"maxTier,omitempty"`
	// AllowedDomains by name. Requests that are routed to another domain, the default one included, are refused. Empty allows all.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +listType=set
	// +optional
	AllowedDomains []string `json:"allowedDomains,omitempty"`
	// AllowedEndpoints of the gateway. Empty allows all.
	// +kubebuilder:validation:MaxItems=6
	// +listType=set
	// +optional
	AllowedEndpoints []TeamEndpoint `json:"allowedEndpoints,omitempty"`
	// MaxReqCostUSD replaces the cap per request of the GuardPolicy. 0 means no cap.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxReqCostUSD *float64 `json:"maxReqCostUSD,omitempty"`
}

// BudgetWindow is a sliding window.
// +kubebuilder:validation:Enum="24h";"7d";"30d"
type BudgetWindow string

// BudgetSoftAction is what happens from the soft threshold on.
// +kubebuilder:validation:Enum=downgrade-to-tier;local-only;alert-only
type BudgetSoftAction string

// BudgetHardAction is what happens from the hard threshold on.
// +kubebuilder:validation:Enum=block-429;local-only
type BudgetHardAction string

const (
	SoftActionDowngrade BudgetSoftAction = "downgrade-to-tier"
	SoftActionLocalOnly BudgetSoftAction = "local-only"
	SoftActionAlertOnly BudgetSoftAction = "alert-only"
	HardActionBlock     BudgetHardAction = "block-429"
	HardActionLocalOnly BudgetHardAction = "local-only"
)

// TeamBudget limits what a team spends in a sliding window. It needs spec.budgets of the gateway, and applies to each gateway that
// selects the policy on its own.
// +kubebuilder:validation:XValidation:rule="!has(self.enabled) || !self.enabled || (has(self.limitUSD) && self.limitUSD > 0.0)",message="limitUSD must be greater than 0 when budget.enabled is true"
// +kubebuilder:validation:XValidation:rule="!has(self.softThresholdPct) || !has(self.hardThresholdPct) || self.hardThresholdPct >= self.softThresholdPct",message="hardThresholdPct must not be lower than softThresholdPct"
type TeamBudget struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:default="24h"
	// +optional
	Window BudgetWindow `json:"window,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	LimitUSD float64 `json:"limitUSD,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=99
	// +kubebuilder:default=80
	// +optional
	SoftThresholdPct int32 `json:"softThresholdPct,omitempty"`
	// +kubebuilder:default=downgrade-to-tier
	// +optional
	SoftAction BudgetSoftAction `json:"softAction,omitempty"`
	// SoftMaxTier is the tier limit while softAction downgrade-to-tier applies.
	// +kubebuilder:default=base
	// +optional
	SoftMaxTier Tier `json:"softMaxTier,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=100
	// +optional
	HardThresholdPct int32 `json:"hardThresholdPct,omitempty"`
	// +kubebuilder:default=block-429
	// +optional
	HardAction BudgetHardAction `json:"hardAction,omitempty"`
}

// TeamPolicySpec configures the access and the budget of a team.
type TeamPolicySpec struct {
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// Priority decides between the policies that match a user: the lowest one applies, alone. Equal ones are ordered by name.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	// +kubebuilder:default=100
	// +optional
	Priority *int32    `json:"priority,omitempty"`
	Match    TeamMatch `json:"match"`
	// +kubebuilder:default={}
	// +optional
	Access TeamAccess `json:"access,omitempty"`
	// +optional
	Budget *TeamBudget `json:"budget,omitempty"`
}

// BudgetState of a team.
// +kubebuilder:validation:Enum=normal;soft-degraded;hard-blocked;metrics-unavailable
type BudgetState string

const (
	BudgetNormal             BudgetState = "normal"
	BudgetSoftDegraded       BudgetState = "soft-degraded"
	BudgetHardBlocked        BudgetState = "hard-blocked"
	BudgetMetricsUnavailable BudgetState = "metrics-unavailable"
)

// TeamPolicyStatus is the observed state of a TeamPolicy. With several gateways it shows the one that uses most of its budget.
type TeamPolicyStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// CurrentSpendUSD in the window. It follows changes of one percentage point or more, and stays at the last known value while the
	// metrics are unavailable.
	// +optional
	CurrentSpendUSD float64 `json:"currentSpendUSD,omitempty"`
	// +optional
	UtilizationPct float64 `json:"utilizationPct,omitempty"`
	// EnforcementState is what the gateway enforces. While the metrics are unavailable, onMetricsUnavailable keep-last goes on with the
	// last state and the BudgetEvaluated condition says why; the other policies set metrics-unavailable.
	// +optional
	EnforcementState BudgetState `json:"enforcementState,omitempty"`
	// LastEvaluatedAt is the time of a successful evaluation. It moves with the numbers, and every ten minutes while they stay.
	// +optional
	LastEvaluatedAt *metav1.Time `json:"lastEvaluatedAt,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// TeamPolicy gives the members of OIDC groups their access and budget, without a Secret per user.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=teampolicies,shortName=tp,categories=topology
// +kubebuilder:printcolumn:name="Team",type=string,JSONPath=`.spec.match.oidcGroups`
// +kubebuilder:printcolumn:name="Priority",type=integer,JSONPath=`.spec.priority`
// +kubebuilder:printcolumn:name="Max-Tier",type=string,JSONPath=`.spec.access.maxTier`
// +kubebuilder:printcolumn:name="Limit",type=number,JSONPath=`.spec.budget.limitUSD`
// +kubebuilder:printcolumn:name="Spend",type=number,JSONPath=`.status.currentSpendUSD`
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.enforcementState`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type TeamPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TeamPolicySpec   `json:"spec"`
	Status TeamPolicyStatus `json:"status,omitempty"`
}

// TeamPolicyList is a list of TeamPolicy.
// +kubebuilder:object:root=true
type TeamPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TeamPolicy `json:"items"`
}
