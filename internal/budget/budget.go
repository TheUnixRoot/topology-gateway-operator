// Package budget finds out in Prometheus what the teams of a gateway spent, and decides what follows from it. It is part of the
// control plane: the data plane only applies the decision that it finds in gateway.yaml.
package budget

import (
	"math"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

const (
	// publishStep is how many percentage points the utilization moves before a decision that stays the same is published again. Each
	// publication is a write of the ConfigMap and a reload of every pod.
	publishStep = 5
	// maxUtilization keeps the numbers finite with a tiny limit.
	maxUtilization = 1e6
	// tolerance of the comparison with a threshold: 0.8 * 100 must count as 80.
	tolerance = 1e-9
)

// Decide applies the thresholds of a budget, whose defaults are filled, to what the team spent. Reaching a threshold is enough.
func Decide(b *v1alpha1.TeamBudget, spendUSD float64) config.TeamBudget {
	spendUSD = round(spendUSD, 6) // the same number that gets published, so that deciding on it again gives the same state
	pct := maxUtilization
	if b.LimitUSD > 0 {
		pct = min(spendUSD/b.LimitUSD*100, maxUtilization)
	}
	state := config.BudgetNormal
	switch {
	case pct+tolerance >= float64(b.HardThresholdPct):
		state = config.BudgetHard
	case pct+tolerance >= float64(b.SoftThresholdPct):
		state = config.BudgetSoft
	}
	d := config.TeamBudget{State: state, Window: string(b.Window), LimitUSD: b.LimitUSD, SpendUSD: spendUSD, UtilizationPct: round(pct, 2)}
	switch state {
	case config.BudgetSoft:
		d.Action = string(b.SoftAction)
		if d.Action == config.ActionDowngrade {
			d.MaxTier = string(b.SoftMaxTier)
		}
	case config.BudgetHard:
		d.Action = string(b.HardAction)
	}
	return d
}

// WithoutMetrics decides while the spending is not known. last is the decision before, or nil.
//
// keep-last goes on with the last known spending: a team that was blocked stays blocked, and the state says what is enforced. The
// thresholds are applied again, so that a policy that changes meanwhile counts; with another window the old number is the best
// estimate there is. The other two policies replace the decision, and their state is metrics-unavailable. So is the state of a
// budget that was never evaluated, which keep-last does not limit: nothing is known that could justify it.
func WithoutMetrics(b *v1alpha1.TeamBudget, last *config.TeamBudget, policy v1alpha1.MetricsUnavailablePolicy) config.TeamBudget {
	d := config.TeamBudget{State: config.BudgetUnavailable, Window: string(b.Window), LimitUSD: b.LimitUSD}
	if last != nil && (last.State != config.BudgetUnavailable || last.SpendUSD > 0) {
		now := Decide(b, last.SpendUSD)
		if policy != v1alpha1.MetricsAllow && policy != v1alpha1.MetricsDegradeToLocal {
			return now
		}
		d.SpendUSD, d.UtilizationPct = now.SpendUSD, now.UtilizationPct
	}
	if policy == v1alpha1.MetricsDegradeToLocal {
		d.Action = config.ActionLocalOnly
	}
	return d
}

// Publish returns the decision that gateway.yaml gets. It stays the published one, numbers included, until the state, the action or
// the budget itself changes, or the utilization moves by a whole step. The published numbers are exact at that moment: after a
// restart of the operator, Decide gives the same state for them.
func Publish(published *config.TeamBudget, now config.TeamBudget) config.TeamBudget {
	if published == nil {
		return now
	}
	same := now
	same.SpendUSD, same.UtilizationPct = published.SpendUSD, published.UtilizationPct
	if same == *published && math.Abs(now.UtilizationPct-published.UtilizationPct) < publishStep {
		return *published
	}
	return now
}

func round(x float64, digits int) float64 {
	if math.Abs(x) > 1e9 { // nothing to round, and the product could overflow
		return x
	}
	f := math.Pow10(digits)
	return math.Round(x*f) / f
}
