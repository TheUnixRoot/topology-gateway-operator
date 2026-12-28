// Package router is the System 0 router: it assigns a request to a domain and a subdomain of the configuration from the
// cosine similarity with their centroids, from keywords, or both. It never calls a language model; the only remote call is
// /embeddings, on text that was already redacted, and no failure of that call ever fails or delays a request for long.
//
// Semantic score of a domain = cosine(text, centroid) + min(maxBoost, pointBoost * keyword points), at most 1.
// Lexical score of a domain = p/(p+1), where p are its keyword points (see lexicon).
package router

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Cosines are not comparable between embedding models, so the gates are deliberately low: they only discard texts that are
// close to nothing. Which of the domains wins is decided by the relative order.
const (
	minScore     = 0.35 // below it the text belongs to no domain (or subdomain)
	minScoreOnly = 0.5  // the same when there is a single candidate and therefore nothing to compare with
	// minSubMargin is the lead a subdomain needs over its siblings: they are close to each other, and a wrong subdomain
	// (prompt, adapter) is worse than none.
	minSubMargin = 0.02

	// Keywords break ties between similar domains but cannot overturn a clear semantic difference.
	pointBoost = 0.03
	maxBoost   = 0.09

	defaultEmbedTimeout = 2 * time.Second
	coolDown            = 10 * time.Second // without embeddings after a failure
)

// Values of Decision.Mode, Decision.Fallback and Decision.Cache.
const (
	ModeSemantic = "semantic"
	ModeLexical  = "lexical"

	FallbackNoBackend = "no_embedding_backend"
	FallbackError     = "embedding_error"
	FallbackNotReady  = "centroids_not_ready"
	FallbackLocalOnly = "local_only"

	CacheHit    = "hit"
	CacheMiss   = "miss"
	CacheBypass = "bypass"
)

// Embedder computes embeddings. Embed must honour its context.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Model() string
	Local() bool
}

// Options of a Router. The zero value is valid.
type Options struct {
	Logger       *slog.Logger
	Now          func() time.Time
	EmbedTimeout time.Duration // per request, default 2s
}

// Router routes according to one configuration snapshot. It is safe for concurrent use.
type Router struct {
	domains       []domain
	byName        map[string]int
	defaultDomain string
	hybridMargin  float64
	pinTTL        time.Duration
	caching       bool
	lexicalOnly   bool // chosen in the configuration, not a fallback

	lex  *lexicon
	want []centroid
	card map[string]int // index in want

	emb     Embedder
	model   string
	st      *State
	log     *slog.Logger
	now     func() time.Time
	timeout time.Duration

	set   atomic.Pointer[centroidSet]
	setMu sync.Mutex

	flight singleflight.Group // embeddings of requests, by cache key, so never shared between tenants
	gate   gate

	warmMu  sync.Mutex
	warming *warmFlight
}

type domain struct {
	name string
	subs []string
	slot int // lexicon slot of the first subdomain; also its index in the centroid set
}

