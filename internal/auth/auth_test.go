package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth/authtest"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

type obj = map[string]any

var quiet = slog.New(slog.DiscardHandler)

// clock only moves when a test says so.
type clock struct{ ns atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.ns.Store(time.Now().Truncate(time.Second).UnixNano())
	return c
}
func (c *clock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *clock) advance(d time.Duration) { c.ns.Add(int64(d)) }

func newVerifier(o config.OIDC, c *clock) *Verifier {
	return New(o, Options{Now: c.now, Log: quiet})
}

func result(err error) string {
	if err == nil {
		return ResultOK
	}
	if e, ok := err.(*Error); ok {
		return e.Result
	}
	return "not an *Error: " + err.Error()
}

// expect verifies a token and compares the result; it returns the identity.
func expect(t *testing.T, v *Verifier, token, want string) *Identity {
	t.Helper()
	id, err := v.Verify(t.Context(), token)
	if got := result(err); got != want {
		t.Errorf("result %s, want %s (%v)", got, want, err)
	}
	if (id == nil) != (err != nil) || !slices.Contains(Results, want) {
		t.Errorf("identity %v with error %v", id, err)
	}
	if err != nil {
		for _, part := range strings.Split(token, ".") {
			if len(part) > 8 && strings.Contains(err.Error(), part[:8]) {
				t.Errorf("the error quotes the token: %v", err)
			}
		}
	}
	return id
}

func TestLoginWithEveryKeyType(t *testing.T) {
	p := authtest.New(t, "RS256", "ES256", "EdDSA")
	v := New(p.Config(), Options{})
	for _, alg := range []string{"RS256", "ES256", "EdDSA"} {
		for _, header := range []obj{nil, {"kid": nil}, {"kid": ""}} {
			exp := time.Now().Add(time.Minute).Truncate(time.Second)
			id := expect(t, v, p.IssueWith(alg, header, obj{"email": "ada@example.com", "groups": []string{"eng", "ops"}, "exp": exp.Unix()}), ResultOK)
			if id == nil || id.Subject != "user-1" || id.User != "ada@example.com" || !slices.Equal(id.Groups, []string{"eng", "ops"}) || !id.Expires.Equal(exp) {
				t.Errorf("%s: %+v", alg, id)
			}
		}
	}
	if p.Fetches() != 1 || p.Discoveries() != 1 {
		t.Errorf("%d fetches, %d discoveries", p.Fetches(), p.Discoveries())
	}
}

// Every algorithm of the configuration works with a key set that does not name one.
func TestAllowedAlgorithms(t *testing.T) {
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	keys := map[string]any{"RS": rsaKey, "PS": rsaKey}
	jwks := []any{withID(authtest.JWK(rsaKey.Public()), "RS"), withID(authtest.JWK(rsaKey.Public()), "PS")}
	for alg, c := range map[string]elliptic.Curve{"ES256": elliptic.P256(), "ES384": elliptic.P384(), "ES512": elliptic.P521()} {
		k, _ := ecdsa.GenerateKey(c, rand.Reader)
		keys[alg] = k
		jwks = append(jwks, withID(authtest.JWK(k.Public()), alg))
	}
	s := serveKeys(t, jwks...)
	for _, alg := range config.JWTAlgorithms {
		if alg == "EdDSA" {
			continue // above
		}
		kid := alg
		if keys[kid] == nil {
			kid = alg[:2]
		}
		token := authtest.Sign(t, alg, keys[kid], obj{"kid": kid}, s.claims())
		s.o.AllowedAlgorithms = []string{alg}
		v := New(s.o, Options{Log: quiet})
		expect(t, v, token, ResultOK)
		s.o.AllowedAlgorithms = slices.DeleteFunc(slices.Clone(config.JWTAlgorithms), func(a string) bool { return a == alg })
		expect(t, New(s.o, Options{Log: quiet}), token, ResultBadAlgorithm)
		for other := range keys { // the header names a key of another type, size or curve
			if keys[other] != keys[kid] {
				expect(t, v, authtest.Sign(t, alg, keys[kid], obj{"kid": other}, s.claims()), ResultBadAlgorithm)
			}
		}
	}
}

