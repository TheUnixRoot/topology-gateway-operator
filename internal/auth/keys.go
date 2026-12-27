package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	refreshCooldown = 10 * time.Second // between fetches caused by unknown keys, and after a failed one
	fetchTimeout    = 5 * time.Second  // discovery and key set together
	maxDocument     = 1 << 20
	maxRedirects    = 5
)

// key is one usable public key of the provider.
type key struct {
	id     string
	algs   []string // the algorithms it may be used with
	public any
}

func (v *Verifier) loaded() []key {
	if p := v.keys.Load(); p != nil {
		return *p
	}
	return nil
}

// Run loads the keys and refreshes them until ctx ends. Keys that the provider removed stop working at the next refresh. While the
// provider fails, the last good ones stay usable without a limit, because refusing everybody would turn its outage into ours; it is
// asked again after the cooldown.
func (v *Verifier) Run(ctx context.Context) {
	for ctx.Err() == nil {
		wait := v.every
		if !v.refresh(ctx, false) {
			wait = v.cooldown
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

// refresh fetches the keys, or waits for the fetch that is running already, and reports whether the last fetch worked. miss marks a
// fetch for an unknown key: anybody can invent those, so they share one allowance and nothing about them is remembered.
func (v *Verifier) refresh(ctx context.Context, miss bool) bool {
	v.mu.Lock()
	if v.flight == nil {
		now := v.now()
		cooling := func(last time.Time) bool { d := now.Sub(last); return d >= 0 && d < v.cooldown }
		if (v.failing && cooling(v.lastTry)) || (miss && cooling(v.lastMiss)) {
			defer v.mu.Unlock()
			return !v.failing
		}
		v.lastTry = now
		if miss && len(v.loaded()) > 0 { // the first load is nobody's miss
			v.lastMiss = now
		}
		done := make(chan struct{})
		v.flight = done
		go func() {
			defer close(done)
			keys, ignored, err := v.fetch()
			v.mu.Lock()
			defer v.mu.Unlock()
			v.publish(keys, ignored, err)
			v.flight = nil
		}()
	}
	done := v.flight
	v.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return !v.failing
}

// publish stores the outcome of a fetch. The caller holds the lock.
func (v *Verifier) publish(keys []key, ignored int, err error) {
	if err == nil {
		v.keys.Store(&keys)
		if len(keys) == 0 { // a valid answer that revokes everything; it is honored, but asked again soon
			err = errors.New("the key set has no usable key")
		}
	}
	if err != nil {
		v.failing = true
		attrs := []any{"error", err, "usableKeys", len(v.loaded())}
		if !v.lastGood.IsZero() {
			attrs = append(attrs, "lastSuccess", v.lastGood.UTC().Format(time.RFC3339))
		}
		v.log.Warn("cannot refresh the keys of the identity provider", attrs...)
		return
	}
	if v.failing || v.lastGood.IsZero() {
		v.log.Info("loaded the keys of the identity provider", "usableKeys", len(keys), "ignoredKeys", ignored)
	}
	v.failing, v.lastGood = false, v.now()
}

// fetch has a deadline of its own: the request that caused it may be gone before it ends.
func (v *Verifier) fetch() (keys []key, ignored int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), v.timeout)
	defer cancel()
	address := v.o.JWKSURL
	if address == "" {
		if address, err = v.discover(ctx); err != nil {
			return nil, 0, fmt.Errorf("discovery: %w", err)
		}
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := v.get(ctx, address, &set); err != nil {
		return nil, 0, fmt.Errorf("key set: %w", err)
	}
	if set.Keys == nil {
		return nil, 0, errors.New("key set: the document has no keys")
	}
	for _, raw := range set.Keys {
		if k, ok := parseKey(raw); ok {
			keys = append(keys, k)
		} else {
			ignored++
		}
	}
	return keys, ignored, nil
}

// discover finds the address of the key set in the metadata of the issuer, whose path is kept.
func (v *Verifier) discover(ctx context.Context) (string, error) {
	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := v.get(ctx, strings.TrimRight(v.o.IssuerURL, "/")+"/.well-known/openid-configuration", &doc); err != nil {
		return "", err
	}
	if doc.Issuer != v.o.IssuerURL {
		return "", fmt.Errorf("the document names another issuer than the configured one: %.200q", doc.Issuer)
	}
	u, err := url.Parse(doc.JWKSURI)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", errors.New("jwks_uri is not an http(s) URL")
	}
	if issuer, err := url.Parse(v.o.IssuerURL); err != nil || (issuer.Scheme == "https" && u.Scheme != "https") {
		return "", errors.New("jwks_uri is less secure than the issuer")
	}
	return doc.JWKSURI, nil
}

func checkRedirect(q *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errors.New("too many redirects")
	}
	if via[len(via)-1].URL.Scheme == "https" && q.URL.Scheme != "https" {
		return errors.New("redirect to an insecure address")
	}
	return nil
}

