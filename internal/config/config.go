// Package config defines gateway.yaml, the contract between the operator (which renders it) and the data plane
// (which loads it). It never holds credentials: every backend names a file of the secrets directory instead.
package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sigs.k8s.io/yaml"
)

// Version of the schema written by this release.
const Version = "v1alpha1"

// Names of the files of the secrets directory that do not belong to a backend. A leading underscore cannot appear in the
// name of a Kubernetes object, so they never collide with a backend.
const (
	GatewayKeysFile = "_gateway-api-keys"
	AdminKeyFile    = "_admin-api-key"
)

// Tiers, from cheapest to most capable.
const (
	TierS    = "s"
	TierBase = "base"
	TierXL   = "xl"
	TierXXL  = "xxl"
)

// Tiers is the ladder in ascending order.
var Tiers = []string{TierS, TierBase, TierXL, TierXXL}

// TierRank returns the position of a tier in the ladder, or -1.
func TierRank(t string) int {
	for i, x := range Tiers {
		if x == t {
			return i
		}
	}
	return -1
}

// Capabilities of a backend.
const (
	CapChat       = "chat"
	CapVision     = "vision"
	CapDiffusion  = "diffusion"
	CapEmbeddings = "embeddings"
	CapDecision   = "decision"
	CapBatch      = "batch"
	CapResponses  = "responses"
	CapMessages   = "messages"
)

// Protocols of a backend.
const (
	ProtocolOpenAI    = "openai"
	ProtocolAnthropic = "anthropic"
)

// Dialects are the APIs of coding agents, besides chat completions. They are also the wire formats a backend may speak.
const (
	DialectChat      = "" // every endpoint of the first release
	DialectResponses = "responses"
	DialectMessages  = "messages"
)

// EndpointNames that a team policy can allow.
var EndpointNames = []string{"chat", "responses", "messages", "systemOne", "images", "batch"}

// Budget states of a team.
const (
	BudgetNormal      = "normal"
	BudgetSoft        = "soft-degraded"
	BudgetHard        = "hard-blocked"
	BudgetUnavailable = "metrics-unavailable"
)

// Budget actions: what the data plane does with the requests of a team.
const (
	ActionNone      = ""
	ActionDowngrade = "downgrade-to-tier"
	ActionLocalOnly = "local-only"
	ActionAlert     = "alert-only"
	ActionBlock     = "block-429"
)

// JWTAlgorithms that can be allowed. A key set is public, so symmetric algorithms and "none" can never be right.
var JWTAlgorithms = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}

// Authentication modes of a backend.
const (
	AuthSecret      = "secret"
	AuthPassthrough = "passthrough"
	AuthNone        = "none"
)

// Batch modes of a backend.
const (
	BatchProvider = "provider-batch-api"
	BatchOffpeak  = "offpeak-window"
	BatchBoth     = "both"
)

// Card slots.
const (
	SlotSystemPrefix = "system-prefix"
	SlotSystemSuffix = "system-suffix"
	SlotUserContext  = "user-context"
)

// Card trigger modes.
const (
	TriggerAlways   = "always"
	TriggerKeyword  = "keyword"
	TriggerSemantic = "semantic"
	TriggerHybrid   = "hybrid"
)

// Execution modes.
const (
	ModeLive  = "live"
	ModeBatch = "batch"
)

// Routing modes.
const (
	RoutingAuto     = "auto"
	RoutingSemantic = "semantic"
	RoutingLexical  = "lexical"
)

// Art9Categories is the closed list of special categories the detector knows.
var Art9Categories = []string{"BIOMETRIC_GENETIC", "HEALTH", "POLITICAL", "RELIGION", "SEXUAL_ORIENTATION", "UNION"}

// GatewayConfig is the root of gateway.yaml.
type GatewayConfig struct {
	Version   string    `json:"version"`
	Name      string    `json:"name"`
	Namespace string    `json:"namespace,omitempty"`
	Backends  []Backend `json:"backends"`
	LoRAs     []LoRA    `json:"loras,omitempty"`
	Domains   []Domain  `json:"domains,omitempty"`
	Cards     []Card    `json:"cards,omitempty"`
	Teams     []Team    `json:"teams,omitempty"`
	Policy    Policy    `json:"policy"`
	Routing   Routing   `json:"routing"`
	Endpoints Endpoints `json:"endpoints"`
	Auth      Auth      `json:"auth"`
	Admin     Admin     `json:"admin"`
	Metrics   Metrics   `json:"metrics,omitzero"`
}

// Metrics of the data plane.
type Metrics struct {
	// IncludeUserLabel adds the name of the user to the cost metric. It is personal data, and every user is a series.
	IncludeUserLabel bool `json:"includeUserLabel,omitempty"`
}

