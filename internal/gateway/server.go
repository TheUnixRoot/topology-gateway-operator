// Package gateway is the data plane: the OpenAI-compatible port and the headless admin API. Every request goes through the
// same pipeline: auth, parsing, GDPR Art. 9 check, PII redaction, loop and cost guards, System 0 routing, upstream call with
// failover, rehydration, telemetry.
package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/router"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/telemetry"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/upstream"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/vsr"
)

const (
	stickyEntries     = 10_000
	stickyTTL         = 30 * time.Minute
	eventBuffer       = 1024
	heartbeatInterval = 15 * time.Second
	warmRetryInterval = 15 * time.Second
	warmTimeout       = 60 * time.Second

	// A client that stops reading must not hold its handler and the upstream connection for ever.
	answerWriteTimeout = 2 * time.Minute
	eventWriteTimeout  = 30 * time.Second // of a stream
)

// Options of a Server.
type Options struct {
	// ConfigPath of gateway.yaml and SecretsDir with the credential files.
	ConfigPath string
	SecretsDir string
	// AdminKey overrides the key read from the secrets directory (ADMIN_API_KEY).
	AdminKey string
	// CORSOrigins are allowed in addition to the ones of the configuration (--admin-cors-origins).
	CORSOrigins []string
	Version     string
	Logger      *slog.Logger
	// Transport replaces the HTTP transport of the upstream pool. For tests.
	Transport http.RoundTripper
}

// Server owns everything that outlives a configuration: metrics, events, breakers, caches and counters. The configuration
// itself is an immutable snapshot behind an atomic pointer; a request keeps the snapshot it started with.
type Server struct {
	opts    Options
	log     *slog.Logger
	metrics *telemetry.Metrics
	bus     *telemetry.Bus
	pool    *upstream.Pool
	routing *router.State
	loops   *guard.LoopState
	sticky  *vsr.Sticky
	bodies  *semaphore.Weighted // memory that the requests in flight hold
	work    *semaphore.Weighted // memory of the work on them
	started time.Time

	snap     atomic.Pointer[snapshot]
	reloadMu sync.Mutex
	last     atomic.Pointer[reloadInfo]
	draining atomic.Bool
	warm     chan struct{}
	verifier chan struct{} // the snapshot may have another one
}

type reloadInfo struct {
	OK    bool      `json:"ok"`
	Time  time.Time `json:"time"`
	Error string    `json:"error,omitempty"`
}

// snapshot is one configuration with the objects derived from it.
type snapshot struct {
	loaded   *config.Loaded
	cfg      *config.GatewayConfig
	guard    *guard.Engine
	router   *router.Router
	cards    *cards.Engine
	client   *upstream.Client
	store    *batch.Client  // nil when off-peak tasks are disabled
	verifier *auth.Verifier // nil without OIDC. It outlives the snapshot while its settings stay
	adminKey string
	loadedAt time.Time
}