// New builds a Router. A nil Embedder means lexical routing. Centroids already known to the State are used at once; call Warm
// for the rest. cfg must not be modified afterwards.
func New(cfg *config.GatewayConfig, emb Embedder, st *State, o Options) *Router {
	if st == nil {
		st = NewState()
	}
	r := &Router{
		byName:        map[string]int{},
		card:          map[string]int{},
		defaultDomain: cfg.Routing.DefaultDomain,
		hybridMargin:  cfg.Routing.HybridMargin,
		pinTTL:        time.Duration(cfg.Routing.SessionPinningTTL) * time.Second,
		caching:       cfg.Routing.CacheMaxEntries > 0,
		lexicalOnly:   cfg.Routing.Mode == config.RoutingLexical,
		st:            st, log: o.Logger, now: o.Now, timeout: o.EmbedTimeout,
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.timeout <= 0 {
		r.timeout = defaultEmbedTimeout
	}
	if emb != nil && !r.lexicalOnly {
		r.emb, r.model = emb, emb.Model()
	}
	lex, base := newLexicon(cfg)
	r.lex = lex
	for i := range cfg.Domains {
		d := &cfg.Domains[i]
		subs := make([]string, len(d.Subdomains))
		for j := range d.Subdomains {
			subs[j] = d.Subdomains[j].Name
		}
		r.byName[d.Name] = i
		r.domains = append(r.domains, domain{d.Name, subs, base[i]})
	}
	r.want = wanted(cfg, r.model)
	for i, c := range r.want {
		if c.kind == kindCard {
			r.card[c.name] = i
		}
	}
	st.attach(r.want, cfg.Routing.CacheMaxEntries)
	r.refresh()
	return r
}

// Query is one request to route.
type Query struct {
	TenantID, ConversationKey string
	Text                      string // already redacted
	LocalOnly                 bool   // the text may not leave the cluster
	DryRun                    bool   // read the pin of the conversation, but do not change it
	// Allowed domains of the caller; empty allows all. It does not change the decision, only what a conversation remembers: a refused
	// request must not lead the next ones to the domain that it was refused for.
	Allowed []string

	// OpeningKey is set when a conversation is only known by its messages: the key of its first turn. That turn has nothing to
	// continue (both keys are equal) and ignores the pin, which may belong to somebody who opened with the same words. Later turns
	// have a key of their own and start from the pin of the first one.
	OpeningKey string
}

func (q *Query) allows(domain string) bool {
	return len(q.Allowed) == 0 || slices.Contains(q.Allowed, domain)
}

// Decision is the result of Route.
type Decision struct {
	Domain    string // the default domain when nothing matched
	Subdomain string
	Secondary string // second domain when Hybrid
	Hybrid    bool
	Mode      string  // ModeSemantic or ModeLexical
	Fallback  string  // why semantic was not used
	Score     float64 // of Domain, or of the best domain when none matched
	Margin    float64 // lead over the best other domain, 0 when a pinned domain trails
	Matched   bool    // Domain was chosen by its score or by a pin, not by default
	Pinned    bool    // the domain is the one the conversation already had
	Cache     string
	Vector    []float32 // unit vector of the text in semantic mode, shared with the cache: read-only
}

// Route never fails: without usable embeddings it decides by keywords, and without keywords it reports the default domain.
func (r *Router) Route(ctx context.Context, q Query) Decision {
	d := Decision{Domain: r.defaultDomain, Mode: ModeLexical, Cache: CacheBypass}
	points := r.lex.match(q.Text)
	set := r.set.Load()
	d.Vector, d.Cache, d.Fallback = r.vector(ctx, q, set)
	scores := make([]float64, len(r.domains))
	if d.Vector != nil {
		d.Mode = ModeSemantic
	}
	for i := range scores {
		if d.Vector != nil {
			scores[i] = semanticScore(d.Vector, set.vecs[i], points[i])
		} else {
			scores[i] = lexicalScore(points[i])
		}
	}
	best, second := top2(scores, func(i int) string { return r.domains[i].name })
	matched := best >= 0 && convincing(d.Mode, scores[best], len(scores) == 1)

	var pinKey digest
	var prev pin
	chosen, rival := -1, -1
	pinning := r.pinTTL > 0 && q.ConversationKey != ""
	if pinning {
		pinKey = hashParts(q.TenantID, q.ConversationKey)
		ok := false
		if q.OpeningKey != q.ConversationKey {
			if prev, ok = r.st.pinned(pinKey, r.now(), r.pinTTL); !ok && q.OpeningKey != "" {
				prev, ok = r.st.pinned(hashParts(q.TenantID, q.OpeningKey), r.now(), r.pinTTL)
			}
		}
		if ok && q.allows(prev.domain) {
			if i, exists := r.byName[prev.domain]; !exists {
				if !q.DryRun {
					r.st.unpin(pinKey)
				}
			} else if !matched || scores[best]-scores[i] <= r.hybridMargin {
				chosen, d.Pinned = i, true
			}
		}
	}
	switch {
	case best < 0:
		return d
	case chosen < 0 && !matched:
		d.Score, d.Margin = max(0, scores[best]), lead(scores, best, second)
		return d
	case chosen < 0:
		chosen = best
	}
	if rival = best; chosen == best {
		rival = second
	}
	d.Domain, d.Matched = r.domains[chosen].name, true
	d.Score, d.Margin = max(0, scores[chosen]), lead(scores, chosen, rival)
	if matched && rival >= 0 && convincing(d.Mode, scores[rival], false) && math.Abs(scores[chosen]-scores[rival]) < r.hybridMargin {
		d.Hybrid, d.Secondary = true, r.domains[rival].name
	}

	dom := &r.domains[chosen]
	d.Subdomain = r.subdomain(dom, d.Vector, set, points)
	if d.Subdomain == "" && d.Pinned {
		for _, s := range dom.subs { // like the domain, it lasts until something better comes
			if s == prev.subdomain {
				d.Subdomain = s
			}
		}
	}
	if pinning && !q.DryRun && q.allows(d.Domain) {
		r.st.putPin(pinKey, pin{d.Domain, d.Subdomain, r.now()}, r.pinTTL)
	}
	return d
}

func (r *Router) subdomain(d *domain, vec []float32, set *centroidSet, points []float64) string {
	if len(d.subs) == 0 {
		return ""
	}
	// Semantic only when every sibling can be compared.
	vecs, mode := set.vecs[d.slot:d.slot+len(d.subs)], ModeSemantic
	for _, v := range vecs {
		if vec == nil || len(v) != len(vec) {
			mode = ModeLexical
		}
	}
	scores := make([]float64, len(d.subs))
	for i := range scores {
		if p := points[d.slot+i]; mode == ModeSemantic {
			scores[i] = semanticScore(vec, vecs[i], p)
		} else {
			scores[i] = lexicalScore(p)
		}
	}
	best, second := top2(scores, func(i int) string { return d.subs[i] })
	if !convincing(mode, scores[best], len(scores) == 1) || (second >= 0 && scores[best]-scores[second] < minSubMargin) {
		return ""
	}
	return d.subs[best]
}

func semanticScore(vec, centroid []float32, points float64) float64 {
	return min(1, dot(vec, centroid)+min(maxBoost, pointBoost*points))
}

func lexicalScore(points float64) float64 { return points / (points + 1) }

func convincing(mode string, score float64, only bool) bool {
	switch {
	case mode == ModeLexical:
		return score > 0
	case only:
		return score >= minScoreOnly
	}
	return score >= minScore
}

// lead of candidate i over candidate j, which may not exist.
func lead(scores []float64, i, j int) float64 {
	if j < 0 {
		return max(0, scores[i])
	}
	return max(0, scores[i]-scores[j])
}

// top2 returns the two best candidates by score, then name; -1 when there is none.
func top2(scores []float64, name func(int) string) (best, second int) {
	better := func(i, j int) bool {
		return j < 0 || scores[i] > scores[j] || (scores[i] == scores[j] && name(i) < name(j))
	}
	best, second = -1, -1
	for i := range scores {
		if better(i, best) {
			best, second = i, best
		} else if better(i, second) {
			second = i
		}
	}
	return best, second
}

// vector returns the unit vector of the text, or nil and the reason why there is none.
func (r *Router) vector(ctx context.Context, q Query, set *centroidSet) (vec []float32, cache, fallback string) {
	switch {
	case r.lexicalOnly:
		return nil, CacheBypass, ""
	case r.emb == nil:
		return nil, CacheBypass, FallbackNoBackend
	case q.LocalOnly && !r.emb.Local():
		return nil, CacheBypass, FallbackLocalOnly
	case len(r.want) == 0: // no domains and no semantic cards: nothing to compare with
		return nil, CacheBypass, ""
	case !set.ready:
		return nil, CacheBypass, FallbackNotReady
	}
	text := normalize(q.Text)
	if text == "" {
		return nil, CacheBypass, ""
	}
	key := hashParts(q.TenantID, r.model, text)
	cache = CacheBypass
	if r.caching {
		if v := r.st.lookup(key, set.dims); v != nil {
			return v, CacheHit, ""
		}
		cache = CacheMiss
	}
	if !r.gate.allow(r.now(), r.timeout) {
		return nil, cache, FallbackError
	}
	v, err := r.embed(ctx, key, text, set.dims)
	if err != nil {
		return nil, cache, FallbackError
	}
	if len(v) != set.dims {
		r.dimensionsChanged(len(v))
		return nil, cache, FallbackNotReady
	}
	return v, cache, ""
}

var errUnusable = errors.New("router: unusable embedding")

// embed calls the backend once for all the concurrent requests with the same key. The call is detached from the request that
// started it, because others may be waiting for it, but never lasts longer than the timeout.
func (r *Router) embed(ctx context.Context, key digest, text string, dims int) ([]float32, error) {
	id := string(key[:])
	ch := r.flight.DoChan(id, func() (any, error) {
		// A call that ended between the lookup of this request and now left its result in the cache.
		if v := r.st.peek(key); r.caching && len(v) == dims {
			return v, nil
		}
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.timeout)
		defer cancel()
		vecs, err := r.emb.Embed(fctx, []string{text})
		if err == nil && fctx.Err() != nil {
			err = fctx.Err()
		}
		if err != nil {
			if refused(err) {
				r.gate.ok()
			} else {
				r.trip(errorClass(err))
			}
			return nil, err
		}
		r.gate.ok()
		var v []float32
		if len(vecs) == 1 {
			v = unit(vecs[0])
		}
		if v == nil {
			return nil, errUnusable
		}
		if r.caching {
			r.st.putVector(key, v)
		}
		return v, nil
	})
	wctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]float32), nil
	case <-wctx.Done():
		if ctx.Err() == nil { // the backend is slow, not the client impatient
			r.flight.Forget(id)
			r.trip("timeout")
		}
		return nil, wctx.Err()
	}
}

