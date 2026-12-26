package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// AuthMode says how the gateway authenticates against a backend.
// +kubebuilder:validation:Enum=secret;passthrough;none
type AuthMode string

const (
	AuthModeSecret      AuthMode = "secret"
	AuthModePassthrough AuthMode = "passthrough"
	AuthModeNone        AuthMode = "none"
)

// Capability is a kind of request a backend can serve.
// +kubebuilder:validation:Enum=chat;vision;diffusion;embeddings;decision;batch;responses;messages
type Capability string

const (
	CapabilityChat       Capability = "chat"
	CapabilityVision     Capability = "vision"
	CapabilityDiffusion  Capability = "diffusion"
	CapabilityEmbeddings Capability = "embeddings"
	CapabilityDecision   Capability = "decision"
	CapabilityBatch      Capability = "batch"
	// CapabilityResponses: the backend serves the OpenAI Responses API itself. Without it, requests are translated for "chat".
	CapabilityResponses Capability = "responses"
	// CapabilityMessages: the backend serves the Anthropic Messages API, natively with protocol "anthropic", translated otherwise.
	CapabilityMessages Capability = "messages"
)

// BackendProtocol is the family of APIs that a backend speaks.
// +kubebuilder:validation:Enum=openai;anthropic
type BackendProtocol string

const (
	ProtocolOpenAI    BackendProtocol = "openai"
	ProtocolAnthropic BackendProtocol = "anthropic"
)

// BackendAuth configures the credentials sent to the backend.
// +kubebuilder:validation:XValidation:rule="self.mode != 'secret' || has(self.tokenSecretRef)",message="tokenSecretRef is required when auth.mode is secret"
type BackendAuth struct {
	// Mode: "secret" sends the token of tokenSecretRef, "passthrough" forwards the credentials of the client, "none" sends nothing.
	// +kubebuilder:default=secret
	// +optional
	Mode AuthMode `json:"mode,omitempty"`
	// TokenSecretRef points at the bearer token. Required when mode is "secret".
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`
}

// BackendModels names the upstream model used for each capability.
type BackendModels struct {
	// +optional
	Chat string `json:"chat,omitempty"`
	// +optional
	Vision string `json:"vision,omitempty"`
	// +optional
	Diffusion string `json:"diffusion,omitempty"`
	// +optional
	Embeddings string `json:"embeddings,omitempty"`
	// +optional
	Decision string `json:"decision,omitempty"`
	// Responses is used for /v1/responses. Defaults to the chat model.
	// +optional
	Responses string `json:"responses,omitempty"`
	// Messages is used for /v1/messages. Defaults to the chat model.
	// +optional
	Messages string `json:"messages,omitempty"`
}

// BackendDecision configures the System 1 endpoint of the backend.
type BackendDecision struct {
	// Endpoint path, relative to baseURL.
	// +kubebuilder:validation:Enum=/systemone;/decisions
	// +kubebuilder:default=/systemone
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// TimeoutSeconds of one System 1 call.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=600
	// +kubebuilder:default=10
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
}

// BackendDiffusion configures image generation.
type BackendDiffusion struct {
	// Endpoint path, relative to baseURL.
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9_./-]*$`
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:default=/images/generations
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// DefaultSize is used when the client sends none.
	// +kubebuilder:validation:Pattern=`^[0-9]{2,5}x[0-9]{2,5}$`
	// +kubebuilder:default="1024x1024"
	// +optional
	DefaultSize string `json:"defaultSize,omitempty"`
	// MaxSteps caps the number of inference steps a client may ask for.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +kubebuilder:default=28
	// +optional
	MaxSteps int32 `json:"maxSteps,omitempty"`
}

// BatchMode says which batch flavours a backend takes part in.
// +kubebuilder:validation:Enum=provider-batch-api;offpeak-window;both
type BatchMode string

const (
	BatchModeProvider BatchMode = "provider-batch-api"
	BatchModeOffpeak  BatchMode = "offpeak-window"
	BatchModeBoth     BatchMode = "both"
)

// BackendBatch configures asynchronous work.
type BackendBatch struct {
	// +kubebuilder:default=offpeak-window
	// +optional
	Mode BatchMode `json:"mode,omitempty"`
	// ProviderEndpoint is the native batch API of the provider, relative to baseURL.
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9_./-]*$`
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:default=/batches
	// +optional
	ProviderEndpoint string `json:"providerEndpoint,omitempty"`
	// WindowUTC is the daily window in which stored tasks may run, as HH:MM-HH:MM in UTC. It may cross midnight.
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]-([01][0-9]|2[0-3]):[0-5][0-9]$`
	// +kubebuilder:default="00:30-08:30"
	// +optional
	WindowUTC string `json:"windowUTC,omitempty"`
	// MaxConcurrency of stored tasks against this backend.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1024
	// +kubebuilder:default=8
	// +optional
	MaxConcurrency int32 `json:"maxConcurrency,omitempty"`
	// RetentionHours keeps finished tasks this long before they are purged.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8760
	// +kubebuilder:default=72
	// +optional
	RetentionHours int32 `json:"retentionHours,omitempty"`
	// DiscountFactor multiplies the price of batch work (0.5 = half price).
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +kubebuilder:default=0.5
	// +optional
	DiscountFactor *float64 `json:"discountFactor,omitempty"`
}