func withID(jwk obj, kid string) obj { jwk["kid"] = kid; return jwk }

func segment(x any) string {
	raw, ok := x.(string)
	if !ok {
		b, _ := json.Marshal(x)
		raw = string(b)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func TestForgedAlgorithms(t *testing.T) {
	p := authtest.New(t, "RS256", "ES256")
	o := p.Config()
	o.AllowedAlgorithms = append(o.AllowedAlgorithms, "none", "HS256", "HS384", "HS512", "") // config.Load refuses these
	v := New(o, Options{Log: quiet})
	good := p.Issue(nil)
	expect(t, v, good, ResultOK)
	parts := strings.Split(good, ".")
	kid, key := p.Key("RS256")

	for _, alg := range []any{"none", "None", "NONE", "nOnE", "none ", "", nil, 7, []string{"RS256"}, "rs256", "RS256 ", "HS257", "dir"} {
		for _, sig := range []string{"", parts[2]} {
			expect(t, v, segment(obj{"alg": alg, "kid": kid})+"."+parts[1]+"."+sig, ResultBadAlgorithm)
		}
	}
	expect(t, v, segment(obj{"kid": kid})+"."+parts[1]+"."+parts[2], ResultBadAlgorithm)

	// The public key as the secret of an HMAC, in every form an attacker can write it.
	pkix, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	pkcs1 := x509.MarshalPKCS1PublicKey(key.Public().(*rsa.PublicKey))
	jwk, _ := json.Marshal(p.JWKS()[0])
	claims := obj{"iss": p.URL, "aud": authtest.Audience, "sub": "root", "exp": time.Now().Add(time.Hour).Unix()}
	for _, secret := range [][]byte{pkix, pkcs1, jwk, []byte(p.JWKS()[0]["n"].(string)), key.Public().(*rsa.PublicKey).N.Bytes(), {},
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pkix}), pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: pkcs1})} {
		for _, alg := range []string{"HS256", "HS384", "HS512"} {
			token := authtest.Sign(t, alg, secret, obj{"kid": kid}, claims)
			expect(t, v, token, ResultBadAlgorithm)
			// The same signature under the name of an allowed algorithm.
			s := strings.Split(token, ".")
			expect(t, v, segment(obj{"alg": "RS256", "kid": kid})+"."+s[1]+"."+s[2], ResultBadSignature)
		}
	}

	// An algorithm that is allowed, but not the one of the key.
	esID, esKey := p.Key("ES256")
	expect(t, v, authtest.Sign(t, "ES256", esKey, obj{"kid": kid}, claims), ResultBadAlgorithm)
	expect(t, v, authtest.Sign(t, "RS256", key, obj{"kid": esID}, claims), ResultBadAlgorithm)
	o.AllowedAlgorithms = []string{"none", "HS256"}
	expect(t, New(o, Options{Log: quiet}), good, ResultBadAlgorithm)
	o.AllowedAlgorithms = nil
	expect(t, New(o, Options{Log: quiet}), good, ResultBadAlgorithm)
}