// refused reports whether the backend is healthy but rejects this text. That must not turn embeddings off for everybody.
func refused(err error) bool {
	var e *oai.Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Status == http.StatusBadRequest || e.Status == http.StatusRequestEntityTooLarge || e.Status == http.StatusUnprocessableEntity
}

func (r *Router) trip(class string) {
	if r.gate.fail(r.now().Add(coolDown)) {
		r.log.Warn("router: embeddings unavailable, routing by keywords", "model", r.model, "error", class, "retryIn", coolDown)
	}
}

// dimensionsChanged handles a model whose vectors changed size under the same name: the centroids are computed again in the
// background. The cool-down bounds the work when the backend keeps alternating between two sizes.
func (r *Router) dimensionsChanged(dims int) {
	if !r.gate.fail(r.now().Add(coolDown)) {
		return
	}
	r.log.Warn("router: the vector size of the embedding model changed", "model", r.model, "dimensions", dims)
	r.st.keepDimensions(r.model, dims)
	r.refresh()
	go func() { _ = r.Warm(context.Background()) }()
}

// gate skips embeddings for a while after a failure. When the time is over a single request probes the backend.
type gate struct {
	mu     sync.Mutex
	closed bool
	until  time.Time
}

func (g *gate) allow(now time.Time, probe time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		return true
	}
	if now.Before(g.until) {
		return false
	}
	g.until = now.Add(probe)
	return true
}

