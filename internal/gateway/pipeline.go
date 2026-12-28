package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/router"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/telemetry"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/upstream"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/vsr"
)

// Guard actions that are not verdicts of the guard package.
const (
	actionArt9Local   = "ART9_LOCAL_ONLY"
	actionAudit       = "AUDIT"
	actionUninspected = "ALLOW_UNINSPECTED"
)

const errPolicy = "topology_policy_violation"

// Reasons of a gdpr_art9_blocked error that can pass, unlike "block".
const (
	noLocalBackend   = "no_local_backend"
	localBackendDown = "no_local_backend_available"
)

// turn is the state of one request on its way through the pipeline.
type turn struct {
	srv   *Server
	sn    *snapshot
	start time.Time

	ep         guard.Endpoint
	capability string
	mode       string // config.ModeLive | config.ModeBatch
	stream     bool
	json       bool // the answer is a JSON document
	dry        bool // a preview leaves no trace in the state of live traffic
	stored     bool // a task of the batch store, whose client got its answer long ago

	dialect protocol.Dialect // nil for the endpoints of chat completions and the ones that have no conversation
	chat    map[string]any   // the redacted request as chat completions: what the router reads. Only with a dialect
	adapter protocol.Adapter

	id     *auth.Identity // nil without OIDC
	team   *config.Team   // nil = no policy applies
	limits limits

	tenant, session string
	opening         string // id of the first turn of a conversation that is only known by its messages
	clientAuth      string
	clientKey       string // x-api-key
	version, beta   string // of the Anthropic API
	requested       string // model named by the client
	tier            string // tier named by the client, or the highest one of its team
	lowered         bool   // because of the team
	pin             string // upstream model named by the client

	mem       *meteredBody // nil for a stored task
	insp      *guard.Inspection
	usage     guard.Usage // worst case of the redacted body
	action    string
	localOnly bool
	batchMode string
	allow     func(*config.Backend) bool // extra backend filter of the batch executor
	prefer    func(*config.Backend) bool // backends the batch executor tries first
	acquire   func(*config.Backend) error

	route  router.Decision
	vsr    vsr.Decision
	sel    cards.Selection
	prompt cards.Prompt
	lora   string

	addUsage bool     // the gateway asked for the usage of a chat stream, not the client
	fallback []string // backends that failed, as name=outcome
	ev       telemetry.Event
}

func (s *Server) newTurn(ep guard.Endpoint, capability string) *turn {
	return &turn{srv: s, sn: s.snap.Load(), start: time.Now(), ep: ep, capability: capability, mode: config.ModeLive, action: guard.Allow,
		ev: telemetry.Event{Type: "request", Endpoint: string(ep), Mode: config.ModeLive}}
}

// fromHTTP takes what the pipeline needs from the request headers. No client header is ever forwarded upstream.
func (t *turn) fromHTTP(r *http.Request, body map[string]any) {
	t.tenant = tenantOf(t.sn.cfg, r)
	t.clientAuth = r.Header.Get("X-Upstream-Authorization")
	if t.clientAuth == "" && !t.sn.cfg.Auth.Required { // the key of the gateway itself must not travel upstream
		t.clientAuth = r.Header.Get("Authorization")
		if t.dialect != nil {
			t.clientKey = r.Header.Get("X-Api-Key")
		}
	}
	chat := body
	if t.dialect != nil {
		chat, _ = t.dialect.ChatRequest(body)
		t.fromDialect(r, body)
	}
	if t.session == "" {
		t.session, t.opening = sessionOf(r, chat)
	}
	t.stream = body["stream"] == true
	format, _ := chat["response_format"].(map[string]any)
	kind, _ := format["type"].(string)
	t.json = strings.HasPrefix(kind, "json")
	t.mem, _ = r.Body.(*meteredBody)
	t.model(body)
}

