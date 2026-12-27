// Package telemetry has the Prometheus metrics of the data plane and the event bus behind the live stream of the admin
// API. Neither ever carries text of a request: labels are names of the configuration and enums, and events are metadata.
package telemetry

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

const (
	prefix = "topology_gateway_"
	// labelNone replaces an empty label and labelOther one that is malformed or over the cardinality limit.
	labelNone  = "none"
	labelOther = "other"
	// maxNames bounds the distinct values of a label that holds configuration names, maxEnums those of the internal enums.
	maxNames = 1024
	maxEnums = 32
	maxUsers = 10_000
	// batchScrapeWait bounds how long a scrape waits for the batch store, which is a remote service.
	batchScrapeWait = 2 * time.Second
)

// Metrics of the data plane, in a registry of their own. Safe for concurrent use.
type Metrics struct {
	Registry *prometheus.Registry
	// counters holds only the counters read by Totals, so that it does not trigger the runtime or batch collectors.
	counters *prometheus.Registry
	bound    *boundCollector

	requests   *prometheus.CounterVec
	duration   *prometheus.HistogramVec
	ttft       *prometheus.HistogramVec
	pii        *prometheus.CounterVec
	art9       *prometheus.CounterVec
	blocks     *prometheus.CounterVec
	cards      *prometheus.CounterVec
	loras      *prometheus.CounterVec
	failovers  *prometheus.CounterVec
	breaker    *prometheus.GaugeVec
	tokens     *prometheus.CounterVec
	cost       *prometheus.CounterVec
	budgets    *prometheus.CounterVec
	oidc       *prometheus.CounterVec
	usage      *prometheus.GaugeVec
	state      *prometheus.GaugeVec
	loops      *prometheus.CounterVec
	reloads    *prometheus.CounterVec
	reloadOK   prometheus.Gauge
	reloadTime prometheus.Gauge
	configInfo *prometheus.GaugeVec

	endpointL, domainL, backendL, cardL, loraL *labelSet
	piiL, ruleL, reasonL, loopL                *labelSet
	actionL, resultL, userL                    *labelSet

	costMu   sync.Mutex // guards cost, which is replaced when its labels change, and users
	withUser bool
	users    map[prometheus.Metric][]string // the cost series of users, with their labels until they are collected and nil after that

	mu       sync.Mutex
	hash     string          // value of the live config_info series
	breakers map[string]bool // backends with a breaker series
}

