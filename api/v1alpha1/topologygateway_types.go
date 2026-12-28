package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GatewayImage selects the data-plane image.
type GatewayImage struct {
	// +kubebuilder:default="ghcr.io/theunixroot/topology-gateway"
	// +kubebuilder:validation:MinLength=1
	// +optional
	Repository string `json:"repository,omitempty"`
	// Tag of the image, or a digest when it starts with "sha256:".
	// +kubebuilder:default=latest
	// +kubebuilder:validation:MinLength=1
	// +optional
	Tag string `json:"tag,omitempty"`
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +kubebuilder:default=IfNotPresent
	// +optional
	PullPolicy corev1.PullPolicy `json:"pullPolicy,omitempty"`
}

// GatewayBackendRef points at an InferenceBackend of the same namespace.
type GatewayBackendRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Priority, lowest first, among the backends of the same tier.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Priority *int32 `json:"priority,omitempty"`
}

// RoutingMode of the System 0 router.
// +kubebuilder:validation:Enum=auto;semantic;lexical
type RoutingMode string

const (
	RoutingModeAuto     RoutingMode = "auto"
	RoutingModeSemantic RoutingMode = "semantic"
	RoutingModeLexical  RoutingMode = "lexical"
)

// GatewayRouting configures the System 0 router.
type GatewayRouting struct {
	// Mode: "auto" uses embeddings when a backend offers them and falls back to keywords, "lexical" never calls embeddings.
	// +kubebuilder:default=auto
	// +optional
	Mode RoutingMode `json:"mode,omitempty"`
	// EmbeddingBackendRef is the InferenceBackend used for embeddings. Defaults to the first one with that capability.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	EmbeddingBackendRef string `json:"embeddingBackendRef,omitempty"`
	// VSREnabled turns on the signal-driven tier selector.
	// +kubebuilder:default=true
	// +optional
	VSREnabled *bool `json:"vsrEnabled,omitempty"`
	// HybridMargin is the score gap under which the two best domains are combined.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +kubebuilder:default=0.06
	// +optional
	HybridMargin *float64 `json:"hybridMargin,omitempty"`
	// SessionPinningTTLSeconds keeps a conversation on its domain. 0 disables pinning.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=604800
	// +kubebuilder:default=1800
	// +optional
	SessionPinningTTLSeconds *int32 `json:"sessionPinningTTLSeconds,omitempty"`
	// CacheMaxEntries of the tenant-isolated embedding cache. 0 disables it.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	// +kubebuilder:default=2048
	// +optional
	CacheMaxEntries *int32 `json:"cacheMaxEntries,omitempty"`
	// DefaultDomain is reported when no domain matches.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:default=general
	// +optional
	DefaultDomain string `json:"defaultDomain,omitempty"`
	// SystemIdentityPrompt opens every system message.
	// +kubebuilder:validation:MaxLength=32768
	// +optional
	SystemIdentityPrompt string `json:"systemIdentityPrompt,omitempty"`
	// MaxCardTokensPerRequest is the budget shared by all the cards of one request.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	// +kubebuilder:default=1200
	// +optional
	MaxCardTokensPerRequest *int32 `json:"maxCardTokensPerRequest,omitempty"`
}

// OffpeakBatch deploys the light task store.
type OffpeakBatch struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Schedule of the CronJob that drains the store.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:default="30 0 * * *"
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// StorageSize of the persistent volume, as a Kubernetes quantity.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|Pi|k|M|G|T|P)?$`
	// +kubebuilder:default="2Gi"
	// +optional
	StorageSize string `json:"storageSize,omitempty"`
	// StorageClassName of the volume. Empty uses the cluster default.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	StorageClassName string `json:"storageClassName,omitempty"`
}

// BatchEndpoints configures asynchronous work.
type BatchEndpoints struct {
	// Enabled exposes /v1/batches (provider passthrough) and /v1/batch/tasks.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Offpeak OffpeakBatch `json:"offpeak,omitempty"`
}

