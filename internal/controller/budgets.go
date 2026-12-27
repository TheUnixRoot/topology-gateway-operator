package controller

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/TheUnixRoot/topology-gateway-operator/api/v1alpha1"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/budget"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/validation"
)

const (
	evaluationOK          = "success"
	evaluationNoData      = "no_data"
	evaluationUnavailable = "unavailable"

	// evaluationTimeout of all the queries about one gateway together, unless the interval is shorter.
	evaluationTimeout = 10 * time.Second
	// budgetWorkers can wait for a Prometheus that does not answer without delaying the gateways of the others.
	budgetWorkers = 64

	// The status of a TeamPolicy gets new numbers when the utilization moves by statusStep points, and in any case after statusRefresh.
	statusStep    = 1
	statusRefresh = 10 * time.Minute

	// firstScrape is how long a new gateway may take to get into Prometheus before its missing metrics are a problem.
	firstScrape = 10 * time.Minute
)

// evaluation is what is known about the budget of a team on one gateway.
type evaluation struct {
	spec      v1alpha1.TeamBudget // the one that was evaluated
	now       config.TeamBudget   // the decision with fresh numbers
	published config.TeamBudget   // the decision for gateway.yaml, whose numbers move in steps
	at        time.Time           // of the last success; zero when there was none since the operator started
	problem   string              // why the last attempt failed, or ""
	noData    bool                // Prometheus knows no cost of the gateway at all, which is no problem yet when there is none
}

// gatewayBudgets is never modified once it is in the store.
type gatewayBudgets struct {
	gateway types.UID
	teams   map[string]evaluation // nil when there was no evaluation yet
	problem string
	invalid string // why the spec allows no evaluation; the teams then keep their last decisions
}

// budgetStore is written by the budget controller, and read by the ones that publish the configuration and the status.
type budgetStore struct {
	mu sync.Mutex
	m  map[types.NamespacedName]*gatewayBudgets
}

// get returns nil when the budgets of the gateway were not evaluated yet.
func (s *budgetStore) get(key types.NamespacedName, gateway types.UID) *gatewayBudgets {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.m[key]; b != nil && b.gateway == gateway {
		return b
	}
	return nil
}

// put replaces the budgets of a gateway; nil forgets them.
func (s *budgetStore) put(key types.NamespacedName, b *gatewayBudgets) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[types.NamespacedName]*gatewayBudgets{}
	}
	if b == nil {
		delete(s.m, key)
	} else {
		s.m[key] = b
	}
	failing := 0
	for _, x := range s.m {
		if x.problem != "" || x.invalid != "" {
			failing++
		}
	}
	budgetsUnavailable.Set(float64(failing))
}

// published returns the decisions for gateway.yaml by team, and why there are no new ones, or "".
func (s *budgetStore) published(key types.NamespacedName, gateway types.UID) (map[string]config.TeamBudget, string) {
	b := s.get(key, gateway)
	if b == nil {
		return nil, ""
	}
	out := make(map[string]config.TeamBudget, len(b.teams))
	for name, e := range b.teams {
		out[name] = e.published
	}
	return out, b.problem
}

// budgetReconciler evaluates the budgets of one gateway, again after each interval and at once when its spec, a policy or the token
// for Prometheus changes. It writes no object: it wakes the controllers that do. That way a slow Prometheus never holds one of
// their workers, and every object has one writer.
type budgetReconciler struct {
	client.Client
	live       client.Reader // Secrets are only ever read through it
	store      *budgetStore
	last       func(context.Context, *v1alpha1.TopologyGateway) (*published, error)
	prometheus *budget.Client

	gateways, teams chan event.GenericEvent // to wake their controllers
}

func newBudgetReconciler(r *TopologyGatewayReconciler) *budgetReconciler {
	return &budgetReconciler{Client: r.Client, live: r.Live, store: r.budgets, last: r.lastPublished, prometheus: budget.NewClient(),
		gateways: make(chan event.GenericEvent, 1024), teams: make(chan event.GenericEvent, 1024)}
}

