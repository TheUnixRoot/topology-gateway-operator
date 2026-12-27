// Package auth verifies the OIDC tokens of users and finds their team. It keeps nothing but the public keys of the provider, in
// memory: no secret per user, no session, no shared store.
package auth

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/golang-jwt/jwt/v5"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

const (
	maxTokenBytes = 16 << 10 // also bounds the claims, and so the number of groups to a few thousand
	maxNameBytes  = 256      // of a user or subject
	maxCandidates = 8        // signatures checked for one token
	maxUnixTime   = 253402300799
)

// Results of a verification, for the metric label.
const (
	ResultOK              = "ok"
	ResultMissing         = "missing"
	ResultMalformed       = "malformed"
	ResultBadAlgorithm    = "bad_algorithm"
	ResultBadSignature    = "bad_signature"
	ResultUnknownKey      = "unknown_key"
	ResultExpired         = "expired"
	ResultNotYetValid     = "not_yet_valid"
	ResultBadIssuer       = "bad_issuer"
	ResultBadAudience     = "bad_audience"
	ResultBadClaims       = "bad_claims"
	ResultKeysUnavailable = "keys_unavailable" // the only one that is not the fault of the token
)

// Results lists all of them.
var Results = []string{ResultOK, ResultMissing, ResultMalformed, ResultBadAlgorithm, ResultBadSignature, ResultUnknownKey,
	ResultExpired, ResultNotYetValid, ResultBadIssuer, ResultBadAudience, ResultBadClaims, ResultKeysUnavailable}

// Identity is what a verified token says about its bearer. It is personal data.
type Identity struct {
	Subject string // the "sub" claim
	User    string // the configured claim, or the subject; printable, at most 256 bytes
	Groups  []string
	Expires time.Time // without the clock skew
	// GroupsUnknown: the token says that the user has groups, but not which, or in a form that nobody can read.
	GroupsUnknown bool
}

// Error says why a token was refused. Message is for the client: it never quotes the token or its claims.
type Error struct {
	Result  string // one of Results
	Message string
}

func (e *Error) Error() string { return e.Message }

func refuse(result, message string) *Error { return &Error{result, message} }

// Options of a Verifier. The zero value works.
type Options struct {
	Client *http.Client     // for the provider; its timeout and redirect policy are replaced
	Now    func() time.Time // for the claims and for the cooldown of the key set
	Log    *slog.Logger
	// Previous verifier. The new one starts with its keys when both read them from the same place, so that a change of another
	// setting does not lock everybody out while the provider is away.
	Previous *Verifier
}

// Verifier checks the tokens of one provider. It is safe for concurrent use.
type Verifier struct {
	o      config.OIDC
	parser *jwt.Parser
	client *http.Client
	now    func() time.Time
	log    *slog.Logger

	every, cooldown, timeout time.Duration
	keys                     atomic.Pointer[[]key] // nil until the first key set

	mu       sync.Mutex
	flight   chan struct{} // closed when the running fetch ends
	failing  bool          // the last fetch failed
	lastTry  time.Time     // start of the last fetch
	lastMiss time.Time     // start of the last fetch caused by an unknown key
	lastGood time.Time
}

// New returns a Verifier for a configuration that config.Load accepted. It makes no call: the keys come with Run or, if that has
// not loaded them yet, with the first token.
func New(o config.OIDC, opts Options) *Verifier {
	v := &Verifier{o: o, now: opts.Now, log: opts.Log, cooldown: refreshCooldown, timeout: fetchTimeout}
	if v.now == nil {
		v.now = time.Now
	}
	if v.log == nil {
		v.log = slog.Default()
	}
	v.every = 300 * time.Second
	if n := o.JWKSRefreshSeconds; n > 0 {
		v.every = time.Duration(min(n, 86400)) * time.Second // revoked keys must not live for longer than a day
	}
	c := http.Client{}
	if opts.Client != nil {
		c = *opts.Client
	}
	c.Timeout, c.CheckRedirect = 0, checkRedirect // each fetch has a deadline
	v.client = &c
	methods := make([]string, 0, len(o.AllowedAlgorithms)) // never nil, which would allow every method
	for _, a := range o.AllowedAlgorithms {
		if slices.Contains(config.JWTAlgorithms, a) { // "none" and HS* stay out, whoever configured them
			methods = append(methods, a)
		}
	}
	v.parser = jwt.NewParser(jwt.WithValidMethods(methods), jwt.WithIssuer(o.IssuerURL), jwt.WithAudience(o.Audience),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(time.Duration(o.ClockSkewSeconds)*time.Second),
		jwt.WithTimeFunc(v.now), jwt.WithStrictDecoding())
	if p := opts.Previous; p != nil && p.o.IssuerURL == o.IssuerURL && p.o.JWKSURL == o.JWKSURL {
		p.mu.Lock()
		v.lastGood = p.lastGood
		v.keys.Store(p.keys.Load())
		p.mu.Unlock()
	}
	return v
}