// tenantOf returns an opaque id: the raw header may be personal data and is neither stored nor exported. With gateway keys the
// header only divides the holder of a key, who could name anybody there. The id is keyed with the gateway because the task store
// keeps it: a plain hash of a credential could be looked up, and compared between installations.
func tenantOf(cfg *config.GatewayConfig, r *http.Request) string {
	user := identityOf(r.Context())
	id, name, credential := "anonymous", r.Header.Get("X-Tenant-Id"), r.Header.Get("Authorization")
	switch {
	case user != nil: // the token itself changes every few minutes
		id = "u:" + user.Subject + "\x00t:" + name
	case cfg.Auth.Required:
		key, _ := clientToken(r)
		id = "k:" + key + "\x00t:" + name
	case name != "":
		id = "t:" + name
	case credential == "": // clients of the Anthropic API have theirs in another header
		if key, ok := clientToken(r); ok {
			id = "k:" + key
		}
	default:
		id = "k:" + credential
	}
	h := hmac.New(sha256.New, []byte(cfg.Namespace+"/"+cfg.Name))
	h.Write([]byte(id))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

// digestOf hashes a value without the copies that a long conversation as one string would take.
func digestOf(kind string, v any) string {
	h := sha256.New()
	h.Write([]byte(kind))
	_ = json.NewEncoder(h).Encode(v)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// sessionOf groups the turns of one conversation by an explicit id or, without one, by the messages that an agent resends every
// time: those up to the first answer to a user, and the answer itself. Many conversations open with the same words, and some
// applications begin all of them with a greeting of the assistant, so the first turn has nothing to continue; it returns
// session == opening, and later turns name it to find what their own first turn decided. A call without messages belongs to no
// conversation.
func sessionOf(r *http.Request, body map[string]any) (session, opening string) {
	for _, h := range []string{"X-Session-Id", "X-Conversation-Id"} {
		if v := r.Header.Get(h); v != "" {
			return digest("h:" + v), ""
		}
	}
	for _, k := range []string{"session_id", "conversation_id", "prompt_cache_key"} {
		if v, _ := body[k].(string); v != "" {
			return digest("b:" + v), ""
		}
	}
	msgs := oai.Messages(body)
	if len(msgs) == 0 {
		return "", ""
	}
	var seen []any
	asked := false
	for _, m := range msgs {
		if asked && oai.Role(m) == "assistant" {
			opening = digestOf("m:", seen)
			return digestOf("a:", append(seen, oai.Text(m["content"]), m["tool_calls"])), opening
		}
		asked = asked || oai.Role(m) == "user"
		text := any(oai.Text(m["content"])) // without the cache marks that agents move from message to message
		if text == "" {
			text = m["content"]
		}
		seen = append(seen, oai.Role(m), text)
	}
	opening = digestOf("m:", seen)
	return opening, opening
}

// model interprets the model named by the client: a virtual tier, the id of a configured upstream model, or anything else,
// which means automatic. Clients that hardcode a model name keep working.
func (t *turn) model(body map[string]any) {
	t.requested, _ = body["model"].(string)
	m := strings.ToLower(strings.TrimSpace(t.requested))
	if tier, ok := strings.CutPrefix(m, "topology-"); ok {
		if config.TierRank(tier) >= 0 {
			t.tier = tier
		}
		if m := t.limits.maxTier; m != "" && config.TierRank(t.tier) > config.TierRank(m) {
			t.tier, t.lowered = m, true
		}
		return
	}
	for i := range t.sn.cfg.Backends {
		b := &t.sn.cfg.Backends[i]
		if _, ok := b.Wire(t.dialectName(), t.capability); ok && t.requested != "" && b.ModelFor(t.dialectName(), t.capability) == t.requested {
			t.pin = t.requested
			return
		}
	}
}

// guardRequest runs steps 1 to 3 of the pipeline. Nothing has left the process when it returns an error.
func (t *turn) guardRequest(body map[string]any, checkLoops bool) *oai.Error {
	pol := t.sn.cfg.Policy
	audit := pol.FailMode == "audit"
	t.insp = t.sn.guard.Inspect(body, t.ep)
	t.usage = guard.WorstCase(t.insp.Redacted, t.ep)
	if t.insp.Uninspectable {
		t.action = actionUninspected
	}
	if t.insp.Redactor.Total() > 0 {
		t.action, t.ev.PIIRedacted = guard.Redact, true
		t.srv.metrics.PII(t.insp.Redactor.Counts)
	}
	if t.insp.Art9 && pol.Art9.Block {
		switch {
		case audit:
			t.note(guard.BlockArt9, "gdpr_art9")
		case pol.Art9.AllowOnLocalBackends:
			t.localOnly = true
			if len(t.candidates()) == 0 {
				return t.art9Blocked(noLocalBackend)
			}
			t.action = actionArt9Local
		default:
			return t.art9Blocked("block")
		}
	}
	if checkLoops {
		if hit := t.srv.loops.Check(pol.LoopGuard, t.tenant+"/"+t.session, body); hit != nil {
			if audit {
				t.note(guard.BlockLoop, hit.Rule)
			} else {
				code, msg := "identical_request_loop", fmt.Sprintf("The same request was sent %d times within the window; the limit is %d.", hit.Observed, hit.Limit)
				if hit.Rule == "max_tool_repeats" {
					code, msg = "tool_loop_detected", fmt.Sprintf("The conversation repeats the same tool call %d times; the limit is %d.", hit.Observed, hit.Limit)
				}
				t.block(guard.BlockLoop, hit.Rule)
				return &oai.Error{Status: http.StatusTooManyRequests, Type: errPolicy, Code: code, Message: msg,
					Extra: map[string]any{"rule": hit.Rule, "limit": hit.Limit, "observed": hit.Observed, "retry_after": hit.RetryAfter}}
			}
		}
	}
	if !pol.PII.SkipForLocalBackends {
		t.insp.Original = nil // nobody gets it, and it may be large
	}
	if t.dialect != nil {
		t.chat, _ = t.dialect.ChatRequest(t.insp.Redacted)
	}
	if e := t.checkTools(body); e != nil {
		return e
	}
	return t.costGuard()
}

func (t *turn) art9Blocked(reason string) *oai.Error {
	t.block(guard.BlockArt9, "gdpr_art9")
	t.srv.metrics.Art9Block(t.insp.Art9Categories)
	return &oai.Error{Status: http.StatusUnavailableForLegalReasons, Type: errPolicy, Code: "gdpr_art9_blocked",
		Message: "The request contains special-category personal data (GDPR Art. 9) and was not sent to any provider.",
		Extra:   map[string]any{"categories": t.insp.Art9Categories, "score": t.insp.Art9Score, "reason": reason}}
}

func (t *turn) block(action, rule string) {
	t.action, t.ev.Type, t.ev.Rule = action, "block", rule
	t.srv.metrics.GuardBlock(rule)
}

// note records a violation that audit mode lets through.
func (t *turn) note(action, rule string) {
	t.action, t.ev.Rule = actionAudit+"_"+strings.TrimPrefix(action, "BLOCK_"), rule
	t.srv.metrics.GuardBlock("audit_" + rule)
}

// costGuard refuses a request that no candidate can serve under the cap. Dearer candidates are filtered out later, so the cap
// holds whatever the router and the failover decide. It runs again after the routing, which may have added prompts and cards.
func (t *turn) costGuard() *oai.Error {
	if e := t.unreachable(); e != nil {
		return e
	}
	limit := t.maxCost()
	if limit <= 0 {
		return nil
	}
	r := t.requirement()
	r.Allow = func(b *config.Backend) bool { return t.permits(b) && (t.allow == nil || t.allow(b)) }
	cs := t.sn.client.Candidates(r)
	if len(cs) == 0 {
		return nil // reported as a missing backend later
	}
	cheapest := math.Inf(1)
	for _, b := range cs {
		cheapest = min(cheapest, t.worstCase(b))
	}
	if cheapest <= limit {
		return nil
	}
	const rule = "max_req_cost_usd"
	if t.sn.cfg.Policy.FailMode == "audit" {
		if t.ev.Rule != rule {
			t.note(guard.BlockCost, rule)
		}
		return nil
	}
	t.block(guard.BlockCost, rule)
	return &oai.Error{Status: http.StatusTooManyRequests, Type: errPolicy, Code: "request_cost_exceeded",
		Message: fmt.Sprintf("The worst-case cost of $%.4f is over the limit of $%.4f per request.", cheapest, limit),
		Extra:   map[string]any{"rule": rule, "limit_usd": limit, "estimated_usd": cheapest}}
}

func (t *turn) worstCase(b *config.Backend) float64 {
	discount := 1.0
	if (t.batchMode != "" || t.mode == config.ModeBatch) && b.Batch.DiscountFactor != nil {
		discount = *b.Batch.DiscountFactor
	}
	u := t.usage
	u.InputTokens += int64(oai.EstimateTokens(t.prompt.Identity) + oai.EstimateTokens(t.prompt.Domain) + t.sel.Tokens)
	return guard.Cost(b.Pricing, t.ep, u, discount)
}

// requirement describes the backends this turn may use.
func (t *turn) requirement() upstream.Requirement {
	return upstream.Requirement{Capability: t.capability, Dialect: t.dialectName(), Tier: t.vsr.Tier, LocalOnly: t.localOnly || t.limits.localOnly, LoRA: t.lora, PinModel: t.pin, BatchMode: t.batchMode, Prefer: t.prefer,
		Allow: func(b *config.Backend) bool {
			if !t.permits(b) || t.allow != nil && !t.allow(b) {
				return false
			}
			limit := t.maxCost()
			return limit <= 0 || t.insp == nil || t.sn.cfg.Policy.FailMode == "audit" || t.worstCase(b) <= limit
		}}
}

func (t *turn) candidates() []*config.Backend { return t.sn.client.Candidates(t.requirement()) }

// routeRequest is step 4: domain, tier, cards and adapter, all decided in process on redacted text. The only call it may make is
// to the embeddings backend, never to a language model.
func (t *turn) routeRequest(ctx context.Context) *oai.Error {
	cfg, body, talk := t.sn.cfg, t.insp.Redacted, t.ep == guard.EndpointChat || t.dialect != nil
	ep := t.ep
	if t.dialect != nil {
		body, ep = t.chat, guard.EndpointChat
	}
	text := routingText(ep, body)
	t.route = t.sn.router.Route(ctx, router.Query{TenantID: t.tenant, ConversationKey: t.session, OpeningKey: t.opening, Text: text, LocalOnly: t.localOnly, DryRun: t.dry, Allowed: t.allowedDomains()})
	if e := t.checkDomain(); e != nil {
		return e
	}
	d := cfg.Domain(t.route.Domain)
	sub := d.Subdomain(t.route.Subdomain)
	if d != nil {
		t.lora = d.LoRA
		if sub != nil && sub.LoRA != "" {
			t.lora = sub.LoRA
		}
		// An adapter only applies to what its backend serves: a chat adapter must not take System 1 or image calls down with it.
		if l := cfg.LoRA(t.lora); l != nil {
			if _, ok := cfg.Backend(l.Backend).Wire(t.dialectName(), t.capability); !ok {
				t.lora = ""
			}
		} else {
			t.lora = ""
		}
	}
	if talk {
		in := vsr.Input{Body: body, RequestedTier: t.tier, Domain: t.route.Domain, Margin: t.route.Margin, Matched: t.route.Matched, Enabled: cfg.Routing.VSREnabled}
		if d != nil {
			in.DomainTier = d.PreferredTier
		}
		for _, b := range t.candidates() {
			if config.TierRank(b.Tier) > config.TierRank(in.Ceiling) {
				in.Ceiling = b.Tier
			}
		}
		key := t.tenant + "/" + t.session
		if t.session != t.opening {
			if in.Sticky = t.srv.sticky.Get(key); in.Sticky == "" && t.opening != "" {
				in.Sticky = t.srv.sticky.Get(t.tenant + "/" + t.opening)
			}
		}
		t.vsr = vsr.Decide(in)
		t.followBackend()
		if t.vsr.Agentic && t.tier == "" && !t.dry && t.session != "" {
			t.srv.sticky.Put(key, t.vsr.Tier)
		}
		t.followLoRA()
	} else {
		t.vsr = vsr.Decision{Tier: t.tier, Reason: "not_applicable"}
	}
	if talk || t.ep == guard.EndpointSystemOne {
		c := cards.Context{Domain: t.route.Domain, Secondary: t.route.Secondary, Subdomain: t.route.Subdomain, Tier: t.cardTier(), Mode: t.mode, Text: text}
		if v := t.route.Vector; v != nil {
			c.Score = func(card string) (float64, bool) { return t.sn.router.CardScore(v, card) }
		}
		t.sel = t.sn.cards.Select(c)
		if !t.dry {
			for _, n := range t.sel.Names() {
				t.srv.metrics.CardHit(n)
			}
		}
	}
	if talk {
		var parts []string
		add := func(p string) {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		if d != nil {
			add(d.SystemPrompt)
			if t.route.Secondary != "" {
				if s := cfg.Domain(t.route.Secondary); s != nil {
					add(s.SystemPrompt)
				}
			}
			if sub != nil {
				add(sub.SystemPrompt)
			}
		}
		t.prompt = cards.Prompt{Identity: cfg.Routing.SystemIdentityPrompt, Domain: strings.Join(parts, "\n\n")}
	}
	t.ev.Domain, t.ev.Subdomain, t.ev.Tier, t.ev.RoutingMode, t.ev.Cards = t.route.Domain, t.route.Subdomain, t.vsr.Tier, t.route.Mode, t.sel.Names()
	return nil
}

// followBackend takes the tier of the backend that will answer when the client named its model, or when no backend has the tier
// that was decided. Otherwise cards, failover and telemetry would work with a tier that nobody serves.
func (t *turn) followBackend() {
	cs := t.candidates()
	if t.tier != "" && !t.lowered || len(cs) == 0 || cs[0].Tier == t.vsr.Tier {
		return
	}
	t.vsr.Tier, t.vsr.Reason = cs[0].Tier, t.vsr.Reason+"_nearest"
	if t.pin != "" && cs[0].ModelFor(t.dialectName(), t.capability) == t.pin {
		t.vsr.Reason = "pinned_model"
	}
}

// followLoRA moves an automatic decision to the tier of the backend that serves the adapter of the domain: the adapter was
// declared on purpose and would otherwise be lost whenever the text looks easier or harder than that tier.
func (t *turn) followLoRA() {
	l := t.sn.cfg.LoRA(t.lora)
	if l == nil || t.tier != "" || t.pin != "" || strings.HasPrefix(t.vsr.Reason, vsr.ReasonOverflow) {
		return
	}
	if home := t.sn.cfg.Backend(l.Backend); slices.Contains(t.candidates(), home) && home.Tier != t.vsr.Tier {
		t.vsr.Tier, t.vsr.Reason = home.Tier, "lora_backend"
	}
}

// cardTier is the tier the scope of a card is matched against: the one decided, or the one of the preferred backend for the
// endpoints that have no tier selector.
func (t *turn) cardTier() string {
	if t.vsr.Tier != "" {
		return t.vsr.Tier
	}
	if cs := t.candidates(); len(cs) > 0 {
		return cs[0].Tier
	}
	return config.TierBase
}

// build renders the body for one backend. Only a local backend can get the original text, and only when the policy says so.
func (t *turn) build(b *config.Backend, _ string) (map[string]any, error) {
	if !t.mem.startWork() { // it ended when the request went to the first backend
		return nil, gatewayBusy()
	}
	if t.acquire != nil {
		if err := t.acquire(b); err != nil {
			return nil, err
		}
	}
	src := t.insp.Redacted
	if b.Local && t.sn.cfg.Policy.PII.SkipForLocalBackends {
		src = t.insp.Original
	}
	var body map[string]any
	if t.dialect != nil {
		body = t.buildDialect(b, src)
	} else {
		body = oai.Clone(src).(map[string]any)
	}
	if t.team != nil {
		dropModelLists(body)
	}
	if t.dialect != nil {
		return body, nil
	}
	switch t.ep {
	case guard.EndpointChat:
		cards.Compose(body, t.prompt, t.sel)
		t.askUsage(body)
	case guard.EndpointSystemOne:
		addFacts(body, t.sel)
	case guard.EndpointBatches:
		if t.team != nil {
			setBatchModels(body, b)
		}
		t.tagBatch(body, b)
	}
	return body, nil // the client sets the model
}

// addFacts gives a System 1 model the selected cards as part of the state it judges.
func addFacts(body map[string]any, sel cards.Selection) {
	if len(sel.Cards) == 0 {
		return
	}
	var parts []string
	for _, c := range sel.Cards {
		parts = append(parts, c.Text)
	}
	facts := strings.Join(parts, "\n\n")
	const key = "factual_context"
	switch st := body["state"].(type) {
	case string:
		body["state"] = st + "\n\n" + facts
	case map[string]any:
		if _, taken := st[key]; !taken {
			st[key] = facts
		}
	case []any:
		body["state"] = append(st, map[string]any{key: facts})
	}
}

// call is step 5.
func (t *turn) call(ctx context.Context) (*upstream.Result, *oai.Error) {
	if e := t.costGuard(); e != nil {
		return nil, e
	}
	res, err := t.sn.client.Do(t.mem.untilSent(ctx), upstream.Call{Requirement: t.requirement(), Build: t.build, Stream: t.stream,
		ClientAuth: t.clientAuth, ClientKey: t.clientKey, Version: t.version, Beta: t.beta})
	t.failovers(res)
	t.accountUnreported(res.Attempts)
	if err != nil {
		var e *oai.Error
		if !errors.As(err, &e) {
			e = &oai.Error{Status: http.StatusBadGateway, Type: "upstream_error", Code: "upstream_failed", Message: "The upstream call failed."}
		}
		if t.localOnly && (e.Code == "no_backend_available" || e.Code == "backends_unavailable") {
			b := t.art9Blocked(localBackendDown)
			if v, ok := e.Extra["retry_after"]; ok {
				b.Extra["retry_after"] = v
			}
			return nil, b
		}
		if e.Code == "no_backend_available" && t.dialect != nil && t.capability == config.CapVision && !t.seesImages() {
			// Agents retry a 503 for minutes and then tell their user that the API is overloaded. No retry can help here.
			e = &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: e.Code, Message: "No backend of this gateway accepts images."}
		}
		return nil, e
	}
	t.ev.Backend = res.Backend.Name
	if t.ev.Tier == "" {
		t.ev.Tier = res.Backend.Tier
	}
	if res.LoRA != "" {
		t.srv.metrics.LoRAUse(res.LoRA, res.LoRAFallback)
		if !res.LoRAFallback {
			t.ev.LoRA = res.LoRA
		}
	}
	return res, nil
}

// seesImages tells whether the configuration has a backend for images in this API, whatever its state and the limits of the caller.
func (t *turn) seesImages() bool {
	return slices.ContainsFunc(t.sn.cfg.Backends, func(b config.Backend) bool {
		_, ok := b.Wire(t.dialectName(), config.CapVision)
		return ok
	})
}

// failovers records the backends that were tried before the one that answered, or all of them when none did.
func (t *turn) failovers(res *upstream.Result) {
	to := ""
	if res.Backend != nil {
		to = res.Backend.Name
	}
	for _, a := range res.Attempts {
		if a.Backend == to || a.Outcome == upstream.OutcomeOK || a.Outcome == upstream.OutcomeCanceled {
			continue
		}
		t.fallback = append(t.fallback, a.Backend+"="+a.Outcome)
		t.srv.metrics.Failover(a.Backend, a.Outcome)
		t.srv.bus.Publish(telemetry.Event{Type: "failover", Endpoint: string(t.ep), From: a.Backend, To: to, Detail: a.Outcome})
	}
	if res.Backend != nil && res.LoRAFallback {
		t.fallback = append(t.fallback, "lora="+res.LoRA)
	}
}

// headers describes the decisions to the client. They only hold names from the configuration.
func (t *turn) headers(h http.Header, res *upstream.Result) {
	h.Set("X-Topology-Config-Hash", t.sn.loaded.Hash)
	h.Set("X-Topology-Guard-Action", t.action)
	h.Set("X-Topology-PII-Redacted", strconv.FormatBool(t.ev.PIIRedacted))
	set := func(k, v string) {
		if v != "" {
			h.Set(k, v)
		}
	}
	set("X-Topology-Domain", t.route.Domain)
	set("X-Topology-Subdomain", t.route.Subdomain)
	set("X-Topology-Tier", t.ev.Tier)
	set("X-Topology-Routing-Mode", t.route.Mode)
	set("X-Topology-Cards", strings.Join(t.sel.Names(), ","))
	set("X-Topology-Fallback", strings.Join(t.fallback, ","))
	if t.team != nil {
		set("X-Topology-Team", t.team.Name)
		set("X-Topology-Effective-Max-Tier", t.limits.maxTier)
		if t.team.Budget != nil {
			set("X-Topology-Budget-State", t.team.Budget.State)
		}
	}
	if res == nil {
		return
	}
	set("X-Topology-Backend", res.Backend.Name)
	set("X-Topology-LoRA", t.ev.LoRA)
}

// finish is step 7. It never blocks the request.
func (t *turn) finish(status int) {
	d := time.Since(t.start)
	t.ev.Status, t.ev.LatencyMS, t.ev.GuardAction, t.ev.Stream, t.ev.Mode = status, float64(d.Microseconds())/1000, t.action, t.stream, t.mode
	t.srv.metrics.Request(string(t.ep), t.ev.Domain, t.ev.Tier, t.ev.Backend, status, d)
	t.srv.bus.Publish(t.ev)
	t.srv.log.Debug("request", "endpoint", t.ep, "status", status, "domain", t.ev.Domain, "tier", t.ev.Tier, "backend", t.ev.Backend, "action", t.action, "ms", t.ev.LatencyMS)
}

func (t *turn) fail(w http.ResponseWriter, e *oai.Error) {
	t.headers(w.Header(), nil)
	writeError(w, e)
	t.finish(e.Status)
}

// writeError answers in the format of the API that the client called.
func writeError(w http.ResponseWriter, e *oai.Error) {
	switch e.Code {
	case "budget_exceeded", "request_cost_exceeded", "tool_loop_detected": // the same request never passes, however long the client waits
		w.Header().Set("X-Should-Retry", "false") // the SDKs of both APIs would try a 429 again and again
	}
	if n, ok := oai.Int(e.Extra["retry_after"]); ok && n > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(n, 10))
	}
	if b, ok := w.(*boundedWriter); ok && b.dialect != nil {
		oai.WriteJSON(w, e.Status, b.dialect.ErrorBody(e))
		return
	}
	oai.WriteError(w, e)
}