func (v *Verifier) get(ctx context.Context, address string, out any) error {
	q, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return errors.New("the address is not valid")
	}
	q.Header.Set("Accept", "application/json")
	r, err := v.client.Do(q)
	if err != nil {
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			err = ue.Err // without the address, whose query may hold a key
		}
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", r.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxDocument+1))
	if err != nil {
		return err
	}
	if len(raw) > maxDocument {
		return errors.New("the document is too large")
	}
	if json.Unmarshal(raw, out) != nil {
		return errors.New("the document is not valid JSON")
	}
	return nil
}

// curves are those of the algorithms, with the size of a coordinate.
var curves = map[string]struct {
	alg   string
	curve elliptic.Curve
	size  int
}{
	"P-256": {"ES256", elliptic.P256(), 32},
	"P-384": {"ES384", elliptic.P384(), 48},
	"P-521": {"ES512", elliptic.P521(), 66},
}

// parseKey reads one JWK. Keys that cannot verify a signature here are not an error: providers publish them for other purposes.
func parseKey(raw []byte) (key, bool) {
	var j struct {
		Kty    string   `json:"kty"`
		Kid    string   `json:"kid"`
		Use    *string  `json:"use"`
		KeyOps []string `json:"key_ops"`
		Alg    string   `json:"alg"`
		N      string   `json:"n"`
		E      string   `json:"e"`
		Crv    string   `json:"crv"`
		X      string   `json:"x"`
		Y      string   `json:"y"`
		D      any      `json:"d"`
	}
	// A key with its private part is known to the whole world.
	if json.Unmarshal(raw, &j) != nil || j.D != nil || (j.Use != nil && *j.Use != "sig") || (j.KeyOps != nil && !slices.Contains(j.KeyOps, "verify")) {
		return key{}, false
	}
	k := key{id: j.Kid}
	switch j.Kty {
	case "RSA":
		n, okN := decode(j.N)
		e, okE := decode(j.E)
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n)}
		exp := new(big.Int).SetBytes(e)
		// Beyond these sizes a key is weak, or each signature with it costs too much.
		if !okN || !okE || pub.N.BitLen() < 2048 || pub.N.BitLen() > 8192 || pub.N.Bit(0) == 0 || exp.BitLen() > 31 || exp.Bit(0) == 0 || exp.Int64() < 3 {
			return key{}, false
		}
		pub.E = int(exp.Int64())
		k.public, k.algs = pub, []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512"}
	case "EC":
		c, known := curves[j.Crv]
		x, okX := decode(j.X)
		y, okY := decode(j.Y)
		if !known || !okX || !okY || len(x) > c.size || len(y) > c.size {
			return key{}, false
		}
		point := make([]byte, 1+2*c.size) // some providers drop leading zeros
		point[0] = 4
		copy(point[1+c.size-len(x):], x)
		copy(point[1+2*c.size-len(y):], y)
		pub, err := ecdsa.ParseUncompressedPublicKey(c.curve, point)
		if err != nil {
			return key{}, false
		}
		k.public, k.algs = pub, []string{c.alg}
	case "OKP":
		x, ok := decode(j.X)
		if j.Crv != "Ed25519" || !ok || len(x) != ed25519.PublicKeySize {
			return key{}, false
		}
		k.public, k.algs = ed25519.PublicKey(x), []string{"EdDSA"}
		if j.Alg == "Ed25519" { // the name of RFC 9864
			j.Alg = "EdDSA"
		}
	default:
		return key{}, false
	}
	if j.Alg != "" {
		if !slices.Contains(k.algs, j.Alg) {
			return key{}, false
		}
		k.algs = []string{j.Alg}
	}
	return k, true
}

func decode(s string) ([]byte, bool) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	return b, err == nil && len(b) > 0
}
