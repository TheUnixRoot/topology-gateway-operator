package telemetry

import (
	"fmt"
	"io"
	"math"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// gather renders the series of a registry as `name{label="value",...}` => value (the sample count for histograms).
func gather(t *testing.T, m *Metrics) map[string]float64 {
	t.Helper()
	families, err := m.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		for _, x := range f.GetMetric() {
			var l []string
			for _, p := range x.GetLabel() {
				l = append(l, fmt.Sprintf("%s=%q", p.GetName(), p.GetValue()))
			}
			sort.Strings(l)
			key := strings.TrimPrefix(f.GetName(), prefix) + "{" + strings.Join(l, ",") + "}"
			switch {
			case x.GetHistogram() != nil:
				out[key] = float64(x.GetHistogram().GetSampleCount())
			case x.GetGauge() != nil:
				out[key] = x.GetGauge().GetValue()
			default:
				out[key] = x.GetCounter().GetValue()
			}
		}
	}
	return out
}

func want(t *testing.T, got, exp map[string]float64) {
	t.Helper()
	for k, v := range exp {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s = %v (present %v), want %v", k, g, ok, v)
		}
	}
}

// absent fails when a series of the given metric family exists.
func absent(t *testing.T, got map[string]float64, families ...string) {
	t.Helper()
	for k := range got {
		for _, f := range families {
			if strings.HasPrefix(k, f+"{") {
				t.Errorf("unexpected series %s", k)
			}
		}
	}
}

func TestMetricsSeries(t *testing.T) {
	m := NewMetrics()
	m.Request("chat", "billing", "xl", "cloud", 200, 2*time.Second)
	m.Request("chat", "billing", "xl", "cloud", 200, -time.Second)
	m.Request("images", "", "", "", 451, time.Millisecond)
	m.Request("chat", "billing", "huge", "cloud", 0, time.Second)
	m.TTFT("chat", "xl", "cloud", 80*time.Millisecond)
	m.PII(map[string]int{"EMAIL": 2, "IBAN": 1, "IPV4": 0, "SECRET_KEY": -3})
	m.PII(nil)
	m.Art9Block([]string{"HEALTH", "RELIGION"})
	m.Art9Block([]string{"text of a user"})
	m.Art9Block(nil)
	m.GuardBlock("max_tool_repeats")
	m.CardHit("refund-policy")
	m.LoRAUse("org/legal-v2", false)
	m.LoRAUse("org/legal-v2", true)
	m.Failover("cloud", "http_5xx")
	m.Tokens("cloud", 100, 20, 60)
	m.Tokens("cloud", -1, -1, -1)
	cloud := Cost{Gateway: "gw", Namespace: "ns", Team: "core", Tier: "xl", Backend: "cloud", User: "ana"}
	m.CostUSD(cloud, 0.25)
	m.CostUSD(cloud, -1)
	m.CostUSD(cloud, math.NaN())
	m.CostUSD(cloud, math.Inf(1))
	m.StreamLoop("sentence_cycle")

	got := gather(t, m)
	want(t, got, map[string]float64{
		`requests_total{backend="cloud",code="200",domain="billing",endpoint="chat",tier="xl"}`:      2,
		`requests_total{backend="none",code="451",domain="none",endpoint="images",tier="none"}`:      1,
		`requests_total{backend="cloud",code="other",domain="billing",endpoint="chat",tier="other"}`: 1,
		`request_duration_seconds{backend="cloud",endpoint="chat",tier="xl"}`:                        2,
		`time_to_first_token_seconds{backend="cloud",endpoint="chat",tier="xl"}`:                     1,
		`pii_redactions_total{type="EMAIL"}`:                                                         2,
		`pii_redactions_total{type="IBAN"}`:                                                          1,
		`pii_redactions_total{type="SECRET_KEY"}`:                                                    0,
		`art9_blocks_total{category="HEALTH"}`:                                                       1,
		`art9_blocks_total{category="RELIGION"}`:                                                     1,
		`art9_blocks_total{category="other"}`:                                                        1,
		`art9_blocks_total{category="none"}`:                                                         1,
		`guard_blocks_total{rule="max_tool_repeats"}`:                                                1,
		`card_activations_total{card="refund-policy"}`:                                               1,
		`lora_requests_total{adapter="org/legal-v2",fallback="false"}`:                               1,
		`lora_requests_total{adapter="org/legal-v2",fallback="true"}`:                                1,
		`failovers_total{from="cloud",reason="http_5xx"}`:                                            1,
		`tokens_total{backend="cloud",kind="input"}`:                                                 100,
		`tokens_total{backend="cloud",kind="output"}`:                                                20,
		`tokens_total{backend="cloud",kind="cached"}`:                                                60,
		`cost_usd_total{backend="cloud",gateway="gw",namespace="ns",team="core",tier="xl"}`:          0.25,
		`stream_loops_total{reason="sentence_cycle"}`:                                                1,
	})
	if _, ok := got["go_goroutines{}"]; !ok {
		t.Error("the Go collector is missing")
	}
	if _, ok := got["process_open_fds{}"]; !ok {
		t.Error("the process collector is missing")
	}
}

