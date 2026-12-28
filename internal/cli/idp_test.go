package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const audience = "topology-gateway"

// idp is an identity provider in memory and, on a second server, the public document of a gateway that uses it. Its mutable fields
// are the ways in which providers differ or misbehave.
type idp struct {
	t       *testing.T
	srv     *httptest.Server
	gateway *httptest.Server

	mu       sync.Mutex
	codes    map[string]url.Values // authorization requests by code
	refresh  string                // the only valid one: every use rotates it
	device   []string              // error codes to answer before the device flow succeeds
	secrets  []string              // whatever must never be printed
	requests []url.Values          // to the token and device endpoints
	refreshes,
	burnt int // uses of the valid refresh token, and of one that was already used
	delay time.Duration

	lifetime     time.Duration
	accessAud    any
	idAud        any
	opaqueAccess bool
	noRefresh    bool // no refresh token in answers to a refresh
	noOffline    bool // none at all
	idClaims     map[string]any
	discovery    map[string]any // overrides, nil removes
	info         map[string]any // overrides of the document of the gateway
	callback     func(url.Values)
	tokenHandler http.HandlerFunc // replaces the token endpoint
}

func newIDP(t *testing.T) *idp {
	p := &idp{t: t, codes: map[string]url.Values{}, lifetime: time.Hour, accessAud: []any{"account", audience}, idAud: defaultClientID, discovery: map[string]any{}, info: map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /realm/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		p.reply(w, 200, merge(map[string]any{"issuer": p.issuer(), "authorization_endpoint": p.issuer() + "/auth?tenant=a", "token_endpoint": p.issuer() + "/token",
			"device_authorization_endpoint": p.issuer() + "/device", "code_challenge_methods_supported": []string{"plain", "S256"},
			"scopes_supported": []string{"openid", "profile", "email", "offline_access", "groups"}}, p.discovery))
	})
	mux.HandleFunc("GET /realm/auth", p.authorize)
	mux.HandleFunc("POST /realm/device", p.startDevice)
	mux.HandleFunc("POST /realm/token", func(w http.ResponseWriter, r *http.Request) {
		if p.tokenHandler != nil {
			p.tokenHandler(w, r)
			return
		}
		p.token(w, r)
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	p.gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/topology-auth" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected request to the gateway: %s", r.URL.Path)
		}
		p.reply(w, 200, merge(map[string]any{"issuer": p.issuer(), "audience": audience, "endpoints": map[string]string{"chat": "/v1/chat/completions",
			"responses": "/v1/responses", "messages": "/v1/messages", "models": "/v1/models"}}, p.info))
	}))
	t.Cleanup(p.gateway.Close)
	return p
}

func merge(m, over map[string]any) map[string]any {
	for k, v := range over {
		if m[k] = v; v == nil {
			delete(m, k)
		}
	}
	return m
}

func (p *idp) issuer() string { return p.srv.URL + "/realm" }

func (p *idp) reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (p *idp) secret() string {
	s := "secret-" + rand.Text()
	p.secrets = append(p.secrets, s)
	return s
}

// authorize signs the user in at once and sends the browser back.
func (p *idp) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("tenant") != "a" || q.Get("response_type") != "code" || q.Get("client_id") != defaultClientID || q.Get("code_challenge_method") != "S256" ||
		len(q.Get("code_challenge")) != 43 || len(q.Get("state")) < 32 || len(q.Get("nonce")) < 22 || !strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") {
		p.t.Errorf("bad authorization request: %v", q)
	}
	p.mu.Lock()
	code := p.secret()
	p.codes[code] = q
	p.mu.Unlock()
	back := url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {p.issuer()}}
	if p.callback != nil {
		p.callback(back)
	}
	http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
}

func (p *idp) startDevice(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r.PostForm)
	code := p.secret()
	p.codes[code] = r.PostForm
	p.reply(w, 200, map[string]any{"device_code": code, "user_code": "ABCD-EFGH", "verification_uri": p.issuer() + "/activate", "expires_in": 600, "interval": 5})
}

func (p *idp) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f := r.PostForm
	p.mu.Lock()
	delay := p.delay
	p.mu.Unlock()
	time.Sleep(delay)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, f)
	fail := func(code string) { // echoes what it got, as some providers do
		p.reply(w, 400, map[string]any{"error": code, "error_description": "<b>bad</b>\x1b[31m " + f.Get("code") + f.Get("refresh_token") + f.Get("device_code") + " " + f.Get("code_verifier")})
	}
	p.secrets = append(p.secrets, f["code_verifier"]...)
	nonce := ""
	switch f.Get("grant_type") {
	case "authorization_code":
		q, ok := p.codes[f.Get("code")]
		delete(p.codes, f.Get("code"))
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || q.Get("redirect_uri") != f.Get("redirect_uri") || q.Get("client_id") != f.Get("client_id") || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
			fail("invalid_grant")
			return
		}
		nonce = q.Get("nonce")
	case "urn:ietf:params:oauth:grant-type:device_code":
		if len(p.device) > 0 {
			code := p.device[0]
			p.device = p.device[1:]
			fail(code)
			return
		}
		if _, ok := p.codes[f.Get("device_code")]; !ok {
			fail("invalid_grant")
			return
		}
	case "refresh_token":
		if f.Get("refresh_token") != p.refresh {
			p.burnt++
			p.refresh = "" // reuse detection ends the whole session
			fail("invalid_grant")
			return
		}
		p.refreshes++
	default:
		fail("unsupported_grant_type")
		return
	}
	p.reply(w, 200, p.answer(nonce, f.Get("grant_type") == "refresh_token"))
}