// GatewayEndpoints selects the exposed APIs.
type GatewayEndpoints struct {
	// +kubebuilder:default=true
	// +optional
	Chat *bool `json:"chat,omitempty"`
	// +kubebuilder:default=true
	// +optional
	SystemOne *bool `json:"systemOne,omitempty"`
	// +kubebuilder:default=true
	// +optional
	Images *bool `json:"images,omitempty"`
	// Responses exposes the OpenAI Responses API, POST /v1/responses.
	// +kubebuilder:default=true
	// +optional
	Responses *bool `json:"responses,omitempty"`
	// Messages exposes the Anthropic Messages API, POST /v1/messages.
	// +kubebuilder:default=true
	// +optional
	Messages *bool `json:"messages,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Batch BatchEndpoints `json:"batch,omitempty"`
}

// JWTAlgorithm that may sign a token. Symmetric algorithms and "none" do not exist here on purpose: the keys of a provider are public.
// +kubebuilder:validation:Enum=RS256;RS384;RS512;PS256;PS384;PS512;ES256;ES384;ES512;EdDSA
type JWTAlgorithm string

// OIDCAuth accepts the JSON Web Tokens of an OpenID Connect provider. The pods verify them in memory: no Secret, database or call
// per user.
// +kubebuilder:validation:XValidation:rule="!has(self.enabled) || !self.enabled || (has(self.issuerURL) && size(self.issuerURL) > 0 && has(self.audience) && size(self.audience) > 0)",message="issuerURL and audience are required when oidc.enabled is true"
type OIDCAuth struct {
	// Enabled requires a valid token on the data-plane port, also when gatewayAuth.enabled is false.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// IssuerURL must equal the "iss" claim, character by character.
	// +kubebuilder:validation:Pattern=`^(https?://[^\s?#@]+)?$`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	IssuerURL string `json:"issuerURL,omitempty"`
	// JWKSURL of the public keys. Empty finds it through /.well-known/openid-configuration of the issuer.
	// +kubebuilder:validation:Pattern=`^(https?://[^\s#@]+)?$`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	JWKSURL string `json:"jwksURL,omitempty"`
	// Audience that the "aud" claim must contain.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Audience string `json:"audience,omitempty"`
	// AllowedAlgorithms of the signature.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:default={"RS256","ES256","EdDSA"}
	// +listType=set
	// +optional
	AllowedAlgorithms []JWTAlgorithm `json:"allowedAlgorithms,omitempty"`
	// UsernameClaim names the user. "sub" is used when the token does not have it.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:default=email
	// +optional
	UsernameClaim string `json:"usernameClaim,omitempty"`
	// GroupsClaim holds the groups that TeamPolicies match. A dotted path such as realm_access.roles reaches a nested claim.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:default=groups
	// +optional
	GroupsClaim string `json:"groupsClaim,omitempty"`
	// JWKSRefreshSeconds is how often the keys are read again.
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=86400
	// +kubebuilder:default=300
	// +optional
	JWKSRefreshSeconds int32 `json:"jwksRefreshSeconds,omitempty"`
	// ClockSkewSeconds tolerated in "exp" and "nbf".
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=300
	// +kubebuilder:default=30
	// +optional
	ClockSkewSeconds *int32 `json:"clockSkewSeconds,omitempty"`
	// AllowAPIKeyFallback also accepts the keys of apiKeySecretRef.
	// +optional
	AllowAPIKeyFallback bool `json:"allowAPIKeyFallback,omitempty"`
}

// GatewayAuth protects the data-plane port.
// +kubebuilder:validation:XValidation:rule="!has(self.enabled) || !self.enabled || (has(self.oidc) && has(self.oidc.enabled) && self.oidc.enabled) || (has(self.apiKeySecretRef) && has(self.apiKeySecretRef.name) && size(self.apiKeySecretRef.name) > 0)",message="apiKeySecretRef is required when gatewayAuth.enabled is true"
// +kubebuilder:validation:XValidation:rule="!has(self.oidc) || !has(self.oidc.enabled) || !self.oidc.enabled || !has(self.oidc.allowAPIKeyFallback) || !self.oidc.allowAPIKeyFallback || (has(self.apiKeySecretRef) && has(self.apiKeySecretRef.name) && size(self.apiKeySecretRef.name) > 0)",message="apiKeySecretRef is required when oidc.allowAPIKeyFallback is true"
type GatewayAuth struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// APIKeySecretRef holds the accepted bearer keys, one per line. With OIDC they only open the port when oidc.allowAPIKeyFallback is
	// set, and the off-peak store needs them in any case: they are what it shares with the gateway.
	// +optional
	APIKeySecretRef *OptionalSecretKeyRef `json:"apiKeySecretRef,omitempty"`
	// OIDC is single sign-on with the identity provider of the company.
	// +optional
	OIDC *OIDCAuth `json:"oidc,omitempty"`
}

// MetricsUnavailablePolicy says what happens to budgets that cannot be evaluated.
// +kubebuilder:validation:Enum=keep-last;allow;degrade-to-local
type MetricsUnavailablePolicy string

const (
	MetricsKeepLast       MetricsUnavailablePolicy = "keep-last"
	MetricsAllow          MetricsUnavailablePolicy = "allow"
	MetricsDegradeToLocal MetricsUnavailablePolicy = "degrade-to-local"
)

