package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

// freshFor is what a printed token is still good for, unless the provider issues shorter ones. The profiles of configure make the
// agents ask again before that.
const freshFor = 60 * time.Second

func (a *app) token(ctx context.Context, args []string) error {
	fs := a.flags("token")
	gateway := fs.String("gateway", "", "URL of the gateway")
	if err := parse(fs, args); err != nil {
		return err
	}
	st, err := a.store()
	if err != nil {
		return err
	}
	all, err := loadForUse(st)
	if err != nil {
		return err
	}
	name, err := all.pick(*gateway)
	if err != nil {
		return err
	}
	token, err := a.validToken(ctx, st, name, all.Gateways[name])
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.stdout, token)
	return err
}

func loadForUse(st *store) (*sessions, error) {
	all, err := st.load()
	if errors.Is(err, errCorrupt) {
		return nil, fmt.Errorf("%w (%w): run 'topology login --gateway <url>'", errLogin, err)
	}
	return all, err
}

func needLogin(gateway, why string) error {
	return fmt.Errorf("%w for %s, %s: run 'topology login --gateway %s'", errLogin, gateway, why, gateway)
}

func (a *app) validToken(ctx context.Context, st *store, gateway string, s *session) (string, error) {
	if s == nil {
		return "", needLogin(gateway, "there is no session")
	}
	if a.remaining(s.Token) >= freshFor {
		return s.Token, nil
	}
	if s.RefreshToken == "" {
		if a.remaining(s.Token) > 0 {
			return s.Token, nil
		}
		return "", needLogin(gateway, "the token expired and there is no refresh token")
	}
	unlock, err := st.lock(ctx)
	if err != nil {
		return a.lastResort(s, err)
	}
	defer unlock()
	// Another process may have done the work while this one waited. Its refresh token replaced the one read above.
	all, err := loadForUse(st)
	if err != nil {
		return "", err
	}
	before := s.Token
	if s = all.Gateways[gateway]; s == nil {
		return "", needLogin(gateway, "there is no session")
	}
	if left := a.remaining(s.Token); left >= freshFor || (s.Token != before && left > 0) {
		return s.Token, nil
	}
	old := s.RefreshToken
	if err := a.refresh(ctx, s); err != nil {
		if s.RefreshToken != old { // the old one no longer works
			err = errors.Join(err, st.save(all))
		}
		if e := (*httpError)(nil); errors.As(err, &e) && e.oauth == "invalid_grant" {
			err = needLogin(gateway, "the provider ended the session")
		}
		return a.lastResort(s, err)
	}
	if err := st.save(all); err != nil { // the token is good all the same
		a.say("warning: the session could not be saved, the next refresh may fail: %v", err)
	}
	return s.Token, nil
}

// lastResort uses the old token while it lasts, so that a provider that is away for a moment stops nobody.
func (a *app) lastResort(s *session, err error) (string, error) {
	if left := a.remaining(s.Token); left > 0 {
		a.say("warning: %v. The current token is valid for %s more", err, left.Round(time.Second))
		return s.Token, nil
	}
	return "", err
}

func (a *app) refresh(ctx context.Context, s *session) error {
	if _, err := checkURL("the token endpoint", s.TokenEndpoint, s.InsecureHTTP); err != nil {
		return err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.RefreshToken}, "client_id": {s.ClientID}}
	s.addResource(form)
	var t tokenAnswer
	// Not cancelled with the command: the provider may already have replaced the refresh token, and the new one would be lost.
	if err := a.postForm(context.WithoutCancel(ctx), s.TokenEndpoint, form, &t); err != nil {
		return err
	}
	s.RefreshToken = cmp.Or(t.Refresh, s.RefreshToken) // no new one means that the old one stays valid
	if err := checkID(t.ID, s.Issuer, s.ClientID, ""); err != nil {
		return err
	}
	token, err := a.choose(t, s.Issuer, s.Audience)
	if err != nil {
		return err
	}
	s.Token = token
	return nil
}

func (a *app) whoami(ctx context.Context, args []string) error {
	fs := a.flags("whoami")
	gateway := fs.String("gateway", "", "URL of the gateway")
	if err := parse(fs, args); err != nil {
		return err
	}
	st, err := a.store()
	if err != nil {
		return err
	}
	all, err := loadForUse(st)
	if err != nil {
		return err
	}
	name, err := all.pick(*gateway)
	if err != nil {
		return err
	}
	s := all.Gateways[name]
	if s == nil {
		return needLogin(name, "there is no session")
	}
	c, ok := decode(s.Token)
	if !ok {
		return needLogin(name, "the saved token is not readable")
	}
	groups := "none in the claim \"groups\""
	if g := c.list("groups"); len(g) > 0 {
		groups = clean(strings.Join(g, ", "), 2000)
	}
	expires := "unknown"
	if exp, ok := c.expiry(); ok {
		if left := exp.Sub(a.now()); left > 0 {
			expires = fmt.Sprintf("%s, in %s", exp.Local().Format(time.RFC3339), left.Round(time.Second))
		} else {
			expires = exp.Local().Format(time.RFC3339) + ", in the past"
		}
		if s.RefreshToken != "" {
			expires += " (refreshed when needed)"
		}
	}
	endpoints := ""
	if info, err := a.gatewayInfo(ctx, name); err != nil {
		endpoints = "unknown: " + clean(err.Error(), 1000)
	} else {
		for _, k := range slices.Sorted(maps.Keys(info.Endpoints)) {
			endpoints += fmt.Sprintf("\n  %-10s %s", clean(k, 40), clean(info.Endpoints[k], 200))
		}
	}
	_, err = fmt.Fprintf(a.stdout, "User:      %s\nGroups:    %s\nExpires:   %s\nIssuer:    %s\nAudience:  %s\nGateway:   %s\nEndpoints: %s\n\nRead from the local token. Its signature was not verified: only the gateway does that.\n",
		c.user(), groups, expires, clean(s.Issuer, 200), clean(s.Audience, 200), clean(name, 200), cmp.Or(endpoints, "none"))
	return err
}

func (a *app) logout(ctx context.Context, args []string) error {
	fs := a.flags("logout")
	gateway := fs.String("gateway", "", "URL of the gateway")
	if err := parse(fs, args); err != nil {
		return err
	}
	st, err := a.store()
	if err != nil {
		return err
	}
	var name string
	var pickErr error
	if err := st.update(ctx, func(all *sessions) {
		if name, pickErr = all.pick(*gateway); pickErr != nil {
			return
		}
		if all.Gateways[name] == nil { // a typo must not look like a success: the refresh token of the real one is still here
			pickErr = fmt.Errorf("there is no session for %s", name)
			if len(all.Gateways) > 0 {
				pickErr = fmt.Errorf("%w. There are sessions for %s", pickErr, strings.Join(slices.Sorted(maps.Keys(all.Gateways)), ", "))
			}
			return
		}
		if delete(all.Gateways, name); all.Last == name {
			all.Last = ""
		}
	}); err != nil || pickErr != nil {
		return cmp.Or(pickErr, err)
	}
	a.say("Forgot the session of %s. The provider still has yours; end it there if this computer is not safe.", name)
	return nil
}
