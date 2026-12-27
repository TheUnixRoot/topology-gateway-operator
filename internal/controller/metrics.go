package controller

import (
	"context"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	reconcileTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "topology_operator_reconcile_total",
		Help: "Reconciliations by controller and result (success, requeue, error)."}, []string{"controller", "result"})
	gatewaysReady = prometheus.NewGauge(prometheus.GaugeOpts{Name: "topology_operator_gateways_ready",
		Help: "TopologyGateways whose Ready condition is True."})
	configUpdates = prometheus.NewCounter(prometheus.CounterOpts{Name: "topology_operator_config_updates_total",
		Help: "Times a gateway.yaml was written."})
	secretRollouts = prometheus.NewCounter(prometheus.CounterOpts{Name: "topology_operator_secret_rollouts_total",
		Help: "Rolling updates started because a referenced Secret changed."})
	budgetEvaluations = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "topology_operator_budget_evaluations_total",
		Help: "Queries for the budgets of a gateway by result (success, no_data, unavailable)."}, []string{"result"})
	budgetsUnavailable = prometheus.NewGauge(prometheus.GaugeOpts{Name: "topology_operator_budgets_unavailable",
		Help: "Gateways whose last evaluation of budgets failed."})
)

func init() {
	metrics.Registry.MustRegister(reconcileTotal, gatewaysReady, configUpdates, secretRollouts, budgetEvaluations, budgetsUnavailable)
	for _, r := range []string{evaluationOK, evaluationNoData, evaluationUnavailable} { // from 0 on, so that increase() sees the first one
		budgetEvaluations.WithLabelValues(r)
	}
}

// counted reports the outcome of every reconciliation.
func counted(controller string, r reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		res, err := r.Reconcile(ctx, req)
		result := "success"
		if err != nil {
			result = "error"
		} else if res.RequeueAfter > 0 {
			result = "requeue"
		}
		reconcileTotal.WithLabelValues(controller, result).Inc()
		return res, err
	})
}

// readySet backs the gateways_ready gauge.
type readySet struct {
	mu sync.Mutex
	m  map[types.NamespacedName]struct{}
}

func (s *readySet) set(k types.NamespacedName, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[types.NamespacedName]struct{}{}
	}
	if ready {
		s.m[k] = struct{}{}
	} else {
		delete(s.m, k)
	}
	gatewaysReady.Set(float64(len(s.m)))
}
