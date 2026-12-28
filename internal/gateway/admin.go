package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/docs"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/router"
)

// AdminHandler is the headless admin port. It serves JSON, SSE and Prometheus text, never HTML.
func (s *Server) AdminHandler() http.Handler {
	api := http.NewServeMux()
	get := func(path string, f func(context.Context, *snapshot) any) {
		api.HandleFunc("GET /api/v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			oai.WriteJSON(w, http.StatusOK, f(r.Context(), s.snap.Load()))
		})
	}
	get("status", s.adminStatus)
	get("backends", s.adminBackends)
	get("domains", s.adminDomains)
	get("cards", s.adminCards)
	get("loras", s.adminLoRAs)
	get("guard", s.adminGuard)
	get("batch/stats", s.adminBatch)
	get("teams", s.adminTeams)
	api.HandleFunc("GET /api/v1/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		b, err := docs.OpenAPIJSON()
		if err != nil {
			writeError(w, asError(err))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
	api.HandleFunc("GET /api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		// The read deadline of a body would end the stream, so it goes once the body, which means nothing here, has arrived.
		if _, err := io.Copy(io.Discard, limitBody(w, r, 64<<10)); err == nil {
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		}
		s.bus.ServeSSE(w, r, heartbeatInterval)
	})
	api.HandleFunc("POST /api/v1/reload", func(w http.ResponseWriter, _ *http.Request) {
		changed, err := s.Reload()
		out := map[string]any{"ok": err == nil, "changed": changed, "configHash": s.snap.Load().loaded.Hash}
		code := http.StatusOK
		if err != nil {
			out["error"], code = err.Error(), http.StatusUnprocessableEntity
		}
		oai.WriteJSON(w, code, out)
	})
	api.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "not_found", Message: "Unknown endpoint or method."})
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		oai.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.draining.Load() {
			oai.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "draining"})
			return
		}
		oai.WriteJSON(w, http.StatusOK, map[string]any{"status": "ready", "configHash": s.snap.Load().loaded.Hash})
	})
	mux.Handle("GET /metrics", s.metrics.Handler())
	protected := s.cors(s.adminAuth(oai.CleanPaths(api)))
	mux.Handle("/", protected)
	return s.recovered(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz", "/readyz", "/metrics":
			mux.ServeHTTP(w, r)
		default: // mux would redirect //x with an HTML body before the key is checked
			protected.ServeHTTP(w, r)
		}
	}))
}