// BackendPricing is used by the FinOps guard. USD per million tokens, and per thousand System 1 calls.
type BackendPricing struct {
	// +kubebuilder:validation:Minimum=0
	// +optional
	InputPer1M float64 `json:"inputPer1M,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	CachedPer1M float64 `json:"cachedPer1M,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	OutputPer1M float64 `json:"outputPer1M,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	DecisionPer1KCalls float64 `json:"decisionPer1KCalls,omitempty"`
}

// CircuitBreakerSpec configures the per-backend circuit breaker.
type CircuitBreakerSpec struct {
	// FailureThreshold is the number of consecutive failures that opens the circuit.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=3
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
	// OpenDurationSeconds before a probe request is let through.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=30
	// +optional
	OpenDurationSeconds int32 `json:"openDurationSeconds,omitempty"`
}

// InferenceBackendSpec describes one OpenAI-compatible endpoint.
// +kubebuilder:validation:XValidation:rule="!has(self.protocol) || self.protocol != 'anthropic' || self.capabilities.all(c, c == 'messages' || c == 'vision')",message="a backend with protocol anthropic only serves the capabilities messages and vision"
type InferenceBackendSpec struct {
	// BaseURL of the OpenAI-compatible API, usually ending in /v1.
	// +kubebuilder:validation:Pattern=`^https?://[^\s/?#@]+(/[^\s?#]*)?$`
	// +kubebuilder:validation:MaxLength=2048
	BaseURL string `json:"baseURL"`
	// Auth against the backend. Required, so that a backend without credentials says so with mode "none".
	Auth BackendAuth `json:"auth"`
	// Protocol: "anthropic" backends get /v1/messages requests in their own format, with the token in x-api-key. For "openai"
	// backends those requests are translated to chat completions.
	// +kubebuilder:default=openai
	// +optional
	Protocol BackendProtocol `json:"protocol,omitempty"`
	// Local marks a backend that stays inside the trust boundary: it may serve GDPR Art. 9 traffic when the GuardPolicy allows it.
	// +optional
	Local bool `json:"local,omitempty"`
	// Tier of the models behind this backend.
	// +kubebuilder:default=base
	// +optional
	Tier Tier `json:"tier,omitempty"`
	// Capabilities served by this backend.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +listType=set
	Capabilities []Capability `json:"capabilities"`
	// Models used for each capability.
	// +optional
	Models BackendModels `json:"models,omitempty"`
	// Decision settings, used when capabilities include "decision".
	// +optional
	Decision *BackendDecision `json:"decision,omitempty"`
	// Diffusion settings, used when capabilities include "diffusion".
	// +optional
	Diffusion *BackendDiffusion `json:"diffusion,omitempty"`
	// Batch settings, used when capabilities include "batch".
	// +optional
	Batch *BackendBatch `json:"batch,omitempty"`
	// Pricing used by the FinOps guard.
	// +optional
	Pricing BackendPricing `json:"pricing,omitempty"`
	// TimeoutSeconds bounds a whole JSON call, and the silence between two events of a stream.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=60
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
	// CircuitBreaker of this backend.
	// +kubebuilder:default={}
	// +optional
	CircuitBreaker CircuitBreakerSpec `json:"circuitBreaker,omitempty"`
}

// InferenceBackendStatus is the observed state of an InferenceBackend.
type InferenceBackendStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// InferenceBackend is an OpenAI-compatible endpoint plus the Secret that holds its token.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ib,categories=topology
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.spec.baseURL`
// +kubebuilder:printcolumn:name="Tier",type=string,JSONPath=`.spec.tier`
// +kubebuilder:printcolumn:name="Local",type=boolean,JSONPath=`.spec.local`
// +kubebuilder:printcolumn:name="Capabilities",type=string,JSONPath=`.spec.capabilities`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type InferenceBackend struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   InferenceBackendSpec   `json:"spec"`
	Status InferenceBackendStatus `json:"status,omitempty"`
}

// InferenceBackendList is a list of InferenceBackend.
// +kubebuilder:object:root=true
type InferenceBackendList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InferenceBackend `json:"items"`
}