// New loads the configuration and returns a server that is ready to handle requests.
func New(o Options) (*Server, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Server{opts: o, log: o.Logger, metrics: telemetry.NewMetrics(), bus: telemetry.NewBus(eventBuffer), routing: router.NewState(),
		loops: guard.NewLoopState(), sticky: vsr.NewSticky(stickyEntries, stickyTTL), bodies: semaphore.NewWeighted(bodyBudget), work: semaphore.NewWeighted(workBudget), started: time.Now(), warm: make(chan struct{}, 1), verifier: make(chan struct{}, 1)}
	s.pool = upstream.NewPool(upstream.PoolOptions{Transport: o.Transport, OnBreaker: func(name, from, to string) {
		s.metrics.BreakerState(name, to)
		s.bus.Publish(telemetry.Event{Type: "breaker", Backend: name, From: from, To: to})
		s.log.Warn("circuit breaker changed", "backend", name, "from", from, "to", to)
	}})
	s.metrics.Bind(func() (hits, misses, entries int64) {
		st := s.routing.Stats()
		return st.Hits, st.Misses, st.Entries
	}, s.batchGauge)
	if _, err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// Reload reads the configuration again and swaps it in atomically. Requests in flight, streams included, finish on the old one.
// A configuration that does not load leaves the running one in place.
func (s *Server) Reload() (changed bool, err error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	next, err := s.load()
	if err != nil {
		s.last.Store(&reloadInfo{Time: time.Now().UTC(), Error: err.Error()})
		s.metrics.ConfigReload(false, "")
		s.bus.Publish(telemetry.Event{Type: "reload", Status: http.StatusInternalServerError, Detail: "rejected"})
		s.log.Error("configuration rejected", "error", err)
		return false, err
	}
	s.last.Store(&reloadInfo{OK: true, Time: time.Now().UTC()})
	if cur := s.snap.Load(); cur != nil && cur.loaded.Hash == next.Hash && reflect.DeepEqual(cur.loaded.Tokens, next.Tokens) &&
		reflect.DeepEqual(cur.loaded.GatewayKeys, next.GatewayKeys) && cur.loaded.AdminKey == next.AdminKey {
		return false, nil
	}
	sn, err := s.build(next)
	if err != nil {
		s.last.Store(&reloadInfo{Time: time.Now().UTC(), Error: err.Error()})
		s.metrics.ConfigReload(false, "")
		return false, err
	}
	s.publishTeams(sn.cfg) // before the first request that may add to them
	s.snap.Store(sn)
	s.metrics.ConfigReload(true, next.Hash)
	names := make([]string, len(next.Config.Backends))
	for i := range names {
		names[i] = next.Config.Backends[i].Name
	}
	s.metrics.RetainBackends(names)
	for _, b := range sn.client.Status() {
		s.metrics.BreakerState(b.Name, b.Breaker)
	}
	s.bus.Publish(telemetry.Event{Type: "reload", Status: http.StatusOK, Detail: next.Hash})
	s.log.Info("configuration loaded", "hash", next.Hash, "backends", len(next.Config.Backends), "domains", len(next.Config.Domains),
		"cards", len(next.Config.Cards), "missingSecrets", next.Missing)
	for _, c := range []chan struct{}{s.warm, s.verifier} {
		select {
		case c <- struct{}{}:
		default:
		}
	}
	return true, nil
}

func (s *Server) load() (*config.Loaded, error) {
	return config.Load(s.opts.ConfigPath, s.opts.SecretsDir)
}

func (s *Server) build(l *config.Loaded) (*snapshot, error) {
	cfg := l.Config
	g, err := guard.NewEngine(cfg.Policy)
	if err != nil {
		return nil, fmt.Errorf("guard policy: %w", err)
	}
	sn := &snapshot{loaded: l, cfg: cfg, guard: g, cards: cards.New(cfg.Cards, cfg.Routing.MaxCardTokensPerRequest), client: s.pool.Snapshot(l),
		adminKey: s.opts.AdminKey, loadedAt: time.Now().UTC()}
	if sn.adminKey == "" {
		sn.adminKey = l.AdminKey
	}
	var emb router.Embedder
	if b := cfg.EmbeddingBackend(); b != nil {
		emb = sn.client.Embedder(b)
	}
	if o := cfg.Auth.OIDC; o != nil {
		if cur := s.snap.Load(); cur != nil && cur.verifier != nil && reflect.DeepEqual(cur.cfg.Auth.OIDC, o) {
			sn.verifier = cur.verifier
		} else {
			opts := auth.Options{Log: s.log}
			if cur != nil {
				opts.Previous = cur.verifier
			}
			sn.verifier = auth.New(*o, opts)
		}
	}
	sn.router = router.New(cfg, emb, s.routing, router.Options{Logger: s.log})
	if cfg.Endpoints.Batch.Enabled && cfg.Endpoints.Batch.StoreURL != "" {
		key := ""
		if len(l.GatewayKeys) > 0 {
			key = l.GatewayKeys[0]
		}
		sn.store = batch.NewClient(cfg.Endpoints.Batch.StoreURL, key, nil) // its own transport never uses a proxy
	}
	return sn, nil
}

// Background keeps the centroids warm and reloads the configuration when its files change. It returns when ctx ends.
func (s *Server) Background(ctx context.Context, watchEvery time.Duration) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.warmLoop(ctx)
	}()
	if watchEvery > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			config.Watch(ctx, s.opts.ConfigPath, s.opts.SecretsDir, watchEvery, func() { _, _ = s.Reload() })
		}()
	}
	wg.Wait()
}

// keysLoop keeps the keys of the identity provider fresh. Only the data plane needs them.
func (s *Server) keysLoop(ctx context.Context) {
	for ctx.Err() == nil {
		v := s.snap.Load().verifier
		vctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if v != nil {
				v.Run(vctx)
			}
		}()
		for changed := false; !changed && ctx.Err() == nil; {
			select {
			case <-ctx.Done():
			case <-s.verifier:
				changed = s.snap.Load().verifier != v
			}
		}
		stop()
		<-done
	}
}

func (s *Server) warmLoop(ctx context.Context) {
	t := time.NewTicker(warmRetryInterval)
	defer t.Stop()
	for {
		wctx, cancel := context.WithTimeout(ctx, warmTimeout)
		if err := s.snap.Load().router.Warm(wctx); err != nil && ctx.Err() == nil {
			s.log.Warn("centroids are not complete, routing lexically meanwhile", "error", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-s.warm:
		case <-t.C:
		}
	}
}

// Serve runs both ports until ctx ends, then drains them.
func (s *Server) Serve(ctx context.Context, data, admin net.Listener, watchEvery, drainDelay, drainTimeout time.Duration) error {
	bg, stop := context.WithCancel(context.Background())
	defer stop()
	go s.Background(bg, watchEvery)
	go s.keysLoop(bg)
	newServer := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10,
			ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)}
	}
	ds, as := newServer(s.DataHandler()), newServer(s.AdminHandler())
	errc := make(chan error, 2)
	go func() { errc <- ds.Serve(data) }()
	go func() { errc <- as.Serve(admin) }()
	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	// Fail the readiness probe first and keep serving while the endpoints are updated.
	s.draining.Store(true)
	if err == nil {
		time.Sleep(drainDelay)
	}
	sctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	derr := ds.Shutdown(sctx)
	if derr != nil {
		_ = ds.Close()
	}
	stop()
	_ = as.Close() // event streams never end by themselves
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return derr
}

func (s *Server) batchGauge() map[string]int64 {
	sn := s.snap.Load()
	if sn == nil || sn.store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := sn.store.Stats(ctx)
	if err != nil {
		return nil
	}
	return map[string]int64{"pending": st.Pending, "running": st.Running, "completed": st.Completed, "failed": st.Failed}
}

// StoreKeys are the bearer keys the batch store accepts: the ones of the gateway. An empty list leaves the store open, which is
// only right when the gateway itself is open; when the keys are required but missing nobody knows the one returned here.
func (s *Server) StoreKeys() []string {
	sn := s.snap.Load()
	if sn.cfg.Auth.Required && len(sn.loaded.GatewayKeys) == 0 {
		return []string{rand.Text()}
	}
	return sn.loaded.GatewayKeys
}
