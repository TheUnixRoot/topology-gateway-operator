package budget

import (
	"math"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

func limits(change ...func(*v1alpha1.TeamBudget)) *v1alpha1.TeamBudget {
	t := &v1alpha1.TeamPolicy{Spec: v1alpha1.TeamPolicySpec{Budget: &v1alpha1.TeamBudget{Enabled: true, LimitUSD: 50}}}
	validation.DefaultTeamPolicy(t)
	for _, c := range change {
		c(t.Spec.Budget)
	}
	return t.Spec.Budget
}

func TestDecide(t *testing.T) {
	type B = v1alpha1.TeamBudget
	for _, tc := range []struct {
		name          string
		budget        *B
		spend         float64
		state, action string
		tier          string
		pct           float64
	}{
		{"nothing", limits(), 0, "normal", "", "", 0},
		{"20 %", limits(), 10, "normal", "", "", 20},
		{"just below", limits(), 39.99, "normal", "", "", 79.98},
		{"soft is inclusive", limits(), 40, "soft-degraded", "downgrade-to-tier", "base", 80},
		{"85 %", limits(), 42.5, "soft-degraded", "downgrade-to-tier", "base", 85},
		{"hard is inclusive", limits(), 50, "hard-blocked", "block-429", "", 100},
		{"105 %", limits(), 52.5, "hard-blocked", "block-429", "", 105},
		{"local only", limits(func(b *B) { b.SoftAction = "local-only" }), 45, "soft-degraded", "local-only", "", 90},
		{"alert only", limits(func(b *B) { b.SoftAction = "alert-only" }), 45, "soft-degraded", "alert-only", "", 90},
		{"hard local only", limits(func(b *B) { b.HardAction = "local-only" }), 60, "hard-blocked", "local-only", "", 120},
		{"equal thresholds", limits(func(b *B) { b.SoftThresholdPct, b.HardThresholdPct = 60, 60 }), 30, "hard-blocked", "block-429", "", 60},
		{"hard above the limit", limits(func(b *B) { b.HardThresholdPct = 150 }), 60, "soft-degraded", "downgrade-to-tier", "base", 120},
		{"floating point", limits(func(b *B) { b.LimitUSD, b.SoftThresholdPct = 0.3, 70 }), 0.1 + 0.11, "soft-degraded", "downgrade-to-tier", "base", 70},
		{"tiny limit", limits(func(b *B) { b.LimitUSD = 5e-324 }), 1, "hard-blocked", "block-429", "", 1e6},
		{"huge spending", limits(), math.MaxFloat64, "hard-blocked", "block-429", "", 1e6},
		{"no limit is no money", limits(func(b *B) { b.LimitUSD = 0 }), 0, "hard-blocked", "block-429", "", 1e6},
	} {
		d := Decide(tc.budget, tc.spend)
		if d.State != tc.state || d.Action != tc.action || d.MaxTier != tc.tier || d.UtilizationPct != tc.pct || d.Window != "24h" || d.LimitUSD != tc.budget.LimitUSD {
			t.Errorf("%s: %+v", tc.name, d)
		}
		if again := Decide(tc.budget, d.SpendUSD); again != d {
			t.Errorf("%s: deciding on the published number gives %+v, not %+v", tc.name, again, d)
		}
	}
}

func TestWithoutMetrics(t *testing.T) {
	type B = v1alpha1.TeamBudget
	at := func(spend float64) *config.TeamBudget { d := Decide(limits(), spend); return &d }
	degraded := WithoutMetrics(limits(), at(45), v1alpha1.MetricsDegradeToLocal)
	for _, tc := range []struct {
		name          string
		budget        *B
		last          *config.TeamBudget
		policy        v1alpha1.MetricsUnavailablePolicy
		state, action string
		spend         float64
	}{
		{"keep a block", limits(), at(52), "keep-last", "hard-blocked", "block-429", 52},
		{"keep a degradation", limits(), at(45), "keep-last", "soft-degraded", "downgrade-to-tier", 45},
		{"keep normal", limits(), at(1), "keep-last", "normal", "", 1},
		{"unknown policy keeps", limits(), at(52), "", "hard-blocked", "block-429", 52},
		{"nothing to keep", limits(), nil, "keep-last", "metrics-unavailable", "", 0},
		{"allow", limits(), at(52), "allow", "metrics-unavailable", "", 52},
		{"allow without a past", limits(), nil, "allow", "metrics-unavailable", "", 0},
		{"degrade", limits(), at(1), "degrade-to-local", "metrics-unavailable", "local-only", 1},
		{"degrade without a past", limits(), nil, "degrade-to-local", "metrics-unavailable", "local-only", 0},
		{"keep after degrade", limits(), &degraded, "keep-last", "soft-degraded", "downgrade-to-tier", 45},
		{"higher limit releases", limits(func(b *B) { b.LimitUSD = 500 }), at(52), "keep-last", "normal", "", 52},
		{"new action", limits(func(b *B) { b.HardAction = "local-only" }), at(52), "keep-last", "hard-blocked", "local-only", 52},
		{"another window", limits(func(b *B) { b.Window = "30d" }), at(52), "keep-last", "hard-blocked", "block-429", 52},
	} {
		d := WithoutMetrics(tc.budget, tc.last, tc.policy)
		if d.State != tc.state || d.Action != tc.action || d.SpendUSD != tc.spend || d.Window != string(tc.budget.Window) || d.LimitUSD != tc.budget.LimitUSD {
			t.Errorf("%s: %+v", tc.name, d)
		}
		if again := WithoutMetrics(tc.budget, &d, tc.policy); again != d {
			t.Errorf("%s: not stable: %+v, then %+v", tc.name, d, again)
		}
	}
}

func TestPublish(t *testing.T) {
	b := limits(func(b *v1alpha1.TeamBudget) { b.LimitUSD = 100 })
	published, writes := Publish(nil, Decide(b, 10)), 0
	step := func(spend float64) {
		if next := Publish(&published, Decide(b, spend)); next != published {
			published = next
			writes++
		}
	}
	for _, s := range []float64{10, 11, 14.9, 9, 5.1, 14} {
		step(s)
	}
	if writes != 0 || published.UtilizationPct != 10 {
		t.Errorf("%d writes within one step, published %+v", writes, published)
	}
	step(15)
	if writes != 1 || published.SpendUSD != 15 {
		t.Errorf("a whole step is not published: %+v", published)
	}
	step(79)
	step(80)
	if writes != 3 || published.State != "soft-degraded" || published.SpendUSD != 80 {
		t.Errorf("a new state is published at once: %+v", published)
	}
	b.SoftMaxTier = "s"
	if step(80); writes != 4 || published.MaxTier != "s" {
		t.Errorf("a new action is published at once: %+v", published)
	}
	b.LimitUSD = 99.99
	if step(80); writes != 5 {
		t.Error("a new limit is not published")
	}
}
