package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth/authtest"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// keyServer serves any key set, without discovery.
type keyServer struct {
	o    config.OIDC
	mu   sync.Mutex
	body string
}

func (s *keyServer) set(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body = body
}

func (s *keyServer) claims() obj {
	return obj{"iss": s.o.IssuerURL, "aud": s.o.Audience, "sub": "user-1", "exp": time.Now().Add(time.Hour).Unix()}
}

func keySet(keys ...any) string {
	raw, _ := json.Marshal(obj{"keys": keys})
	return string(raw)
}

func serveKeys(t *testing.T, keys ...any) *keyServer {
	t.Helper()
	s := &keyServer{body: keySet(keys...)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, _ = io.WriteString(w, s.body)
	}))
	t.Cleanup(srv.Close)
	s.o = config.OIDC{IssuerURL: "https://idp.example.com", JWKSURL: srv.URL + "/any", Audience: "gw", AllowedAlgorithms: config.JWTAlgorithms}
	return s
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", what)
		}
	}
}

func TestRotation(t *testing.T) {
	p := authtest.New(t)
	c := newClock()
	v := newVerifier(p.Config(), c)
	old := p.Issue(nil)
	expect(t, v, old, ResultOK)

	p.Rotate()
	expect(t, v, old, ResultOK) // until the next refresh
	expect(t, v, p.Issue(nil), ResultOK)
	expect(t, v, old, ResultUnknownKey)
	if p.Fetches() != 2 {
		t.Errorf("%d fetches", p.Fetches())
	}

	p.Rotate() // within the cooldown
	expect(t, v, p.Issue(nil), ResultUnknownKey)
	c.advance(refreshCooldown - time.Millisecond)
	expect(t, v, p.Issue(nil), ResultUnknownKey)
	if p.Fetches() != 2 {
		t.Errorf("%d fetches", p.Fetches())
	}
	c.advance(time.Millisecond)
	expect(t, v, p.Issue(nil), ResultOK)

	c.advance(-time.Hour) // a clock that was set back must not stop the refreshes for an hour
	p.Rotate()
	expect(t, v, p.Issue(obj{"iat": nil}), ResultOK)
}

func TestFloodOfUnknownKeys(t *testing.T) {
	p := authtest.New(t)
	c := newClock()
	v := newVerifier(p.Config(), c)
	good := p.Issue(nil)
	expect(t, v, good, ResultOK)
	flood := func(round int) {
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Go(func() {
				for j := range 25 {
					expect(t, v, p.IssueWith("ES256", obj{"kid": fmt.Sprintf("bogus-%d-%d-%d", round, i, j)}, nil), ResultUnknownKey)
					expect(t, v, good, ResultOK)
				}
			})
		}
		wg.Wait()
	}
	for round := range 3 {
		flood(round)
		if got, want := p.Fetches(), 2+round; got != want {
			t.Errorf("round %d: %d fetches, want %d", round, got, want)
		}
		c.advance(refreshCooldown)
	}
}