func (g *gate) open() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.closed
}

func (g *gate) ok() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = false
}

// fail reports whether the gate was open.
func (g *gate) fail(until time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	was := g.closed
	g.closed, g.until = true, until
	return !was
}

// Semantic reports whether requests are compared with the centroids right now, or only routed by keywords.
func (r *Router) Semantic() bool {
	return r.emb != nil && r.set.Load().ready && r.gate.open()
}

// CardScore returns the cosine between a vector of Route and the centroid of a card. It is false when either is missing or
// they come from different models.
func (r *Router) CardScore(vec []float32, card string) (score float64, ok bool) {
	i, ok := r.card[card]
	if !ok || len(vec) == 0 {
		return 0, false
	}
	c := r.set.Load().vecs[i]
	if len(c) != len(vec) {
		return 0, false
	}
	s := dot(vec, c)
	if math.IsNaN(s) {
		return 0, false
	}
	return max(-1, min(1, s)), true
}

// CentroidStatus describes one centroid for the admin API.
type CentroidStatus struct {
	Kind       string // domain, subdomain or card
	Name       string // "domain/sub" for a subdomain
	Ready      bool
	Dimensions int
}

// Centroids lists the centroids the configuration needs, ready or not.
func (r *Router) Centroids() []CentroidStatus {
	set := r.set.Load()
	out := make([]CentroidStatus, len(r.want))
	for i, c := range r.want {
		out[i] = CentroidStatus{Kind: c.kind, Name: c.name, Ready: set.vecs[i] != nil, Dimensions: len(set.vecs[i])}
	}
	return out
}