// Team is one TeamPolicy: what the members of some groups may use, and what their budget says now.
type Team struct {
	Name     string   `json:"name"`
	Priority int      `json:"priority"`           // the lowest one wins when several match, then the name
	Groups   []string `json:"groups,omitempty"`   // any of them
	Subjects []string `json:"subjects,omitempty"` // "sub" claims
	Default  bool     `json:"default,omitempty"`  // for the callers that no other team matches

	MaxTier          string   `json:"maxTier,omitempty"`          // "" = no limit
	AllowedDomains   []string `json:"allowedDomains,omitempty"`   // empty = all
	AllowedEndpoints []string `json:"allowedEndpoints,omitempty"` // of EndpointNames; empty = all
	MaxReqCostUSD    *float64 `json:"maxReqCostUSD,omitempty"`    // replaces the cap of the policy

	Budget *TeamBudget `json:"budget,omitempty"`
}

// TeamBudget is what the operator found out in Prometheus. The data plane only applies Action: it never adds up spending.
type TeamBudget struct {
	State   string `json:"state"`
	Action  string `json:"action,omitempty"`
	MaxTier string `json:"maxTier,omitempty"` // for ActionDowngrade

	// For the admin API. They change with the state and in steps, not with every evaluation, because each change is a reload.
	Window         string  `json:"window"`
	LimitUSD       float64 `json:"limitUSD"`
	SpendUSD       float64 `json:"spendUSD"`
	UtilizationPct float64 `json:"utilizationPct"`
}

// Backend is one OpenAI-compatible endpoint.
type Backend struct {
	Name    string `json:"name"`
	BaseURL string `json:"baseURL"`
	// Auth is secret, passthrough or none. With "secret" the token is the content of TokenFile in the secrets directory.
	Auth      string `json:"auth"`
	TokenFile string `json:"tokenFile,omitempty"`
	Local     bool   `json:"local,omitempty"`
	Tier      string `json:"tier"`
	Priority  int    `json:"priority"`

	// Protocol is openai or anthropic. "" = openai, and is what gets published for it.
	Protocol string `json:"protocol,omitempty"`

	Capabilities []string  `json:"capabilities"`
	Models       Models    `json:"models"`
	Decision     Decision  `json:"decision"`
	Diffusion    Diffusion `json:"diffusion"`
	Batch        Batch     `json:"batch"`
	Pricing      Pricing   `json:"pricing"`

	TimeoutSeconds int     `json:"timeoutSeconds"`
	Breaker        Breaker `json:"circuitBreaker"`
}

// Models per capability.
type Models struct {
	Chat       string `json:"chat,omitempty"`
	Vision     string `json:"vision,omitempty"`
	Diffusion  string `json:"diffusion,omitempty"`
	Embeddings string `json:"embeddings,omitempty"`
	Decision   string `json:"decision,omitempty"`
	Responses  string `json:"responses,omitempty"`
	Messages   string `json:"messages,omitempty"`
}

