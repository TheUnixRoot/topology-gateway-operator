package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const defaultClientID = "topology-cli"

type loginFlags struct {
	gateway, issuer, clientID, audience, audienceParam, scopes string
	device, noBrowser, insecure                                bool
	port                                                       int
	timeout                                                    time.Duration
}

func (a *app) login(ctx context.Context, args []string) error {
	var f loginFlags
	fs := a.flags("login")
	fs.StringVar(&f.gateway, "gateway", "", "URL of the gateway (or TOPOLOGY_GATEWAY)")
	fs.StringVar(&f.issuer, "issuer", "", "issuer of the identity provider, instead of the one the gateway names")
	fs.StringVar(&f.clientID, "client-id", "", "public OAuth client (default \""+defaultClientID+"\")")
	fs.StringVar(&f.audience, "audience", "", "audience of the token, instead of the one the gateway names")
	fs.StringVar(&f.audienceParam, "audience-param", paramAudience, "how to ask the provider for the audience: audience, resource (RFC 8707), both or none")
	fs.StringVar(&f.scopes, "scopes", "", "scopes, separated by spaces or commas (default: openid profile email offline_access, as far as the provider knows them)")
	fs.BoolVar(&f.device, "device-flow", false, "sign in with a code on another device, for SSH and servers")
	fs.BoolVar(&f.noBrowser, "no-browser", false, "only print the URL")
	fs.IntVar(&f.port, "callback-port", 0, "port of the local callback, for providers that only accept a fixed one (default: any free port)")
	fs.DurationVar(&f.timeout, "timeout", 3*time.Minute, "how long to wait for the browser")
	fs.BoolVar(&f.insecure, "insecure-http", false, "accept http for hosts other than this computer. Tokens can then be read on the network")
	if err := parse(fs, args); err != nil {
		return err
	}
	if f.gateway = cmp.Or(f.gateway, os.Getenv("TOPOLOGY_GATEWAY")); f.gateway == "" {
		return usageError(fs, "--gateway is required")
	}
	if !slices.Contains([]string{paramAudience, paramResource, paramBoth, paramNone}, f.audienceParam) {
		return usageError(fs, "--audience-param must be audience, resource, both or none")
	}
	if f.timeout <= 0 || f.port < 0 || f.port > 65535 {
		return usageError(fs, "--timeout or --callback-port is out of range")
	}
	gateway, err := gatewayURL(f.gateway, f.insecure)
	if err != nil {
		return err
	}
	st, err := a.store() // before anybody signs in for nothing
	if err != nil {
		return err
	}
	info, err := a.gatewayInfo(ctx, gateway)
	if err != nil && (f.issuer == "" || f.audience == "") {
		return fmt.Errorf("%w. --issuer and --audience replace what the gateway says", err)
	}
	s := &session{Issuer: strings.TrimSpace(cmp.Or(f.issuer, info.Issuer)), Audience: cmp.Or(f.audience, info.Audience), ClientID: cmp.Or(f.clientID, info.ClientID, defaultClientID),
		AudienceParam: f.audienceParam, InsecureHTTP: f.insecure}
	if s.Issuer == "" || s.Audience == "" {
		return errors.New("the gateway names no issuer or no audience: use --issuer and --audience")
	}
	p, err := a.discover(ctx, s.Issuer, f.insecure)
	if err != nil {
		return err
	}
	s.Issuer, s.TokenEndpoint = p.Issuer, p.Token
	scopes := strings.Join(strings.FieldsFunc(f.scopes, func(r rune) bool { return r == ' ' || r == ',' }), " ")
	scopes = cmp.Or(scopes, p.defaultScopes())

	// The gateway chose the provider and the audience. The user is the one who can tell whether they are right.
	iss, _ := url.Parse(s.Issuer)
	a.say("Gateway:   %s\nSign-in:   %s (%s)\nAudience:  %s", gateway, clean(iss.Host, 200), clean(s.Issuer, 200), clean(s.Audience, 200))

	flow, nonce := a.browserFlow, rand.Text()
	if f.device {
		flow, nonce = a.deviceFlow, "" // a device request has no nonce
	}
	t, err := flow(ctx, p, s, f, scopes, nonce)
	if err != nil {
		return err
	}
	if err := checkID(t.ID, s.Issuer, s.ClientID, nonce); err != nil {
		return err
	}
	if s.Token, err = a.choose(t, s.Issuer, s.Audience); err != nil {
		return err
	}
	s.RefreshToken = t.Refresh
	// Not cancelled with the command: a login that succeeded should be kept.
	if err := st.update(context.WithoutCancel(ctx), func(all *sessions) { all.Gateways[gateway], all.Last = s, gateway }); err != nil {
		return err
	}
	c, _ := decode(s.Token)
	a.say("Signed in as %s. The token is valid for %s.", c.user(), a.remaining(s.Token).Round(time.Second))
	if s.RefreshToken == "" {
		a.say("The provider sent no refresh token, so you must log in again after that. The scope offline_access usually asks for one.")
	}
	return nil
}

