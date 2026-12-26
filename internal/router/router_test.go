package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// fakeEmbedder hashes the words of a text into dims buckets, so texts that share words are similar. fixed overrides texts.
type fakeEmbedder struct {
	model string
	local bool

	mu     sync.Mutex
	dims   int
	fixed  map[string][]float32
	err    error
	hang   chan struct{} // when set, Embed waits for it or for the context
	deaf   bool          // hang without honouring the context
	calls  int
	texts  []string
	sizes  []int
	inside chan struct{} // receives one value per call that started
}

func (f *fakeEmbedder) Model() string { return f.model }
func (f *fakeEmbedder) Local() bool   { return f.local }

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	f.calls++
	f.texts = append(f.texts, texts...)
	f.sizes = append(f.sizes, len(texts))
	dims, err, hang, deaf, inside := f.dims, f.err, f.hang, f.deaf, f.inside
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if v, ok := f.fixed[t]; ok {
			out[i] = v
			continue
		}
		out[i] = make([]float32, dims)
		for _, w := range words(t) {
			h := fnv.New32a()
			h.Write([]byte(w))
			out[i][int(h.Sum32())%dims]++
		}
	}
	f.mu.Unlock()
	if inside != nil {
		inside <- struct{}{}
	}
	if hang != nil {
		if deaf {
			<-hang
		} else {
			select {
			case <-hang:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (f *fakeEmbedder) set(fn func(*fakeEmbedder)) { f.mu.Lock(); defer f.mu.Unlock(); fn(f) }
func (f *fakeEmbedder) count() int                 { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock                   { return &clock{t: time.Unix(1_700_000_000, 0)} }
func (c *clock) now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

func testConfig() *config.GatewayConfig {
	c := config.Default()
	c.Domains = []config.Domain{
		{Name: "finance", Description: "invoices budgets taxes accounting balance", Keywords: []string{"invoice", "cash flow"},
			Examples: []string{"prepare the quarterly budget and taxes"}},
		{Name: "software", Description: "programming code debugging compilers databases", Keywords: []string{"golang", "pull request", "c++"},
			Examples: []string{"debugging code that leaks memory"},
			Subdomains: []config.Subdomain{
				{Name: "backend", Description: "servers queues storage replication", Keywords: []string{"grpc"}},
				{Name: "frontend", Description: "browsers layout styles components", Keywords: []string{"css"}},
			}},
		{Name: "writing", Description: "essays novels poetry style narrative", Keywords: []string{"résumé", "poem"}},
	}
	c.Cards = []config.Card{
		{Name: "tax-card", Domains: []string{"*"}, Trigger: config.TriggerSemantic, Examples: []string{"taxes accounting", "budgets taxes"}},
		{Name: "kw-card", Domains: []string{"*"}, Trigger: config.TriggerKeyword, Keywords: []string{"x"}, Examples: []string{"ignored"}},
	}
	return &c
}

// axes returns a vector with the given leading components.
func axes(dims int, v ...float32) []float32 {
	out := make([]float32, dims)
	copy(out, v)
	return out
}

// axisConfig has the domains a, b and c, whose centroids are the first three axes.
func axisConfig(emb *fakeEmbedder) *config.GatewayConfig {
	c := config.Default()
	for i, n := range []string{"a", "b", "c"} {
		c.Domains = append(c.Domains, config.Domain{Name: "dom-" + n, Description: "about " + n, Keywords: nil})
		v := make([]float32, emb.dims)
		v[i] = 1
		if emb.fixed == nil {
			emb.fixed = map[string][]float32{}
		}
		emb.fixed["about "+n] = v
	}
	return &c
}

func mustWarm(t testing.TB, r *Router) {
	t.Helper()
	if err := r.Warm(context.Background()); err != nil {
		t.Fatalf("Warm: %v", err)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-4 }

func TestSemanticAcrossDimensions(t *testing.T) {
	for _, dims := range []int{384, 1024, 4096} {
		t.Run(fmt.Sprint(dims), func(t *testing.T) {
			emb := &fakeEmbedder{model: "m", dims: dims}
			r := New(testConfig(), emb, NewState(), Options{})
			if d := r.Route(context.Background(), Query{Text: "golang"}); d.Fallback != FallbackNotReady || d.Mode != ModeLexical || d.Domain != "software" {
				t.Fatalf("before Warm: %+v", d)
			}
			if emb.count() != 0 {
				t.Fatal("a request was embedded without centroids to compare with")
			}
			mustWarm(t, r)
			calls := emb.count()
			mustWarm(t, r)
			if emb.count() != calls {
				t.Fatal("the second Warm called the backend")
			}
			d := r.Route(context.Background(), Query{TenantID: "t", Text: "Taxes   and ACCOUNTING budgets"})
			if d.Domain != "finance" || d.Mode != ModeSemantic || d.Fallback != "" || d.Cache != CacheMiss || !d.Matched || len(d.Vector) != dims {
				t.Fatalf("got %+v", d)
			}
			if s, ok := r.CardScore(d.Vector, "tax-card"); !ok || s < 0.5 || s > 1 {
				t.Fatalf("CardScore = %v, %v", s, ok)
			}
			if _, ok := r.CardScore(d.Vector, "kw-card"); ok {
				t.Fatal("a keyword card has no centroid")
			}
			if _, ok := r.CardScore(d.Vector[:dims-1], "tax-card"); ok {
				t.Fatal("vectors of different size were compared")
			}
			if _, ok := r.CardScore(nil, "tax-card"); ok {
				t.Fatal("score without a vector")
			}
			if d = r.Route(context.Background(), Query{TenantID: "t", Text: "servers queues storage replication code debugging"}); d.Domain != "software" || d.Subdomain != "backend" {
				t.Fatalf("subdomain: %+v", d)
			}
			for _, c := range r.Centroids() {
				if !c.Ready || c.Dimensions != dims {
					t.Fatalf("centroid %+v", c)
				}
			}
		})
	}
}

func TestCentroidsListing(t *testing.T) {
	r := New(testConfig(), nil, nil, Options{})
	var got []string
	for _, c := range r.Centroids() {
		if c.Ready || c.Dimensions != 0 {
			t.Fatalf("%+v is ready without an embedder", c)
		}
		got = append(got, c.Kind+":"+c.Name)
	}
	want := "domain:finance domain:software domain:writing subdomain:software/backend subdomain:software/frontend card:tax-card"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %v", got)
	}
	if err := r.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCentroidIsNormalisedMeanOfUnitVectors(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 4, fixed: map[string][]float32{
		"desc": {10, 0, 0, 0}, "example": {0, 0.1, 0, 0}, "one, two": {0, 0, 3, 0}}}
	c := config.Default()
	c.Domains = []config.Domain{{Name: "d", Description: " Desc ", Examples: []string{"example"}, Keywords: []string{"one", "two"}}}
	r := New(&c, emb, nil, Options{})
	mustWarm(t, r)
	for i, x := range r.set.Load().vecs[0] {
		want := 1 / math.Sqrt(3)
		if i == 3 {
			want = 0
		}
		if !near(float64(x), want) {
			t.Fatalf("component %d = %v", i, x)
		}
	}
}

func TestSemanticDecisions(t *testing.T) {
	// The three centroids are orthogonal axes; components are the cosines, the 4th axis is unrelated content.
	rest := func(v ...float32) []float32 {
		sum := float32(0)
		for _, x := range v {
			sum += x * x
		}
		out := axes(384, v...)
		out[3] = float32(math.Sqrt(float64(1 - sum)))
		return out
	}
	emb := &fakeEmbedder{model: "m", dims: 384, fixed: map[string][]float32{
		"clear":       rest(0.8, 0.3, 0),
		"border":      rest(0.6, 0.57, 0),
		"weak":        rest(0.34, 0.1, 0),
		"weak second": rest(0.36, 0.34, 0),
		"tie":         rest(0, 0.6, 0.6),
		"tie magic":   rest(0, 0.6, 0.6),
	}}
	cfg := axisConfig(emb)
	r := New(cfg, emb, nil, Options{})
	mustWarm(t, r)
	for _, c := range []struct {
		text, domain, secondary string
		matched                 bool
		score, margin           float64
	}{
		{"clear", "dom-a", "", true, 0.8, 0.5},
		{"border", "dom-a", "dom-b", true, 0.6, 0.03},
		{"weak", "general", "", false, 0.34, 0.24},
		{"weak second", "dom-a", "", true, 0.36, 0.02},
		{"tie", "dom-b", "dom-c", true, 0.6, 0},
	} {
		d := r.Route(context.Background(), Query{Text: c.text})
		if d.Domain != c.domain || d.Secondary != c.secondary || d.Hybrid != (c.secondary != "") || d.Matched != c.matched ||
			!near(d.Score, c.score) || !near(d.Margin, c.margin) || d.Mode != ModeSemantic {
			t.Errorf("%s: %+v", c.text, d)
		}
	}

	// An exact keyword decides a semantic tie, but does not overturn a clear winner.
	emb.fixed["about c"], emb.fixed["magic"] = axes(384, 0, 0, 1), axes(384, 0, 0, 1)
	emb.fixed["clear magic"] = rest(0.8, 0, 0.3)
	cfg.Domains[2].Keywords = []string{"magic"}
	r = New(cfg, emb, nil, Options{})
	mustWarm(t, r)
	if d := r.Route(context.Background(), Query{Text: "tie magic"}); d.Domain != "dom-c" || d.Secondary != "dom-b" || !near(d.Margin, pointBoost) {
		t.Errorf("keyword boost: %+v", d)
	}
	if d := r.Route(context.Background(), Query{Text: "clear magic"}); d.Domain != "dom-a" || d.Hybrid {
		t.Errorf("a keyword overturned a clear match: %+v", d)
	}
}

func TestSingleDomainNeedsMoreEvidence(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 8, fixed: map[string][]float32{
		"about it": axes(8, 1), "so-so": axes(8, 0.45, 0.893), "good": axes(8, 0.55, 0.835)}}
	c := config.Default()
	c.Domains = []config.Domain{{Name: "it", Description: "about it"}}
	r := New(&c, emb, nil, Options{})
	mustWarm(t, r)
	if d := r.Route(context.Background(), Query{Text: "so-so"}); d.Domain != "general" || d.Matched {
		t.Errorf("%+v", d)
	}
	if d := r.Route(context.Background(), Query{Text: "good"}); d.Domain != "it" || d.Hybrid || !near(d.Score, 0.55) {
		t.Errorf("%+v", d)
	}
}

func TestSubdomainGate(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 16, fixed: map[string][]float32{
		"dom": axes(16, 1), "s1": axes(16, 0, 1), "s2": axes(16, 0, 0, 1),
		"none":  axes(16, 0.9, 0.2, 0.1, 0.374),
		"near":  axes(16, 0.7, 0.505, 0.504),
		"first": axes(16, 0.7, 0.6, 0.387),
	}}
	c := config.Default()
	c.Domains = []config.Domain{{Name: "dom", Description: "dom", Subdomains: []config.Subdomain{{Name: "one", Description: "s1"}, {Name: "two", Description: "s2"}}}}
	r := New(&c, emb, nil, Options{})
	mustWarm(t, r)
	for text, want := range map[string]string{"none": "", "near": "", "first": "one"} {
		if d := r.Route(context.Background(), Query{Text: text}); d.Domain != "dom" || d.Subdomain != want {
			t.Errorf("%s: %+v", text, d)
		}
	}
}

func TestNoDomainsStillGivesVectorForCards(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 384}
	c := testConfig()
	c.Domains = nil
	r := New(c, emb, nil, Options{})
	mustWarm(t, r)
	d := r.Route(context.Background(), Query{Text: "budgets taxes", ConversationKey: "x"})
	if d.Domain != "general" || d.Matched || d.Vector == nil {
		t.Fatalf("%+v", d)
	}
	if s, ok := r.CardScore(d.Vector, "tax-card"); !ok || s < 0.72 {
		t.Fatalf("score %v %v", s, ok)
	}

	c.Cards = nil
	r = New(c, emb, nil, Options{})
	mustWarm(t, r)
	before := emb.count()
	if d = r.Route(context.Background(), Query{Text: "budgets taxes"}); d.Vector != nil || emb.count() != before {
		t.Fatalf("embedded with nothing to compare: %+v", d)
	}
}

func TestSubdomainAndCardFailuresDoNotBlockDomains(t *testing.T) {
	nan := float32(math.NaN())
	emb := &fakeEmbedder{model: "m", dims: 64, fixed: map[string][]float32{
		"taxes accounting": make([]float32, 64), "budgets taxes": axes(64, nan)}}
	r := New(testConfig(), emb, nil, Options{})
	if err := r.Warm(context.Background()); err == nil {
		t.Fatal("no error for a card without a usable vector")
	}
	d := r.Route(context.Background(), Query{Text: "budgets taxes accounting"})
	if d.Mode != ModeSemantic || d.Domain != "finance" {
		t.Fatalf("%+v", d)
	}
	if _, ok := r.CardScore(d.Vector, "tax-card"); ok {
		t.Fatal("score for an unusable centroid")
	}
}

func TestUnusableQueryVectors(t *testing.T) {
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	emb := &fakeEmbedder{model: "m", dims: 384, fixed: map[string][]float32{
		"golang zero": make([]float32, 384), "golang nan": axes(384, 1, nan), "golang inf": axes(384, inf), "golang empty": {}, "golang nil": nil}}
	st := NewState()
	r := New(testConfig(), emb, st, Options{})
	mustWarm(t, r)
	for text := range emb.fixed {
		d := r.Route(context.Background(), Query{Text: text})
		if d.Mode != ModeLexical || d.Fallback != FallbackError || d.Domain != "software" || d.Vector != nil {
			t.Errorf("%s: %+v", text, d)
		}
	}
	if st.Stats().Entries != 0 {
		t.Error("an unusable vector was cached")
	}
	// One strange text does not disable embeddings for the others.
	if d := r.Route(context.Background(), Query{Text: "budgets taxes accounting"}); d.Mode != ModeSemantic {
		t.Errorf("%+v", d)
	}
}

func TestReloadKeepsStateAndSurvivesModelChange(t *testing.T) {
	st := NewState()
	small, big := &fakeEmbedder{model: "small", dims: 384}, &fakeEmbedder{model: "big", dims: 4096}
	q := Query{TenantID: "t", ConversationKey: "c", Text: "budgets taxes accounting"}
	r1 := New(testConfig(), small, st, Options{})
	mustWarm(t, r1)
	r1.Route(context.Background(), q)
	calls := small.count()

	// Same configuration: ready at once, and the cached vector is reused.
	r2 := New(testConfig(), small, st, Options{})
	if d := r2.Route(context.Background(), q); d.Cache != CacheHit || d.Mode != ModeSemantic || !d.Pinned {
		t.Fatalf("after reload: %+v", d)
	}
	mustWarm(t, r2)
	if small.count() != calls {
		t.Fatal("an unchanged reload called the backend")
	}

	// One domain edited: only its texts are embedded.
	edited := testConfig()
	edited.Domains[2].Examples = []string{"a new example"}
	r3 := New(edited, small, st, Options{})
	small.set(func(f *fakeEmbedder) { f.texts = nil })
	mustWarm(t, r3)
	if len(small.texts) != 3 {
		t.Fatalf("embedded %q", small.texts)
	}

	// Another model with another size: old vectors are never compared with the new ones.
	r4 := New(edited, big, st, Options{})
	if d := r4.Route(context.Background(), q); d.Fallback != FallbackNotReady {
		t.Fatalf("%+v", d)
	}
	mustWarm(t, r4)
	if d := r4.Route(context.Background(), q); d.Mode != ModeSemantic || d.Cache != CacheMiss || len(d.Vector) != 4096 || d.Domain != "finance" {
		t.Fatalf("%+v", d)
	}
	// The previous Router still works while requests drain.
	if d := r3.Route(context.Background(), q); d.Mode != ModeSemantic || len(d.Vector) != 384 {
		t.Fatalf("%+v", d)
	}

	// Rolling back is free; centroids of older generations are dropped.
	calls = small.count()
	r5 := New(edited, small, st, Options{})
	mustWarm(t, r5)
	if small.count() != calls {
		t.Fatal("a rollback computed the centroids again")
	}
	for range 3 {
		New(edited, small, st, Options{})
	}
	if n := len(st.centroids); n != len(r5.want) {
		t.Fatalf("%d centroids kept, want %d", n, len(r5.want))
	}
}

func TestSameModelChangesDimensions(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 384}
	clk := newClock()
	st := NewState()
	r := New(testConfig(), emb, st, Options{Now: clk.now})
	mustWarm(t, r)
	ctx := context.Background()
	old := Query{Text: "budgets taxes accounting golang"}
	r.Route(ctx, old)

	emb.set(func(f *fakeEmbedder) { f.dims = 1024 })
	d := r.Route(ctx, Query{Text: "golang code"})
	if d.Mode != ModeLexical || d.Fallback != FallbackNotReady || d.Domain != "software" {
		t.Fatalf("%+v", d)
	}
	mustWarm(t, r) // joins the one started in the background, or finds it finished
	clk.advance(coolDown)
	if d = r.Route(ctx, old); d.Mode != ModeSemantic || len(d.Vector) != 1024 || d.Cache != CacheMiss {
		t.Fatalf("a stale vector was used: %+v", d)
	}

	// A change noticed by Warm itself, because only one centroid was missing.
	emb.set(func(f *fakeEmbedder) { f.dims = 256 })
	c := testConfig()
	c.Domains[0].Description = "something else"
	r = New(c, emb, st, Options{Now: clk.now})
	mustWarm(t, r)
	for _, s := range r.Centroids() {
		if !s.Ready || s.Dimensions != 256 {
			t.Fatalf("%+v", s)
		}
	}
}