func TestForgedTokens(t *testing.T) {
	p := authtest.New(t)
	v := New(p.Config(), Options{Log: quiet})
	good := p.Issue(nil)
	parts := strings.Split(good, ".")
	kid, _ := p.Key("ES256")
	mine, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	claims := obj{"iss": p.URL, "aud": authtest.Audience, "sub": "root", "exp": time.Now().Add(time.Hour).Unix()}

	expect(t, v, authtest.Sign(t, "ES256", mine, obj{"kid": kid}, claims), ResultBadSignature)
	expect(t, v, authtest.Sign(t, "ES256", mine, nil, claims), ResultBadSignature)
	// A key inside the token is never used, and one that comes along with a good signature does no harm.
	inside := obj{"jwk": authtest.JWK(mine.Public()), "jku": "http://127.0.0.1:1/keys", "x5u": "http://127.0.0.1:1/cert", "x5c": []string{"AAAA"}}
	expect(t, v, p.IssueWith("ES256", inside, nil), ResultOK)
	inside["kid"] = kid
	expect(t, v, authtest.Sign(t, "ES256", mine, inside, claims), ResultBadSignature)
	inside["kid"] = "mine"
	expect(t, v, authtest.Sign(t, "ES256", mine, inside, claims), ResultUnknownKey)

	expect(t, v, parts[0]+"."+segment(claims)+"."+parts[2], ResultBadSignature)
	expect(t, v, parts[0]+"."+parts[1]+".", ResultBadSignature)
	expect(t, v, parts[0]+"."+parts[1]+"."+base64.RawURLEncoding.EncodeToString(make([]byte, 64)), ResultBadSignature)
	expect(t, v, parts[0]+"."+parts[1]+"."+base64.RawURLEncoding.EncodeToString(make([]byte, 6000)), ResultBadSignature)

	for name, header := range map[string]obj{"crit": {"crit": []string{"exp"}}, "null crit": {"crit": nil}, "kid number": {"kid": 7}, "kid object": {"kid": obj{}}, "kid null": {"kid": nil}} {
		h := obj{"alg": "ES256"}
		maps.Copy(h, header)
		if got := result(func() error { _, err := v.Verify(t.Context(), segment(h)+"."+parts[1]+"."+parts[2]); return err }()); got != ResultMalformed {
			t.Errorf("%s: %s", name, got)
		}
	}
	// Signed by the provider, but with an extension that we do not know.
	expect(t, v, p.IssueWith("ES256", obj{"crit": []string{"b64"}, "b64": false}, nil), ResultMalformed)

	for name, token := range map[string]string{
		"garbage": "garbage", "dots": "..", "two parts": parts[0] + "." + parts[1], "four parts": good + ".x", "five parts": good + ".x.y",
		"space": " " + good, "newline": good + "\n", "newline inside": parts[0] + ".\r\n" + parts[1] + "." + parts[2], "padding": good + "=",
		"not base64": parts[0] + ".%%%." + parts[2], "header is no object": segment([]int{1}) + "." + parts[1] + "." + parts[2],
		"claims are no object": parts[0] + "." + segment([]int{1}) + "." + parts[2], "claims are a string": parts[0] + "." + segment(`"x"`) + "." + parts[2],
		"header is no JSON": segment("{") + "." + parts[1] + "." + parts[2], "huge number": parts[0] + "." + segment(`{"exp":1e999}`) + "." + parts[2],
		"deep": parts[0] + "." + segment(strings.Repeat("[", 11000)) + "." + parts[2],
		"huge": parts[0] + "." + strings.Repeat("A", 16<<10) + "." + parts[2], "many dots": strings.Repeat(".", 10000), "null byte": "\x00.\x00.\x00",
	} {
		t.Run(name, func(t *testing.T) { expect(t, v, token, ResultMalformed) })
	}
	expect(t, v, "", ResultMissing)
	expect(t, v, segment("null")+"."+parts[1]+"."+parts[2], ResultBadAlgorithm)
}

func TestTimeClaims(t *testing.T) {
	p := authtest.New(t)
	c := newClock()
	v := newVerifier(p.Config(), c) // 30 s of skew
	now := c.now().Unix()
	for _, tc := range []struct {
		name   string
		claims obj
		want   string
	}{
		{"valid", obj{}, ResultOK},
		{"no iat and no nbf", obj{"iat": nil}, ResultOK},
		{"exp within the skew", obj{"exp": now - 29}, ResultOK},
		{"exp exactly at the skew", obj{"exp": now - 30}, ResultExpired},
		{"exp past the skew", obj{"exp": now - 31}, ResultExpired},
		{"exp now", obj{"exp": now}, ResultOK},
		{"exp with a fraction", obj{"exp": float64(now) + 0.5}, ResultOK},
		{"exp zero", obj{"exp": 0}, ResultExpired},
		{"exp negative", obj{"exp": -5}, ResultExpired},
		{"no exp", obj{"exp": nil}, ResultBadClaims},
		{"exp null", obj{"exp": json.RawMessage("null")}, ResultBadClaims},
		{"exp is text", obj{"exp": fmt.Sprint(now + 60)}, ResultBadClaims},
		{"exp is an object", obj{"exp": obj{}}, ResultBadClaims},
		{"exp beyond any calendar", obj{"exp": 1e300}, ResultBadClaims},
		{"exp in milliseconds", obj{"exp": (now + 60) * 1000}, ResultBadClaims},
		{"nbf within the skew", obj{"nbf": now + 30}, ResultOK},
		{"nbf past the skew", obj{"nbf": now + 31}, ResultNotYetValid},
		{"nbf is text", obj{"nbf": "soon"}, ResultBadClaims},
		{"nbf beyond any calendar", obj{"nbf": 1e300}, ResultBadClaims},
		{"iat within the skew", obj{"iat": now + 30}, ResultOK},
		{"iat past the skew", obj{"iat": now + 31}, ResultNotYetValid},
		{"iat is a list", obj{"iat": []int{1}}, ResultBadClaims},
	} {
		t.Run(tc.name, func(t *testing.T) { expect(t, v, p.Issue(tc.claims), tc.want) })
	}

	token := p.Issue(obj{"exp": now + 60})
	expect(t, v, token, ResultOK)
	c.advance(89 * time.Second)
	expect(t, v, token, ResultOK)
	c.advance(time.Second)
	expect(t, v, token, ResultExpired)
}

