package telemetry

// Regression test for a finding of the second adversarial review of v0.2.

import (
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// The operator refuses the members of a policy that was never valid with a budget that has no window. An alert would say that it is used up.
func TestAnInvalidPolicyIsNoSpentBudget(t *testing.T) {
	m := NewMetrics()
	m.Teams([]config.Team{{Name: "newcomers", Budget: &config.TeamBudget{State: config.BudgetHard, Action: config.ActionBlock}}})
	for k := range gather(t, m) {
		if strings.Contains(k, `"newcomers"`) {
			t.Errorf("the policy has no budget, but it exports %s", k)
		}
	}
}