// NewMetrics registers every metric, the Go runtime and the process collectors in a new registry.
func NewMetrics() *Metrics {
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: prefix + name, Help: help}, labels)
	}
	gauge := func(name, help string) prometheus.GaugeOpts {
		return prometheus.GaugeOpts{Name: prefix + name, Help: help}
	}
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		counters: prometheus.NewRegistry(),
		bound:    newBoundCollector(batchScrapeWait),

		requests: counter("requests_total", "Requests answered by the data plane.", "endpoint", "domain", "tier", "backend", "code"),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: prefix + "request_duration_seconds",
			Help:    "Time until the whole response was sent.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 20, 40, 80, 160, 320, 600}}, []string{"endpoint", "tier", "backend"}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: prefix + "time_to_first_token_seconds",
			Help:    "Time until the first event of a stream.",
			Buckets: []float64{.01, .025, .05, .1, .2, .3, .5, .75, 1, 1.5, 2.5, 5, 10, 20, 40, 60}}, []string{"endpoint", "tier", "backend"}),
		pii:        counter("pii_redactions_total", "Personal data replaced in requests, by type.", "type"),
		art9:       counter("art9_blocks_total", "Requests blocked for special-category data (GDPR Art. 9), by category. A request counts once per category.", "category"),
		blocks:     counter("guard_blocks_total", "Requests blocked by the guard, by rule.", "rule"),
		cards:      counter("card_activations_total", "Factual cards injected in prompts.", "card"),
		loras:      counter("lora_requests_total", "Requests routed to a LoRA adapter. fallback=true means that the base model answered.", "adapter", "fallback"),
		failovers:  counter("failovers_total", "Attempts abandoned in favour of the next backend.", "from", "reason"),
		breaker:    prometheus.NewGaugeVec(gauge("breaker_state", "Circuit breaker of a backend: 0 closed, 1 half-open, 2 open."), []string{"backend"}),
		tokens:     counter("tokens_total", "Tokens reported by the backends. cached is a subset of input.", "backend", "kind"),
		cost:       newCost(false),
		budgets:    counter("budget_blocks_total", "Requests that the budget of a team refused or restricted, by action.", "team", "action"),
		oidc:       counter("oidc_auth_total", "Tokens checked, by result.", "result"),
		usage:      prometheus.NewGaugeVec(gauge("team_budget_utilization_ratio", "Used part of the budget of a team, as the operator published it last, in steps."), []string{"team"}),
		state:      prometheus.NewGaugeVec(gauge("team_budget_state", "1 for the state the budget of a team is in, 0 for the others."), []string{"team", "state"}),
		loops:      counter("stream_loops_total", "Streams cut because the text was looping.", "reason"),
		reloads:    counter("config_reloads_total", "Configuration reloads.", "result"),
		reloadOK:   prometheus.NewGauge(gauge("config_last_reload_successful", "1 when the last reload was applied, 0 when it was rejected.")),
		reloadTime: prometheus.NewGauge(gauge("config_last_reload_success_timestamp_seconds", "Unix time of the last applied configuration.")),
		configInfo: prometheus.NewGaugeVec(gauge("config_info", "Hash of the active configuration; the value is always 1."), []string{"hash"}),

		endpointL: newLabelSet(maxEnums, false, "chat", "systemone", "images", "batches", "batch_task", "routing-preview", "responses", "messages"),
		domainL:   newLabelSet(maxNames, true),
		backendL:  newLabelSet(maxNames, true),
		cardL:     newLabelSet(maxNames, true),
		loraL:     newLabelSet(maxNames, true),
		piiL:      newLabelSet(maxEnums, false),
		ruleL:     newLabelSet(maxEnums, false),
		reasonL:   newLabelSet(maxEnums, false),
		loopL:     newLabelSet(maxEnums, false),
		actionL:   newLabelSet(maxEnums, false),
		resultL:   newLabelSet(maxEnums, false),
		userL:     newLabelSet(maxUsers, true),
		breakers:  map[string]bool{},
	}
	m.counters.MustRegister(m.requests, m.pii, m.art9, m.blocks, m.cards, m.loras, m.failovers, m.loops)
	m.Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests, m.duration, m.ttft, m.pii, m.art9, m.blocks, m.cards, m.loras, m.failovers, m.breaker, m.tokens, costCollector{m}, m.budgets, m.oidc, m.usage, m.state, m.loops,
		m.reloads, m.reloadOK, m.reloadTime, m.configInfo, m.bound)
	return m
}

// Request records one answered request.
func (m *Metrics) Request(endpoint, domain, tier, backend string, status int, d time.Duration) {
	code := labelOther
	if status >= 100 && status <= 599 {
		code = strconv.Itoa(status)
	}
	e, t, b := m.endpointL.value(endpoint), tierLabel(tier), m.backendL.value(backend)
	m.requests.WithLabelValues(e, m.domainL.value(domain), t, b, code).Inc()
	m.duration.WithLabelValues(e, t, b).Observe(max(d, 0).Seconds())
}

// TTFT records the time to the first event of a stream.
func (m *Metrics) TTFT(endpoint, tier, backend string, d time.Duration) {
	m.ttft.WithLabelValues(m.endpointL.value(endpoint), tierLabel(tier), m.backendL.value(backend)).Observe(max(d, 0).Seconds())
}

