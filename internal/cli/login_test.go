package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoginWithBrowser(t *testing.T) {
	home(t)
	p := newIDP(t)
	var opened *url.URL
	var page string
	r := p.command(t.Context(), func(a *app) {
		a.browse = func(u string) error {
			opened, _ = url.Parse(u)
			_, page = p.visit(u)
			return nil
		}
	}, "login", "--gateway", p.gateway.URL+"/v1/")
	if r.code != 0 || r.out != "" {
		t.Fatalf("%+v", r)
	}
	host, _ := url.Parse(p.issuer())
	has(t, r.errOut, "Sign-in:   "+host.Host, "Audience:  "+audience, "Signed in as jane.doe@example.com", "http")
	if strings.Index(r.errOut, "Sign-in:") > strings.Index(r.errOut, "Opening the browser") {
		t.Error("the issuer must be shown before the browser opens")
	}
	has(t, page, "close this window")
	if q := opened.Query(); q.Get("audience") != audience || q.Has("resource") || q.Get("scope") != "openid profile email offline_access groups" {
		t.Errorf("authorization request %v", q)
	}
	s := readSessions(t)
	if g := s.Gateways[p.gateway.URL]; s.Last != p.gateway.URL || g == nil || g.RefreshToken == "" || !slices.Contains(tokenAud(t, g.Token), audience) {
		t.Errorf("wrong session for %s", s.Last)
	}
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{sessionFile(): 0o600, filepath.Dir(sessionFile()): 0o700} {
			if i, err := os.Stat(path); err != nil || i.Mode().Perm() != want {
				t.Errorf("%s: %v %v", path, i.Mode(), err)
			}
		}
	}

	if r := p.run("token"); r.code != 0 || r.out != s.Gateways[s.Last].Token+"\n" || r.errOut != "" {
		t.Errorf("token: %d %q", r.code, r.errOut)
	}
	r = p.run("whoami")
	has(t, r.out, "jane.doe@example.com", "eng-backend, ml", "refreshed when needed", p.issuer(), "messages   /v1/messages", "not verified")
	if r := p.run("logout"); r.code != 0 {
		t.Errorf("logout: %+v", r)
	}
	if r := p.run("token"); r.code != exitLogin || r.out != "" {
		t.Errorf("token after logout: %+v", r)
	}
}