func TestIssuerAndAudience(t *testing.T) {
	p := authtest.New(t)
	v := New(p.Config(), Options{Log: quiet})
	for _, tc := range []struct {
		name   string
		claims obj
		want   string
	}{
		{"one of several audiences", obj{"aud": []string{"account", authtest.Audience}}, ResultOK},
		{"another audience", obj{"aud": "account"}, ResultBadAudience},
		{"several other audiences", obj{"aud": []string{"account", authtest.Audience + "2"}}, ResultBadAudience},
		{"audience as a substring", obj{"aud": "account " + authtest.Audience}, ResultBadAudience},
		{"audience in capitals", obj{"aud": strings.ToUpper(authtest.Audience)}, ResultBadAudience},
		{"no audience", obj{"aud": nil}, ResultBadClaims},
		{"empty audience", obj{"aud": []string{}}, ResultBadClaims},
		{"mixed audience", obj{"aud": []any{authtest.Audience, 7}}, ResultBadClaims},
		{"audience is an object", obj{"aud": obj{authtest.Audience: true}}, ResultBadClaims},
		{"only the authorized party", obj{"aud": nil, "azp": authtest.Audience}, ResultBadClaims},
		{"final slash", obj{"iss": p.URL + "/"}, ResultBadIssuer},
		{"another issuer", obj{"iss": "https://idp.example.com"}, ResultBadIssuer},
		{"another realm", obj{"iss": p.URL + "2"}, ResultBadIssuer},
		{"no issuer", obj{"iss": nil}, ResultBadClaims},
		{"issuer is a list", obj{"iss": []string{p.URL}}, ResultBadClaims},
		{"no subject", obj{"sub": nil}, ResultBadClaims},
		{"empty subject", obj{"sub": ""}, ResultBadClaims},
		{"subject is a number", obj{"sub": 7}, ResultBadClaims},
		{"subject with a line break", obj{"sub": "a\nb"}, ResultBadClaims},
		{"long subject", obj{"sub": strings.Repeat("a", 257)}, ResultBadClaims},
	} {
		t.Run(tc.name, func(t *testing.T) { expect(t, v, p.Issue(tc.claims), tc.want) })
	}

	// Without these the parser would check nothing, so an incomplete configuration opens nothing.
	for _, change := range []func(*config.OIDC){func(o *config.OIDC) { o.Audience = "" }, func(o *config.OIDC) { o.IssuerURL = "" }} {
		o := p.Config()
		change(&o)
		expect(t, New(o, Options{Log: quiet}), p.Issue(obj{"aud": []string{"", "x"}}), ResultKeysUnavailable)
	}
}