// Verify returns the identity in a token. The error is always an *Error. A token with an unknown key can wait for one fetch of the
// key set; ctx only ends the waiting, never the fetch, which others may need.
func (v *Verifier) Verify(ctx context.Context, token string) (*Identity, error) {
	switch {
	case v.o.IssuerURL == "" || v.o.Audience == "": // the parser would skip these checks
		return nil, refuse(ResultKeysUnavailable, "the identity provider is not configured")
	case token == "":
		return nil, refuse(ResultMissing, "a bearer token is required")
	case len(token) > maxTokenBytes:
		return nil, refuse(ResultMalformed, "the token is too large")
	}
	var claims jwt.MapClaims
	looked := false
	parse := func() error {
		claims = jwt.MapClaims{}
		_, err := v.parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
			looked = true
			return v.candidates(ctx, t)
		})
		return err
	}
	keys := v.keys.Load()
	err := parse()
	if errors.Is(err, jwt.ErrTokenSignatureInvalid) { // some providers change a key without a new id
		if v.refresh(ctx, true); v.keys.Load() != keys {
			err = parse()
		}
	}
	var own *Error
	switch {
	case err == nil:
	case errors.As(err, &own):
		return nil, own
	case errors.Is(err, jwt.ErrTokenMalformed):
		return nil, refuse(ResultMalformed, "the token is not a valid JWT")
	case !looked:
		return nil, refuse(ResultBadAlgorithm, "the signing algorithm of the token is not allowed")
	case !errors.Is(err, jwt.ErrTokenInvalidClaims):
		return nil, refuse(ResultBadSignature, "the signature of the token is not valid")
	}
	// From here on the provider did sign the claims. Times out of range come first: their conversion depends on the CPU.
	switch {
	case !saneTimes(claims):
		return nil, refuse(ResultBadClaims, "a time claim of the token is not valid")
	case errors.Is(err, jwt.ErrTokenInvalidIssuer):
		return nil, refuse(ResultBadIssuer, "the token comes from another issuer")
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return nil, refuse(ResultBadAudience, "the token is for another audience")
	case errors.Is(err, jwt.ErrTokenExpired):
		return nil, refuse(ResultExpired, "the token has expired")
	case errors.Is(err, jwt.ErrTokenNotValidYet), errors.Is(err, jwt.ErrTokenUsedBeforeIssued):
		return nil, refuse(ResultNotYetValid, "the token is not valid yet")
	case err != nil:
		return nil, refuse(ResultBadClaims, "the token lacks a required claim, or one has the wrong type")
	}
	sub, _ := claims["sub"].(string)
	if !usableName(sub) {
		return nil, refuse(ResultBadClaims, "the token has no usable subject")
	}
	exp, _ := claims.GetExpirationTime()
	member, unreadable := groups(claims, v.o.GroupsClaim)
	return &Identity{Subject: sub, User: user(claims, v.o.UsernameClaim, sub), Groups: member, Expires: exp.Time,
		GroupsUnknown: unreadable || groupsElsewhere(claims, v.o.GroupsClaim)}, nil
}

// candidates returns the keys that may have signed the token. It only trusts what the key set says about a key: a key or an address
// inside the token (jwk, jku, x5c, x5u) is never read.
func (v *Verifier) candidates(ctx context.Context, t *jwt.Token) (any, error) {
	if _, ok := t.Header["crit"]; ok { // extensions we would have to understand, and there is none we do
		return nil, refuse(ResultMalformed, "the token uses an unsupported critical header")
	}
	kid := ""
	if x, ok := t.Header["kid"]; ok {
		if kid, ok = x.(string); !ok {
			return nil, refuse(ResultMalformed, "the key id of the token is not a string")
		}
	}
	alg := t.Method.Alg()
	found, known := v.find(kid, alg)
	if len(found) == 0 {
		v.refresh(ctx, true)
		found, known = v.find(kid, alg)
	}
	switch {
	case len(found) > 0:
		return jwt.VerificationKeySet{Keys: found}, nil
	case len(v.loaded()) == 0:
		return nil, refuse(ResultKeysUnavailable, "the keys of the identity provider are not available")
	case known:
		return nil, refuse(ResultBadAlgorithm, "the signing algorithm of the token does not match its key")
	}
	return nil, refuse(ResultUnknownKey, "the token was signed with an unknown key")
}

