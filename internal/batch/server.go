package batch

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	purgeEvery   = time.Hour
	drainEvery   = time.Minute // how late a drain may start after a window opens
	closeGrace   = 20 * time.Second
	closeHard    = 3 * time.Second
	bodyBudget   = 256 << 20 // bytes of request and result bodies held at the same time
	transferTime = 2 * time.Minute
)

// ServerOptions of the batch-store service.
type ServerOptions struct {
	Store    *Store
	Executor Executor
	// Keys returns the accepted bearer keys. An empty list leaves the service open.
	Keys   func() []string
	Logger *slog.Logger
	Now    func() time.Time
	// RetryBackoff is the delay before the second attempt of a task; the third waits four times as long. Default one minute.
	RetryBackoff time.Duration
}

// Server is the HTTP service of the store and the owner of the drain loop.
type Server struct {
	store   *Store
	exec    Executor
	keys    func() []string
	log     *slog.Logger
	now     func() time.Time
	backoff time.Duration
	poll    time.Duration
	grace   time.Duration
	hard    time.Duration
	mem     *semaphore.Weighted

	stop, kill             context.Context // stop: no new tasks; kill: running tasks are cancelled
	stopCancel, killCancel context.CancelFunc
	wg                     sync.WaitGroup

	mu  sync.Mutex // guards run, and the start of a drain
	run *drainRun
	taskSet
}

// NewServer goes on with a drain that the end of the previous process interrupted. From then on it purges every hour and starts a
// drain when there is work and a window opens, until Close.
func NewServer(o ServerOptions) *Server {
	s := &Server{store: o.Store, exec: o.Executor, keys: o.Keys, log: o.Logger, now: o.Now, backoff: o.RetryBackoff,
		poll: drainPoll, grace: closeGrace, hard: closeHard, mem: semaphore.NewWeighted(bodyBudget), taskSet: taskSet{tasks: map[string]context.CancelFunc{}}}
	if s.keys == nil {
		s.keys = func() []string { return nil }
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.backoff <= 0 {
		s.backoff = defaultBackoff
	}
	s.stop, s.stopCancel = context.WithCancel(context.Background())
	s.kill, s.killCancel = context.WithCancel(context.Background())
	s.wg.Go(func() {
		purge, drain := time.NewTicker(purgeEvery), time.NewTicker(drainEvery)
		defer purge.Stop()
		defer drain.Stop()
		for {
			select {
			case <-purge.C:
				s.purge()
			case <-drain.C:
				s.drainWhenDue()
			case <-s.stop.Done():
				return
			}
		}
	})
	s.resume()
	return s
}

// Close stops the drain and waits for the running tasks. Those that need longer than the grace time are cancelled and go
// back to pending. Call it before http.Server.Shutdown, so that waiting drain requests get their answer, and before Store.Close.
func (s *Server) Close() {
	s.mu.Lock() // no drain can start after this
	s.stopCancel()
	s.mu.Unlock()
	defer s.killCancel()
	idle := make(chan struct{})
	go func() { s.wg.Wait(); close(idle) }()
	select {
	case <-idle:
		return
	case <-time.After(s.grace):
	}
	s.killCancel()
	select {
	case <-idle:
	case <-time.After(s.hard):
		s.log.Warn("batch tasks did not stop in time; they are recovered at the next start")
	}
}

// Handler serves the internal API.
func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("POST /internal/tasks", s.tenant(s.postTask))
	api.HandleFunc("GET /internal/tasks", s.tenant(s.listTasks))
	api.HandleFunc("GET /internal/tasks/{id}", s.tenant(s.getTask))
	api.HandleFunc("DELETE /internal/tasks/{id}", s.tenant(func(w http.ResponseWriter, r *http.Request, tenant string) error {
		if err := s.remove(tenant, r.PathValue("id")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	api.HandleFunc("POST /internal/drain", s.handle(s.postDrain))
	api.HandleFunc("GET /internal/stats", s.handle(s.getStats))

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		oai.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	root.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if s.stop.Err() != nil || s.store.ping(ctx) != nil {
			oai.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not_ready"})
			return
		}
		oai.WriteJSON(w, http.StatusOK, map[string]any{"status": "ready"})
	})
	internal := func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r.Header.Get("Authorization"), s.keys()) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			oai.WriteError(w, errUnauthorized())
			return
		}
		api.ServeHTTP(w, r)
	}
	root.HandleFunc("/internal/", internal)
	root.HandleFunc("/internal", internal) // or the mux redirects it, with an HTML body
	h := oai.CleanPaths(root)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			// net/http waits for an announced body before it answers, also when the handler refused the request without reading it.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferTime))
		}
		h.ServeHTTP(w, r)
	})
}