func TestProviderDownAtStart(t *testing.T) {
	p := authtest.New(t)
	p.SetDown(true)
	c := newClock()
	var logs bytes.Buffer
	v := New(p.Config(), Options{Now: c.now, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	token := p.Issue(nil)
	expect(t, v, token, ResultKeysUnavailable)
	expect(t, v, "x.y.z", ResultMalformed) // needs no key
	p.SetDown(false)
	expect(t, v, token, ResultKeysUnavailable) // cooldown
	if p.Discoveries() != 0 {
		t.Error("asked again within the cooldown")
	}
	c.advance(refreshCooldown)
	expect(t, v, token, ResultOK)

	// An outage later on keeps the keys, however long it takes.
	p.SetDown(true)
	for range 5 {
		c.advance(refreshCooldown)
		expect(t, v, p.IssueWith("ES256", obj{"kid": "new"}, nil), ResultUnknownKey)
		expect(t, v, token, ResultOK)
	}
	p.Rotate()
	p.SetDown(false)
	c.advance(refreshCooldown)
	expect(t, v, p.Issue(nil), ResultOK)
	expect(t, v, token, ResultUnknownKey)
	if n := strings.Count(logs.String(), "cannot refresh the keys"); n != 6 {
		t.Errorf("%d warnings: %s", n, &logs)
	}
	if s := logs.String(); !strings.Contains(s, "status 503") || !strings.Contains(s, "lastSuccess=") || strings.Contains(s, token) || strings.Contains(s, "user-1") {
		t.Errorf("logs: %s", s)
	}
}

func TestRunRefreshes(t *testing.T) {
	p := authtest.New(t)
	p.SetDown(true)
	v := New(p.Config(), Options{Log: quiet})
	v.every, v.cooldown = 5*time.Millisecond, time.Millisecond
	old := p.Issue(nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	go func() { defer close(stopped); v.Run(ctx) }()

	p.SetDown(false)
	eventually(t, "keys after the provider is back", func() bool { return len(v.loaded()) == 1 })
	expect(t, v, old, ResultOK)
	p.Rotate()
	id, _ := p.Key("ES256")
	eventually(t, "the new key without any request", func() bool { return v.loaded()[0].id == id })
	expect(t, v, p.Issue(nil), ResultOK)
	expect(t, v, old, ResultUnknownKey)

	cancel()
	<-stopped
	v.Run(ctx) // returns at once
}

// The client that starts a fetch goes away. Those who wait for the same one still get their keys.
func TestFetchSurvivesItsClient(t *testing.T) {
	p := authtest.New(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.Handle("GET /slow", func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(arrived) })
		<-release
		_ = json.NewEncoder(w).Encode(obj{"keys": p.JWKS()})
	})
	o := p.Config()
	o.JWKSURL = p.URL + "/slow"
	v := New(o, Options{Log: quiet})
	token := p.Issue(nil)

	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { _, err := v.Verify(ctx, token); first <- err }()
	<-arrived
	others := make(chan error, 10)
	for range cap(others) {
		go func() { _, err := v.Verify(context.Background(), token); others <- err }()
	}
	cancel()
	if got := result(<-first); got != ResultKeysUnavailable {
		t.Errorf("the canceled one: %s", got)
	}
	close(release)
	for range cap(others) {
		if err := <-others; err != nil {
			t.Errorf("another one: %v", err)
		}
	}
	expect(t, v, token, ResultOK)
	if p.Discoveries() != 0 {
		t.Error("discovery in spite of jwksURL")
	}
}

func TestFetchHasADeadline(t *testing.T) {
	p := authtest.New(t)
	release := make(chan struct{})
	defer close(release)
	p.Handle("GET /stuck", func(http.ResponseWriter, *http.Request) { <-release })
	o := p.Config()
	o.JWKSURL = p.URL + "/stuck"
	v := New(o, Options{Log: quiet, Client: &http.Client{Timeout: time.Hour}})
	if v.timeout != 5*time.Second {
		t.Error(v.timeout)
	}
	v.timeout = 20 * time.Millisecond
	expect(t, v, p.Issue(nil), ResultKeysUnavailable)
}

func TestKeySet(t *testing.T) {
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	edPub, ed, _ := ed25519.GenerateKey(rand.Reader)
	rs, es, okp := authtest.JWK(rsaKey.Public()), authtest.JWK(ec.Public()), authtest.JWK(edPub)
	b64 := base64.RawURLEncoding.EncodeToString
	with := func(base obj, change obj) obj {
		j := maps.Clone(base)
		j["kid"] = "k"
		maps.Copy(j, change)
		return j
	}
	for _, tc := range []struct {
		name string
		jwk  any
		alg  string
		key  any
		want string
	}{
		{"plain", with(rs, nil), "RS256", rsaKey, ResultOK},
		{"alg fits", with(rs, obj{"alg": "PS256"}), "PS256", rsaKey, ResultOK},
		{"alg does not fit", with(rs, obj{"alg": "RS512"}), "RS256", rsaKey, ResultBadAlgorithm},
		{"alg of an encryption key", with(rs, obj{"alg": "RSA-OAEP"}), "RS256", rsaKey, ResultUnknownKey},
		{"alg HS256 on an RSA key", with(rs, obj{"alg": "HS256"}), "RS256", rsaKey, ResultUnknownKey},
		{"use enc", with(rs, obj{"use": "enc"}), "RS256", rsaKey, ResultUnknownKey},
		{"key_ops verify", with(rs, obj{"key_ops": []string{"verify"}}), "RS256", rsaKey, ResultOK},
		{"key_ops encrypt", with(rs, obj{"key_ops": []string{"encrypt"}}), "RS256", rsaKey, ResultUnknownKey},
		{"key_ops empty", with(rs, obj{"key_ops": []string{}}), "RS256", rsaKey, ResultUnknownKey},
		{"weak RSA", with(authtest.JWK(weak.Public()), nil), "RS256", weak, ResultUnknownKey},
		{"huge RSA", with(rs, obj{"n": b64(bytes.Repeat([]byte{0xff}, 1025))}), "RS256", rsaKey, ResultUnknownKey},
		{"even modulus", with(rs, obj{"n": b64(bytes.Repeat([]byte{0xfe}, 256))}), "RS256", rsaKey, ResultUnknownKey},
		{"exponent 1", with(rs, obj{"e": "AQ"}), "RS256", rsaKey, ResultUnknownKey},
		{"exponent too large", with(rs, obj{"e": b64(bytes.Repeat([]byte{0xff}, 200))}), "RS256", rsaKey, ResultUnknownKey},
		{"no exponent", with(rs, obj{"e": ""}), "RS256", rsaKey, ResultUnknownKey},
		{"modulus is no base64", with(rs, obj{"n": "%%%"}), "RS256", rsaKey, ResultUnknownKey},
		{"modulus is a number", with(rs, obj{"n": 7}), "RS256", rsaKey, ResultUnknownKey},
		{"private part published", with(rs, obj{"d": "AQAB"}), "RS256", rsaKey, ResultUnknownKey},
		{"padded base64", with(rs, obj{"e": "AQAB====", "n": rs["n"].(string) + "=="}), "RS256", rsaKey, ResultOK},
		{"EC", with(es, obj{"alg": "ES256"}), "ES256", ec, ResultOK},
		{"EC with the alg of another curve", with(es, obj{"alg": "ES384"}), "ES256", ec, ResultUnknownKey},
		{"EC with the name of another curve", with(es, obj{"crv": "P-384"}), "ES256", ec, ResultUnknownKey},
		{"EC with an unknown curve", with(es, obj{"crv": "secp256k1"}), "ES256", ec, ResultUnknownKey},
		{"EC not on the curve", with(es, obj{"y": es["x"]}), "ES256", ec, ResultUnknownKey},
		{"EC at zero", with(es, obj{"x": "AA", "y": "AA"}), "ES256", ec, ResultUnknownKey},
		{"EC too long", with(es, obj{"x": b64(make([]byte, 33))}), "ES256", ec, ResultUnknownKey},
		{"Ed25519", with(okp, nil), "EdDSA", ed, ResultOK},
		{"Ed25519 by its new name", with(okp, obj{"alg": "Ed25519"}), "EdDSA", ed, ResultOK},
		{"Ed25519 too short", with(okp, obj{"x": "AAAA"}), "EdDSA", ed, ResultUnknownKey},
		{"X25519", with(okp, obj{"crv": "X25519"}), "EdDSA", ed, ResultUnknownKey},
		{"symmetric", obj{"kty": "oct", "kid": "k", "k": "AAAA"}, "HS256", []byte{0, 0, 0}, ResultBadAlgorithm},
		{"symmetric, asymmetric token", obj{"kty": "oct", "kid": "k", "k": "AAAA"}, "RS256", rsaKey, ResultUnknownKey},
		{"unknown type", obj{"kty": "AKP", "kid": "k", "alg": "ML-DSA-65"}, "RS256", rsaKey, ResultUnknownKey},
		{"not an object", "k", "RS256", rsaKey, ResultUnknownKey},
		{"null", nil, "RS256", rsaKey, ResultUnknownKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A good key next to the odd one always works.
			s := serveKeys(t, tc.jwk, with(es, obj{"kid": "good"}))
			v := New(s.o, Options{Log: quiet})
			expect(t, v, authtest.Sign(t, tc.alg, tc.key, obj{"kid": "k"}, s.claims()), tc.want)
			expect(t, v, authtest.Sign(t, "ES256", ec, obj{"kid": "good"}, s.claims()), ResultOK)
		})
	}

	// A coordinate with a leading zero, which some providers cut.
	t.Run("short coordinate", func(t *testing.T) {
		for {
			k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			j := authtest.JWK(k.Public())
			x, _ := base64.RawURLEncoding.DecodeString(j["x"].(string))
			if x[0] != 0 {
				continue
			}
			j["x"] = b64(x[1:])
			s := serveKeys(t, j)
			expect(t, New(s.o, Options{Log: quiet}), authtest.Sign(t, "ES256", k, nil, s.claims()), ResultOK)
			return
		}
	})
}