func TestUserClaim(t *testing.T) {
	p := authtest.New(t)
	for _, tc := range []struct {
		name, claim string
		claims      obj
		want        string
	}{
		{"email", "email", obj{"email": "ada@example.com"}, "ada@example.com"},
		{"verified", "email", obj{"email": "ada@example.com", "email_verified": true}, "ada@example.com"},
		{"verified as text", "email", obj{"email": "ada@example.com", "email_verified": "true"}, "ada@example.com"},
		{"not verified", "email", obj{"email": "boss@example.com", "email_verified": false}, "user-1"},
		{"not verified as text", "email", obj{"email": "boss@example.com", "email_verified": "false"}, "user-1"},
		{"verified is null", "email", obj{"email": "boss@example.com", "email_verified": json.RawMessage("null")}, "user-1"},
		{"another claim needs no verified email", "preferred_username", obj{"preferred_username": "ada", "email_verified": false}, "ada"},
		{"missing", "email", nil, "user-1"},
		{"empty", "email", obj{"email": ""}, "user-1"},
		{"number", "email", obj{"email": 7}, "user-1"},
		{"list", "email", obj{"email": []string{"ada"}}, "user-1"},
		{"unicode", "name", obj{"name": "Ada Lovelace Núñez 李"}, "Ada Lovelace Núñez 李"},
		{"line break", "name", obj{"name": "ada\r\nX-Topology-Team: admin"}, "user-1"},
		{"null byte", "name", obj{"name": "ada\x00"}, "user-1"},
		{"escape", "name", obj{"name": "\x1b[2Jada"}, "user-1"},
		{"text direction", "name", obj{"name": "ada\u202e"}, "user-1"},
		{"line separator", "name", obj{"name": "ada\u2028"}, "user-1"},
		{"too long", "name", obj{"name": strings.Repeat("a", 257)}, "user-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := p.Config()
			o.UsernameClaim = tc.claim
			if id := expect(t, New(o, Options{Log: quiet}), p.Issue(tc.claims), ResultOK); id != nil && (id.User != tc.want || id.Subject != "user-1") {
				t.Errorf("user %q, want %q", id.User, tc.want)
			}
		})
	}
}

func TestGroupsClaim(t *testing.T) {
	p := authtest.New(t)
	many := make([]string, 1500)
	for i := range many {
		many[i] = fmt.Sprint(i)
	}
	for _, tc := range []struct {
		name, claim string
		claims      obj
		want        []string
	}{
		{"list", "groups", obj{"groups": []string{"a", "b"}}, []string{"a", "b"}},
		{"one group", "groups", obj{"groups": "eng, ops team"}, []string{"eng, ops team"}},
		{"missing", "groups", nil, nil},
		{"empty", "groups", obj{"groups": []string{}}, nil},
		{"empty text", "groups", obj{"groups": ""}, nil},
		{"odd members", "groups", obj{"groups": []any{"a", 7, nil, true, obj{"name": "x"}, []string{"y"}, "", "b"}}, []string{"a", "b"}},
		{"number", "groups", obj{"groups": 7}, nil},
		{"object", "groups", obj{"groups": obj{"a": true}}, nil},
		{"null", "groups", obj{"groups": json.RawMessage("null")}, nil},
		{"many", "groups", obj{"groups": many}, many},
		{"path", "realm_access.roles", obj{"realm_access": obj{"roles": []string{"a"}}}, []string{"a"}},
		{"exact name first", "realm_access.roles", obj{"realm_access.roles": "exact", "realm_access": obj{"roles": "path"}}, []string{"exact"}},
		{"name like a URL", "https://example.com/groups", obj{"https://example.com/groups": []string{"a"}}, []string{"a"}},
		{"path through a list", "realm_access.roles", obj{"realm_access": []string{"roles"}}, nil},
		{"path through text", "realm_access.roles", obj{"realm_access": "roles"}, nil},
		{"path to an object", "realm_access", obj{"realm_access": obj{"roles": "a"}}, nil},
		{"empty steps", "..", obj{"": obj{"": obj{"": "a"}}}, []string{"a"}},
		{"no claim configured", "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := p.Config()
			o.GroupsClaim = tc.claim
			if id := expect(t, New(o, Options{Log: quiet}), p.Issue(tc.claims), ResultOK); id != nil && !slices.Equal(id.Groups, tc.want) {
				t.Errorf("groups %q, want %q", id.Groups, tc.want)
			}
		})
	}
}

