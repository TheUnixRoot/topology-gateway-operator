package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// gatewayInfo is the public document of a gateway. Whoever answers at that URL writes it, so nothing in it is trusted.
type gatewayInfo struct {
	Issuer    string            `json:"issuer"`
	Audience  string            `json:"audience"`
	ClientID  string            `json:"client_id"`
	Endpoints map[string]string `json:"endpoints"`
}

var errNoSSO = errors.New("the gateway does not offer single sign-on")

func (a *app) gatewayInfo(ctx context.Context, gateway string) (gatewayInfo, error) {
	var g gatewayInfo
	err := a.getJSON(ctx, gateway+"/.well-known/topology-auth", &g)
	if e := (*httpError)(nil); errors.As(err, &e) && e.status == 404 {
		err = errNoSSO
	}
	return g, err
}

// provider is the part of the discovery document that the CLI uses.
type provider struct {
	Issuer         string   `json:"issuer"`
	Authorization  string   `json:"authorization_endpoint"`
	Token          string   `json:"token_endpoint"`
	Device         string   `json:"device_authorization_endpoint"`
	Scopes         []string `json:"scopes_supported"`
	PKCE           []string `json:"code_challenge_methods_supported"`
	SendsIssuerRef bool     `json:"authorization_response_iss_parameter_supported"`
}