// GatewayBudgets evaluates the budgets of the TeamPolicies from the cost metric of the pods in Prometheus.
// +kubebuilder:validation:XValidation:rule="!has(self.enabled) || !self.enabled || (has(self.prometheusURL) && size(self.prometheusURL) > 0)",message="prometheusURL is required when budgets.enabled is true"
type GatewayBudgets struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// PrometheusURL is the base of the HTTP API of Prometheus, Mimir, Thanos or VictoriaMetrics.
	// +kubebuilder:validation:Pattern=`^(https?://[^\s?#@]+)?$`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	PrometheusURL string `json:"prometheusURL,omitempty"`
	// AuthSecretRef holds a bearer token for it.
	// +optional
	AuthSecretRef *OptionalSecretKeyRef `json:"authSecretRef,omitempty"`
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=30
	// +optional
	EvaluationIntervalSeconds int32 `json:"evaluationIntervalSeconds,omitempty"`
	// UseRecordingRule reads topology_gateway_team_cost_usd_1h, which the PrometheusRule of the chart records, instead of the metric.
	// +optional
	UseRecordingRule bool `json:"useRecordingRule,omitempty"`
	// OnMetricsUnavailable: "keep-last" goes on with the last known decision, "allow" lifts the limits, "degrade-to-local" only leaves
	// the local backends.
	// +kubebuilder:default=keep-last
	// +optional
	OnMetricsUnavailable MetricsUnavailablePolicy `json:"onMetricsUnavailable,omitempty"`
}

// AdminAPI configures the headless admin port.
type AdminAPI struct {
	// CORSOrigins allowed to call the admin API from a browser. "*" allows any origin.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Pattern=`^(\*|https?://[^\s/]+)$`
	// +optional
	CORSOrigins []string `json:"corsOrigins,omitempty"`
	// AuthSecretRef holds the bearer key of /api/v1/*. Health probes stay open.
	// +optional
	AuthSecretRef *OptionalSecretKeyRef `json:"authSecretRef,omitempty"`
}

// GatewayService configures the Service.
type GatewayService struct {
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +kubebuilder:default=ClusterIP
	// +optional
	Type corev1.ServiceType `json:"type,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Port int32 `json:"port,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=9090
	// +optional
	AdminPort int32 `json:"adminPort,omitempty"`
}

// GatewayAutoscaling configures the HorizontalPodAutoscaler.
// +kubebuilder:validation:XValidation:rule="!has(self.minReplicas) || !has(self.maxReplicas) || self.minReplicas <= self.maxReplicas",message="minReplicas must not exceed maxReplicas"
type GatewayAutoscaling struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=2
	// +optional
	MinReplicas int32 `json:"minReplicas,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +kubebuilder:default=10
	// +optional
	MaxReplicas int32 `json:"maxReplicas,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=75
	// +optional
	TargetCPUUtilizationPercentage int32 `json:"targetCPUUtilizationPercentage,omitempty"`
}

// GatewayPDB configures the PodDisruptionBudget.
type GatewayPDB struct {
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=500
	// +kubebuilder:default=1
	// +optional
	MinAvailable *int32 `json:"minAvailable,omitempty"`
}

// GatewayNetworkPolicy configures the NetworkPolicy.
type GatewayNetworkPolicy struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// AllowExternalEgress lets the gateway reach any address. When false only cluster-internal destinations are allowed: with oidc the
	// identity provider must then run in the cluster too.
	// +kubebuilder:default=true
	// +optional
	AllowExternalEgress *bool `json:"allowExternalEgress,omitempty"`
}

// GatewayMetrics configures Prometheus scraping.
type GatewayMetrics struct {
	// Enabled adds the prometheus.io scrape annotations.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// ServiceMonitor creates a ServiceMonitor when the Prometheus Operator CRD is installed.
	// +optional
	ServiceMonitor bool `json:"serviceMonitor,omitempty"`
	// IncludeUserLabel adds the user to topology_gateway_cost_usd_total. That is personal data in Prometheus and one series per user.
	// +optional
	IncludeUserLabel bool `json:"includeUserLabel,omitempty"`
}