func TestDuplicateAndMissingKeyIDs(t *testing.T) {
	var keys []*ecdsa.PrivateKey
	var same, none []any
	for range maxCandidates + 1 {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		keys = append(keys, k)
		same = append(same, withID(authtest.JWK(k.Public()), "same"))
		none = append(none, authtest.JWK(k.Public()))
	}
	last := len(keys) - 1
	for name, set := range map[string][]any{"same": same, "": none} {
		s := serveKeys(t, set...)
		v := New(s.o, Options{Log: quiet})
		expect(t, v, authtest.Sign(t, "ES256", keys[0], obj{"kid": name}, s.claims()), ResultOK)
		expect(t, v, authtest.Sign(t, "ES256", keys[last-1], obj{"kid": name}, s.claims()), ResultOK)
		expect(t, v, authtest.Sign(t, "ES256", keys[last], obj{"kid": name}, s.claims()), ResultBadSignature) // over the limit
		expect(t, v, authtest.Sign(t, "ES256", keys[0], obj{"kid": "other"}, s.claims()), ResultUnknownKey)
	}
	// The same id for two types: the algorithm decides.
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	s := serveKeys(t, same[0], withID(authtest.JWK(rsaKey.Public()), "same"))
	v := New(s.o, Options{Log: quiet})
	expect(t, v, authtest.Sign(t, "RS256", rsaKey, obj{"kid": "same"}, s.claims()), ResultOK)
	expect(t, v, authtest.Sign(t, "ES256", keys[0], obj{"kid": "same"}, s.claims()), ResultOK)
}