func (s *Server) adminAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sn := s.snap.Load()
		if sn.adminKey != "" || sn.cfg.Admin.AuthRequired {
			var keys []string
			if sn.adminKey != "" {
				keys = []string{sn.adminKey}
			}
			if !validBearer(r, keys) {
				unauthorized(w)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) cors(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := slices.Concat(s.snap.Load().cfg.Admin.CORSOrigins, s.opts.CORSOrigins)
		if len(allowed) > 0 {
			w.Header().Add("Vary", "Origin")
		}
		if origin != "" && (slices.Contains(allowed, origin) || slices.Contains(allowed, "*")) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Expose-Headers", "X-Topology-Config-Hash")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
				w.Header().Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) adminStatus(_ context.Context, sn *snapshot) any {
	c := sn.cfg
	effective, model, name := config.RoutingLexical, "", ""
	if b := c.EmbeddingBackend(); b != nil {
		model, name = b.Models.Embeddings, b.Name
	}
	if sn.router.Semantic() {
		effective = config.RoutingSemantic
	}
	ready, total := 0, 0
	for _, x := range sn.router.Centroids() {
		if total++; x.Ready {
			ready++
		}
	}
	degraded := []string{}
	for _, m := range sn.loaded.Missing {
		degraded = append(degraded, "missing_secret:"+m)
	}
	if len(c.Backends) == 0 {
		degraded = append(degraded, "no_backends")
	}
	if ready < total {
		degraded = append(degraded, "centroids_not_ready")
	}
	last := s.last.Load()
	if last != nil && !last.OK {
		degraded = append(degraded, "last_reload_failed")
	}
	cs, tot := s.routing.Stats(), s.metrics.Totals()
	var requests int64
	for _, n := range tot.Status {
		requests += n
	}
	return map[string]any{
		"name": c.Name, "namespace": c.Namespace, "version": s.opts.Version, "configHash": sn.loaded.Hash, "loadedAt": sn.loadedAt,
		"uptimeSeconds": int64(time.Since(s.started).Seconds()),
		"routing": map[string]any{"mode": c.Routing.Mode, "effectiveMode": effective, "embeddingBackend": name, "embeddingModel": model,
			"vsrEnabled": c.Routing.VSREnabled, "centroidsReady": ready, "centroidsTotal": total},
		"endpoints": map[string]any{"chat": c.Endpoints.Chat, "systemOne": c.Endpoints.SystemOne, "images": c.Endpoints.Images, "responses": c.Endpoints.Responses, "messages": c.Endpoints.Messages, "batch": c.Endpoints.Batch.Enabled, "offpeak": sn.store != nil},
		"counts":    map[string]any{"backends": len(c.Backends), "domains": len(c.Domains), "cards": len(c.Cards), "loras": len(c.LoRAs), "teams": len(c.Teams)},
		"cache":     map[string]any{"hits": cs.Hits, "misses": cs.Misses, "entries": cs.Entries, "pins": cs.Pins},
		"requests":  map[string]any{"total": requests, "byStatus": nonNil(tot.Status)}, "lastReload": last, "degraded": degraded,
	}
}

func (s *Server) adminBackends(_ context.Context, sn *snapshot) any {
	tot := s.metrics.Totals()
	items := []any{}
	for _, st := range sn.client.Status() {
		b := sn.cfg.Backend(st.Name)
		if b == nil {
			continue
		}
		host := ""
		if u, err := url.Parse(b.BaseURL); err == nil {
			host = u.Host
		}
		br := map[string]any{"state": st.Breaker, "consecutiveFailures": st.ConsecutiveFailures, "openUntil": st.OpenUntil}
		items = append(items, map[string]any{"name": b.Name, "host": host, "local": b.Local, "tier": b.Tier, "priority": b.Priority, "protocol": cmp.Or(b.Protocol, config.ProtocolOpenAI), "auth": b.Auth,
			"capabilities": b.Capabilities, "models": b.Models, "credentialReady": st.CredentialReady, "breaker": br,
			"requests": st.Requests, "failures": st.Failures, "failoversFrom": tot.Failovers[b.Name]})
	}
	return map[string]any{"items": items}
}

type centroidView struct {
	Ready      bool `json:"ready"`
	Dimensions int  `json:"dimensions"`
}

func centroids(r *router.Router) map[string]centroidView {
	m := map[string]centroidView{}
	for _, c := range r.Centroids() {
		m[c.Kind+":"+c.Name] = centroidView{c.Ready, c.Dimensions}
	}
	return m
}

func (s *Server) adminDomains(_ context.Context, sn *snapshot) any {
	cs, tot := centroids(sn.router), s.metrics.Totals()
	items := []any{}
	for i := range sn.cfg.Domains {
		d := &sn.cfg.Domains[i]
		subs := []any{}
		for j := range d.Subdomains {
			b := &d.Subdomains[j]
			subs = append(subs, map[string]any{"name": b.Name, "description": b.Description, "keywords": list(b.Keywords), "lora": b.LoRA, "centroid": cs["subdomain:"+d.Name+"/"+b.Name]})
		}
		items = append(items, map[string]any{"name": d.Name, "description": d.Description, "keywords": list(d.Keywords), "preferredTier": d.PreferredTier, "lora": d.LoRA,
			"centroid": cs["domain:"+d.Name], "requests": tot.Domain[d.Name], "subdomains": subs})
	}
	return map[string]any{"defaultDomain": sn.cfg.Routing.DefaultDomain, "items": items}
}

func (s *Server) adminCards(_ context.Context, sn *snapshot) any {
	cs, tot := centroids(sn.router), s.metrics.Totals()
	items := []any{}
	for i := range sn.cfg.Cards {
		c := &sn.cfg.Cards[i]
		h := sha256.Sum256([]byte(c.Content))
		items = append(items, map[string]any{"name": c.Name,
			"scope":   map[string]any{"domains": list(c.Domains), "subdomains": list(c.Subdomains), "tiers": list(c.Tiers), "executionModes": list(c.ExecutionModes)},
			"trigger": map[string]any{"mode": c.Trigger, "keywords": list(c.Keywords), "minScore": c.MinScore, "examples": len(c.Examples)},
			"slot":    c.Slot, "priority": c.Priority, "maxTokenBudget": c.MaxTokens, "estimatedTokens": oai.EstimateTokens(c.Content), "contentHash": hex.EncodeToString(h[:]),
			"centroid": cs["card:"+c.Name], "activations": tot.Card[c.Name]})
	}
	return map[string]any{"maxTokensPerRequest": sn.cfg.Routing.MaxCardTokensPerRequest, "items": items}
}

func (s *Server) adminLoRAs(_ context.Context, sn *snapshot) any {
	tot := s.metrics.Totals()
	items := []any{}
	for i := range sn.cfg.LoRAs {
		l := &sn.cfg.LoRAs[i]
		items = append(items, map[string]any{"name": l.Name, "backend": l.Backend, "adapterName": l.AdapterName, "injectionMode": l.InjectionMode, "headerName": l.HeaderName,
			"version": l.Version, "fallbackPolicy": l.Fallback, "uses": tot.LoRA[l.Name], "fallbacks": tot.LoRAFallback[l.Name]})
	}
	return map[string]any{"items": items}
}

func (s *Server) adminGuard(_ context.Context, sn *snapshot) any {
	p, tot := sn.cfg.Policy, s.metrics.Totals()
	return map[string]any{"name": p.Name, "failMode": p.FailMode, "pii": p.PII,
		"art9": map[string]any{"block": p.Art9.Block, "threshold": p.Art9.Threshold, "allowOnLocalBackends": p.Art9.AllowOnLocalBackends,
			"disabledCategories": list(p.Art9.DisabledCategories), "extraRules": len(p.Art9.ExtraRules)},
		"finops": p.FinOps, "loopGuard": p.LoopGuard,
		"counters": map[string]any{"piiRedactions": nonNil(tot.PII), "art9Blocks": nonNil(tot.Art9), "blocks": nonNil(tot.GuardRule), "streamLoops": tot.StreamLoops}}
}

func (s *Server) adminBatch(ctx context.Context, sn *snapshot) any {
	out := map[string]any{"enabled": sn.cfg.Endpoints.Batch.Enabled, "offpeak": sn.store != nil, "available": false, "pending": 0, "running": 0, "completed": 0, "failed": 0,
		"oldestPendingSeconds": 0, "lastDrain": nil, "draining": false, "windowOpen": false}
	if sn.store == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := sn.store.Stats(ctx)
	if err != nil {
		return out
	}
	out["available"], out["pending"], out["running"], out["completed"], out["failed"] = true, st.Pending, st.Running, st.Completed, st.Failed
	out["oldestPendingSeconds"], out["lastDrain"], out["draining"], out["windowOpen"] = st.OldestPendingSeconds, st.LastDrain, st.Draining, st.WindowOpen
	return out
}

// list renders a nil slice as [] so that clients always get an array.
func list(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}