func TestLoginIsRefused(t *testing.T) {
	long := strings.Repeat("x", 100)
	for name, tc := range map[string]struct {
		change func(*idp)
		args   []string
		want   string
	}{
		"wrong state":     {func(p *idp) { p.callback = func(q url.Values) { q.Set("state", "guess") } }, nil, "wrong state"},
		"no state":        {func(p *idp) { p.callback = func(q url.Values) { q.Del("state") } }, nil, "wrong state"},
		"two codes":       {func(p *idp) { p.callback = func(q url.Values) { q.Add("code", "x") } }, nil, "malformed"},
		"no code":         {func(p *idp) { p.callback = func(q url.Values) { q.Del("code") } }, nil, "has no code"},
		"mixed-up issuer": {func(p *idp) { p.callback = func(q url.Values) { q.Set("iss", "https://evil.example.com") } }, nil, `another issuer, "https://evil.example.com"`},
		"empty issuer":    {func(p *idp) { p.callback = func(q url.Values) { q.Set("iss", "") } }, nil, "another issuer"},
		"issuer promised": {func(p *idp) {
			p.discovery["authorization_response_iss_parameter_supported"] = true
			p.callback = func(q url.Values) { q.Del("iss") }
		}, nil, "another issuer"},
		"error of the provider": {func(p *idp) { p.callback = errorBack("access_denied", "<script>no</script>\x1b[2J "+long) }, nil, "access_denied: <script>no</script> [2J [withheld]"},
		"unknown audience":      {func(p *idp) { p.callback = errorBack("invalid_request", "") }, nil, "--audience-param none"},
		"wrong verifier":        {func(p *idp) { p.breakPKCE() }, nil, "invalid_grant: <b>bad</b> [31m [withheld]"},
		"wrong nonce":           {func(p *idp) { p.idClaims = map[string]any{"nonce": "other"} }, nil, "wrong nonce"},
		"no nonce":              {func(p *idp) { p.idClaims = map[string]any{"nonce": nil} }, nil, "wrong nonce"},
		"foreign client":        {func(p *idp) { p.idAud = "other" }, nil, "not for this client"},
		"foreign ID token":      {func(p *idp) { p.idClaims = map[string]any{"iss": "https://x.example.com"} }, nil, "names another issuer"},
		"no usable audience":    {func(p *idp) { p.accessAud = []any{"account", 5} }, nil, `the provider sent an access token for "account" and an ID token for "topology-cli"`},
		"opaque access token":   {func(p *idp) { p.opaqueAccess = true }, nil, "an access token that is not a JWT"},
		"expired":               {func(p *idp) { p.lifetime = -time.Minute }, nil, "expired by the clock of this computer"},
		"no PKCE":               {func(p *idp) { p.discovery["code_challenge_methods_supported"] = []string{"plain"} }, nil, "does not support PKCE"},
		"other issuer":          {func(p *idp) { p.discovery["issuer"] = "https://idp.example.com" }, nil, "calls itself"},
		"plain token endpoint":  {func(p *idp) { p.discovery["token_endpoint"] = "http://idp.example.com/token" }, nil, "the token endpoint uses http"},
		"plain authorization":   {func(p *idp) { p.discovery["authorization_endpoint"] = "http://idp.example.com/a" }, nil, "the authorization endpoint uses http"},
		"javascript":            {func(p *idp) { p.discovery["authorization_endpoint"] = "javascript://x/%0aalert(1)" }, nil, "must be an https URL"},
		"no authorization":      {func(p *idp) { p.discovery["authorization_endpoint"] = nil }, nil, "try --device-flow"},
		"no token endpoint":     {func(p *idp) { p.discovery["token_endpoint"] = nil }, nil, "the token endpoint is not a URL"},
		"no device endpoint":    {func(p *idp) { p.discovery["device_authorization_endpoint"] = nil }, []string{"--device-flow"}, "does not offer the device flow"},
		"wrong types":           {func(p *idp) { p.discovery["issuer"] = 5 }, nil, "expected JSON"},
		"plain issuer":          {func(p *idp) { p.info["issuer"] = "http://idp.example.com" }, nil, "tokens would travel in the clear"},
		"issuer with login":     {func(p *idp) { p.info["issuer"] = "https://a:b@idp.example.com" }, nil, "must not contain credentials"},
		"issuer with a query":   {func(p *idp) { p.info["issuer"] = p.issuer() + "?x=1" }, nil, "must not have a query"},
		"no issuer":             {func(p *idp) { p.info["issuer"] = nil }, nil, "use --issuer and --audience"},
		"gateway wrong types":   {func(p *idp) { p.info["endpoints"] = []int{1} }, nil, "expected JSON"},
		"plain gateway":         {func(p *idp) {}, []string{"--gateway", "http://gateway.example.com"}, "the gateway uses http"},
		"gateway with a query":  {func(p *idp) {}, []string{"--gateway", "https://gateway.example.com/?a=b"}, "must not have a query"},
		"unreachable":           {func(p *idp) { p.gateway.Close() }, nil, "cannot reach"},
	} {
		t.Run(name, func(t *testing.T) {
			home(t)
			p := newIDP(t)
			tc.change(p)
			r := p.run(append([]string{"login", "--gateway", p.gateway.URL}, tc.args...)...)
			if r.code != exitError || r.out != "" {
				t.Errorf("exit code %d, stdout %q", r.code, r.out)
			}
			has(t, r.errOut, tc.want)
			if strings.ContainsAny(r.errOut, "\x1b") || strings.Contains(r.errOut, long) {
				t.Errorf("raw text of the provider: %q", r.errOut)
			}
			if _, err := os.Stat(sessionFile()); err == nil {
				t.Error("a failed login left a session")
			}
		})
	}
}