func (a *app) discover(ctx context.Context, issuer string, insecure bool) (*provider, error) {
	u, err := checkURL("the issuer", issuer, insecure)
	if err != nil {
		return nil, err
	}
	if u.RawQuery != "" {
		return nil, errors.New("the issuer must not have a query")
	}
	var p provider
	if err := a.getJSON(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", &p); err != nil {
		return nil, fmt.Errorf("discovery of the identity provider: %w", err)
	}
	// Only the final slash may differ, which people often forget. The form of the document is the one in the tokens.
	if p.Issuer == "" || strings.TrimSuffix(p.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
		return nil, fmt.Errorf("the identity provider calls itself %q, not %q", clean(p.Issuer, 200), clean(issuer, 200))
	}
	for _, e := range []struct{ what, url string }{{"the token endpoint", p.Token}, {"the authorization endpoint", p.Authorization}, {"the device endpoint", p.Device}} {
		if e.url == "" && e.what != "the token endpoint" {
			continue // its flow says so
		}
		if _, err := checkURL(e.what, e.url, insecure); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

// defaultScopes asks for nothing that the provider says it does not know: some refuse the whole request for that.
func (p *provider) defaultScopes() string {
	scopes := []string{"openid"}
	for _, s := range []string{"profile", "email", "offline_access"} {
		if len(p.Scopes) == 0 || slices.Contains(p.Scopes, s) {
			scopes = append(scopes, s)
		}
	}
	if slices.Contains(p.Scopes, "groups") {
		scopes = append(scopes, "groups")
	}
	return strings.Join(scopes, " ")
}

// tokenAnswer is a success of the token endpoint.
type tokenAnswer struct {
	Access  string `json:"access_token"`
	ID      string `json:"id_token"`
	Refresh string `json:"refresh_token"`
}

type claims map[string]any

// decode reads the claims of a JWT without verifying it. That is the job of the gateway; here the token comes straight from the
// token endpoint over TLS, which OpenID Connect Core 3.1.3.7 accepts in place of the signature.
func decode(token string) (claims, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return nil, false
	}
	for _, r := range token {
		if r <= ' ' || r > '~' {
			return nil, false
		}
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, false
	}
	var c claims
	if json.Unmarshal(raw, &c) != nil || c == nil {
		return nil, false
	}
	return c, true
}

func (c claims) text(name string) string {
	s, _ := c[name].(string)
	return s
}

// list reads a claim that may be one string or an array of them, as aud and groups are.
func (c claims) list(name string) []string {
	switch v := c[name].(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []any:
		var out []string
		for _, x := range v {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (c claims) expiry() (time.Time, bool) {
	f, ok := c["exp"].(float64)
	if !ok || !(f > 0 && f < 1e11) {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

func (c claims) user() string {
	for _, k := range []string{"email", "preferred_username", "upn", "name", "sub"} {
		if s := c.text(k); s != "" {
			return clean(s, 200)
		}
	}
	return "unknown"
}

// remaining is how long a token can still be used. 0 for anything that is not a token with an expiry.
func (a *app) remaining(token string) time.Duration {
	if c, ok := decode(token); ok {
		if exp, ok := c.expiry(); ok {
			return max(0, exp.Sub(a.now()))
		}
	}
	return 0
}

// choose returns the token that the gateway will accept: it checks iss and aud. Many providers issue an access token for their own
// API, or an opaque one, and an ID token for the client; which of them has the audience depends on their setup.
func (a *app) choose(t tokenAnswer, issuer, audience string) (string, error) {
	var seen []string
	for _, c := range []struct{ name, token string }{{"access token", t.Access}, {"ID token", t.ID}} {
		m, ok := decode(c.token)
		switch {
		case c.token == "":
			seen = append(seen, "no "+c.name)
		case !ok:
			seen = append(seen, "an "+c.name+" that is not a JWT")
		case !slices.Contains(m.list("aud"), audience):
			seen = append(seen, fmt.Sprintf("an %s for %s", c.name, quoted(m.list("aud"))))
		case m.text("iss") != issuer:
			seen = append(seen, fmt.Sprintf("an %s of another issuer, %q", c.name, clean(m.text("iss"), 200)))
		case a.remaining(c.token) == 0:
			seen = append(seen, "an "+c.name+" that is expired by the clock of this computer")
		default:
			return c.token, nil
		}
	}
	return "", fmt.Errorf("the gateway needs a token for the audience %q, but the provider sent %s. Give the client that audience at the provider, or see --scopes and --audience-param",
		clean(audience, 200), strings.Join(seen, " and "))
}

func quoted(list []string) string {
	if len(list) == 0 {
		return "no audience"
	}
	var out []string
	for _, s := range list[:min(len(list), 5)] {
		out = append(out, fmt.Sprintf("%q", clean(s, 200)))
	}
	return strings.Join(out, ", ")
}

// checkID makes the checks of OpenID Connect on an ID token, whichever token is used later. nonce is empty for the device flow.
func checkID(token, issuer, clientID, nonce string) error {
	if token == "" {
		return nil
	}
	c, ok := decode(token)
	switch {
	case !ok:
		return errors.New("the provider sent an invalid ID token")
	case c.text("iss") != issuer:
		return fmt.Errorf("the ID token names another issuer, %q", clean(c.text("iss"), 200))
	case !slices.Contains(c.list("aud"), clientID):
		return errors.New("the ID token is not for this client")
	case nonce != "" && !equal(c.text("nonce"), nonce):
		return errors.New("the ID token does not belong to this login: wrong nonce")
	}
	return nil
}

// audienceParams asks the provider for a token with the audience of the gateway. Providers differ:
//   - "audience" is what Auth0 and Ory Hydra need, and others ignore it, as OAuth tells them to.
//   - "resource" (RFC 8707) is the standard, but Entra ID and strict servers fail on one they do not expect, so it must be asked for.
//   - An audience that is the client itself is the audience of the ID token. No parameter is needed, and Auth0 refuses it.
const (
	paramAudience = "audience"
	paramResource = "resource"
	paramBoth     = "both"
	paramNone     = "none"
)

func (s *session) addAudience(form url.Values) {
	if (s.AudienceParam == paramAudience && s.Audience != s.ClientID) || s.AudienceParam == paramBoth {
		form.Set("audience", s.Audience)
	}
	s.addResource(form)
}

// addResource is also for token requests: RFC 8707 wants resource there again.
func (s *session) addResource(form url.Values) {
	if s.AudienceParam == paramResource || s.AudienceParam == paramBoth {
		form.Set("resource", s.Audience)
	}
}