// find returns the keys with that id, or all without one, that fit the algorithm. known: the id exists, whatever its algorithm.
func (v *Verifier) find(kid, alg string) (found []jwt.VerificationKey, known bool) {
	for _, k := range v.loaded() {
		if kid != "" && k.id != kid {
			continue
		}
		known = known || kid != ""
		if slices.Contains(k.algs, alg) && len(found) < maxCandidates {
			found = append(found, k.public)
		}
	}
	return found, known
}

func saneTimes(c jwt.MapClaims) bool {
	for _, name := range []string{"exp", "nbf", "iat"} {
		if f, ok := c[name].(float64); ok && math.Abs(f) > maxUnixTime {
			return false
		}
	}
	return true
}

// user falls back to the subject when the claim is no usable name, or an email address that the provider did not verify.
func user(c jwt.MapClaims, claim, sub string) string {
	name, _ := c[claim].(string)
	if !usableName(name) {
		return sub
	}
	if verified, ok := c["email_verified"]; ok && claim == "email" && verified != true && verified != "true" { // some providers send a string
		return sub
	}
	return name
}

// usableName refuses what could forge a log line or a header, or hide in a dashboard. Cleaning it instead would let two users share a name.
func usableName(s string) bool {
	return s != "" && len(s) <= maxNameBytes && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

// groups reads the claim with that exact name or, failing that, follows it as a path, like realm_access.roles. A string is one
// group, even with spaces or commas. The number of groups is bounded by the size of the token; none is dropped, because the team
// of the user could then be the wrong one. For the same reason unreadable reports a claim with anything else in it, such as an object:
// that is not the same as no groups.
func groups(c jwt.MapClaims, claim string) (out []string, unreadable bool) {
	x, ok := c[claim]
	if !ok {
		x = map[string]any(c)
		for name := range strings.SplitSeq(claim, ".") {
			m, ok := x.(map[string]any)
			if !ok && x != nil {
				return nil, true
			}
			x = m[name]
		}
	}
	switch x := x.(type) {
	case nil:
	case string:
		out = []string{x}
	case []any:
		for _, g := range x {
			s, ok := g.(string)
			unreadable = unreadable || !ok && g != nil
			out = append(out, s)
		}
	default:
		unreadable = true
	}
	return slices.DeleteFunc(out, func(s string) bool { return s == "" }), unreadable
}

// groupsElsewhere reports a token that only refers to its groups: a distributed claim (OpenID Connect Core 5.6.2), which Entra ID uses
// for users of many groups. Read as "no groups", it would lift the restrictions of their team, and nobody would notice.
func groupsElsewhere(c jwt.MapClaims, claim string) bool {
	if names, ok := c["_claim_names"].(map[string]any); ok {
		first, _, _ := strings.Cut(claim, ".")
		if names[claim] != nil || names[first] != nil {
			return true
		}
	}
	has := c["hasgroups"]
	return claim == "groups" && c[claim] == nil && (has == true || has == "true")
}

// TeamFor returns the team of a caller; teams are in the order of the configuration, by priority and name. An identity takes the
// first team with one of its groups or its subject, else the first default team; ok is false when there are teams, but none for it.
// A caller without an identity (an API key, or an open gateway) can only take a default team, and is fine without one. An identity whose
// groups are unknown gets no further than the first team that has groups: nobody can tell whether it is a member.
func TeamFor(teams []config.Team, id *Identity) (team *config.Team, ok bool) {
	if len(teams) == 0 {
		return nil, true
	}
	if id != nil {
		member := make(map[string]bool, len(id.Groups))
		for _, g := range id.Groups {
			member[g] = true
		}
		for i := range teams {
			t := &teams[i]
			if slices.Contains(t.Subjects, id.Subject) || slices.ContainsFunc(t.Groups, func(g string) bool { return member[g] }) {
				return t, true
			}
			if id.GroupsUnknown && len(t.Groups) > 0 {
				return nil, false
			}
		}
	}
	for i := range teams {
		if teams[i].Default {
			return &teams[i], true
		}
	}
	return nil, id == nil
}