func errorBack(code, text string) func(url.Values) {
	return func(q url.Values) {
		q.Del("code")
		q.Set("error", code)
		q.Set("error_description", text)
	}
}

// breakPKCE remembers another challenge than the one that was sent.
func (p *idp) breakPKCE() {
	p.callback = func(q url.Values) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.codes[q.Get("code")].Set("code_challenge", "other")
	}
}

func TestLoginVariants(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*idp)
		args   func(*idp) []string
		check  func(t *testing.T, p *idp, sent url.Values, s *session)
	}{
		"ID token when the access token has another audience": {
			change: func(p *idp) { p.accessAud, p.idAud = "graph", []any{defaultClientID, audience} },
			check: func(t *testing.T, p *idp, _ url.Values, s *session) {
				if got := tokenAud(t, s.Token); len(got) != 2 {
					t.Errorf("audiences %v", got)
				}
			},
		},
		"the gateway is the client itself": {
			change: func(p *idp) { p.info["audience"], p.accessAud = defaultClientID, "graph" },
			check: func(t *testing.T, p *idp, sent url.Values, s *session) {
				if sent.Has("audience") {
					t.Error("Auth0 refuses the client as an audience")
				}
			},
		},
		"resource": {
			args: func(p *idp) []string { return []string{"--audience-param", "resource"} },
			check: func(t *testing.T, p *idp, sent url.Values, s *session) {
				if sent.Has("audience") || sent.Get("resource") != audience || p.lastRequest().Get("resource") != audience {
					t.Errorf("sent %v", sent)
				}
			},
		},
		"flags win, without the document of the gateway": {
			change: func(p *idp) { p.gateway.Config.Handler = http.NotFoundHandler() },
			args: func(p *idp) []string {
				return []string{"--issuer", p.issuer() + "/", "--audience", audience, "--scopes", "openid,custom", "--audience-param", "none", "--no-browser"}
			},
			check: func(t *testing.T, p *idp, sent url.Values, s *session) {
				if sent.Get("scope") != "openid custom" || sent.Has("audience") || s.Issuer != p.issuer() {
					t.Errorf("sent %v, issuer %s", sent, s.Issuer)
				}
			},
		},
		"scopes the provider knows": {
			change: func(p *idp) { p.discovery["scopes_supported"] = []string{"openid", "email"}; p.noOffline = true },
			check: func(t *testing.T, p *idp, sent url.Values, s *session) {
				if sent.Get("scope") != "openid email" || s.RefreshToken != "" {
					t.Errorf("sent %v", sent)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			home(t)
			p := newIDP(t)
			if tc.change != nil {
				tc.change(p)
			}
			var sent url.Values
			p.callback = func(url.Values) {
				p.mu.Lock()
				defer p.mu.Unlock()
				for _, q := range p.codes {
					sent = q
				}
			}
			args := []string{"login", "--gateway", p.gateway.URL}
			if tc.args != nil {
				args = append(args, tc.args(p)...)
			}
			browser := make(chan struct{})
			r := p.command(t.Context(), func(a *app) {
				if slices.Contains(args, "--no-browser") { // read the URL from the terminal
					pr, pw := io.Pipe()
					a.stderr = io.MultiWriter(a.stderr, pw)
					go func() {
						defer close(browser)
						buf, seen := make([]byte, 4096), ""
						for {
							n, err := pr.Read(buf)
							if err != nil {
								return
							}
							seen += string(buf[:n])
							if i := strings.Index(seen, "  http"); i >= 0 {
								u, _, ok := strings.Cut(seen[i+2:], "\n")
								if seen = ""; ok {
									go p.visit(u)
								}
							}
						}
					}()
					t.Cleanup(func() { pw.Close(); <-browser })
				}
			}, args...)
			if r.code != 0 {
				t.Fatalf("%+v", r)
			}
			tc.check(t, p, sent, readSessions(t).Gateways[p.gateway.URL])
		})
	}
}