// authorized compares hashes, against every key, so that the time tells neither the length nor which key came close.
func authorized(header string, keys []string) bool {
	if len(keys) == 0 {
		return true
	}
	scheme, token, _ := strings.Cut(header, " ")
	token = strings.TrimSpace(token)
	got, ok := sha256.Sum256([]byte(token)), 0
	for _, k := range keys {
		want := sha256.Sum256([]byte(k))
		match := subtle.ConstantTimeCompare(got[:], want[:])
		if k == "" { // a blank line in a key file must not open the service
			match = 0
		}
		ok |= match
	}
	return ok == 1 && strings.EqualFold(scheme, "Bearer")
}

func (s *Server) handle(f func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := f(w, r); err != nil {
			e := asError(err)
			if e.Status >= 500 {
				s.log.Warn("batch request failed", "method", r.Method, "code", e.Code, "message", e.Message)
			}
			oai.WriteError(w, e)
		}
	}
}

func (s *Server) tenant(f func(http.ResponseWriter, *http.Request, string) error) http.HandlerFunc {
	return s.handle(func(w http.ResponseWriter, r *http.Request) error {
		t := r.Header.Get(TenantHeader)
		if err := checkTenant(t); err != nil {
			return err
		}
		return f(w, r, t)
	})
}

// reserve waits until n bytes of the body budget are free.
func (s *Server) reserve(ctx context.Context, n int64) (release func(), err error) {
	n = min(max(n, 0), bodyBudget)
	if err := s.mem.Acquire(ctx, n); err != nil {
		return nil, errUnavailable("the request ended while it was waiting")
	}
	return func() { s.mem.Release(n) }, nil
}

func (s *Server) postTask(w http.ResponseWriter, r *http.Request, tenant string) error {
	if r.ContentLength > MaxBody {
		return errTooLarge()
	}
	n := r.ContentLength
	if n < 0 {
		n = MaxBody
	}
	release, err := s.reserve(r.Context(), n)
	if err != nil {
		return err
	}
	defer release()
	// A slow sender must not keep its share of the budget forever. Recorders do not support deadlines, which is fine.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(transferTime))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err == nil { // else the deadline stays, for the rest of the body that net/http waits for
		_ = rc.SetReadDeadline(time.Time{})
	}
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return errTooLarge()
	} else if err != nil {
		return badRequest("invalid_body", "the body could not be read")
	}
	var in struct {
		Team      string          `json:"team"`
		Endpoint  string          `json:"endpoint"`
		Payload   json.RawMessage `json:"payload"`
		LocalOnly bool            `json:"localOnly"`
		Priority  int             `json:"priority"`
	}
	if json.Unmarshal(raw, &in) != nil { // the text of the error may quote the body
		return badRequest("invalid_body", "the body must be a JSON task")
	}
	t, err := s.store.Enqueue(r.Context(), Task{Tenant: tenant, Team: in.Team, Endpoint: in.Endpoint, Payload: in.Payload, LocalOnly: in.LocalOnly, Priority: in.Priority})
	if err != nil {
		return err
	}
	oai.WriteJSON(w, http.StatusCreated, t)
	return nil
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request, tenant string) error {
	id := r.PathValue("id")
	size, err := s.store.resultSize(r.Context(), tenant, id)
	if err != nil {
		return err
	}
	release, err := s.reserve(r.Context(), size)
	if err != nil {
		return err
	}
	defer release()
	t, err := s.store.Get(r.Context(), tenant, id)
	if err != nil {
		return err
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(transferTime))
	oai.WriteJSON(w, http.StatusOK, t)
	_ = rc.Flush()
	_ = rc.SetWriteDeadline(time.Time{})
	return nil
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request, tenant string) error {
	q, limit := r.URL.Query(), 0
	if v := q.Get("limit"); v != "" {
		var err error
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 {
			return badRequest("invalid_limit", "limit must be a positive integer")
		}
	}
	l, more, err := s.store.List(r.Context(), tenant, limit, q.Get("after"))
	if err != nil {
		return err
	}
	oai.WriteJSON(w, http.StatusOK, taskList{Object: "list", Data: l, HasMore: more})
	return nil
}

func (s *Server) postDrain(w http.ResponseWriter, r *http.Request) error {
	flag := func(name string) (bool, error) {
		v := r.URL.Query().Get(name)
		if v == "" {
			return false, nil
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			return false, badRequest("invalid_"+name, name+" must be true or false")
		}
		return b, nil
	}
	force, err := flag("force")
	if err != nil {
		return err
	}
	wait, err := flag("wait")
	if err != nil {
		return err
	}
	if wait { // the answer may come hours later
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}
	res, err := s.drain(r.Context(), force, wait)
	if err != nil {
		return err
	}
	oai.WriteJSON(w, http.StatusOK, res)
	return nil
}

func (s *Server) getStats(w http.ResponseWriter, r *http.Request) error {
	st, err := s.store.Stats(r.Context())
	if err != nil {
		return err
	}
	s.mu.Lock()
	st.Draining = s.run != nil
	s.mu.Unlock()
	st.WindowOpen = s.exec.Slots(s.now(), false) > 0
	oai.WriteJSON(w, http.StatusOK, st)
	return nil
}
