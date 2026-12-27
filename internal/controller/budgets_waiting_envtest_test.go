package controller

import (
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// The pods of a gateway that cannot publish go on blocking a team. The status of its policy must not claim the opposite.
func TestTeamStatusOfAnUnpublishedConfiguration(t *testing.T) {
	message := func(o *v1alpha1.TeamPolicy) string {
		return apimeta.FindStatusCondition(o.Status.Conditions, v1alpha1.ConditionBudgetEvaluated).Message
	}
	blocked := func(t *testing.T, change func(*v1alpha1.TopologyGateway)) *world {
		w, p := newWorld(t), newPrometheus(t)
		p.spends("backend", 105)
		w.create(testTeam("backend"))
		w.quickstart(p.enforced())
		w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
		update(w, "gw", &v1alpha1.TopologyGateway{}, change)
		w.status("gw", v1alpha1.ConditionDegraded, true, "InvalidSpec")
		return w
	}
	t.Run("budget off", func(t *testing.T) {
		w := blocked(t, func(g *v1alpha1.TopologyGateway) { g.Spec.Service.AdminPort = g.Spec.Service.Port })
		update(w, "backend", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) { o.Spec.Budget.Enabled = false })
		if m := message(w.evaluated("backend", false, "BudgetDisabled", "", nil)); strings.Contains(m, "nothing limits") {
			t.Errorf("message: %s", m)
		}
		update(w, "backend", &v1alpha1.TeamPolicy{}, func(o *v1alpha1.TeamPolicy) { o.Spec.Budget.Enabled = true })
		update(w, "gw", &v1alpha1.TopologyGateway{}, func(g *v1alpha1.TopologyGateway) { g.Spec.Budgets.Enabled = false })
		if m := message(w.evaluated("backend", false, "GatewayBudgetsDisabled", "", nil)); strings.Contains(m, "nothing limits") {
			t.Errorf("message: %s", m)
		}
		w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
	})
	t.Run("selector", func(t *testing.T) {
		w := blocked(t, func(g *v1alpha1.TopologyGateway) {
			g.Spec.TeamPolicySelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "team", Operator: "Like"}}}
		})
		if m := message(w.evaluated("backend", false, "NotSelected", "", nil)); !strings.Contains(m, "spec.teamPolicySelector is invalid on gw") {
			t.Errorf("message: %s", m)
		}
		w.decision("gw", "backend", config.BudgetHard, config.ActionBlock)
	})
}