func TestLoginEndsWithoutAnAnswer(t *testing.T) {
	home(t)
	p := newIDP(t)
	var redirect string
	silent := func(a *app) {
		a.browse = func(u string) error {
			q, _ := url.Parse(u)
			redirect = q.Query().Get("redirect_uri")
			return errors.New("no display")
		}
	}
	r := p.command(t.Context(), silent, "login", "--gateway", p.gateway.URL, "--timeout", "30ms")
	if r.code != exitError {
		t.Errorf("exit code %d", r.code)
	}
	has(t, r.errOut, "nobody signed in within 30ms", "--device-flow")
	if _, err := http.Get(redirect); err == nil {
		t.Error("the callback is still open")
	}

	ctx, cancel := context.WithCancel(t.Context())
	r = p.command(ctx, func(a *app) { a.browse = func(string) error { cancel(); return nil } }, "login", "--gateway", p.gateway.URL)
	has(t, r.errOut, "cancelled")
}

func TestCallbackTakesOneAnswer(t *testing.T) {
	done := make(chan callback, 1)
	srv := httptest.NewUnstartedServer(nil)
	host := srv.Listener.Addr().String()
	srv.Config.Handler = callbackHandler(host, "right", &provider{Issuer: "https://idp.example.com"}, done)
	srv.Start()
	defer srv.Close()
	p := &idp{t: t}
	for _, tc := range []struct {
		url    string
		status int
	}{
		{"/favicon.ico", 404}, // no attempt
		{"/callback?state=right&code=%zz", 400},
		{"/callback?state=right&code=a", 410},
	} {
		if status, page := p.visit(srv.URL + tc.url); status != tc.status {
			t.Errorf("%s: %d %s", tc.url, status, page)
		}
	}
	if cb := <-done; cb.err == nil {
		t.Error("a malformed callback was accepted")
	}
	rebound, _ := http.NewRequest("GET", srv.URL+"/callback", nil)
	rebound.Host = "evil.example.com"
	post, _ := http.NewRequest("POST", srv.URL+"/callback", nil)
	for r, want := range map[*http.Request]int{rebound: 404, post: 405} {
		res, err := http.DefaultClient.Do(r)
		if err != nil || res.StatusCode != want {
			t.Errorf("%s: %v %v", r.Method, res, err)
		}
		res.Body.Close()
	}
}

