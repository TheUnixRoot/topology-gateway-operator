package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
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

// turn is the state of one request on its way through the pipeline.
type turn struct {
	srv   *Server
	sn    *snapshot
	start time.Time

	ep         guard.Endpoint
	capability string
	mode       string // config.ModeLive | config.ModeBatch
	stream     bool

	tenant, session string
	clientAuth      string
	requested       string // model named by the client
	tier            string // tier named by the client
	pin             string // upstream model named by the client

	insp      *guard.Inspection
	action    string
	localOnly bool
	batchMode string
	allow     func(*config.Backend) bool // extra backend filter of the batch executor
	acquire   func(*config.Backend) error

	route  router.Decision
	vsr    vsr.Decision
	sel    cards.Selection
	prompt cards.Prompt
	lora   string

	fallback []string // backends that failed, as name=outcome
	ev       telemetry.Event
}

func (s *Server) newTurn(ep guard.Endpoint, capability string) *turn {
	return &turn{srv: s, sn: s.snap.Load(), start: time.Now(), ep: ep, capability: capability, mode: config.ModeLive, action: guard.Allow,
		ev: telemetry.Event{Type: "request", Endpoint: string(ep), Mode: config.ModeLive}}
}

// fromHTTP takes what the pipeline needs from the request headers. No client header is ever forwarded upstream.
func (t *turn) fromHTTP(r *http.Request, body map[string]any) {
	auth := r.Header.Get("Authorization")
	t.tenant = tenantOf(r)
	t.clientAuth = r.Header.Get("X-Upstream-Authorization")
	if t.clientAuth == "" && !t.sn.cfg.Auth.Required { // the key of the gateway itself must not travel upstream
		t.clientAuth = auth
	}
	t.session = sessionOf(r, body)
	t.stream = body["stream"] == true
	t.model(body)
}

// tenantOf returns an opaque id: the raw header may be personal data and is neither stored nor exported.
func tenantOf(r *http.Request) string {
	id := "anonymous"
	if v := r.Header.Get("X-Tenant-Id"); v != "" {
		id = "t:" + v
	} else if v := r.Header.Get("Authorization"); v != "" {
		id = "k:" + v
	}
	return digest(id)
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:16])
}