// Reconcile implements reconcile.Reconciler.
func (r *budgetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	gw := &v1alpha1.TopologyGateway{}
	if err := r.Get(ctx, req.NamespacedName, gw); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	} else if err != nil || gw.DeletionTimestamp != nil || !budgetsEnabled(gw) {
		r.store.put(req.NamespacedName, nil)
		return ctrl.Result{}, nil
	}
	validation.DefaultTopologyGateway(gw)
	var policies v1alpha1.TeamPolicyList
	if err := r.List(ctx, &policies, client.InNamespace(gw.Namespace), client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}
	// The other errors of a spec do not stop the evaluation: the pods go on spending, and keepConfig gives them the decisions.
	if errs := budgetErrors(gw); len(errs) > 0 {
		kept := &gatewayBudgets{gateway: gw.UID, invalid: errs.ToAggregate().Error()}
		if b := r.store.get(req.NamespacedName, gw.UID); b != nil {
			kept.teams = b.teams
		}
		r.store.put(req.NamespacedName, kept)
		for i := range policies.Items {
			wake(ctx, r.teams, &policies.Items[i])
		}
		return ctrl.Result{}, nil // a new spec wakes this controller
	}
	budgets := map[string]*v1alpha1.TeamBudget{}
	for _, t := range selectTeams(gw, policies.Items) {
		if b := t.budget(); b != nil {
			budgets[t.Name] = b
		}
	}
	if len(budgets) == 0 { // a policy that gets one wakes this controller
		b := r.store.get(req.NamespacedName, gw.UID)
		r.store.put(req.NamespacedName, nil)
		if b != nil && b.problem != "" { // the status of the gateway may still show it
			wake(ctx, r.gateways, gw)
		}
		return ctrl.Result{}, nil
	}
	before, last := r.store.get(req.NamespacedName, gw.UID), &published{}
	if before == nil || before.teams == nil { // after a restart the published decisions are all that is known
		before = &gatewayBudgets{}
		if p, err := r.last(ctx, gw); err != nil {
			return ctrl.Result{}, err
		} else if p != nil {
			last = p
		}
	}
	answers, err := r.ask(ctx, gw, budgets)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The gateways export a series of every team from the start, so an answer without any means that the metrics are missing.
	missing := "Prometheus has no cost series of this gateway: check that it scrapes the pods"
	if gw.Spec.Budgets.UseRecordingRule {
		missing += " and has the recording rule"
	}
	again, patience := time.Duration(gw.Spec.Budgets.EvaluationIntervalSeconds)*time.Second, time.Duration(0)
	if !decidedBefore(before, last) {
		patience = time.Until(gw.CreationTimestamp.Add(firstScrape))
	}
	after := &gatewayBudgets{gateway: gw.UID, teams: make(map[string]evaluation, len(budgets))}
	for name, b := range budgets {
		old, seen := before.teams[name]
		decided, shown := &old.now, &old.published
		if !seen {
			decided = lastBudget(last.teams, name)
			shown = decided
		}
		a, e := answers[b.Window], evaluation{spec: *b, at: old.at}
		e.problem, e.noData = a.problem, a.problem == "" && len(a.spend) == 0
		switch {
		case e.noData && patience > 0: // as before the first evaluation
			e.now, again = budget.WithoutMetrics(b, nil, v1alpha1.MetricsKeepLast), min(again, patience)
		case e.noData || e.problem != "":
			e.problem = cmp.Or(e.problem, missing)
			e.now = budget.WithoutMetrics(b, decided, gw.Spec.Budgets.OnMetricsUnavailable)
			after.problem = max(after.problem, e.problem) // always the same one of several: a new text wakes the gateway
		default:
			e.now, e.at = budget.Decide(b, a.spend[name]), time.Now()
		}
		e.published = budget.Publish(shown, e.now)
		after.teams[name] = e
	}
	r.store.put(req.NamespacedName, after)
	if before.gateway == "" || before.problem != after.problem ||
		!maps.EqualFunc(before.teams, after.teams, func(a, b evaluation) bool { return a.published == b.published }) {
		wake(ctx, r.gateways, gw)
	}
	for name := range budgets {
		wake(ctx, r.teams, &v1alpha1.TeamPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: gw.Namespace, Name: name}})
	}
	return ctrl.Result{RequeueAfter: again}, nil
}

// budgetErrors returns what is wrong with the parts of a spec that an evaluation needs.
func budgetErrors(gw *v1alpha1.TopologyGateway) (errs field.ErrorList) {
	for _, e := range validation.TopologyGateway(gw) {
		if strings.HasPrefix(e.Field, "spec.budgets") || strings.HasPrefix(e.Field, "spec.teamPolicySelector") {
			errs = append(errs, e)
		}
	}
	return errs
}

// decidedBefore reports whether the spending of any team of a gateway was ever known. After a restart, last has the published decisions.
func decidedBefore(before *gatewayBudgets, last *published) bool {
	known := func(d *config.TeamBudget) bool { return d.State != config.BudgetUnavailable || d.SpendUSD > 0 }
	for _, e := range before.teams {
		if !e.at.IsZero() || known(&e.now) {
			return true
		}
	}
	return slices.ContainsFunc(last.teams, func(t config.Team) bool {
		return t.Budget != nil && !isBlockedTeam(&t) && known(t.Budget)
	})
}