// TopologyGatewaySpec is the desired state of a gateway.
// +kubebuilder:validation:XValidation:rule="!has(self.gatewayAuth) || !has(self.gatewayAuth.oidc) || !has(self.gatewayAuth.oidc.enabled) || !self.gatewayAuth.oidc.enabled || !has(self.endpoints) || !has(self.endpoints.batch) || !has(self.endpoints.batch.enabled) || !self.endpoints.batch.enabled || !has(self.endpoints.batch.offpeak) || !has(self.endpoints.batch.offpeak.enabled) || !self.endpoints.batch.offpeak.enabled || (has(self.gatewayAuth.apiKeySecretRef) && has(self.gatewayAuth.apiKeySecretRef.name) && size(self.gatewayAuth.apiKeySecretRef.name) > 0)",message="with oidc, endpoints.batch.offpeak needs gatewayAuth.apiKeySecretRef: the key protects the task store"
type TopologyGatewaySpec struct {
	// Replicas of the stateless data plane. Ignored while autoscaling is enabled.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=2
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Image GatewayImage `json:"image,omitempty"`
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
	// Backends available to this gateway.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	Backends []GatewayBackendRef `json:"backends"`
	// PolicyRef is the name of a GuardPolicy. Without it the fail-closed defaults apply.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PolicyRef string `json:"policyRef,omitempty"`
	// DomainSelector picks the Domains of the namespace. Omitted or empty selects all of them.
	// +optional
	DomainSelector *metav1.LabelSelector `json:"domainSelector,omitempty"`
	// FactualCardSelector picks the FactualCards of the namespace. Omitted or empty selects all of them.
	// +optional
	FactualCardSelector *metav1.LabelSelector `json:"factualCardSelector,omitempty"`
	// LoRASelector picks LoRAAdapters, in addition to the ones referenced by the selected Domains.
	// +optional
	LoRASelector *metav1.LabelSelector `json:"loraSelector,omitempty"`
	// TeamPolicySelector picks the TeamPolicies of the namespace. Omitted or empty selects all of them.
	// +optional
	TeamPolicySelector *metav1.LabelSelector `json:"teamPolicySelector,omitempty"`
	// Budgets enforces the budgets of the TeamPolicies.
	// +optional
	Budgets *GatewayBudgets `json:"budgets,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Routing GatewayRouting `json:"routing,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Endpoints GatewayEndpoints `json:"endpoints,omitempty"`
	// +kubebuilder:default={}
	// +optional
	GatewayAuth GatewayAuth `json:"gatewayAuth,omitempty"`
	// +kubebuilder:default={}
	// +optional
	AdminAPI AdminAPI `json:"adminAPI,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Service GatewayService `json:"service,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Autoscaling GatewayAutoscaling `json:"autoscaling,omitempty"`
	// +kubebuilder:default={}
	// +optional
	PDB GatewayPDB `json:"pdb,omitempty"`
	// +kubebuilder:default={}
	// +optional
	NetworkPolicy GatewayNetworkPolicy `json:"networkPolicy,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Metrics GatewayMetrics `json:"metrics,omitempty"`
}

// TopologyGatewayStatus is the observed state of a gateway. It never holds secret material.
type TopologyGatewayStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`
	// +optional
	DesiredReplicas int32 `json:"desiredReplicas,omitempty"`
	// ConfigHash of the rendered gateway.yaml. It matches X-Topology-Config-Hash once the pods reloaded it.
	// +optional
	ConfigHash string `json:"configHash,omitempty"`
	// SecretHash is a salted digest that changes when a referenced Secret changes.
	// +optional
	SecretHash string `json:"secretHash,omitempty"`
	// +optional
	ResolvedBackends int32 `json:"resolvedBackends,omitempty"`
	// +optional
	ResolvedDomains int32 `json:"resolvedDomains,omitempty"`
	// +optional
	ResolvedCards int32 `json:"resolvedCards,omitempty"`
	// +optional
	ResolvedLoRAs int32 `json:"resolvedLoRAs,omitempty"`
	// +optional
	ResolvedTeams int32 `json:"resolvedTeams,omitempty"`
	// RoutingMode in effect: "semantic" when an embeddings backend is available, otherwise "lexical".
	// +optional
	RoutingMode string `json:"routingMode,omitempty"`
	// Endpoint of the data plane inside the cluster.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`
	// AdminEndpoint of the headless admin API inside the cluster.
	// +optional
	AdminEndpoint string `json:"adminEndpoint,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// TopologyGateway is a highly available, stateless LLM gateway.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=topologygateways,shortName=tgw,categories=topology
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.status.desiredReplicas`
// +kubebuilder:printcolumn:name="Backends",type=integer,JSONPath=`.status.resolvedBackends`
// +kubebuilder:printcolumn:name="Domains",type=integer,JSONPath=`.status.resolvedDomains`
// +kubebuilder:printcolumn:name="Cards",type=integer,JSONPath=`.status.resolvedCards`
// +kubebuilder:printcolumn:name="Teams",type=integer,JSONPath=`.status.resolvedTeams`,priority=1
// +kubebuilder:printcolumn:name="Routing",type=string,JSONPath=`.status.routingMode`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`,priority=1
// +kubebuilder:printcolumn:name="Degraded",type=string,JSONPath=`.status.conditions[?(@.type=="Degraded")].status`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type TopologyGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TopologyGatewaySpec   `json:"spec"`
	Status TopologyGatewayStatus `json:"status,omitempty"`
}

// TopologyGatewayList is a list of TopologyGateway.
// +kubebuilder:object:root=true
type TopologyGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TopologyGateway `json:"items"`
}