func TestBrokenKeySets(t *testing.T) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	jwk := withID(authtest.JWK(k.Public()), "k")
	s := serveKeys(t, jwk)
	good := s.body
	c := newClock()
	v := newVerifier(s.o, c)
	token := authtest.Sign(t, "ES256", k, obj{"kid": "k"}, s.claims())
	expect(t, v, token, ResultOK)
	refresh := func() {
		c.advance(refreshCooldown)
		v.refresh(t.Context(), false)
	}
	for _, body := range []string{"", "null", "[]", "{}", `{"keys":null}`, `{"keys":{}}`, `{"keys":"x"}`, "<html>", good + "x", good[:len(good)-1],
		good + strings.Repeat(" ", maxDocument)} {
		s.set(body)
		refresh()
		expect(t, v, token, ResultOK) // a broken answer revokes nothing
		if !v.failing {
			t.Errorf("%.20q is not a failure", body)
		}
	}
	s.set(good + strings.Repeat(" ", maxDocument-len(good)))
	refresh()
	if v.failing {
		t.Error("a document of the maximum size fails")
	}
	// A valid answer without a usable key revokes all of them, but is asked again soon.
	for _, body := range []string{`{"keys":[]}`, `{"keys":[{"kty":"oct","k":"AAAA"}]}`} {
		s.set(body)
		refresh()
		expect(t, v, token, ResultKeysUnavailable)
		s.set(good)
		c.advance(refreshCooldown)
		expect(t, v, token, ResultOK)
	}
}

func TestDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(p *authtest.Provider, o *config.OIDC)
		want  string
	}{
		{"another issuer in the document", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("issuer", "https://idp.example.com") }, ResultKeysUnavailable},
		{"final slash only in the document", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("issuer", p.URL+"/") }, ResultKeysUnavailable},
		{"no issuer in the document", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("issuer", nil) }, ResultKeysUnavailable},
		{"issuer with a final slash", func(p *authtest.Provider, o *config.OIDC) {
			p.SetMetadata("issuer", p.URL+"/")
			o.IssuerURL = p.URL + "/"
			p.URL += "/" // of the tokens
		}, ResultOK},
		{"no jwks_uri", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("jwks_uri", nil) }, ResultKeysUnavailable},
		{"jwks_uri is a number", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("jwks_uri", 7) }, ResultKeysUnavailable},
		{"relative jwks_uri", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("jwks_uri", "/keys") }, ResultKeysUnavailable},
		{"file", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("jwks_uri", "file:///etc/passwd") }, ResultKeysUnavailable},
		{"credentials", func(p *authtest.Provider, _ *config.OIDC) {
			p.SetMetadata("jwks_uri", strings.Replace(p.URL, "://", "://a:b@", 1)+"/keys")
		}, ResultKeysUnavailable},
		{"not a URL", func(p *authtest.Provider, _ *config.OIDC) { p.SetMetadata("jwks_uri", "http://[") }, ResultKeysUnavailable},
		{"jwksURL skips it", func(p *authtest.Provider, o *config.OIDC) {
			p.SetMetadata("issuer", "x")
			o.JWKSURL = p.URL + "/keys"
		}, ResultOK},
		{"invalid jwksURL", func(_ *authtest.Provider, o *config.OIDC) { o.JWKSURL = "http://[" }, ResultKeysUnavailable},
		{"redirect", func(p *authtest.Provider, o *config.OIDC) {
			p.Handle("GET /moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, p.URL+"/keys", http.StatusFound) })
			o.JWKSURL = p.URL + "/moved"
		}, ResultOK},
		{"endless redirect", func(p *authtest.Provider, o *config.OIDC) {
			p.Handle("GET /loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, p.URL+"/loop", http.StatusFound) })
			o.JWKSURL = p.URL + "/loop"
		}, ResultKeysUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := authtest.New(t)
			o := p.Config()
			tc.setup(p, &o)
			expect(t, New(o, Options{Log: quiet}), p.Issue(nil), tc.want)
		})
	}
}