func TestSingleflight(t *testing.T) {
	const n = 50
	emb := &fakeEmbedder{model: "m", dims: 384}
	r := New(testConfig(), emb, nil, Options{EmbedTimeout: 30 * time.Second})
	mustWarm(t, r)
	before := emb.count()
	release := make(chan struct{})
	emb.set(func(f *fakeEmbedder) { f.hang, f.inside = release, make(chan struct{}, n) })

	// The request that starts the call gives up; the others must not notice.
	first, cancel := context.WithCancel(context.Background())
	gone := make(chan Decision)
	go func() { gone <- r.Route(first, Query{TenantID: "t", Text: "golang code"}) }()
	<-emb.inside
	cancel()
	if d := <-gone; d.Mode != ModeLexical || d.Fallback != FallbackError || d.Domain != "software" {
		t.Fatalf("cancelled: %+v", d)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	semantic := 0
	for range n {
		wg.Go(func() {
			if d := r.Route(context.Background(), Query{TenantID: "t", Text: "golang  CODE"}); d.Mode == ModeSemantic {
				mu.Lock()
				semantic++
				mu.Unlock()
			}
		})
	}
	close(release)
	wg.Wait()
	if semantic != n || emb.count() != before+1 {
		t.Fatalf("%d semantic decisions with %d calls", semantic, emb.count()-before)
	}
}

func TestTenantIsolation(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 384}
	st := NewState()
	r := New(testConfig(), emb, st, Options{})
	mustWarm(t, r)
	before := emb.count()
	ctx := context.Background()
	for _, tenant := range []string{"a", "b", "a|m", ""} {
		if d := r.Route(ctx, Query{TenantID: tenant, ConversationKey: "same", Text: "golang code"}); d.Cache != CacheMiss || d.Pinned {
			t.Errorf("tenant %q saw the state of another: %+v", tenant, d)
		}
	}
	if emb.count() != before+4 {
		t.Fatalf("%d calls", emb.count()-before)
	}
	if d := r.Route(ctx, Query{TenantID: "a", ConversationKey: "same", Text: "Golang code "}); d.Cache != CacheHit || !d.Pinned {
		t.Fatalf("%+v", d)
	}
	if s := st.Stats(); s != (CacheStats{Hits: 1, Misses: 4, Entries: 4, Pins: 4}) {
		t.Fatalf("%+v", s)
	}
	if hashParts("a", "b|c") == hashParts("a|b", "c") || hashParts("ab", "c") == hashParts("a", "bc") {
		t.Fatal("ambiguous key")
	}

	// Concurrent identical prompts of two tenants do not share the call in flight either.
	release := make(chan struct{})
	emb.set(func(f *fakeEmbedder) { f.hang, f.inside = release, make(chan struct{}, 2) })
	var wg sync.WaitGroup
	for _, tenant := range []string{"a", "b"} {
		wg.Go(func() { r.Route(ctx, Query{TenantID: tenant, Text: "poem"}) })
	}
	<-emb.inside
	<-emb.inside
	close(release)
	wg.Wait()
}