func TestBreakerState(t *testing.T) {
	m := NewMetrics()
	for i, s := range []string{"closed", "half-open", "open"} {
		m.BreakerState("cloud", s)
		want(t, gather(t, m), map[string]float64{`breaker_state{backend="cloud"}`: float64(i)})
	}
	m.BreakerState("cloud", "exploded") // unknown states keep the last known one
	m.BreakerState("local", "closed")
	m.BreakerState("", "open")
	m.BreakerState("not a name", "open")
	got := gather(t, m)
	want(t, got, map[string]float64{`breaker_state{backend="cloud"}`: 2, `breaker_state{backend="local"}`: 0})
	for _, l := range []string{labelNone, labelOther} {
		if _, ok := got[`breaker_state{backend="`+l+`"}`]; ok {
			t.Errorf("breaker of %q published", l)
		}
	}
	m.RetainBackends([]string{"local"})
	got = gather(t, m)
	if _, ok := got[`breaker_state{backend="cloud"}`]; ok {
		t.Error("the breaker of a removed backend is still reported")
	}
	want(t, got, map[string]float64{`breaker_state{backend="local"}`: 0})
}

func TestLabelsAreBounded(t *testing.T) {
	m := NewMetrics()
	bad := []string{"john.doe@example.com", "two words", "a\nb", "ñ", strings.Repeat("x", 254)}
	for _, v := range bad {
		m.Request(v, v, v, v, 200, 0)
		m.Failover(v, v)
		m.CardHit(v)
		m.LoRAUse(v, false)
		m.GuardBlock(v)
		m.StreamLoop(v)
		m.PII(map[string]int{v: 1})
	}
	m.Request("/v1/chat/completions", "d", "s", "b", 200, 0) // paths are not endpoints
	for i := range maxNames + 100 {
		m.CardHit(fmt.Sprintf("card-%d", i))
	}
	for i := range maxEnums + 100 {
		m.GuardBlock(fmt.Sprintf("rule-%d", i))
		m.Request(fmt.Sprintf("endpoint-%d", i), "d", "s", "b", 200, 0)
	}
	m.Request("chat", "d", "s", "b", 200, 0) // a flood does not evict the real endpoints
	got := gather(t, m)
	n := map[string]int{}
	for k := range got {
		n[k[:strings.IndexByte(k, '{')]]++
		for _, v := range bad {
			if strings.Contains(k, strings.Trim(fmt.Sprintf("%q", v), `"`)) {
				t.Fatalf("raw value exported: %s", k)
			}
		}
	}
	if n["card_activations_total"] != maxNames+1 || n["guard_blocks_total"] != maxEnums+1 {
		t.Errorf("series: cards %d, rules %d", n["card_activations_total"], n["guard_blocks_total"])
	}
	if n["requests_total"] > maxEnums+3 {
		t.Errorf("requests_total has %d series", n["requests_total"])
	}
	want(t, got, map[string]float64{
		`card_activations_total{card="other"}`:                                                    float64(len(bad) + 100),
		`requests_total{backend="other",code="200",domain="other",endpoint="other",tier="other"}`: float64(len(bad)),
		`requests_total{backend="b",code="200",domain="d",endpoint="chat",tier="s"}`:              1,
	})
}

