// Package authtest is an OIDC provider in memory, for the tests of everything that takes or fetches tokens.
package authtest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// Audience of the tokens, unless their claims say otherwise.
const Audience = "topology-gateway"

const realm = "/realms/corp"

// Provider serves a discovery document and a key set below a path, like Keycloak does.
type Provider struct {
	URL string // the issuer

	t           testing.TB
	mux         *http.ServeMux
	down        atomic.Bool
	discoveries atomic.Int64
	fetches     atomic.Int64

	mu       sync.Mutex
	metadata map[string]any
	algs     []string
	keys     map[string]*signer // by algorithm
	serial   int
}

type signer struct {
	id  string
	key crypto.Signer
}

// New starts a provider with one key for each algorithm named (RS256, ES256, EdDSA), or for ES256, the fastest, when none is. The
// first one signs what Issue returns. It stops with the test.
func New(t testing.TB, algs ...string) *Provider {
	if len(algs) == 0 {
		algs = []string{"ES256"}
	}
	p := &Provider{t: t, mux: http.NewServeMux(), algs: algs}
	p.Rotate()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		p.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.URL = srv.URL + realm
	p.metadata = map[string]any{"issuer": p.URL, "jwks_uri": p.URL + "/keys"}
	p.Handle("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		p.discoveries.Add(1)
		p.mu.Lock()
		defer p.mu.Unlock()
		_ = json.NewEncoder(w).Encode(p.metadata)
	})
	p.Handle("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		p.fetches.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": p.JWKS()})
	})
	return p
}

// Handle adds an endpoint, for example "POST /token". The path is relative to the issuer.
func (p *Provider) Handle(pattern string, h http.HandlerFunc) {
	var method, path string
	if _, err := fmt.Sscanf(pattern, "%s %s", &method, &path); err != nil {
		p.t.Fatalf("authtest: pattern %q is not \"METHOD /path\"", pattern)
	}
	p.mux.HandleFunc(method+" "+realm+path, h)
}

// SetMetadata adds a field to the discovery document, or replaces one.
func (p *Provider) SetMetadata(name string, value any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.metadata[name] = value
}

// SetDown makes every endpoint answer 503.
func (p *Provider) SetDown(down bool) { p.down.Store(down) }

// Fetches counts the answers with the key set, and Discoveries those with the discovery document.
func (p *Provider) Fetches() int     { return int(p.fetches.Load()) }
func (p *Provider) Discoveries() int { return int(p.discoveries.Load()) }

// Config for a gateway that trusts this provider, as config.Load would complete it.
func (p *Provider) Config() config.OIDC {
	return config.OIDC{IssuerURL: p.URL, Audience: Audience, AllowedAlgorithms: []string{"RS256", "ES256", "EdDSA"},
		UsernameClaim: "email", GroupsClaim: "groups", JWKSRefreshSeconds: 300, ClockSkewSeconds: 30}
}

// Rotate replaces every key. Tokens signed before are not valid any more once the new key set is loaded.
func (p *Provider) Rotate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.serial++
	p.keys = make(map[string]*signer, len(p.algs))
	for _, alg := range p.algs {
		var k crypto.Signer
		var err error
		switch alg {
		case "RS256":
			k, err = rsa.GenerateKey(rand.Reader, 2048)
		case "ES256":
			k, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		case "EdDSA":
			_, k, err = ed25519.GenerateKey(rand.Reader)
		default:
			err = fmt.Errorf("unsupported algorithm %q", alg)
		}
		if err != nil {
			p.t.Fatalf("authtest: %v", err)
		}
		p.keys[alg] = &signer{fmt.Sprintf("%s-%d", alg, p.serial), k}
	}
}

// Key returns the private key of an algorithm and its id.
func (p *Provider) Key(alg string) (id string, key crypto.Signer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.keys[alg]
	if s == nil {
		p.t.Errorf("authtest: no key for %q", alg) // not Fatal: any goroutine may ask for a token
		return "", nil
	}
	return s.id, s.key
}

// JWKS returns the public keys, as the key set has them.
func (p *Provider) JWKS() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []map[string]any
	for _, alg := range p.algs {
		j := JWK(p.keys[alg].key.Public())
		j["kid"], j["alg"], j["use"] = p.keys[alg].id, alg, "sig"
		out = append(out, j)
	}
	return out
}

// Issue signs a token for the subject "user-1" that is valid for an hour. claims are added to that; a nil value removes a claim.
func (p *Provider) Issue(claims map[string]any) string { return p.IssueWith(p.algs[0], nil, claims) }

// IssueWith signs with the key of another algorithm and adds to the header; a nil value removes a field there too.
func (p *Provider) IssueWith(alg string, header, claims map[string]any) string {
	id, key := p.Key(alg)
	now := time.Now()
	c := jwt.MapClaims{"iss": p.URL, "aud": Audience, "sub": "user-1", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	h := map[string]any{"kid": id}
	maps.Copy(c, claims)
	maps.Copy(h, header)
	return Sign(p.t, alg, key, h, c)
}

// Sign makes a token with any registered method and key, also those that no gateway should accept.
func Sign(t testing.TB, alg string, key any, header, claims map[string]any) string {
	c := jwt.MapClaims(maps.Clone(claims))
	maps.DeleteFunc(c, func(_ string, v any) bool { return v == nil })
	tok := jwt.NewWithClaims(jwt.GetSigningMethod(alg), c)
	maps.Copy(tok.Header, header)
	maps.DeleteFunc(tok.Header, func(_ string, v any) bool { return v == nil })
	s, err := tok.SignedString(key)
	if err != nil {
		t.Errorf("authtest: cannot sign: %v", err)
	}
	return s
}

// JWK describes an RSA, ECDSA or Ed25519 public key, without an id.
func JWK(public crypto.PublicKey) map[string]any {
	b64 := base64.RawURLEncoding.EncodeToString
	switch k := public.(type) {
	case *rsa.PublicKey:
		return map[string]any{"kty": "RSA", "n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())}
	case *ecdsa.PublicKey:
		point, err := k.Bytes()
		if err != nil {
			panic(err)
		}
		half := len(point) / 2 // after the leading 4
		return map[string]any{"kty": "EC", "crv": k.Params().Name, "x": b64(point[1 : 1+half]), "y": b64(point[1+half:])}
	case ed25519.PublicKey:
		return map[string]any{"kty": "OKP", "crv": "Ed25519", "x": b64(k)}
	}
	panic(fmt.Sprintf("authtest: unsupported key %T", public))
}