func (p *idp) answer(nonce string, refresh bool) map[string]any {
	base := map[string]any{"iss": p.issuer(), "sub": "u-1", "email": "jane.doe@example.com", "groups": []any{"eng-backend", 7, "ml"}, "exp": time.Now().Add(p.lifetime).Unix(), "jti": rand.Text()}
	id := merge(map[string]any{"aud": p.idAud, "nonce": nonce}, base)
	if nonce == "" {
		delete(id, "nonce")
	}
	out := map[string]any{"token_type": "Bearer", "id_token": p.jwt(merge(id, p.idClaims)), "access_token": p.jwt(merge(map[string]any{"aud": p.accessAud}, base))}
	if p.opaqueAccess {
		out["access_token"] = p.secret()
	}
	if !p.noOffline && !(refresh && p.noRefresh) {
		p.refresh = p.secret()
		out["refresh_token"] = p.refresh
	}
	return out
}

func (p *idp) jwt(c map[string]any) string {
	raw, _ := json.Marshal(c)
	e := base64.RawURLEncoding.EncodeToString
	s := e([]byte(`{"alg":"ES256"}`)) + "." + e(raw) + "." + e([]byte("signature"))
	p.secrets = append(p.secrets, s)
	return s
}

// result of a command.
type result struct {
	code        int
	out, errOut string
}

// home gives a test its own configuration directories.
func home(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("TOPOLOGY_CONFIG_DIR", filepath.Join(dir, "topology"))
	for _, k := range []string{"TOPOLOGY_GATEWAY", "XDG_CONFIG_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "CLINE_DIR", "CLINE_DATA_DIR", "CLINE_PROVIDER_SETTINGS_PATH", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		t.Setenv(k, "")
	}
	return dir
}

// command runs the CLI with a browser that follows the login, and checks that no secret of the provider is printed.
func (p *idp) command(ctx context.Context, change func(*app), args ...string) result {
	p.t.Helper()
	var out, errOut bytes.Buffer
	a := newApp(&out, &errOut, "test")
	a.self = func() string { return "topology" }
	a.browse = func(u string) error { _, _ = p.visit(u); return nil }
	if change != nil {
		change(a)
	}
	res := result{a.run(ctx, args), out.String(), errOut.String()}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.secrets {
		if s != "" && (strings.Contains(res.errOut, s) || (args[0] != "token" && strings.Contains(res.out, s))) {
			p.t.Errorf("%v printed a secret:\n%s%s", args, res.out, res.errOut)
		}
	}
	return res
}

func (p *idp) run(args ...string) result {
	p.t.Helper()
	return p.command(p.t.Context(), nil, args...)
}

// visit is the browser. It checks that the pages of the CLI are plain text.
func (p *idp) visit(u string) (int, string) {
	res, err := http.Get(u)
	if err != nil {
		p.t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") || res.Header.Get("X-Content-Type-Options") != "nosniff" || bytes.ContainsAny(body, "<>") {
		p.t.Errorf("the callback page is not plain text: %s %s", ct, body)
	}
	return res.StatusCode, string(body)
}

func (p *idp) login(args ...string) {
	p.t.Helper()
	if r := p.run(append([]string{"login", "--gateway", p.gateway.URL}, args...)...); r.code != 0 {
		p.t.Fatalf("login: %d %s", r.code, r.errOut)
	}
}

func sessionFile() string { return filepath.Join(os.Getenv("TOPOLOGY_CONFIG_DIR"), "sessions.json") }

func readSessions(t *testing.T) *sessions {
	t.Helper()
	raw, err := os.ReadFile(sessionFile())
	if err != nil {
		t.Fatal(err)
	}
	s := &sessions{}
	if err := json.Unmarshal(raw, s); err != nil {
		t.Fatal(err)
	}
	return s
}

func has(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("%q is missing in:\n%s", p, s)
		}
	}
}

func tokenAud(t *testing.T, token string) []string {
	t.Helper()
	c, ok := decode(strings.TrimSuffix(token, "\n"))
	if !ok {
		t.Fatalf("not a token: %d bytes", len(token))
	}
	return c.list("aud")
}

func (p *idp) lastRequest() url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[len(p.requests)-1]
}