// PII adds the redactions of one request.
func (m *Metrics) PII(types map[string]int) {
	for t, n := range types {
		add(m.pii.WithLabelValues(m.piiL.value(t)), float64(n))
	}
}

// Art9Block records a request blocked for the given categories.
func (m *Metrics) Art9Block(categories []string) {
	if len(categories) == 0 {
		m.art9.WithLabelValues(labelNone).Inc()
	}
	for _, c := range categories {
		m.art9.WithLabelValues(enumLabel(c, config.Art9Categories)).Inc()
	}
}

// GuardBlock records a request blocked by a rule.
func (m *Metrics) GuardBlock(rule string) { m.blocks.WithLabelValues(m.ruleL.value(rule)).Inc() }

// CardHit records one injected card.
func (m *Metrics) CardHit(card string) { m.cards.WithLabelValues(m.cardL.value(card)).Inc() }

// LoRAUse records a request for an adapter; fallback means that the base model answered instead.
func (m *Metrics) LoRAUse(adapter string, fallback bool) {
	m.loras.WithLabelValues(m.loraL.value(adapter), strconv.FormatBool(fallback)).Inc()
}

// Failover records that a request left a backend.
func (m *Metrics) Failover(from, reason string) {
	m.failovers.WithLabelValues(m.backendL.value(from), m.reasonL.value(reason)).Inc()
}

// BreakerState publishes the state of a breaker: closed, half-open or open. Other states are ignored.
func (m *Metrics) BreakerState(backend, state string) {
	var v float64
	switch state {
	case "closed":
	case "half-open":
		v = 1
	case "open":
		v = 2
	default:
		return
	}
	b := m.backendL.value(backend)
	if b == labelNone || b == labelOther {
		return // a gauge shared by several backends would lie
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.breakers[b] = true
	m.breaker.WithLabelValues(b).Set(v)
}

// RetainBackends drops the breaker series of every backend that is not listed. Call it after a reload: the last state of a
// removed backend would otherwise be reported (and alerted on) forever.
func (m *Metrics) RetainBackends(names []string) {
	keep := make(map[string]bool, len(names))
	for _, n := range names {
		keep[n] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for b := range m.breakers {
		if !keep[b] {
			delete(m.breakers, b)
			m.breaker.DeleteLabelValues(b)
		}
	}
}

// Tokens adds the usage reported by a backend. cached is the part of in that was served from the prompt cache.
func (m *Metrics) Tokens(backend string, in, out, cached int64) {
	b := m.backendL.value(backend)
	add(m.tokens.WithLabelValues(b, "input"), float64(in))
	add(m.tokens.WithLabelValues(b, "output"), float64(out))
	add(m.tokens.WithLabelValues(b, "cached"), float64(cached))
}

// Cost says who pays for what. The names of the gateway and the team are empty when there is none: "none" could be the name of one.
type Cost struct{ Gateway, Namespace, Team, Tier, Backend, User string }

func newCost(user bool) *prometheus.CounterVec {
	labels, help := []string{"gateway", "namespace", "team", "tier", "backend"}, "Cost in USD computed from the configured prices."
	if user {
		labels = append(labels, "user")
		help += " A series with a user is 0 the first time that it is collected, so that increase() sees where it begins; a second Prometheus may miss that."
	}
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: prefix + "cost_usd_total", Help: help}, labels)
}

// UserLabel switches the user label of the cost. The counters start again, as after a restart: a family has one set of labels.
func (m *Metrics) UserLabel(on bool) {
	m.costMu.Lock()
	defer m.costMu.Unlock()
	if on == m.withUser {
		return
	}
	m.withUser, m.cost, m.users = on, newCost(on), map[prometheus.Metric][]string{}
}

// costCollector describes nothing: a registry never lets a metric change its labels otherwise.
type costCollector struct{ m *Metrics }

func (costCollector) Describe(chan<- *prometheus.Desc) {}