func TestConfigReload(t *testing.T) {
	m := NewMetrics()
	absent(t, gather(t, m), "config_info")
	m.ConfigReload(true, "aaaa")
	m.ConfigReload(true, "bbbb")
	m.ConfigReload(false, "cccc")
	got := gather(t, m)
	want(t, got, map[string]float64{
		`config_info{hash="bbbb"}`:               1,
		`config_reloads_total{result="success"}`: 2,
		`config_reloads_total{result="failure"}`: 1,
		`config_last_reload_successful{}`:        0,
	})
	for _, h := range []string{"aaaa", "cccc"} {
		if _, ok := got[`config_info{hash="`+h+`"}`]; ok {
			t.Errorf("stale hash %s", h)
		}
	}
	if ts := got["config_last_reload_success_timestamp_seconds{}"]; time.Since(time.Unix(int64(ts), 0)) > time.Minute {
		t.Errorf("timestamp %v", ts)
	}
	m.ConfigReload(true, "bbbb") // the same hash again must not delete its series
	want(t, gather(t, m), map[string]float64{`config_info{hash="bbbb"}`: 1, `config_last_reload_successful{}`: 1})
}

func TestBind(t *testing.T) {
	m := NewMetrics()
	families := []string{"routing_cache_hits_total", "routing_cache_misses_total", "routing_cache_entries", "batch_tasks"}
	absent(t, gather(t, m), families...)

	var hits int64
	m.Bind(func() (int64, int64, int64) { hits++; return hits, 7, 3 },
		func() map[string]int64 { return map[string]int64{"pending": 4, "bad state": 1, "worse state": 2} })
	gather(t, m)
	want(t, gather(t, m), map[string]float64{ // read again on every scrape
		`routing_cache_hits_total{}`: 2, `routing_cache_misses_total{}`: 7, `routing_cache_entries{}`: 3,
		`batch_tasks{state="pending"}`: 4, `batch_tasks{state="other"}`: 3,
	})
	m.Bind(nil, func() map[string]int64 { return nil })
	absent(t, gather(t, m), families...)
	m.Bind(nil, nil)
	absent(t, gather(t, m), families...)
}

func TestScrapeSurvivesAStuckBatchStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewMetrics()
		var calls atomic.Int32
		release := make(chan struct{})
		m.Bind(nil, func() map[string]int64 {
			calls.Add(1)
			<-release
			return map[string]int64{"running": 1}
		})
		m.CardHit("a")
		for range 3 {
			start := time.Now()
			got := gather(t, m)
			if d := time.Since(start); d != batchScrapeWait {
				t.Errorf("the scrape took %v", d)
			}
			absent(t, got, "batch_tasks")
			want(t, got, map[string]float64{`card_activations_total{card="a"}`: 1})
		}
		if calls.Load() != 1 {
			t.Errorf("%d calls pile up on a stuck store", calls.Load())
		}
		close(release)
		synctest.Wait()
		want(t, gather(t, m), map[string]float64{`batch_tasks{state="running"}`: 1})
	})
}

func TestTotals(t *testing.T) {
	m := NewMetrics()
	if z := m.Totals(); z.Requests != 0 || z.Domain == nil || z.Failovers == nil {
		t.Fatalf("empty totals: %+v", z)
	}
	m.Bind(nil, func() map[string]int64 { t.Error("Totals must not read the batch store"); return nil })
	m.Request("chat", "billing", "xl", "cloud", 200, time.Second)
	m.Request("chat", "billing", "s", "local", 201, time.Second)
	m.Request("systemone", "legal", "s", "local", 502, time.Second)
	m.Request("chat", "legal", "s", "", -1, time.Second)
	m.CardHit("a")
	m.LoRAUse("l", false)
	m.LoRAUse("l", true)
	m.PII(map[string]int{"EMAIL": 3})
	m.Art9Block([]string{"HEALTH"})
	m.GuardBlock("max_req_cost")
	m.Failover("cloud", "timeout")
	m.Failover("cloud", "network")
	m.StreamLoop("periodic_block")
	m.Tokens("cloud", 5, 5, 5)
	got := fmt.Sprint(m.Totals())
	exp := fmt.Sprint(Totals{
		Requests: 4,
		Status:   map[string]int64{"2xx": 2, "5xx": 1, "other": 1},
		Domain:   map[string]int64{"billing": 2, "legal": 2},
		Tier:     map[string]int64{"xl": 1, "s": 3},
		Backend:  map[string]int64{"cloud": 1, "local": 2, "none": 1},
		Card:     map[string]int64{"a": 1}, LoRA: map[string]int64{"l": 2}, LoRAFallback: map[string]int64{"l": 1},
		PII: map[string]int64{"EMAIL": 3}, Art9: map[string]int64{"HEALTH": 1}, GuardRule: map[string]int64{"max_req_cost": 1},
		Failovers: map[string]int64{"cloud": 2}, StreamLoops: 1,
	})
	if got != exp {
		t.Errorf("totals\n got %s\nwant %s", got, exp)
	}
}