func TestCacheBounds(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 64}
	st := NewState()
	cfg := testConfig()
	cfg.Routing.CacheMaxEntries = 3
	r := New(cfg, emb, st, Options{})
	mustWarm(t, r)
	ctx := context.Background()
	for i := range 5 {
		r.Route(ctx, Query{Text: fmt.Sprint("golang ", i)})
		r.Route(ctx, Query{Text: "golang 0"}) // stays because it is used
	}
	if s := st.Stats(); s.Entries != 3 || s.Hits != 5 {
		t.Fatalf("%+v", s)
	}

	cfg = testConfig()
	cfg.Routing.CacheMaxEntries = 0
	r = New(cfg, emb, st, Options{})
	before := emb.count()
	for range 2 {
		if d := r.Route(ctx, Query{Text: "golang 0"}); d.Cache != CacheBypass || d.Mode != ModeSemantic {
			t.Fatalf("%+v", d)
		}
	}
	if s := st.Stats(); s.Entries != 0 || s.Hits != 5 || emb.count() != before+2 {
		t.Fatalf("%+v after %d calls", s, emb.count()-before)
	}
}

func TestPinning(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 32}
	cfg := axisConfig(emb)
	cfg.Routing.SessionPinningTTL = 60
	cfg.Domains[0].Subdomains = []config.Subdomain{{Name: "x", Description: "sub x"}, {Name: "y", Description: "sub y"}}
	for text, v := range map[string][]float32{
		"sub x": axes(32, 0, 0, 0, 1), "sub y": axes(32, 0, 0, 0, 0, 1),
		"start a":   axes(32, 0.7, 0, 0, 0.6),
		"continue":  axes(32, 0.1, 0.2, 0, 0, 0, 0.97),
		"slightly":  axes(32, 0.6, 0.64, 0, 0, 0, 0.48),
		"clearly b": axes(32, 0.5, 0.8, 0, 0, 0, 0.33),
	} {
		emb.fixed[text] = v
	}
	clk, st := newClock(), NewState()
	r := New(cfg, emb, st, Options{Now: clk.now})
	mustWarm(t, r)
	route := func(text string) Decision {
		return r.Route(context.Background(), Query{TenantID: "t", ConversationKey: "conv", Text: text})
	}
	check := func(step string, d Decision, domain, sub, secondary string, pinned bool) {
		t.Helper()
		if d.Domain != domain || d.Subdomain != sub || d.Secondary != secondary || d.Pinned != pinned {
			t.Fatalf("%s: %+v", step, d)
		}
	}
	check("no pin yet", route("continue"), "general", "", "", false)
	if st.Stats().Pins != 0 {
		t.Fatal("the default domain was pinned")
	}
	check("first", route("start a"), "dom-a", "x", "", false)
	check("vague follow-up", route("continue"), "dom-a", "x", "", true)
	d := route("slightly")
	check("rival within the margin", d, "dom-a", "x", "dom-b", true)
	if d.Margin != 0 || !near(d.Score, 0.6) {
		t.Fatalf("%+v", d)
	}
	check("clearly better", route("clearly b"), "dom-b", "", "", false)
	check("stays there", route("continue"), "dom-b", "", "", true)

	clk.advance(59 * time.Second)
	check("use renews the pin", route("continue"), "dom-b", "", "", true)
	clk.advance(59 * time.Second)
	check("renewed", route("continue"), "dom-b", "", "", true)
	clk.advance(60 * time.Second)
	check("expired", route("continue"), "general", "", "", false)

	check("again", route("clearly b"), "dom-b", "", "", false)
	reloaded := *cfg
	reloaded.Domains = cfg.Domains[:1:1]
	reloaded.Domains = append(reloaded.Domains, cfg.Domains[2])
	r = New(&reloaded, emb, st, Options{Now: clk.now})
	check("domain removed", route("continue"), "general", "", "", false)
	if st.Stats().Pins != 0 {
		t.Fatal("the pin of a removed domain survived")
	}

	reloaded.Routing.SessionPinningTTL = 0
	r = New(&reloaded, emb, st, Options{Now: clk.now})
	route("start a")
	check("pinning disabled", route("continue"), "general", "", "", false)
}

