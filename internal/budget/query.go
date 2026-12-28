package budget

import (
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// Metric is the counter of the data plane, and Rule what the PrometheusRule of the chart records from it:
	//
	//	sum by (gateway, namespace, team) (increase(topology_gateway_cost_usd_total[1h]))
	Metric = "topology_gateway_cost_usd_total"
	Rule   = "topology_gateway_team_cost_usd_1h"
)

// Query is one question about a gateway and a window. The answer has one sample per team.
type Query struct {
	Expr string
	// At is the time to evaluate it at. The zero value means the clock of the server.
	At time.Time
}

// NewQuery asks for the spending of every team of a gateway in a window that ends now. Only names that follow the grammar of
// Kubernetes get into the query, quoted all the same, and the window comes from a fixed list. Names of teams are never sent: the
// answer is grouped by team instead.
//
// Without the recording rule this is increase(), with its known limits: the first sample of a new series is lost, so spending
// between the start of a series and its first scrape does not count, and the rest is extrapolated to the ends of the window. The
// limit is one scrape interval for each new pod, unless the data plane creates its series with 0.
//
// With the rule, each sample is the spending of the hour before it. Samples that are exactly one hour apart cover the window once,
// without gaps or overlaps, so their sum is the answer. A subquery takes its steps at full hours of the clock, which would leave out
// the hour that is still running, so the series is shifted by the minutes since then: the last sample is the one of right now. An
// average over all samples would be wrong for a team that is younger than the window, because it ignores the hours without samples.
func NewQuery(gateway, namespace, window string, useRule bool, now time.Time) (Query, error) {
	if len(validation.IsDNS1123Subdomain(gateway)) > 0 || len(validation.IsDNS1123Label(namespace)) > 0 {
		return Query{}, errors.New("the gateway or its namespace has no valid name")
	}
	switch window {
	case "24h", "7d", "30d":
	default:
		return Query{}, errors.New("the window is not one of 24h, 7d and 30d")
	}
	selector := fmt.Sprintf("{gateway=%q,namespace=%q}", gateway, namespace)
	if !useRule {
		return Query{Expr: fmt.Sprintf("sum by (team) (increase(%s%s[%s]))", Metric, selector, window)}, nil
	}
	at := now.Unix()
	if at%3600 == 0 { // both ends of the window would be steps, and Prometheus 2 includes both
		at--
	}
	return Query{
		Expr: fmt.Sprintf("sum by (team) (sum_over_time((%s%s offset -%ds)[%s:1h]))", Rule, selector, at%3600, window),
		At:   time.Unix(at, 0),
	}, nil
}