func usageError(fs *flag.FlagSet, msg string) error {
	fmt.Fprintln(fs.Output(), msg)
	return errFlags
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

type callback struct {
	code string
	err  error
}

// browserFlow is the authorization code flow with PKCE and a callback on the loopback interface (RFC 8252).
func (a *app) browserFlow(ctx context.Context, p *provider, s *session, f loginFlags, scopes, nonce string) (tokenAnswer, error) {
	var t tokenAnswer
	if p.Authorization == "" {
		return t, errors.New("the provider has no authorization endpoint: try --device-flow")
	}
	if len(p.PKCE) > 0 && !slices.Contains(p.PKCE, "S256") {
		return t, errors.New("the provider does not support PKCE with S256")
	}
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(f.port)))
	if err != nil {
		return t, fmt.Errorf("cannot open the local callback: %w", err)
	}
	redirect := "http://" + l.Addr().String() + "/callback"
	state, verifier := rand.Text()+rand.Text(), rand.Text()+rand.Text()
	sum := sha256.Sum256([]byte(verifier))

	u, _ := url.Parse(p.Authorization) // discover checked it
	q := u.Query()
	for k, v := range map[string]string{"response_type": "code", "client_id": s.ClientID, "redirect_uri": redirect, "scope": scopes, "state": state, "nonce": nonce,
		"code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "code_challenge_method": "S256"} {
		q.Set(k, v)
	}
	s.addAudience(q)
	u.RawQuery = q.Encode()

	done := make(chan callback, 1)
	srv := &http.Server{Handler: callbackHandler(l.Addr().String(), state, p, done), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 64 << 10}
	go func() { _ = srv.Serve(l) }()
	defer func() {
		grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second) // the browser gets its answer
		defer cancel()
		if srv.Shutdown(grace) != nil {
			srv.Close()
		}
	}()

	if f.noBrowser {
		a.say("\nOpen this URL in a browser on this computer:\n\n  %s\n", u)
	} else {
		a.say("\nOpening the browser. If nothing happens, open this URL:\n\n  %s\n", u)
		if err := a.browse(u.String()); err != nil {
			a.say("No browser could be started. Without one on this computer, use --device-flow.")
		}
	}
	timer := time.NewTimer(f.timeout)
	defer timer.Stop()
	var cb callback
	select {
	case cb = <-done:
	case <-timer.C:
		return t, fmt.Errorf("nobody signed in within %s", f.timeout)
	case <-ctx.Done():
		return t, errors.New("cancelled")
	}
	if cb.err != nil {
		return t, cb.err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {cb.code}, "redirect_uri": {redirect}, "client_id": {s.ClientID}, "code_verifier": {verifier}}
	s.addResource(form)
	return t, a.postForm(ctx, p.Token, form, &t)
}

// callbackHandler takes one answer of the provider, right or wrong. Its page is plain text and repeats nothing of the request.
func callbackHandler(host, state string, p *provider, done chan<- callback) http.Handler {
	var used atomic.Bool
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'")
		h.Set("Connection", "close")
		answer := func(status int, text string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, text+"\n")
		}
		switch {
		case r.URL.Path != "/callback" || r.Host != host:
			answer(http.StatusNotFound, "Not found.")
		case r.Method != http.MethodGet:
			answer(http.StatusMethodNotAllowed, "Method not allowed.")
		case used.Swap(true):
			answer(http.StatusGone, "This login has already ended.")
		default:
			code, err := readCallback(r.URL.RawQuery, state, p)
			done <- callback{code, err}
			if err != nil {
				answer(http.StatusBadRequest, "The login failed. The terminal shows why.")
				return
			}
			answer(http.StatusOK, "Signed in. You can close this window and go back to the terminal.")
		}
	})
}