func TestPinsAreBounded(t *testing.T) {
	st, clk := NewState(), newClock()
	for i := range maxPins + 100 {
		st.putPin(hashParts(fmt.Sprint(i)), pin{domain: "d", used: clk.now()}, time.Minute)
	}
	if n := st.Stats().Pins; n != maxPins {
		t.Fatalf("%d pins", n)
	}
	clk.advance(time.Minute)
	st.putPin(hashParts("new"), pin{domain: "d", used: clk.now()}, time.Minute)
	if n := st.Stats().Pins; n != 1 {
		t.Fatalf("%d pins after the others expired", n)
	}
}

func TestLocalOnly(t *testing.T) {
	remote, local := &fakeEmbedder{model: "m", dims: 64}, &fakeEmbedder{model: "m", dims: 64, local: true}
	q := Query{Text: "golang code debugging", LocalOnly: true}
	r := New(testConfig(), remote, nil, Options{})
	mustWarm(t, r)
	before := remote.count()
	if d := r.Route(context.Background(), q); d.Mode != ModeLexical || d.Fallback != FallbackLocalOnly || d.Cache != CacheBypass || d.Domain != "software" {
		t.Fatalf("%+v", d)
	}
	if remote.count() != before {
		t.Fatal("a local-only text left the cluster")
	}
	r = New(testConfig(), local, nil, Options{})
	mustWarm(t, r)
	if d := r.Route(context.Background(), q); d.Mode != ModeSemantic || d.Fallback != "" {
		t.Fatalf("%+v", d)
	}
}