func TestHandler(t *testing.T) {
	m := NewMetrics()
	m.CardHit("a")
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 || !strings.Contains(string(body), `topology_gateway_card_activations_total{card="a"} 1`) {
		t.Errorf("status %d, body:\n%s", w.Code, body)
	}
}

func TestMetricsConcurrency(t *testing.T) {
	m := NewMetrics()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				n := fmt.Sprintf("n-%d", i%20)
				m.Request("chat", n, "s", n, 200, time.Millisecond)
				m.BreakerState(n, "open")
				m.ConfigReload(true, n)
				if i%50 == 0 {
					m.Bind(func() (int64, int64, int64) { return 1, 1, 1 }, func() map[string]int64 { return map[string]int64{"pending": 1} })
					m.RetainBackends([]string{"n-1"})
					_ = m.Totals()
					if _, err := m.Registry.Gather(); err != nil {
						t.Errorf("goroutine %d: %v", g, err)
					}
				}
			}
		})
	}
	wg.Wait()
	if n := m.Totals().Requests; n != 1600 {
		t.Errorf("requests = %d", n)
	}
	infos := 0
	for k := range gather(t, m) {
		if strings.HasPrefix(k, "config_info{") {
			infos++
		}
	}
	if infos != 1 {
		t.Errorf("%d config_info series", infos)
	}
}

func TestCostByUser(t *testing.T) {
	m := NewMetrics()
	c := Cost{Gateway: "gw", Namespace: "ns", Team: "core", Tier: "xl", Backend: "cloud"}
	m.CostUSD(c, 1)
	m.UserLabel(true)
	for u, usd := range map[string]float64{"ana@example.com": 1, "": 2, "a\nb": 3, strings.Repeat("x", 300): 4} {
		c.User = u
		m.CostUSD(c, usd)
	}
	const l = `cost_usd_total{backend="cloud",gateway="gw",namespace="ns",team="core",tier="xl"`
	want(t, gather(t, m), map[string]float64{l + `,user="ana@example.com"}`: 0, l + `,user=""}`: 2, l + `,user="other"}`: 0}) // increase() needs the 0
	c.User = "ana@example.com"
	m.CostUSD(c, 0.5)
	want(t, gather(t, m), map[string]float64{l + `,user="ana@example.com"}`: 1.5, l + `,user=""}`: 2, l + `,user="other"}`: 7})
	m.UserLabel(true)
	m.UserLabel(false)
	m.CostUSD(c, 0)
	want(t, gather(t, m), map[string]float64{l + `}`: 0})
}

func TestTeamBudgets(t *testing.T) {
	m := NewMetrics()
	m.Teams([]config.Team{{Name: "gone", Budget: &config.TeamBudget{State: config.BudgetHard, Window: "24h"}}})
	m.Teams([]config.Team{{Name: "core", Budget: &config.TeamBudget{State: config.BudgetSoft, UtilizationPct: 85, Window: "24h"}}, {Name: "free"}})
	m.Budget("core", config.ActionBlock)
	m.OIDC("expired")
	got := gather(t, m)
	want(t, got, map[string]float64{
		`team_budget_utilization_ratio{team="core"}`:           0.85,
		`team_budget_state{state="soft-degraded",team="core"}`: 1,
		`team_budget_state{state="normal",team="core"}`:        0,
		`team_budget_state{state="hard-blocked",team="core"}`:  0,
		`budget_blocks_total{action="block-429",team="core"}`:  1,
		`oidc_auth_total{result="expired"}`:                    1,
	})
	for k := range got {
		if strings.Contains(k, `"gone"`) || strings.Contains(k, `"free"`) {
			t.Errorf("stale series %s", k)
		}
	}
}