func TestDeviceFlow(t *testing.T) {
	for name, tc := range map[string]struct {
		answers []string
		waits   []int // seconds
		change  func(*idp)
		want    string
	}{
		"success":     {answers: []string{"authorization_pending", "slow_down", "authorization_pending"}, waits: []int{5, 5, 10, 10}, want: "Signed in as"},
		"denied":      {answers: []string{"authorization_pending", "access_denied"}, waits: []int{5, 5}, want: "the login was denied"},
		"expired":     {answers: []string{"expired_token"}, waits: []int{5}, want: "expired before anybody"},
		"never":       {answers: slices.Repeat([]string{"slow_down"}, 100), waits: []int{5, 10, 15, 20, 25, 30, 35, 40, 45, 50, 55, 60, 65, 70, 75}, want: "expired before anybody"},
		"other error": {answers: []string{"invalid_client"}, waits: []int{5}, want: "invalid_client: <b>bad</b> [31m [withheld]"},
		"server away": {waits: []int{5, 10}, want: "Signed in as", change: func(p *idp) {
			p.tokenHandler = func(w http.ResponseWriter, r *http.Request) { p.tokenHandler = nil; http.Error(w, "<html>", 503) }
		}},
		"connection lost": {waits: []int{5, 10}, want: "trying again", change: func(p *idp) {
			p.tokenHandler = func(w http.ResponseWriter, r *http.Request) { p.tokenHandler = nil; panic(http.ErrAbortHandler) }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			home(t)
			p := newIDP(t)
			p.device = tc.answers
			if tc.change != nil {
				tc.change(p)
			}
			var waits []int
			now := time.Now()
			r := p.command(t.Context(), func(a *app) {
				a.browse = func(string) error { t.Error("browser"); return nil }
				a.sleep = func(_ context.Context, d time.Duration) error {
					waits, now = append(waits, int(d.Seconds())), now.Add(d)
					return nil
				}
				a.now = func() time.Time { return now }
			}, "login", "--gateway", p.gateway.URL, "--device-flow")
			if ok := strings.HasPrefix(tc.want, "Signed") || tc.want == "trying again"; ok != (r.code == 0) {
				t.Errorf("exit code %d", r.code)
			}
			has(t, r.errOut, tc.want, "/activate", "ABCD-EFGH")
			if !slices.Equal(waits, tc.waits) {
				t.Errorf("waited %v, want %v", waits, tc.waits)
			}
			if p.requests[0].Get("audience") != audience {
				t.Errorf("device request %v", p.requests[0])
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		home(t)
		p := newIDP(t)
		ctx, cancel := context.WithCancel(t.Context())
		r := p.command(ctx, func(a *app) {
			a.sleep = func(ctx context.Context, d time.Duration) error { cancel(); return sleep(ctx, d) }
		}, "login", "--gateway", p.gateway.URL, "--device-flow")
		has(t, r.errOut, "cancelled")
	})
	for body, want := range map[string]string{
		`{}`: "no device code",
		`{"device_code":"d","user_code":"u","verification_uri":"http://idp.example.com"}`:                                                                                          "the page of the device flow uses http",
		`{"device_code":"d","user_code":"u","verification_uri":"https://a.example.com","interval":"5"}`:                                                                            "expected JSON",
		`{"device_code":"d","user_code":"u","verification_url":"https://a.example.com","verification_uri_complete":"https://a.example.com/x","interval":1e300,"expires_in":1e300}`: "or open https://a.example.com/x",
	} {
		home(t)
		p := newIDP(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		p.discovery["device_authorization_endpoint"] = srv.URL
		p.device = []string{"access_denied"}
		r := p.command(t.Context(), func(a *app) { a.sleep = func(context.Context, time.Duration) error { return nil } }, "login", "--gateway", p.gateway.URL, "--device-flow")
		if has(t, r.errOut, want); r.code != exitError {
			t.Errorf("%s: %+v", body, r)
		}
		srv.Close()
	}
}

func TestUsage(t *testing.T) {
	home(t)
	p := newIDP(t)
	for _, tc := range []struct {
		args string
		code int
		out  string
		err  string
	}{
		{"bogus", 2, "", "unknown command"},
		{"help", 0, "Commands:", ""},
		{"version", 0, "test\n", ""},
		{"login", 2, "", "--gateway is required"},
		{"login --gateway x --audience-param y", 2, "", "--audience-param must be"},
		{"login --gateway x --timeout 0s", 2, "", "out of range"},
		{"login --bogus", 2, "", "not defined"},
		{"login --help", 0, "", "-device-flow"},
		{"token extra", 2, "", "unexpected argument"},
		{"token", 3, "", "topology login"},
		{"token --gateway https://gw.example.com", 3, "", "topology login --gateway https://gw.example.com"},
		{"whoami", 3, "", "topology login"},
		{"whoami --gateway https://gw.example.com", 3, "", "there is no session"},
		{"whoami --x", 2, "", "not defined"},
		{"logout", 3, "", "topology login"},
		{"logout --x", 2, "", "not defined"},
		{"configure", 2, "", "name one agent"},
		{"configure emacs", 2, "", "name one agent"},
		{"configure codex cline", 2, "", "unexpected argument"},
		{"configure --help", 0, "", "claude-code|codex"},
		{"configure codex --x", 2, "", "not defined"},
		{"configure codex", 3, "", "topology login"},
	} {
		r := p.run(strings.Fields(tc.args)...)
		if r.code != tc.code || !strings.Contains(r.out, tc.out) || !strings.Contains(r.errOut, tc.err) {
			t.Errorf("%s: %+v", tc.args, r)
		}
	}
	var out strings.Builder
	if code := Run(t.Context(), nil, &out, &out, "v1"); code != exitUsage {
		t.Errorf("exit code %d", code)
	}
	has(t, out.String(), "Usage: topology")
}