func TestFailingEmbedderCoolsDown(t *testing.T) {
	const secret = "https://user:hunter2@host/embeddings golang private text"
	emb := &fakeEmbedder{model: "m", dims: 384}
	clk := newClock()
	var logs bytes.Buffer
	r := New(testConfig(), emb, nil, Options{Now: clk.now, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	mustWarm(t, r)
	before := emb.count()
	emb.set(func(f *fakeEmbedder) { f.err = errors.New(secret) })
	route := func(i int) Decision {
		return r.Route(context.Background(), Query{Text: fmt.Sprint("golang ", i)})
	}
	for i := range 20 {
		if d := route(i); d.Domain != "software" || d.Mode != ModeLexical || d.Fallback != FallbackError {
			t.Fatalf("%+v", d)
		}
	}
	if n := emb.count() - before; n != 1 {
		t.Fatalf("%d calls to a failing backend", n)
	}
	clk.advance(coolDown)
	route(30) // the probe fails
	route(31)
	if n := emb.count() - before; n != 2 {
		t.Fatalf("%d calls after the first cool-down", n)
	}
	emb.set(func(f *fakeEmbedder) { f.err = nil })
	clk.advance(coolDown)
	if d := route(32); d.Mode != ModeSemantic {
		t.Fatalf("no recovery: %+v", d)
	}
	if d := route(33); d.Mode != ModeSemantic {
		t.Fatalf("no recovery: %+v", d)
	}

	// A text the model refuses is not an outage.
	emb.set(func(f *fakeEmbedder) { f.err = &oai.Error{Status: 400, Code: "too_long"} })
	route(34)
	emb.set(func(f *fakeEmbedder) { f.err = nil })
	if d := route(35); d.Mode != ModeSemantic {
		t.Fatalf("a refused text disabled embeddings: %+v", d)
	}

	emb.set(func(f *fakeEmbedder) { f.err = errors.New(secret) })
	r2 := New(testConfig(), emb, nil, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	err := r2.Warm(context.Background())
	if err == nil {
		t.Fatal("Warm hid the failure")
	}
	for _, w := range []string{"hunter2", "private", "host/"} {
		if strings.Contains(logs.String()+err.Error(), w) {
			t.Fatalf("%q leaked", w)
		}
	}
	if !strings.Contains(logs.String(), "embeddings unavailable") {
		t.Fatal("the outage was not logged")
	}
}

func TestOnlyOneProbeAfterCoolDown(t *testing.T) {
	var g gate
	now := time.Unix(0, 0)
	if !g.allow(now, time.Second) || !g.fail(now.Add(coolDown)) || g.fail(now.Add(coolDown)) {
		t.Fatal("gate")
	}
	now = now.Add(coolDown)
	if !g.allow(now, time.Second) || g.allow(now, time.Second) {
		t.Fatal("want exactly one probe")
	}
	if !g.allow(now.Add(time.Second), time.Second) {
		t.Fatal("a lost probe must not close the gate for ever")
	}
	g.ok()
	if !g.allow(now, time.Second) || !g.allow(now, time.Second) {
		t.Fatal("not open after a success")
	}
}

func TestHangingEmbedder(t *testing.T) {
	for _, deaf := range []bool{false, true} {
		t.Run(fmt.Sprintf("deaf=%v", deaf), func(t *testing.T) {
			emb := &fakeEmbedder{model: "m", dims: 384}
			r := New(testConfig(), emb, nil, Options{EmbedTimeout: 30 * time.Millisecond, Now: newClock().now})
			mustWarm(t, r)
			before := emb.count()
			release := make(chan struct{})
			defer close(release)
			emb.set(func(f *fakeEmbedder) { f.hang, f.deaf = release, deaf })
			start := time.Now()
			for i := range 50 {
				if d := r.Route(context.Background(), Query{Text: fmt.Sprint("poem ", i)}); d.Domain != "writing" || d.Fallback != FallbackError {
					t.Fatalf("%+v", d)
				}
			}
			// 50 timeouts would be 1.5 s.
			if e := time.Since(start); e > time.Second || emb.count() != before+1 {
				t.Fatalf("%v with %d calls", e, emb.count()-before)
			}
		})
	}
}

func TestClientDeadlineIsNotAnOutage(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 384}
	r := New(testConfig(), emb, nil, Options{EmbedTimeout: 30 * time.Second})
	mustWarm(t, r)
	release := make(chan struct{})
	emb.set(func(f *fakeEmbedder) { f.hang = release })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if d := r.Route(ctx, Query{Text: "poem"}); d.Domain != "writing" || d.Fallback != FallbackError {
		t.Fatalf("%+v", d)
	}
	close(release)
	if d := r.Route(context.Background(), Query{Text: "golang"}); d.Mode != ModeSemantic {
		t.Fatalf("an impatient client disabled embeddings: %+v", d)
	}
}

func TestWarmBatchesResumesAndShares(t *testing.T) {
	c := config.Default()
	for i := range 10 {
		d := config.Domain{Name: fmt.Sprintf("d%02d", i), Description: fmt.Sprint("description ", i)}
		for j := range 10 {
			d.Examples = append(d.Examples, fmt.Sprint("example ", i, " ", j))
		}
		c.Domains = append(c.Domains, d)
	}
	emb := &fakeEmbedder{model: "m", dims: 128}
	r := New(&c, emb, nil, Options{})
	release := make(chan struct{})
	emb.set(func(f *fakeEmbedder) { f.hang, f.inside = release, make(chan struct{}, 100) })
	errs := make(chan error, 20)
	for range 20 {
		go func() { errs <- r.Warm(context.Background()) }()
	}
	<-emb.inside
	close(release)
	for range 20 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if len(emb.texts) != 110 || len(emb.sizes) != 4 {
		t.Fatalf("%d texts in batches %v", len(emb.texts), emb.sizes)
	}

	// Cancelling the only caller cancels the backend call, and the next caller starts again.
	emb = &fakeEmbedder{model: "m", dims: 128, hang: make(chan struct{}), inside: make(chan struct{}, 10)}
	r = New(&c, emb, nil, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-emb.inside; cancel() }()
	if err := r.Warm(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	emb.set(func(f *fakeEmbedder) { f.hang = nil })
	mustWarm(t, r)

	// A failure in the middle keeps what was finished.
	st := NewState()
	fail := &failAfter{fakeEmbedder: fakeEmbedder{model: "m", dims: 128}, ok: 2}
	r = New(&c, fail, st, Options{})
	if r.Warm(context.Background()) == nil {
		t.Fatal("no error")
	}
	fail.ok = 100
	fail.texts = nil
	mustWarm(t, r)
	if n := len(fail.texts); n >= 110 || n == 0 {
		t.Fatalf("resumed with %d texts", n)
	}
}

type failAfter struct {
	fakeEmbedder
	ok int
}

func (f *failAfter) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if f.ok--; f.ok < 0 {
		return nil, errors.New("down")
	}
	return f.fakeEmbedder.Embed(ctx, texts)
}

type shortEmbedder struct{ fakeEmbedder }

func (s *shortEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return [][]float32{}, nil
}

func TestWrongNumberOfVectors(t *testing.T) {
	emb := &shortEmbedder{fakeEmbedder{model: "m", dims: 8}}
	if err := New(testConfig(), emb, nil, Options{}).Warm(context.Background()); err == nil {
		t.Fatal("no error")
	}
}

func TestConcurrentRouteWarmReload(t *testing.T) {
	st := NewState()
	embs := []*fakeEmbedder{{model: "m1", dims: 384}, {model: "m2", dims: 1024}, {model: "m1", dims: 1024}}
	var mu sync.RWMutex
	cur := New(testConfig(), embs[0], st, Options{})
	get := func() *Router { mu.RLock(); defer mu.RUnlock(); return cur }
	stop := make(chan struct{})
	var wg sync.WaitGroup
	loop := func(fn func(i int)) {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					fn(i)
				}
			}
		})
	}
	for g := range 4 {
		loop(func(i int) {
			r := get()
			d := r.Route(context.Background(), Query{TenantID: fmt.Sprint(g % 2), ConversationKey: fmt.Sprint(i % 7), Text: fmt.Sprint("golang code debugging ", i%50)})
			if d.Domain != "software" {
				t.Errorf("%+v", d)
			}
			r.CardScore(d.Vector, "tax-card")
		})
	}
	loop(func(int) { _ = get().Warm(context.Background()) })
	loop(func(int) { get().Centroids(); st.Stats() })
	for i := range 60 {
		c := testConfig()
		c.Routing.CacheMaxEntries = i % 3 * 20
		c.Domains[2].Description += fmt.Sprint(i % 5)
		r := New(c, embs[i%3], st, Options{})
		mu.Lock()
		cur = r
		mu.Unlock()
		_ = r.Warm(context.Background())
	}
	close(stop)
	wg.Wait()
	mustWarm(t, cur)
	if n := len(st.centroids); n > 4*len(cur.want) {
		t.Fatalf("%d centroids kept", n)
	}
}