const maxRoutingText = 8000

// routingText is what the System 0 router looks at. The body is already redacted.
func routingText(ep guard.Endpoint, body map[string]any) string {
	var text string
	switch ep {
	case guard.EndpointChat:
		msgs := oai.Messages(body)
		if text = oai.LastUserText(msgs); text == "" {
			text = oai.SystemText(msgs)
		}
	case guard.EndpointImages:
		text, _ = body["prompt"].(string)
	case guard.EndpointSystemOne:
		var instructions strings.Builder
		if qs, ok := body["questions"].(map[string]any); ok {
			for _, k := range sortedKeys(qs) {
				q, _ := qs[k].(map[string]any)
				flatten(&instructions, q["instructions"])
			}
		}
		var state strings.Builder
		flatten(&state, body["state"])
		ask := bothEnds(instructions.String(), maxRoutingText/2)
		return bothEnds(state.String(), maxRoutingText-len(ask)) + ask
	}
	return bothEnds(text, maxRoutingText)
}

// bothEnds shortens a text in the middle: people paste a log and ask at the end, or ask first and then paste.
func bothEnds(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	half := (limit - 1) / 2
	return strings.ToValidUTF8(s[:half], "") + "\n" + strings.ToValidUTF8(s[len(s)-half:], "")
}

func flatten(b *strings.Builder, v any) {
	switch x := v.(type) {
	case string:
		b.WriteString(x)
		b.WriteByte('\n')
	case []any:
		for _, e := range x {
			flatten(b, e)
		}
	case map[string]any:
		for _, k := range sortedKeys(x) {
			flatten(b, x[k])
		}
	}
}