// Decision (System 1) settings.
type Decision struct {
	Endpoint       string `json:"endpoint,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

// Diffusion settings.
type Diffusion struct {
	Endpoint    string `json:"endpoint,omitempty"`
	DefaultSize string `json:"defaultSize,omitempty"`
	MaxSteps    int    `json:"maxSteps,omitempty"`
}

// Batch settings.
type Batch struct {
	Mode             string `json:"mode,omitempty"`
	ProviderEndpoint string `json:"providerEndpoint,omitempty"`
	WindowUTC        string `json:"windowUTC,omitempty"`
	MaxConcurrency   int    `json:"maxConcurrency,omitempty"`
	RetentionHours   int    `json:"retentionHours,omitempty"`
	// DiscountFactor multiplies the price of batch work. Unset means 1 (no discount).
	DiscountFactor *float64 `json:"discountFactor,omitempty"`
}

// Pricing in USD per million tokens, and per thousand System 1 calls.
type Pricing struct {
	InputPer1M         float64 `json:"inputPer1M,omitempty"`
	CachedPer1M        float64 `json:"cachedPer1M,omitempty"`
	OutputPer1M        float64 `json:"outputPer1M,omitempty"`
	DecisionPer1KCalls float64 `json:"decisionPer1KCalls,omitempty"`
}

// Breaker settings.
type Breaker struct {
	FailureThreshold    int `json:"failureThreshold"`
	OpenDurationSeconds int `json:"openDurationSeconds"`
}

// LoRA is one adapter.
type LoRA struct {
	Name          string `json:"name"`
	Backend       string `json:"backend"`
	AdapterName   string `json:"adapterName"`
	InjectionMode string `json:"injectionMode"` // header | model-name
	HeaderName    string `json:"headerName,omitempty"`
	Version       string `json:"version,omitempty"`
	Fallback      string `json:"fallbackPolicy"` // base-model | fail
}

// Domain is one routing target.
type Domain struct {
	Name          string      `json:"name"`
	Description   string      `json:"description,omitempty"`
	Keywords      []string    `json:"keywords,omitempty"`
	Examples      []string    `json:"examples,omitempty"`
	PreferredTier string      `json:"preferredTier,omitempty"`
	LoRA          string      `json:"lora,omitempty"`
	SystemPrompt  string      `json:"systemPrompt,omitempty"`
	Subdomains    []Subdomain `json:"subdomains,omitempty"`
}

// Subdomain is the second level.
type Subdomain struct {
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	Keywords     []string `json:"keywords,omitempty"`
	Examples     []string `json:"examples,omitempty"`
	LoRA         string   `json:"lora,omitempty"`
	SystemPrompt string   `json:"systemPrompt,omitempty"`
}

// Card is one FactualCard.
type Card struct {
	Name           string   `json:"name"`
	Domains        []string `json:"domains"` // names, or "*"
	Subdomains     []string `json:"subdomains,omitempty"`
	Tiers          []string `json:"tiers,omitempty"`
	ExecutionModes []string `json:"executionModes,omitempty"`
	Trigger        string   `json:"trigger"`
	Keywords       []string `json:"keywords,omitempty"`
	Examples       []string `json:"examples,omitempty"`
	MinScore       float64  `json:"minScore"`
	Slot           string   `json:"slot"`
	Priority       int      `json:"priority"`
	MaxTokens      int      `json:"maxTokenBudget"`
	Content        string   `json:"content"`
}

// Policy is the effective GuardPolicy. The zero value is NOT safe: start from DefaultPolicy.
type Policy struct {
	Name      string     `json:"name,omitempty"`
	FailMode  string     `json:"failMode"` // closed | audit
	PII       PIIPolicy  `json:"pii"`
	Art9      Art9Policy `json:"art9"`
	FinOps    FinOps     `json:"finops"`
	LoopGuard LoopGuard  `json:"loopGuard"`
}

// PIIPolicy configures redaction.
type PIIPolicy struct {
	Redact               bool `json:"redact"`
	Rehydrate            bool `json:"rehydrateResponse"`
	SkipForLocalBackends bool `json:"skipForLocalBackends"`
}

// Art9Policy configures the special-category detector.
type Art9Policy struct {
	Block                bool       `json:"block"`
	Threshold            float64    `json:"threshold"`
	AllowOnLocalBackends bool       `json:"allowOnLocalBackends"`
	DisabledCategories   []string   `json:"disabledCategories,omitempty"`
	ExtraRules           []Art9Rule `json:"extraRules,omitempty"`
}

// Art9Rule is one user-defined term.
type Art9Rule struct {
	Category string  `json:"category"`
	Term     string  `json:"term"`
	Weight   float64 `json:"weight"`
}

// Valid reports whether the detector can use the rule.
func (r Art9Rule) Valid() bool {
	return slices.Contains(Art9Categories, r.Category) && ValidArt9Term(r.Term) && r.Weight >= 0 && r.Weight <= 1
}

// MaxArt9TermWords is the longest user-defined term the detector matches.
const MaxArt9TermWords = 8

// ValidArt9Term reports whether the detector finds 1 to MaxArt9TermWords words in a term of up to 128 characters. Unicode counts the
// ordinal indicators as letters, the detector does not.
func ValidArt9Term(term string) bool {
	return len(strings.Fields(term)) <= MaxArt9TermWords && utf8.RuneCountInString(term) <= 128 &&
		strings.ContainsFunc(term, func(c rune) bool { return c != 'ª' && c != 'º' && (unicode.IsLetter(c) || unicode.IsDigit(c)) })
}

// FinOps caps.
type FinOps struct {
	MaxReqCostUSD float64 `json:"maxReqCostUSD"`
}

// LoopGuard limits. 0 disables a check.
type LoopGuard struct {
	MaxToolRepeats        int  `json:"maxToolRepeats"`
	MaxIdenticalRequests  int  `json:"maxIdenticalRequests"`
	WindowSeconds         int  `json:"windowSeconds"`
	DetectTextStreamLoops bool `json:"detectTextStreamLoops"`
}

// Routing configures the System 0 router.
type Routing struct {
	Mode                    string  `json:"mode"`
	EmbeddingBackend        string  `json:"embeddingBackend,omitempty"`
	VSREnabled              bool    `json:"vsrEnabled"`
	HybridMargin            float64 `json:"hybridMargin"`
	SessionPinningTTL       int     `json:"sessionPinningTTLSeconds"`
	CacheMaxEntries         int     `json:"cacheMaxEntries"`
	DefaultDomain           string  `json:"defaultDomain"`
	SystemIdentityPrompt    string  `json:"systemIdentityPrompt,omitempty"`
	MaxCardTokensPerRequest int     `json:"maxCardTokensPerRequest"`
}

// Endpoints exposed by the data plane.
type Endpoints struct {
	Chat      bool         `json:"chat"`
	SystemOne bool         `json:"systemOne"`
	Images    bool         `json:"images"`
	Responses bool         `json:"responses"`
	Messages  bool         `json:"messages"`
	Batch     BatchService `json:"batch"`
}

// BatchService configures the batch endpoints.
type BatchService struct {
	Enabled bool `json:"enabled"`
	// StoreURL of the internal batch-store service. Empty when off-peak tasks are disabled.
	StoreURL string `json:"storeURL,omitempty"`
}

// Auth of the data-plane port. When required and no key can be read, every request is refused.
type Auth struct {
	Required bool  `json:"required"`
	OIDC     *OIDC `json:"oidc,omitempty"` // only with Required
}

// OIDC verifies the tokens of an identity provider. The gateway keys then only open the port when AllowAPIKeyFallback is set;
// they always protect the batch store.
type OIDC struct {
	IssuerURL           string   `json:"issuerURL"`
	JWKSURL             string   `json:"jwksURL,omitempty"` // "" = found through the discovery document of the issuer
	Audience            string   `json:"audience"`
	AllowedAlgorithms   []string `json:"allowedAlgorithms"`
	UsernameClaim       string   `json:"usernameClaim"`
	GroupsClaim         string   `json:"groupsClaim"`
	JWKSRefreshSeconds  int      `json:"jwksRefreshSeconds"`
	ClockSkewSeconds    int      `json:"clockSkewSeconds"`
	AllowAPIKeyFallback bool     `json:"allowAPIKeyFallback,omitempty"`
}

// Admin API settings. When AuthRequired and no key can be read, /api/v1/* refuses every request.
type Admin struct {
	CORSOrigins  []string `json:"corsOrigins,omitempty"`
	AuthRequired bool     `json:"authRequired"`
}

// DefaultPolicy is the fail-closed policy used when a gateway names none.
func DefaultPolicy() Policy {
	return Policy{
		FailMode:  "closed",
		PII:       PIIPolicy{Redact: true, Rehydrate: true},
		Art9:      Art9Policy{Block: true, Threshold: 0.7},
		FinOps:    FinOps{MaxReqCostUSD: 1},
		LoopGuard: LoopGuard{MaxToolRepeats: 5, MaxIdenticalRequests: 5, WindowSeconds: 60, DetectTextStreamLoops: true},
	}
}

// Default returns a configuration with every default set and no backends.
func Default() GatewayConfig {
	return GatewayConfig{
		Version: Version,
		Name:    "gateway",
		Policy:  DefaultPolicy(),
		Routing: Routing{Mode: RoutingAuto, VSREnabled: true, HybridMargin: 0.06, SessionPinningTTL: 1800, CacheMaxEntries: 2048,
			DefaultDomain: "general", MaxCardTokensPerRequest: 1200},
		Endpoints: Endpoints{Chat: true, SystemOne: true, Images: true, Responses: true, Messages: true},
	}
}

// Has reports whether the backend serves a capability.
func (b *Backend) Has(capability string) bool {
	for _, c := range b.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// Model configured for a capability.
func (b *Backend) Model(capability string) string {
	switch capability {
	case CapVision:
		if b.Models.Vision != "" {
			return b.Models.Vision
		}
		return b.Models.Chat
	case CapDiffusion:
		return b.Models.Diffusion
	case CapEmbeddings:
		return b.Models.Embeddings
	case CapDecision:
		return b.Models.Decision
	}
	return b.Models.Chat
}

// ModelFor a request in a dialect. The models of the dialects default to the chat model.
func (b *Backend) ModelFor(dialect, capability string) string {
	m := ""
	switch {
	case capability == CapVision:
		m = b.Models.Vision
	case capability != CapChat:
		return b.Model(capability)
	}
	if m == "" && dialect == DialectResponses {
		m = b.Models.Responses
	}
	if m == "" && (dialect == DialectMessages || b.Protocol == ProtocolAnthropic) {
		m = b.Models.Messages
	}
	if m == "" {
		m = b.Models.Chat
	}
	return m
}

// Wire returns the format in which the backend gets a request of a dialect, and whether it can serve it at all. The capability is
// chat or vision for the dialects. Requests of the dialects are translated for a backend that only knows chat completions;
// nothing is translated for an Anthropic backend, which serves the messages dialect only.
func (b *Backend) Wire(dialect, capability string) (wire string, ok bool) {
	sees := capability != CapVision || b.Has(CapVision)
	if b.Protocol == ProtocolAnthropic {
		return DialectMessages, dialect == DialectMessages && b.Has(CapMessages) && sees
	}
	switch dialect {
	case DialectResponses:
		if b.Has(CapResponses) {
			return DialectResponses, sees
		}
	case DialectMessages:
		if b.Has(CapMessages) {
			return DialectChat, sees
		}
	}
	return DialectChat, b.Has(capability)
}

// Timeout of a whole JSON call or of the silence between two stream events.
func (b *Backend) Timeout() time.Duration { return time.Duration(b.TimeoutSeconds) * time.Second }

// Backend returns the backend with that name, or nil.
func (c *GatewayConfig) Backend(name string) *Backend {
	for i := range c.Backends {
		if c.Backends[i].Name == name {
			return &c.Backends[i]
		}
	}
	return nil
}

// LoRA returns the adapter with that name, or nil.
func (c *GatewayConfig) LoRA(name string) *LoRA {
	for i := range c.LoRAs {
		if c.LoRAs[i].Name == name {
			return &c.LoRAs[i]
		}
	}
	return nil
}

// Domain returns the domain with that name, or nil.
func (c *GatewayConfig) Domain(name string) *Domain {
	for i := range c.Domains {
		if c.Domains[i].Name == name {
			return &c.Domains[i]
		}
	}
	return nil
}

// Subdomain returns the subdomain with that name, or nil.
func (d *Domain) Subdomain(name string) *Subdomain {
	if d == nil {
		return nil
	}
	for i := range d.Subdomains {
		if d.Subdomains[i].Name == name {
			return &d.Subdomains[i]
		}
	}
	return nil
}

// Team returns the team with that name, or nil.
func (c *GatewayConfig) Team(name string) *Team {
	for i := range c.Teams {
		if c.Teams[i].Name == name {
			return &c.Teams[i]
		}
	}
	return nil
}

// ForeignPassthrough names the passthrough backends that never get the credential of the client, in the order of the
// configuration. A provider key belongs to one provider, so only one origin receives it: that of the first passthrough backend by
// priority, then name. A backend that only serves embeddings does not count, because the gateway calls it for itself.
func (c *GatewayConfig) ForeignPassthrough() []string {
	client := func(b *Backend) bool {
		return b.Auth == AuthPassthrough && slices.ContainsFunc(b.Capabilities, func(s string) bool { return s != CapEmbeddings })
	}
	var home *Backend
	for i := range c.Backends {
		b := &c.Backends[i]
		if client(b) && (home == nil || b.Priority < home.Priority || (b.Priority == home.Priority && b.Name < home.Name)) {
			home = b
		}
	}
	var out []string
	for i := range c.Backends {
		if b := &c.Backends[i]; client(b) && origin(b.BaseURL) != origin(home.BaseURL) {
			out = append(out, b.Name)
		}
	}
	return out
}

// origin is the scheme and host of a URL, without the default port.
func origin(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	host := strings.ToLower(u.Host)
	switch u.Scheme {
	case "http":
		host = strings.TrimSuffix(host, ":80")
	case "https":
		host = strings.TrimSuffix(host, ":443")
	}
	return u.Scheme + "://" + host
}

// EmbeddingBackend returns the backend used by the semantic router, or nil when the gateway routes lexically.
func (c *GatewayConfig) EmbeddingBackend() *Backend {
	if c.Routing.Mode == RoutingLexical {
		return nil
	}
	if c.Routing.EmbeddingBackend != "" {
		if b := c.Backend(c.Routing.EmbeddingBackend); b != nil && b.Has(CapEmbeddings) {
			return b
		}
		return nil
	}
	var best *Backend
	for i := range c.Backends {
		b := &c.Backends[i]
		if b.Has(CapEmbeddings) && (best == nil || b.Priority < best.Priority) {
			best = b
		}
	}
	return best
}

// Normalize fills the defaults of optional nested settings and orders the lists, so that equal configurations render equal bytes.
func (c *GatewayConfig) Normalize() {
	def := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	defi := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	def(&c.Version, Version)
	def(&c.Name, "gateway")
	def(&c.Policy.FailMode, "closed")
	defi(&c.Policy.LoopGuard.WindowSeconds, 60)
	def(&c.Routing.Mode, RoutingAuto)
	def(&c.Routing.DefaultDomain, "general")
	for i := range c.Backends {
		b := &c.Backends[i]
		b.BaseURL = strings.TrimRight(b.BaseURL, "/")
		def(&b.Auth, AuthNone)
		if b.Auth == AuthSecret {
			def(&b.TokenFile, b.Name)
		}
		if b.Protocol == ProtocolOpenAI {
			b.Protocol = ""
		}
		def(&b.Tier, TierBase)
		defi(&b.TimeoutSeconds, 60)
		defi(&b.Breaker.FailureThreshold, 3)
		defi(&b.Breaker.OpenDurationSeconds, 30)
		if b.Has(CapDecision) {
			def(&b.Decision.Endpoint, "/systemone")
			defi(&b.Decision.TimeoutSeconds, 10)
		}
		if b.Has(CapDiffusion) {
			def(&b.Diffusion.Endpoint, "/images/generations")
			def(&b.Diffusion.DefaultSize, "1024x1024")
			defi(&b.Diffusion.MaxSteps, 28)
		}
		if b.Has(CapBatch) {
			def(&b.Batch.Mode, BatchOffpeak)
			def(&b.Batch.ProviderEndpoint, "/batches")
			def(&b.Batch.WindowUTC, "00:30-08:30")
			defi(&b.Batch.MaxConcurrency, 8)
			defi(&b.Batch.RetentionHours, 72)
		}
	}
	for i := range c.LoRAs {
		l := &c.LoRAs[i]
		def(&l.InjectionMode, "header")
		if l.InjectionMode == "header" {
			def(&l.HeaderName, "X-LoRA-Adapter")
		}
		def(&l.Fallback, "base-model")
	}
	for i := range c.Cards {
		k := &c.Cards[i]
		def(&k.Trigger, TriggerAlways)
		def(&k.Slot, SlotSystemSuffix)
		defi(&k.MaxTokens, 350)
	}
	if o := c.Auth.OIDC; o != nil {
		o.IssuerURL = strings.TrimSpace(o.IssuerURL) // compared as it is with the claim: a final slash counts
		if len(o.AllowedAlgorithms) == 0 {
			o.AllowedAlgorithms = []string{"RS256", "ES256", "EdDSA"}
		}
		def(&o.UsernameClaim, "email")
		def(&o.GroupsClaim, "groups")
		defi(&o.JWKSRefreshSeconds, 300)
	}
	for i := range c.Teams {
		if b := c.Teams[i].Budget; b != nil {
			def(&b.State, BudgetNormal)
		}
	}
	sort.SliceStable(c.Teams, func(i, j int) bool {
		a, b := &c.Teams[i], &c.Teams[j]
		return a.Priority < b.Priority || (a.Priority == b.Priority && a.Name < b.Name)
	})
	sort.SliceStable(c.Backends, func(i, j int) bool {
		a, b := &c.Backends[i], &c.Backends[j]
		return a.Priority < b.Priority || (a.Priority == b.Priority && a.Name < b.Name)
	})
	sort.SliceStable(c.LoRAs, func(i, j int) bool { return c.LoRAs[i].Name < c.LoRAs[j].Name })
	sort.SliceStable(c.Domains, func(i, j int) bool { return c.Domains[i].Name < c.Domains[j].Name })
	sort.SliceStable(c.Cards, func(i, j int) bool {
		a, b := &c.Cards[i], &c.Cards[j]
		return a.Priority < b.Priority || (a.Priority == b.Priority && a.Name < b.Name)
	})
}

// Validate reports every problem that would make the data plane misbehave.
func (c *GatewayConfig) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.Version != Version {
		bad("version: unsupported %q", c.Version)
	}
	oneOf := func(field, v string, allowed ...string) {
		for _, a := range allowed {
			if v == a {
				return
			}
		}
		bad("%s: %q is not one of %s", field, v, strings.Join(allowed, ", "))
	}
	seen := map[string]bool{}
	unique := func(kind, name string) {
		if name == "" {
			bad("%s: empty name", kind)
		}
		if seen[kind+"/"+name] {
			bad("%s %s: duplicated", kind, name)
		}
		seen[kind+"/"+name] = true
	}
	for i := range c.Backends {
		b := &c.Backends[i]
		p := "backend " + b.Name
		unique("backend", b.Name)
		if u, err := url.Parse(b.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
			bad("%s: baseURL must be an http(s) URL without credentials or query", p)
		}
		oneOf(p+": auth", b.Auth, AuthSecret, AuthPassthrough, AuthNone)
		if b.Auth == AuthSecret && (b.TokenFile == "" || b.TokenFile != filepath.Base(b.TokenFile) || strings.HasPrefix(b.TokenFile, ".")) {
			bad("%s: tokenFile must be a plain file name", p)
		}
		if TierRank(b.Tier) < 0 {
			bad("%s: unknown tier %q", p, b.Tier)
		}
		if len(b.Capabilities) == 0 {
			bad("%s: no capabilities", p)
		}
		for _, k := range b.Capabilities {
			oneOf(p+": capability", k, CapChat, CapVision, CapDiffusion, CapEmbeddings, CapDecision, CapBatch, CapResponses, CapMessages)
			if b.Protocol == ProtocolAnthropic && k != CapMessages && k != CapVision {
				bad("%s: an anthropic backend only serves messages and vision, not %s", p, k)
			}
		}
		oneOf(p+": protocol", b.Protocol, "", ProtocolAnthropic)
		if b.Has(CapBatch) {
			oneOf(p+": batch.mode", b.Batch.Mode, BatchProvider, BatchOffpeak, BatchBoth)
			if _, err := ParseWindow(b.Batch.WindowUTC); err != nil {
				bad("%s: %v", p, err)
			}
		}
		if b.Pricing.InputPer1M < 0 || b.Pricing.OutputPer1M < 0 || b.Pricing.CachedPer1M < 0 || b.Pricing.DecisionPer1KCalls < 0 {
			bad("%s: negative price", p)
		}
	}
	for i := range c.LoRAs {
		l := &c.LoRAs[i]
		unique("lora", l.Name)
		if c.Backend(l.Backend) == nil {
			bad("lora %s: unknown backend %q", l.Name, l.Backend)
		}
		if l.AdapterName == "" {
			bad("lora %s: empty adapterName", l.Name)
		}
		oneOf("lora "+l.Name+": injectionMode", l.InjectionMode, "header", "model-name")
		oneOf("lora "+l.Name+": fallbackPolicy", l.Fallback, "base-model", "fail")
	}
	for i := range c.Domains {
		d := &c.Domains[i]
		unique("domain", d.Name)
		if d.PreferredTier != "" && TierRank(d.PreferredTier) < 0 {
			bad("domain %s: unknown tier %q", d.Name, d.PreferredTier)
		}
		if d.LoRA != "" && c.LoRA(d.LoRA) == nil {
			bad("domain %s: unknown lora %q", d.Name, d.LoRA)
		}
		for j := range d.Subdomains {
			s := &d.Subdomains[j]
			unique("subdomain "+d.Name, s.Name)
			if s.LoRA != "" && c.LoRA(s.LoRA) == nil {
				bad("subdomain %s/%s: unknown lora %q", d.Name, s.Name, s.LoRA)
			}
		}
	}
	for i := range c.Cards {
		k := &c.Cards[i]
		p := "card " + k.Name
		unique("card", k.Name)
		oneOf(p+": trigger", k.Trigger, TriggerAlways, TriggerKeyword, TriggerSemantic, TriggerHybrid)
		oneOf(p+": slot", k.Slot, SlotSystemPrefix, SlotSystemSuffix, SlotUserContext)
		if k.MinScore < 0 || k.MinScore > 1 {
			bad("%s: minScore out of range", p)
		}
		for _, t := range k.Tiers {
			if TierRank(t) < 0 {
				bad("%s: unknown tier %q", p, t)
			}
		}
		for _, m := range k.ExecutionModes {
			oneOf(p+": executionMode", m, ModeLive, ModeBatch)
		}
	}
	for i := range c.Teams {
		t := &c.Teams[i]
		p := "team " + t.Name
		unique("team", t.Name)
		if t.MaxTier != "" && TierRank(t.MaxTier) < 0 {
			bad("%s: unknown tier %q", p, t.MaxTier)
		}
		for _, e := range t.AllowedEndpoints {
			oneOf(p+": allowedEndpoints", e, EndpointNames...)
		}
		if t.MaxReqCostUSD != nil && !(*t.MaxReqCostUSD >= 0) {
			bad("%s: negative maxReqCostUSD", p)
		}
		if b := t.Budget; b != nil {
			oneOf(p+": budget.state", b.State, BudgetNormal, BudgetSoft, BudgetHard, BudgetUnavailable)
			oneOf(p+": budget.action", b.Action, ActionNone, ActionDowngrade, ActionLocalOnly, ActionAlert, ActionBlock)
			if b.Action == ActionDowngrade && TierRank(b.MaxTier) < 0 {
				bad("%s: budget.maxTier: unknown tier %q", p, b.MaxTier)
			}
		}
	}
	if o := c.Auth.OIDC; o != nil {
		if !c.Auth.Required {
			bad("auth.oidc needs auth.required")
		}
		httpURL := func(field, v string) {
			if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
				bad("auth.oidc.%s must be an http(s) URL without credentials", field)
			}
		}
		httpURL("issuerURL", o.IssuerURL)
		if o.JWKSURL != "" {
			httpURL("jwksURL", o.JWKSURL)
		}
		if o.Audience == "" {
			bad("auth.oidc.audience: empty") // a token for any other service of the provider would open the gateway
		}
		for _, a := range o.AllowedAlgorithms {
			oneOf("auth.oidc.allowedAlgorithms", a, JWTAlgorithms...)
		}
		if o.JWKSRefreshSeconds < 0 || o.ClockSkewSeconds < 0 || o.ClockSkewSeconds > 300 {
			bad("auth.oidc: jwksRefreshSeconds or clockSkewSeconds out of range")
		}
	}
	oneOf("policy.failMode", c.Policy.FailMode, "closed", "audit")
	if t := c.Policy.Art9.Threshold; t < 0 || t > 1 {
		bad("policy.art9.threshold out of range")
	}
	for _, k := range c.Policy.Art9.DisabledCategories {
		oneOf("policy.art9.disabledCategories", k, Art9Categories...)
	}
	for _, r := range c.Policy.Art9.ExtraRules {
		oneOf("policy.art9.extraRules", r.Category, Art9Categories...)
		if !ValidArt9Term(r.Term) || !(r.Weight >= 0 && r.Weight <= 1) {
			bad("policy.art9.extraRules: a term needs 1 to 8 words, up to 128 characters, and a weight between 0 and 1")
		}
	}
	if c.Policy.FinOps.MaxReqCostUSD < 0 || c.Policy.LoopGuard.MaxToolRepeats < 0 || c.Policy.LoopGuard.MaxIdenticalRequests < 0 {
		bad("policy: negative limit")
	}
	oneOf("routing.mode", c.Routing.Mode, RoutingAuto, RoutingSemantic, RoutingLexical)
	if h := c.Routing.HybridMargin; h < 0 || h > 1 {
		bad("routing.hybridMargin out of range")
	}
	if c.Endpoints.Batch.StoreURL != "" {
		if u, err := url.Parse(c.Endpoints.Batch.StoreURL); err != nil || u.Host == "" {
			bad("endpoints.batch.storeURL: invalid URL")
		}
	}
	return errors.Join(errs...)
}

// Marshal renders the canonical YAML of a configuration. Equal configurations give equal bytes.
func Marshal(c *GatewayConfig) ([]byte, error) {
	c.Normalize()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return yaml.JSONToYAML(escapeControls(raw))
}

// escapeControls escapes the characters of a JSON document that YAML refuses or changes when they are written as they are.
func escapeControls(raw []byte) []byte {
	odd := func(r rune) bool { return (r >= 0x7F && r <= 0x9F) || r == 0xFFFE || r == 0xFFFF }
	if !bytes.ContainsFunc(raw, odd) {
		return raw
	}
	var b bytes.Buffer
	for _, r := range string(raw) { // valid UTF-8: it comes from json.Marshal
		if odd(r) {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.Bytes()
}

// Parse reads gateway.yaml. Unknown fields are an error: a typo must not silently disable a control. Fields that are missing
// keep the safe values of Default.
func Parse(raw []byte) (*GatewayConfig, error) {
	c := Default()
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("config: empty document")
	}
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c.Normalize()
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, nil
}

// Hash of the raw bytes of gateway.yaml. The operator publishes it in Status.ConfigHash, the data plane in X-Topology-Config-Hash.
func Hash(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])[:16]
}

// Loaded is a configuration together with the credentials read from the secrets directory.
type Loaded struct {
	Config *GatewayConfig
	Hash   string
	// Tokens by backend name. A backend with auth "secret" and no entry must not be called.
	Tokens map[string]string
	// GatewayKeys accepted on the data-plane port.
	GatewayKeys []string
	// AdminKey of the admin API.
	AdminKey string
	// Missing lists the secret files that could not be read (names only).
	Missing []string
}

// Load reads a configuration file and the secrets it names.
func Load(path, secretsDir string) (*Loaded, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return LoadBytes(raw, secretsDir)
}

// LoadBytes is Load for a document already in memory.
func LoadBytes(raw []byte, secretsDir string) (*Loaded, error) {
	c, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	l := &Loaded{Config: c, Hash: Hash(raw), Tokens: map[string]string{}}
	read := func(name string) string {
		if secretsDir == "" {
			l.Missing = append(l.Missing, name)
			return ""
		}
		b, err := os.ReadFile(filepath.Join(secretsDir, name))
		v := strings.TrimSpace(string(b))
		if err != nil || v == "" {
			l.Missing = append(l.Missing, name)
			return ""
		}
		return v
	}
	for i := range c.Backends {
		if b := &c.Backends[i]; b.Auth == AuthSecret {
			if t := read(b.TokenFile); t != "" {
				l.Tokens[b.Name] = t
			}
		}
	}
	if c.Auth.Required {
		for _, k := range strings.Split(read(GatewayKeysFile), "\n") {
			if k = strings.TrimSpace(k); k != "" {
				l.GatewayKeys = append(l.GatewayKeys, k)
			}
		}
	}
	if c.Admin.AuthRequired {
		l.AdminKey = read(AdminKeyFile)
	}
	return l, nil
}

// Window is a daily interval in minutes of the UTC day.
type Window struct{ Start, End int }

// ParseWindow reads HH:MM-HH:MM.
func ParseWindow(s string) (Window, error) {
	a, b, ok := strings.Cut(s, "-")
	x, err1 := minutes(a)
	y, err2 := minutes(b)
	if !ok || err1 != nil || err2 != nil {
		return Window{}, fmt.Errorf("invalid window %q, want HH:MM-HH:MM", s)
	}
	return Window{x, y}, nil
}

func minutes(s string) (int, error) {
	if len(s) != 5 || s[2] != ':' {
		return 0, errors.New("want HH:MM")
	}
	h, err1 := strconv.ParseUint(s[:2], 10, 8)
	m, err2 := strconv.ParseUint(s[3:], 10, 8)
	if err1 != nil || err2 != nil || h > 23 || m > 59 {
		return 0, errors.New("want HH:MM")
	}
	return int(h*60 + m), nil
}

// Contains reports whether the window is open at t. The end is exclusive; equal ends mean the whole day.
func (w Window) Contains(t time.Time) bool {
	t = t.UTC()
	m := t.Hour()*60 + t.Minute()
	switch {
	case w.Start == w.End:
		return true
	case w.Start < w.End:
		return m >= w.Start && m < w.End
	}
	return m >= w.Start || m < w.End
}