func TestEmptyText(t *testing.T) {
	emb := &fakeEmbedder{model: "m", dims: 64}
	r := New(testConfig(), emb, nil, Options{})
	mustWarm(t, r)
	before := emb.count()
	r.Route(context.Background(), Query{ConversationKey: "c", Text: "golang code debugging"})
	d := r.Route(context.Background(), Query{ConversationKey: "c", Text: " \n\t "})
	if d.Domain != "software" || !d.Pinned || emb.count() != before+1 {
		t.Fatalf("%+v", d)
	}
}

func TestDryRunChangesNoPin(t *testing.T) {
	cfg := testConfig()
	st := NewState()
	r := New(cfg, nil, st, Options{})
	route := func(text string, dry bool) Decision {
		return r.Route(context.Background(), Query{TenantID: "t", ConversationKey: "c", Text: text, DryRun: dry})
	}
	if d := route("golang code", true); d.Domain != "software" || st.Stats().Pins != 0 {
		t.Fatalf("%+v, %d pins", d, st.Stats().Pins)
	}
	route("golang code", false)
	if d := route("hello", true); d.Domain != "software" || !d.Pinned {
		t.Errorf("the pin is not read: %+v", d)
	}
	st.putPin(hashParts("t", "c"), pin{domain: "gone", used: time.Now()}, time.Hour)
	if route("hello", true); st.Stats().Pins != 1 {
		t.Error("a dry run removed a pin")
	}
	if route("hello", false); st.Stats().Pins != 0 {
		t.Error("the pin of a domain that no longer exists stays")
	}
}

func TestOpeningKey(t *testing.T) {
	r := New(testConfig(), nil, NewState(), Options{})
	route := func(key, opening, text string) Decision {
		return r.Route(context.Background(), Query{TenantID: "t", ConversationKey: key, OpeningKey: opening, Text: text})
	}
	route("open", "open", "golang code")
	if d := route("open", "open", "hello"); d.Matched || d.Pinned {
		t.Errorf("a first turn continues another conversation: %+v", d)
	}
	if d := route("later", "open", "hello"); d.Domain != "software" || !d.Pinned {
		t.Errorf("the second turn lost the domain: %+v", d)
	}
	if d := route("other", "", "hello"); d.Matched {
		t.Errorf("%+v", d)
	}
}