func readCallback(rawQuery, state string, p *provider) (code string, err error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errors.New("the callback is malformed")
	}
	for _, k := range []string{"state", "code", "iss", "error"} {
		if len(q[k]) > 1 {
			return "", errors.New("the callback is malformed")
		}
	}
	if !equal(q.Get("state"), state) {
		return "", errors.New("the callback does not belong to this login: wrong state. Start again")
	}
	// RFC 9207: the code must come from the provider that was asked, not from another one that mixed itself in.
	if iss := q.Get("iss"); (q.Has("iss") || p.SendsIssuerRef) && iss != p.Issuer {
		return "", fmt.Errorf("the callback comes from another issuer, %q", clean(iss, 200))
	}
	if e := q.Get("error"); e != "" {
		msg := "the provider refused the login: " + clean(withhold(e, nil), 60)
		if d := clean(withhold(q.Get("error_description"), nil), 300); d != "" {
			msg += ": " + d
		}
		if e != "access_denied" {
			msg += ". If it does not know the audience, try --audience-param none"
		}
		return "", errors.New(msg)
	}
	if q.Get("code") == "" {
		return "", errors.New("the callback has no code")
	}
	return q.Get("code"), nil
}

// deviceFlow is the device authorization grant (RFC 8628).
func (a *app) deviceFlow(ctx context.Context, p *provider, s *session, _ loginFlags, scopes, _ string) (tokenAnswer, error) {
	var t tokenAnswer
	if p.Device == "" {
		return t, errors.New("the provider does not offer the device flow")
	}
	var d struct {
		DeviceCode string  `json:"device_code"`
		UserCode   string  `json:"user_code"`
		URI        string  `json:"verification_uri"`
		OldURI     string  `json:"verification_url"` // of providers older than the RFC
		Complete   string  `json:"verification_uri_complete"`
		ExpiresIn  float64 `json:"expires_in"`
		Interval   float64 `json:"interval"`
	}
	form := url.Values{"client_id": {s.ClientID}, "scope": {scopes}}
	s.addAudience(form)
	if err := a.postForm(ctx, p.Device, form, &d); err != nil {
		return t, err
	}
	d.URI = cmp.Or(d.URI, d.OldURI)
	if d.DeviceCode == "" || d.UserCode == "" {
		return t, errors.New("the provider sent no device code")
	}
	if _, err := checkURL("the page of the device flow", d.URI, s.InsecureHTTP); err != nil {
		return t, err
	}
	a.say("\nOpen %s on any device and enter the code %s", clean(d.URI, 500), clean(d.UserCode, 50))
	if _, err := checkURL("", d.Complete, s.InsecureHTTP); err == nil {
		a.say("or open %s", clean(d.Complete, 500))
	}
	a.say("Only enter a code that you see here, in your own terminal.\n")

	const step = 5 * time.Second
	wait := step
	if d.Interval >= 1 {
		wait = time.Duration(min(d.Interval, 600)) * time.Second
	}
	if d.ExpiresIn <= 0 {
		d.ExpiresIn = 600
	}
	end := a.now().Add(time.Duration(min(d.ExpiresIn, 1800)) * time.Second)
	form = url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {d.DeviceCode}, "client_id": {s.ClientID}}
	s.addResource(form)
	for {
		if a.now().Add(wait).After(end) {
			return t, errors.New("the code expired before anybody signed in")
		}
		if a.sleep(ctx, wait) != nil {
			return t, errors.New("cancelled")
		}
		err := a.postForm(ctx, p.Token, form, &t)
		if err == nil {
			return t, nil
		}
		e := (*httpError)(nil)
		if !errors.As(err, &e) {
			if ctx.Err() != nil {
				return t, errors.New("cancelled")
			}
			a.say("%v, trying again", err)
			wait += step
			continue
		}
		switch {
		case e.oauth == "authorization_pending":
		case e.oauth == "slow_down", e.oauth == "" && (e.status >= 500 || e.status == http.StatusTooManyRequests):
			wait += step
		case e.oauth == "expired_token":
			return t, errors.New("the code expired before anybody signed in")
		case e.oauth == "access_denied":
			return t, errors.New("the login was denied")
		default:
			return t, err
		}
	}
}