// Collect shows a series with a user as 0 the first time, whatever it is worth by then. increase() in PromQL ignores the first value of
// a series, and nobody knows the users before they spend something, so the budget of a team would miss the first requests of each one, on
// every pod. The real value follows with the next scrape. "The first time" is once per process: of two Prometheus servers that scrape the
// same pod, only one gets the 0. The other may count less for a new user, by what was spent before its first scrape. So may the only one
// when somebody else reads /metrics before it.
func (c costCollector) Collect(ch chan<- prometheus.Metric) {
	m := c.m
	m.costMu.Lock()
	defer m.costMu.Unlock()
	all := make(chan prometheus.Metric)
	go func(cost *prometheus.CounterVec) {
		cost.Collect(all)
		close(all)
	}(m.cost)
	for x := range all {
		if labels := m.users[x]; labels != nil {
			m.users[x] = nil
			x = prometheus.MustNewConstMetric(x.Desc(), prometheus.CounterValue, 0, labels...)
		}
		ch <- x
	}
}

// CostUSD adds the cost of a request. A cost of 0 only creates the series: increase() in PromQL does not see the first value of a
// series that starts with one.
func (m *Metrics) CostUSD(c Cost, usd float64) {
	m.costMu.Lock()
	defer m.costMu.Unlock()
	l := []string{c.Gateway, c.Namespace, c.Team, tierLabel(c.Tier), m.backendL.value(c.Backend)}
	if m.withUser {
		l = append(l, m.user(c.User))
	}
	x := m.cost.WithLabelValues(l...)
	if m.withUser && c.User != "" {
		if _, known := m.users[x]; !known {
			m.users[x] = l
		}
	}
	add(x, usd)
}

// user names are data of the identity provider, such as e-mail addresses.
func (m *Metrics) user(v string) string {
	if v == "" {
		return ""
	}
	return m.userL.admit(v, len(v) <= 253 && utf8.ValidString(v) && !strings.ContainsFunc(v, unicode.IsControl))
}

// Budget records a request that the budget of a team refused or restricted.
func (m *Metrics) Budget(team, action string) {
	m.budgets.WithLabelValues(team, m.actionL.value(action)).Inc()
}

// OIDC records the result of a token check.
func (m *Metrics) OIDC(result string) { m.oidc.WithLabelValues(m.resultL.value(result)).Inc() }

// Teams publishes the budgets of a configuration and forgets those of the last one. A budget without a window only blocks the members of
// an invalid policy: nothing is used up, which is what the alerts say about these numbers.
func (m *Metrics) Teams(teams []config.Team) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage.Reset()
	m.state.Reset()
	for i := range teams {
		b := teams[i].Budget
		if b == nil || b.Window == "" {
			continue
		}
		m.usage.WithLabelValues(teams[i].Name).Set(b.UtilizationPct / 100)
		for _, s := range []string{config.BudgetNormal, config.BudgetSoft, config.BudgetHard, config.BudgetUnavailable} {
			v := 0.0
			if s == b.State {
				v = 1
			}
			m.state.WithLabelValues(teams[i].Name, s).Set(v)
		}
	}
}

// StreamLoop records a stream cut by the loop detector.
func (m *Metrics) StreamLoop(reason string) { m.loops.WithLabelValues(m.loopL.value(reason)).Inc() }

// ConfigReload records a reload. The hash is published only when it was applied.
func (m *Metrics) ConfigReload(ok bool, hash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !ok {
		m.reloads.WithLabelValues("failure").Inc()
		m.reloadOK.Set(0)
		return
	}
	m.reloads.WithLabelValues("success").Inc()
	m.reloadOK.Set(1)
	m.reloadTime.SetToCurrentTime()
	switch {
	case hash == "":
		hash = labelNone
	case !wellFormed(hash, false):
		hash = labelOther
	}
	m.configInfo.WithLabelValues(hash).Set(1)
	if m.hash != "" && m.hash != hash {
		m.configInfo.DeleteLabelValues(m.hash)
	}
	m.hash = hash
}

