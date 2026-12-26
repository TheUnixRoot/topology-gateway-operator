// Package upstream calls the inference backends: candidate selection, failover, circuit breaking, LoRA injection, SSE
// reading and embeddings. It never logs, and its errors never carry a URL, a token or the text of a request.
package upstream

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

const (
	defaultTimeout     = 60 * time.Second
	defaultMaxResponse = 64 << 20
	maxErrorBody       = 1 << 20
)

// PoolOptions of NewPool. The zero value is ready for production.
type PoolOptions struct {
	Transport http.RoundTripper
	Now       func() time.Time
	// OnBreaker is called in order for every state change of a breaker, never concurrently for one backend.
	OnBreaker func(backend, from, to string)
	// Timeout replaces the configured timeouts of a backend. It bounds a JSON call, the wait for the first event of a stream
	// and the silence between two events.
	Timeout func(b *config.Backend, capability string) time.Duration
	// MaxResponseBytes caps a JSON response. Default 64 MiB.
	MaxResponseBytes int64
}

type breakerKey struct{ name, baseURL string }

// Pool holds what survives a configuration reload: connections and circuit breakers. It is safe for concurrent use.
type Pool struct {
	http        *http.Client
	now         func() time.Time
	onBreaker   func(backend, from, to string)
	timeout     func(b *config.Backend, capability string) time.Duration
	maxResponse int64

	mu       sync.Mutex
	breakers map[breakerKey]*circuits
}

// NewPool returns an empty pool.
func NewPool(o PoolOptions) *Pool {
	p := &Pool{now: o.Now, onBreaker: o.OnBreaker, timeout: o.Timeout, maxResponse: o.MaxResponseBytes, breakers: map[breakerKey]*circuits{}}
	if p.now == nil {
		p.now = time.Now
	}
	if p.timeout == nil {
		p.timeout = configuredTimeout
	}
	if p.maxResponse <= 0 {
		p.maxResponse = defaultMaxResponse
	}
	rt := o.Transport
	if rt == nil {
		rt = newTransport()
	}
	p.http = &http.Client{
		Transport: rt,
		// A redirect could carry the token and the prompt to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return p
}

// newTransport has no response-header timeout: each call is bounded by the timeout of its backend.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                  http.ProxyFromEnvironment,
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		HTTP2:                  &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
		MaxIdleConns:           512,
		MaxIdleConnsPerHost:    64,
		MaxConnsPerHost:        2048,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ExpectContinueTimeout:  time.Second,
		MaxResponseHeaderBytes: 1 << 20,
		DisableCompression:     true,
	}
}

func configuredTimeout(b *config.Backend, capability string) time.Duration {
	if capability == config.CapDecision && b.Decision.TimeoutSeconds > 0 {
		return time.Duration(b.Decision.TimeoutSeconds) * time.Second
	}
	if t := b.Timeout(); t > 0 {
		return t
	}
	return defaultTimeout
}

// Snapshot returns the client of one configuration. Breakers of backends that are not in it any more are dropped. The
// configuration must not change afterwards.
func (p *Pool) Snapshot(l *config.Loaded) *Client {
	c := &Client{pool: p, cfg: l.Config, tokens: make(map[string]string, len(l.Tokens)), breakers: make(map[string]*circuits, len(l.Config.Backends)),
		foreign: l.Config.ForeignPassthrough()}
	for k, v := range l.Tokens {
		if v != "" && validHeaderValue(v) {
			c.tokens[k] = v
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	keep := make(map[breakerKey]*circuits, len(l.Config.Backends))
	for i := range l.Config.Backends {
		b := &l.Config.Backends[i]
		k := breakerKey{b.Name, b.BaseURL}
		br := p.breakers[k]
		if br == nil {
			br = newCircuits(b.Name, p.now, p.onBreaker)
		}
		keep[k] = br
		c.breakers[b.Name] = br
	}
	old := p.breakers
	p.breakers = keep
	for k, br := range old {
		if keep[k] == nil {
			br.main.retire()
		}
	}
	return c
}

// CloseIdleConnections drops the idle connections, on shutdown.
func (p *Pool) CloseIdleConnections() { p.http.CloseIdleConnections() }

// deadline cancels a context with errTimeout unless it is stopped or rearmed in time.
type deadline struct {
	parent, ctx context.Context
	cancel      context.CancelCauseFunc
	timer       *time.Timer
}

func newDeadline(parent context.Context, d time.Duration) *deadline {
	ctx, cancel := context.WithCancelCause(parent)
	return &deadline{parent: parent, ctx: ctx, cancel: cancel, timer: time.AfterFunc(d, func() { cancel(errTimeout) })}
}

func (d *deadline) release() {
	d.timer.Stop()
	d.cancel(errReleased)
}

func (d *deadline) expired() bool { return context.Cause(d.ctx) == errTimeout }