// With an https issuer, neither the document nor a redirect may lead to plain http.
func TestNoDowngrade(t *testing.T) {
	p := authtest.New(t) // plain http
	var mode atomic.Value
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/keys" {
			if mode.Load() == "redirect" {
				http.Redirect(w, r, p.URL+"/keys", http.StatusFound)
				return
			}
			_ = json.NewEncoder(w).Encode(obj{"keys": p.JWKS()})
			return
		}
		uri := srv.URL + "/keys"
		if mode.Load() == "document" {
			uri = p.URL + "/keys"
		}
		_ = json.NewEncoder(w).Encode(obj{"issuer": srv.URL, "jwks_uri": uri})
	}))
	defer srv.Close()
	o := p.Config()
	o.IssuerURL = srv.URL
	for m, want := range map[string]string{"document": ResultKeysUnavailable, "redirect": ResultKeysUnavailable, "https": ResultOK} {
		mode.Store(m)
		expect(t, New(o, Options{Client: srv.Client(), Log: quiet}), p.Issue(obj{"iss": srv.URL}), want)
	}
	if p.Fetches() != 0 {
		t.Error("keys were fetched over plain http")
	}
	// The certificate of the provider is checked.
	expect(t, New(o, Options{Log: slog.New(slog.DiscardHandler)}), p.Issue(obj{"iss": srv.URL}), ResultKeysUnavailable)
}

// The query of an address can hold a key of the provider.
func TestLogsHideTheAddress(t *testing.T) {
	var logs bytes.Buffer
	o := config.OIDC{IssuerURL: "http://idp.example.com", Audience: "gw", JWKSURL: "http://127.0.0.1:1/keys?code=hidden", AllowedAlgorithms: []string{"ES256"}}
	v := New(o, Options{Log: slog.New(slog.NewTextHandler(&logs, nil))})
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	expect(t, v, authtest.Sign(t, "ES256", k, nil, obj{"sub": "x"}), ResultKeysUnavailable)
	if s := logs.String(); !strings.Contains(s, "cannot refresh") || strings.Contains(s, "hidden") {
		t.Errorf("logs: %s", s)
	}
}

func TestRefreshInterval(t *testing.T) {
	for n, want := range map[int]time.Duration{0: 300 * time.Second, -1: 300 * time.Second, 60: time.Minute, 1 << 62: 24 * time.Hour} {
		if v := New(config.OIDC{JWKSRefreshSeconds: n}, Options{}); v.every != want {
			t.Errorf("%d: %v", n, v.every)
		}
	}
}

// A provider may change its only key without a new id, or without any id at all.
func TestRotationWithoutANewID(t *testing.T) {
	for _, kid := range []string{"", "default"} {
		jwk := func(k *ecdsa.PrivateKey) obj {
			m := authtest.JWK(k.Public())
			delete(m, "kid")
			if kid != "" {
				m["kid"] = kid
			}
			return m
		}
		newKey := func() *ecdsa.PrivateKey {
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			return k
		}
		header := obj{}
		if kid != "" {
			header["kid"] = kid
		}
		first, second := newKey(), newKey()
		s := serveKeys(t, jwk(first))
		c := newClock()
		v := newVerifier(s.o, c)
		expect(t, v, authtest.Sign(t, "ES256", first, header, s.claims()), ResultOK)
		s.set(keySet(jwk(second)))
		expect(t, v, authtest.Sign(t, "ES256", second, header, s.claims()), ResultOK)
		expect(t, v, authtest.Sign(t, "ES256", first, header, s.claims()), ResultBadSignature)
	}
}