// Bind sets the sources that are read at scrape time: the routing cache and the tasks of the batch store by state. Either may
// be nil, and a later call replaces both. A batch source that is slow or returns nil only leaves its series out of the scrape.
func (m *Metrics) Bind(cache func() (hits, misses, entries int64), batch func() map[string]int64) {
	m.bound.set(cache, batch)
}

// Totals are the counters since the start of the process, for the admin API.
type Totals struct {
	Requests int64
	// Status is keyed by class ("2xx"); the other maps by the name of the thing counted.
	Status, Domain, Tier, Backend map[string]int64
	Card                          map[string]int64
	// LoRA counts every request for an adapter, LoRAFallback the subset answered by the base model.
	LoRA, LoRAFallback map[string]int64
	PII, Art9          map[string]int64
	GuardRule          map[string]int64
	// Failovers by the backend that was left.
	Failovers   map[string]int64
	StreamLoops int64
}

// Totals sums the counters. The maps belong to the caller and are never nil.
func (m *Metrics) Totals() Totals {
	t := Totals{Status: map[string]int64{}, Domain: map[string]int64{}, Tier: map[string]int64{}, Backend: map[string]int64{},
		Card: map[string]int64{}, LoRA: map[string]int64{}, LoRAFallback: map[string]int64{}, PII: map[string]int64{}, Art9: map[string]int64{},
		GuardRule: map[string]int64{}, Failovers: map[string]int64{}}
	families, _ := m.counters.Gather() // plain counters cannot fail to collect
	for _, f := range families {
		for _, x := range f.GetMetric() {
			n, l := int64(x.GetCounter().GetValue()), map[string]string{}
			for _, p := range x.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			switch f.GetName() {
			case prefix + "requests_total":
				class := labelOther
				if c := l["code"]; c != labelOther {
					class = c[:1] + "xx"
				}
				t.Requests += n
				t.Status[class] += n
				t.Domain[l["domain"]] += n
				t.Tier[l["tier"]] += n
				t.Backend[l["backend"]] += n
			case prefix + "card_activations_total":
				t.Card[l["card"]] += n
			case prefix + "lora_requests_total":
				t.LoRA[l["adapter"]] += n
				if l["fallback"] == "true" {
					t.LoRAFallback[l["adapter"]] += n
				}
			case prefix + "pii_redactions_total":
				t.PII[l["type"]] += n
			case prefix + "art9_blocks_total":
				t.Art9[l["category"]] += n
			case prefix + "guard_blocks_total":
				t.GuardRule[l["rule"]] += n
			case prefix + "failovers_total":
				t.Failovers[l["from"]] += n
			case prefix + "stream_loops_total":
				t.StreamLoops += n
			}
		}
	}
	return t
}

// Handler serves the registry in the Prometheus and OpenMetrics formats.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError, EnableOpenMetrics: true})
}

// add ignores what a counter cannot represent; a negative value would panic and NaN would poison the series.
func add(c prometheus.Counter, v float64) {
	if v > 0 && !math.IsInf(v, 1) {
		c.Add(v)
	}
}

func tierLabel(t string) string { return enumLabel(t, config.Tiers) }

func enumLabel(v string, allowed []string) string {
	if v == "" {
		return labelNone
	}
	for _, a := range allowed {
		if a == v {
			return v
		}
	}
	return labelOther
}

// labelSet admits a bounded number of well-formed values. It is the last line of defence against a caller that passes
// something other than a name of the configuration.
type labelSet struct {
	mu    sync.RWMutex
	seen  map[string]struct{}
	max   int
	slash bool // names may contain "/"
}

func newLabelSet(limit int, slash bool, known ...string) *labelSet {
	l := &labelSet{seen: make(map[string]struct{}, len(known)), max: limit, slash: slash}
	for _, k := range known {
		l.seen[k] = struct{}{}
	}
	return l
}