// sessionOf groups the turns of one conversation: an explicit id, or the first user message, which an agent resends every time.
func sessionOf(r *http.Request, body map[string]any) string {
	for _, h := range []string{"X-Session-Id", "X-Conversation-Id"} {
		if v := r.Header.Get(h); v != "" {
			return digest("h:" + v)
		}
	}
	for _, k := range []string{"session_id", "conversation_id", "prompt_cache_key"} {
		if v, _ := body[k].(string); v != "" {
			return digest("b:" + v)
		}
	}
	for _, m := range oai.Messages(body) {
		if oai.Role(m) == "user" {
			return digest("m:" + string(oai.Encode(m["content"])))
		}
	}
	return digest("x:" + string(oai.Encode(body)))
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
		return
	}
	for i := range t.sn.cfg.Backends {
		b := &t.sn.cfg.Backends[i]
		if t.requested != "" && b.Has(t.capability) && b.Model(t.capability) == t.requested {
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
				return t.art9Blocked("no_local_backend")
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
	return t.costGuard(audit)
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
// holds whatever the router and the failover decide.
func (t *turn) costGuard(audit bool) *oai.Error {
	limit := t.sn.cfg.Policy.FinOps.MaxReqCostUSD
	if limit <= 0 {
		return nil
	}
	r := t.requirement()
	r.Allow = t.allow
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
	if audit {
		t.note(guard.BlockCost, "max_req_cost_usd")
		return nil
	}
	t.block(guard.BlockCost, "max_req_cost_usd")
	return &oai.Error{Status: http.StatusTooManyRequests, Type: errPolicy, Code: "request_cost_exceeded",
		Message: fmt.Sprintf("The worst-case cost of $%.4f is over the limit of $%.4f per request.", cheapest, limit),
		Extra:   map[string]any{"rule": "max_req_cost_usd", "limit_usd": limit, "estimated_usd": cheapest}}
}

func (t *turn) worstCase(b *config.Backend) float64 {
	discount := 1.0
	if (t.batchMode != "" || t.mode == config.ModeBatch) && b.Batch.DiscountFactor != nil {
		discount = *b.Batch.DiscountFactor
	}
	return guard.Cost(b.Pricing, t.ep, guard.WorstCase(t.insp.Redacted, t.ep), discount)
}

// requirement describes the backends this turn may use.
func (t *turn) requirement() upstream.Requirement {
	return upstream.Requirement{Capability: t.capability, Tier: t.vsr.Tier, LocalOnly: t.localOnly, LoRA: t.lora, PinModel: t.pin, BatchMode: t.batchMode,
		Allow: func(b *config.Backend) bool {
			if t.allow != nil && !t.allow(b) {
				return false
			}
			limit := t.sn.cfg.Policy.FinOps.MaxReqCostUSD
			return limit <= 0 || t.insp == nil || t.sn.cfg.Policy.FailMode == "audit" || t.worstCase(b) <= limit
		}}
}

func (t *turn) candidates() []*config.Backend { return t.sn.client.Candidates(t.requirement()) }

// routeRequest is step 4: domain, tier, cards and adapter, all decided in process on redacted text. The only call it may make is
// to the embeddings backend, never to a language model.
func (t *turn) routeRequest(ctx context.Context) {
	cfg, body := t.sn.cfg, t.insp.Redacted
	text := routingText(t.ep, body)
	t.route = t.sn.router.Route(ctx, router.Query{TenantID: t.tenant, ConversationKey: t.session, Text: text, LocalOnly: t.localOnly})
	d := cfg.Domain(t.route.Domain)
	sub := d.Subdomain(t.route.Subdomain)
	if d != nil {
		t.lora = d.LoRA
		if sub != nil && sub.LoRA != "" {
			t.lora = sub.LoRA
		}
		// An adapter only applies to what its backend serves: a chat adapter must not take System 1 or image calls down with it.
		if l := cfg.LoRA(t.lora); l == nil || !cfg.Backend(l.Backend).Has(t.capability) {
			t.lora = ""
		}
	}
	switch t.ep {
	case guard.EndpointChat:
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
		in.Sticky = t.srv.sticky.Get(key)
		t.vsr = vsr.Decide(in)
		if t.vsr.Agentic && t.tier == "" {
			t.srv.sticky.Put(key, t.vsr.Tier)
		}
		t.followLoRA()
	default:
		t.vsr = vsr.Decision{Tier: t.tier, Reason: "not_applicable"}
	}
	if t.ep == guard.EndpointChat || t.ep == guard.EndpointSystemOne {
		c := cards.Context{Domain: t.route.Domain, Secondary: t.route.Secondary, Subdomain: t.route.Subdomain, Tier: t.cardTier(), Mode: t.mode, Text: text}
		if v := t.route.Vector; v != nil {
			c.Score = func(card string) (float64, bool) { return t.sn.router.CardScore(v, card) }
		}
		t.sel = t.sn.cards.Select(c)
		for _, n := range t.sel.Names() {
			t.srv.metrics.CardHit(n)
		}
	}
	if t.ep == guard.EndpointChat {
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
	if t.acquire != nil {
		if err := t.acquire(b); err != nil {
			return nil, err
		}
	}
	src := t.insp.Redacted
	if b.Local && t.sn.cfg.Policy.PII.SkipForLocalBackends {
		src = t.insp.Original
	}
	body := oai.Clone(src).(map[string]any)
	switch t.ep {
	case guard.EndpointChat:
		cards.Compose(body, t.prompt, t.sel)
	case guard.EndpointSystemOne:
		addFacts(body, t.sel)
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
	res, err := t.sn.client.Do(ctx, upstream.Call{Requirement: t.requirement(), Build: t.build, Stream: t.stream, ClientAuth: t.clientAuth})
	t.failovers(res)
	if err != nil {
		var e *oai.Error
		if !errors.As(err, &e) {
			e = &oai.Error{Status: http.StatusBadGateway, Type: "upstream_error", Code: "upstream_failed", Message: "The upstream call failed."}
		}
		if t.localOnly && (e.Code == "no_backend_available" || e.Code == "backends_unavailable") {
			b := t.art9Blocked("no_local_backend_available")
			if v, ok := e.Extra["retry_after"]; ok {
				b.Extra["retry_after"] = v
			}
			return nil, b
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

func writeError(w http.ResponseWriter, e *oai.Error) {
	if v, ok := e.Extra["retry_after"]; ok {
		if n, ok := oai.Int(v); ok && n > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(n, 10))
		}
	}
	oai.WriteError(w, e)
}

// readBody enforces the size limit and refuses what cannot be inspected.
func readBody(w http.ResponseWriter, r *http.Request) (map[string]any, *oai.Error) {
	bad := func(status int, code, msg string) *oai.Error {
		return &oai.Error{Status: status, Type: "invalid_request_error", Code: code, Message: msg}
	}
	if ce := r.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		return nil, bad(http.StatusUnsupportedMediaType, "unsupported_encoding", "Compressed bodies cannot be inspected; send the request uncompressed.")
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err != nil || strings.HasPrefix(mt, "multipart/") {
			return nil, bad(http.StatusUnsupportedMediaType, "unsupported_media_type", "Send the request as application/json.")
		}
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return nil, bad(http.StatusRequestEntityTooLarge, "request_too_large", "The request body is over 32 MiB.")
		}
		return nil, bad(http.StatusBadRequest, "unreadable_body", "The request body could not be read.")
	}
	body, err := oai.DecodeObject(raw)
	if err != nil {
		return nil, bad(http.StatusBadRequest, "invalid_json", "The request body is not a valid JSON object.")
	}
	return body, nil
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
		var b strings.Builder
		flatten(&b, body["state"])
		if qs, ok := body["questions"].(map[string]any); ok {
			for _, k := range sortedKeys(qs) {
				q, _ := qs[k].(map[string]any)
				flatten(&b, q["instructions"])
			}
		}
		text = b.String()
	}
	if len(text) > maxRoutingText {
		text = strings.ToValidUTF8(text[:maxRoutingText], "")
	}
	return text
}

func flatten(b *strings.Builder, v any) {
	if b.Len() > maxRoutingText {
		return
	}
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