func wake(ctx context.Context, c chan<- event.GenericEvent, o client.Object) {
	select {
	case c <- event.GenericEvent{Object: o}:
	case <-ctx.Done():
	}
}

// answer is the spending by team in one window, or why it is not known.
type answer struct {
	spend   map[string]float64
	problem string
}

// ask sends one query for each window that a budget uses. It only fails when nothing can be said about Prometheus.
func (r *budgetReconciler) ask(ctx context.Context, gw *v1alpha1.TopologyGateway, budgets map[string]*v1alpha1.TeamBudget) (map[v1alpha1.BudgetWindow]answer, error) {
	s := gw.Spec.Budgets
	out := map[v1alpha1.BudgetWindow]answer{}
	for _, b := range budgets {
		out[b.Window] = answer{}
	}
	token, problem := "", ""
	if ref := s.AuthSecretRef; ref.IsSet() {
		secret, err := readSecret(ctx, r.live, gw.Namespace, ref.Name)
		if err != nil && (isTransient(err) || ctx.Err() != nil) {
			return nil, err
		}
		if err != nil {
			problem = fmt.Sprintf("the operator may not read Secret %q", ref.Name)
		} else if problem = secretProblem(secret, v1alpha1.SecretKeyRef(*ref)); problem == "" {
			token = strings.TrimSpace(string(secret.Data[ref.Key]))
		}
	}
	limited, cancel := context.WithTimeout(ctx, min(evaluationTimeout, time.Duration(s.EvaluationIntervalSeconds)*time.Second))
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, window := range slices.Collect(maps.Keys(out)) {
		wg.Go(func() {
			a := answer{problem: problem}
			if problem == "" {
				q, err := budget.NewQuery(gw.Name, gw.Namespace, string(window), s.UseRecordingRule, time.Now())
				if err == nil {
					a.spend, err = r.prometheus.Spend(limited, s.PrometheusURL, token, q)
				}
				if err != nil {
					a.problem = "Prometheus: " + err.Error()
				}
			}
			result := evaluationOK
			if a.problem != "" {
				result = evaluationUnavailable
			} else if len(a.spend) == 0 {
				result = evaluationNoData
			}
			mu.Lock()
			defer mu.Unlock()
			out[window] = a
			if ctx.Err() == nil {
				budgetEvaluations.WithLabelValues(result).Inc()
			}
		})
	}
	wg.Wait()
	return out, ctx.Err() // an operator that stops did not lose Prometheus
}

// newTeamReconciler publishes the status of the TeamPolicies.
func newTeamReconciler(c client.Client, store *budgetStore) *statusReconciler[*v1alpha1.TeamPolicy] {
	return &statusReconciler[*v1alpha1.TeamPolicy]{Client: c,
		new:    func() *v1alpha1.TeamPolicy { return &v1alpha1.TeamPolicy{} },
		status: func(o *v1alpha1.TeamPolicy) any { return &o.Status },
		evaluate: func(ctx context.Context, o *v1alpha1.TeamPolicy) error {
			var l v1alpha1.TopologyGatewayList
			if err := c.List(ctx, &l, client.InNamespace(o.Namespace), client.UnsafeDisableDeepCopy); err != nil {
				return err
			}
			var users, unknown []*v1alpha1.TopologyGateway
			for i := range l.Items {
				if g := &l.Items[i]; g.DeletionTimestamp != nil {
					continue
				} else if selects(g.Spec.TeamPolicySelector, o.Labels) {
					users = append(users, g)
				} else if _, err := metav1.LabelSelectorAsSelector(g.Spec.TeamPolicySelector); err != nil {
					unknown = append(unknown, g)
				}
			}
			for _, x := range [][]*v1alpha1.TopologyGateway{users, unknown} {
				slices.SortFunc(x, func(a, b *v1alpha1.TopologyGateway) int { return strings.Compare(a.Name, b.Name) })
			}
			nobody := "no TopologyGateway of the namespace selects this policy"
			if len(unknown) > 0 {
				nobody += ", but spec.teamPolicySelector is invalid on " + gatewayNames(unknown) + ": the pods there keep the last published teams and decisions"
			}
			t, st := checkTeam(o), &o.Status
			if ready := func(ok bool, reason, message string) {
				setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionReady, ok, reason, message)
			}; len(t.errs) == 0 && *t.Spec.Enabled && len(users) == 0 {
				ready(false, "NotSelected", nobody)
			} else if len(t.errs) == 0 && *t.Spec.Enabled {
				ready(true, "Accepted", "used by "+gatewayNames(users))
			} else {
				readyFrom(&st.Conditions, o.Generation, *t.Spec.Enabled, t.errs, "")
			}
			budgetStatus(o, t, users, nobody, store)
			st.ObservedGeneration = o.Generation
			return nil
		}}
}