func (l *labelSet) value(v string) string {
	if v == "" {
		return labelNone
	}
	l.mu.RLock()
	_, ok := l.seen[v]
	l.mu.RUnlock()
	if ok {
		return v
	}
	return l.admit(v, wellFormed(v, l.slash))
}

func (l *labelSet) admit(v string, valid bool) string {
	if !valid {
		return labelOther
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.seen[v]; !ok {
		if len(l.seen) >= l.max {
			return labelOther
		}
		l.seen[v] = struct{}{}
	}
	return v
}

// wellFormed accepts identifiers: up to 253 letters, digits and "-_.:", plus "/" when allowed.
func wellFormed(v string, slash bool) bool {
	if v == "" || len(v) > 253 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == ':':
		case c == '/' && slash:
		default:
			return false
		}
	}
	return true
}

var (
	cacheHitsDesc    = prometheus.NewDesc(prefix+"routing_cache_hits_total", "Routing embeddings served from the cache.", nil, nil)
	cacheMissesDesc  = prometheus.NewDesc(prefix+"routing_cache_misses_total", "Routing embeddings that had to be computed.", nil, nil)
	cacheEntriesDesc = prometheus.NewDesc(prefix+"routing_cache_entries", "Entries of the routing cache.", nil, nil)
	batchTasksDesc   = prometheus.NewDesc(prefix+"batch_tasks", "Tasks of the batch store by state.", []string{"state"}, nil)
)

// boundCollector reads the sources of Bind when the registry is scraped.
type boundCollector struct {
	wait   time.Duration
	states *labelSet

	mu     sync.Mutex
	cache  func() (hits, misses, entries int64)
	batch  func() map[string]int64
	flight *batchRead
}

type batchRead struct {
	done   chan struct{}
	counts map[string]int64
}

func newBoundCollector(wait time.Duration) *boundCollector {
	return &boundCollector{wait: wait, states: newLabelSet(maxEnums, false)}
}

func (b *boundCollector) set(cache func() (int64, int64, int64), batch func() map[string]int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cache, b.batch = cache, batch
}

func (b *boundCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- cacheHitsDesc
	ch <- cacheMissesDesc
	ch <- cacheEntriesDesc
	ch <- batchTasksDesc
}

func (b *boundCollector) Collect(ch chan<- prometheus.Metric) {
	b.mu.Lock()
	cache := b.cache
	b.mu.Unlock()
	if cache != nil {
		hits, misses, entries := cache()
		ch <- prometheus.MustNewConstMetric(cacheHitsDesc, prometheus.CounterValue, float64(hits))
		ch <- prometheus.MustNewConstMetric(cacheMissesDesc, prometheus.CounterValue, float64(misses))
		ch <- prometheus.MustNewConstMetric(cacheEntriesDesc, prometheus.GaugeValue, float64(entries))
	}
	counts := map[string]int64{} // several states may collapse into "other"; duplicated series would fail the scrape
	for s, n := range b.readBatch() {
		counts[b.states.value(s)] += n
	}
	for s, n := range counts {
		ch <- prometheus.MustNewConstMetric(batchTasksDesc, prometheus.GaugeValue, float64(n), s)
	}
}

// readBatch calls the batch source for at most b.wait. Concurrent and later scrapes join a call that is still running, so a
// store that hangs holds one goroutine and never the scrape.
func (b *boundCollector) readBatch() map[string]int64 {
	b.mu.Lock()
	r := b.flight
	if r == nil {
		if b.batch == nil {
			b.mu.Unlock()
			return nil
		}
		r = &batchRead{done: make(chan struct{})}
		b.flight = r
		go func(read func() map[string]int64) {
			r.counts = read()
			b.mu.Lock()
			b.flight = nil
			b.mu.Unlock()
			close(r.done)
		}(b.batch)
	}
	b.mu.Unlock()
	t := time.NewTimer(b.wait)
	defer t.Stop()
	select {
	case <-r.done:
		return r.counts
	case <-t.C:
		return nil
	}
}
