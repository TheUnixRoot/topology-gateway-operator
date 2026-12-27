package gateway

import (
	"net/http"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// StoreMetricsHandler is the metrics port of the batch store. The store runs its tasks in its own process, so nobody else knows what
// they cost. What the gateways already report about all of them stays out, and so does the admin API.
func (s *Server) StoreMetricsHandler() http.Handler {
	// The gateways ask the store how many tasks it has. The store would ask itself over the network, where its NetworkPolicy only lets
	// the gateways in, and each scrape would wait for that.
	s.metrics.Bind(func() (hits, misses, entries int64) {
		st := s.routing.Stats()
		return st.Hits, st.Misses, st.Entries
	}, nil)
	// A second source of the budget states would raise each of their alerts twice.
	scrape := prometheus.GathererFunc(without(s.metrics.Registry.Gather, "topology_gateway_team_budget_"))
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(scrape, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError, EnableOpenMetrics: true}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		oai.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "not_found", Message: "Unknown endpoint or method."})
	})
	return s.recovered(oai.CleanPaths(mux))
}

// without leaves out the metrics whose name starts with a prefix.
func without[F interface{ GetName() string }](gather func() ([]F, error), prefix string) func() ([]F, error) {
	return func() ([]F, error) {
		l, err := gather()
		return slices.DeleteFunc(l, func(f F) bool { return strings.HasPrefix(f.GetName(), prefix) }), err
	}
}