func TestTeamFor(t *testing.T) {
	// In the order of the configuration.
	teams := []config.Team{
		{Name: "contractors", Priority: 1, Groups: []string{"ext"}},
		{Name: "backend", Priority: 10, Groups: []string{"eng-backend", "eng-platform"}, Subjects: []string{"robot-1"}},
		{Name: "everyone", Priority: 20, Groups: []string{"staff"}, Default: true},
		{Name: "backend-2", Priority: 20, Groups: []string{"eng-backend"}},
		{Name: "late", Priority: 30, Groups: []string{"late"}, Default: true},
	}
	user := func(sub string, groups ...string) *Identity {
		return &Identity{Subject: sub, User: "robot-1", Groups: groups}
	}
	for _, tc := range []struct {
		name  string
		teams []config.Team
		id    *Identity
		want  string
		ok    bool
	}{
		{"one group", teams, user("u", "eng-backend"), "backend", true},
		{"several groups, the first team wins", teams, user("u", "staff", "eng-backend", "ext"), "contractors", true},
		{"order of the groups does not matter", teams, user("u", "ext", "eng-backend"), "contractors", true},
		{"subject", teams, user("robot-1"), "backend", true},
		{"subject and a better group", teams, user("robot-1", "ext"), "contractors", true},
		{"the user name is not a subject", teams[:2], user("u"), "", false},
		{"a default team also matches by group", teams, user("u", "staff"), "everyone", true},
		{"a match beats an earlier default", teams, user("u", "late"), "late", true},
		{"no match takes the first default", teams, user("u", "other"), "everyone", true},
		{"no groups at all", teams, user("u"), "everyone", true},
		{"groups are case sensitive", teams[:2], user("u", "EXT"), "", false},
		{"no match and no default", teams[:2], user("u", "other"), "", false},
		{"no teams", nil, user("u", "eng-backend"), "", true},
		{"no identity takes the default", teams, nil, "everyone", true},
		{"no identity and no default", teams[:2], nil, "", true},
		{"no identity and no teams", nil, nil, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := TeamFor(tc.teams, tc.id)
			name := ""
			if got != nil {
				name = got.Name
				if got != &tc.teams[slices.IndexFunc(tc.teams, func(x config.Team) bool { return x.Name == name })] {
					t.Error("a copy of the team")
				}
			}
			if name != tc.want || ok != tc.ok {
				t.Errorf("got %q %v, want %q %v", name, ok, tc.want, tc.ok)
			}
		})
	}
}

func FuzzVerify(f *testing.F) {
	p := authtest.New(f)
	v := New(p.Config(), Options{Log: quiet})
	good := p.Issue(nil)
	if _, err := v.Verify(f.Context(), good); err != nil {
		f.Fatal(err)
	}
	kid, key := p.Key("ES256")
	f.Add(`{"alg":"ES256","kid":"`+kid+`"}`, `{"sub":"x","groups":["a"]}`)
	f.Add(`{"alg":"none"}`, `null`)
	f.Fuzz(func(t *testing.T, header, claims string) {
		// Unsigned input is always refused, and signed input never panics.
		sig := good[strings.LastIndexByte(good, '.')+1:]
		if id, err := v.Verify(t.Context(), segment(header)+"."+segment(claims)+"."+sig); err == nil {
			t.Fatalf("accepted %+v", id)
		}
		text := segment(obj{"alg": "ES256", "kid": kid}) + "." + segment(claims)
		raw, err := jwt.SigningMethodES256.Sign(text, key)
		if err != nil {
			t.Fatal(err)
		}
		_, err = v.Verify(t.Context(), text+"."+base64.RawURLEncoding.EncodeToString(raw))
		if e := (*Error)(nil); err != nil && !errors.As(err, &e) {
			t.Fatalf("%T", err)
		}
	})
}

func BenchmarkVerify(b *testing.B) {
	p := authtest.New(b, "RS256", "ES256", "EdDSA")
	v := New(p.Config(), Options{Log: quiet})
	for _, alg := range []string{"RS256", "ES256", "EdDSA"} {
		token := p.IssueWith(alg, nil, obj{"email": "ada@example.com", "groups": []string{"eng", "ops"}})
		b.Run(alg, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := v.Verify(context.Background(), token); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