func gatewayNames(l []*v1alpha1.TopologyGateway) string {
	names := make([]string, len(l))
	for i, g := range l {
		names[i] = g.Name
	}
	return cut(strings.Join(names, ", "), 1000)
}

// budgetStatus reports the budget of a policy. With several gateways it is the one that uses most of it.
func budgetStatus(o *v1alpha1.TeamPolicy, t checkedTeam, users []*v1alpha1.TopologyGateway, nobody string, store *budgetStore) {
	st, b := &o.Status, t.budget()
	condition := func(ok bool, reason, message string) {
		setCondition(&st.Conditions, o.Generation, v1alpha1.ConditionBudgetEvaluated, ok, reason, message)
	}
	enforcing := slices.DeleteFunc(slices.Clone(users), func(g *v1alpha1.TopologyGateway) bool { return !budgetsEnabled(g) })
	reason, message := "", ""
	switch {
	case !*t.Spec.Enabled:
		reason, message = "Disabled", "spec.enabled is false"
	case t.Spec.Budget == nil || !t.Spec.Budget.Enabled:
		reason, message = "BudgetDisabled", "spec.budget is not enabled"
	case len(users) == 0:
		reason, message = "NotSelected", nobody
	case len(enforcing) == 0:
		reason, message = "GatewayBudgetsDisabled", "spec.budgets is not enabled on "+gatewayNames(users)
	case b == nil:
		condition(false, "InvalidSpec", "spec.budget is invalid: the last decision stays in force")
		return
	}
	if reason != "" {
		st.CurrentSpendUSD, st.UtilizationPct, st.EnforcementState, st.LastEvaluatedAt = 0, 0, "", nil
		condition(false, reason, message)
		return
	}

	var most evaluation
	var problems []string
	where, reason := "", "NoData"
	for _, g := range enforcing {
		all := store.get(client.ObjectKeyFromObject(g), g.UID)
		if all != nil && all.invalid != "" {
			reason = "InvalidSpec"
			problems = append(problems, fmt.Sprintf("%s: nothing is evaluated and the last decision stays in force: %s", g.Name, all.invalid))
		}
		if all == nil || all.teams[o.Name].spec != *b { // of the policy before the last change: a new one comes at once
			continue
		}
		e := all.teams[o.Name]
		if where == "" || e.now.UtilizationPct > most.now.UtilizationPct {
			most, where = e, g.Name
		}
		if e.problem != "" && all.invalid == "" {
			if !e.noData {
				reason = "MetricsUnavailable"
			}
			problems = append(problems, fmt.Sprintf("%s: %s; onMetricsUnavailable is %s, the state is %s", g.Name, e.problem, unavailablePolicy(g), e.now.State))
		}
	}
	if where == "" {
		if len(problems) > 0 {
			condition(false, reason, strings.Join(problems, "; "))
		} else if st.EnforcementState == "" {
			condition(false, "Pending", "waiting for the first evaluation")
		}
		return // otherwise the last status is still the best answer
	}
	d := most.now
	// The numbers in the status are as old as the condition. status.observedGeneration can be newer: it does not wait for an evaluation.
	c := apimeta.FindStatusCondition(st.Conditions, v1alpha1.ConditionBudgetEvaluated)
	same := string(st.EnforcementState) == d.State && math.Abs(st.UtilizationPct-d.UtilizationPct) < statusStep && c != nil && c.ObservedGeneration == o.Generation
	recent := most.at.IsZero() || (st.LastEvaluatedAt != nil && most.at.Sub(st.LastEvaluatedAt.Time) < statusRefresh)
	if !same || !recent {
		st.CurrentSpendUSD, st.UtilizationPct, st.EnforcementState = d.SpendUSD, d.UtilizationPct, v1alpha1.BudgetState(d.State)
		if !most.at.IsZero() {
			st.LastEvaluatedAt = &metav1.Time{Time: most.at}
		}
	}
	switch {
	case len(problems) > 0:
		condition(false, reason, strings.Join(problems, "; "))
	case most.noData:
		condition(false, "NoData", "Prometheus has no cost series of the new gateway "+where+" yet: nothing is limited until it scrapes the pods")
	case len(enforcing) > 1:
		condition(true, "Evaluated", "the numbers are those of gateway "+where+", which uses most of the budget")
	default:
		condition(true, "Evaluated", "")
	}
}

func unavailablePolicy(g *v1alpha1.TopologyGateway) v1alpha1.MetricsUnavailablePolicy {
	if p := g.Spec.Budgets.OnMetricsUnavailable; p != "" {
		return p
	}
	return v1alpha1.MetricsKeepLast
}
