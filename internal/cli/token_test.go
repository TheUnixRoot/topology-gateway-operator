package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTokenRefreshes(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.lifetime = 59 * time.Second
	p.login()
	first := readSessions(t).Gateways[p.gateway.URL]
	p.lifetime = 5 * time.Minute
	r := p.run("token")
	second := readSessions(t).Gateways[p.gateway.URL]
	if r.code != 0 || r.errOut != "" || r.out != second.Token+"\n" || second.Token == first.Token || second.RefreshToken == first.RefreshToken || p.refreshes != 1 {
		t.Fatalf("%d refreshes, code %d, %s", p.refreshes, r.code, r.errOut)
	}
	if p.run("token"); p.refreshes != 1 {
		t.Error("a fresh token was refreshed")
	}
}

func TestTokenKeepsTheRefreshToken(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.lifetime, p.noRefresh = time.Second, true
	p.login()
	old := p.refresh
	p.lifetime = time.Hour
	if r := p.run("token"); r.code != 0 || readSessions(t).Gateways[p.gateway.URL].RefreshToken != old {
		t.Errorf("code %d %s", r.code, r.errOut)
	}
}

// Agents call the helper in parallel. A provider that rotates refresh tokens ends the session when one is used twice.
func TestParallelTokens(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.lifetime = time.Second
	p.login()
	p.lifetime, p.delay = time.Hour, 20*time.Millisecond
	var wg sync.WaitGroup
	out := make([]result, 24)
	for i := range out {
		wg.Go(func() { out[i] = p.run("token") })
	}
	wg.Wait()
	for _, r := range out {
		if r.code != 0 || r.out != out[0].out {
			t.Errorf("code %d, %s", r.code, r.errOut)
		}
	}
	if p.refreshes != 1 || p.burnt != 0 {
		t.Errorf("%d refreshes, %d burnt", p.refreshes, p.burnt)
	}
}

// TestMain makes the test binary a CLI for the test with processes.
func TestMain(m *testing.M) {
	if os.Getenv("TOPOLOGY_TEST_PROCESS") != "" {
		os.Exit(Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, "test"))
	}
	os.Exit(m.Run())
}

func TestParallelProcesses(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.lifetime = time.Second
	p.login()
	p.mu.Lock()                                               // other processes do not order these writes for the race detector
	p.lifetime, p.delay = 30*time.Second, 20*time.Millisecond // shorter than freshFor: every process wants a new one
	p.mu.Unlock()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			c := exec.Command(exe, "token")
			c.Env = append(os.Environ(), "TOPOLOGY_TEST_PROCESS=1")
			out, err := c.Output()
			if err != nil || len(tokenAud(t, string(out))) == 0 {
				t.Errorf("%v", err)
			}
		})
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.burnt != 0 {
		t.Errorf("%d burnt", p.burnt)
	}
}

func TestTokenWhenTheProviderFails(t *testing.T) {
	secret := "a.b.c"
	for name, tc := range map[string]struct {
		left    time.Duration
		handler http.HandlerFunc
		change  func(*idp)
		code    int
		want    string
	}{
		"session ended":          {left: -time.Second, change: func(p *idp) { p.refresh = "other" }, code: exitLogin, want: "the provider ended the session: run 'topology login --gateway "},
		"away, token still good": {left: 30 * time.Second, handler: status(500), code: 0, want: "valid for"},
		"away, token expired":    {left: -time.Second, handler: status(500), code: exitError, want: "answered with status 500"},
		"redirect":               {left: -time.Second, handler: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "https://evil.example.com/", 307) }, code: exitError, want: "answered with status 307"},
		"not JSON":               {left: -time.Second, handler: write("<html>" + secret), code: exitError, want: "expected JSON"},
		"huge":                   {left: -time.Second, handler: write(strings.Repeat(" ", maxBody+1)), code: exitError, want: "too large"},
		"array":                  {left: -time.Second, handler: write(`[1]`), code: exitError, want: "expected JSON"},
		"empty":                  {left: -time.Second, handler: write(`{}`), code: exitError, want: "no access token and no ID token"},
		"other user's ID token":  {left: -time.Second, change: func(p *idp) { p.idAud = "x" }, code: exitError, want: "not for this client"},
		"truncated": {left: -time.Second, handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "50")
			_, _ = io.WriteString(w, "{")
		}, code: exitError, want: "cannot read the answer"},
		"error of another shape": {left: -time.Second, handler: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"message":"`+secret+`"}}`)
		}, code: exitError, want: "status 400"},
		"no refresh token at all": {left: -time.Second, change: func(p *idp) { p.noOffline = true }, code: exitLogin, want: "there is no refresh token"},
	} {
		t.Run(name, func(t *testing.T) {
			home(t)
			p := newIDP(t)
			if name == "no refresh token at all" {
				tc.change(p)
			}
			p.login()
			if tc.change != nil {
				tc.change(p)
			}
			p.tokenHandler = tc.handler
			p.expire(tc.left)
			r := p.run("token")
			if r.code != tc.code || strings.Contains(r.errOut, secret) || (tc.code != 0) != (r.out == "") {
				t.Errorf("code %d, stdout %d bytes", r.code, len(r.out))
			}
			has(t, r.errOut, tc.want)
		})
	}
}

// The provider rotated, but the new token is of no use. The next attempt must not reuse the old refresh token.
func TestRotationIsKeptWhenTheTokenIsNot(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.login()
	p.expire(-time.Second)
	p.accessAud = "other"
	if r := p.run("token"); r.code != exitError {
		t.Errorf("%+v", r)
	}
	p.accessAud = audience
	if r := p.run("token"); r.code != 0 || p.burnt != 0 {
		t.Errorf("code %d %s", r.code, r.errOut)
	}
}

func status(n int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(n) }
}

func write(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, s) }
}

// expire gives the saved token another end.
func (p *idp) expire(left time.Duration) {
	s := readSessions(p.t)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range s.Gateways {
		g.Token = p.jwt(map[string]any{"iss": p.issuer(), "aud": audience, "sub": "u", "exp": time.Now().Add(left).Unix()})
	}
	raw, _ := json.Marshal(s)
	if err := os.WriteFile(sessionFile(), raw, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func TestSeveralGateways(t *testing.T) {
	home(t)
	a, b := newIDP(t), newIDP(t)
	a.login()
	b.login()
	tokens := readSessions(t).Gateways
	if r := a.run("token"); r.out != tokens[b.gateway.URL].Token+"\n" {
		t.Error("the last login is the default")
	}
	if r := a.run("token", "--gateway", a.gateway.URL+"/"); r.out != tokens[a.gateway.URL].Token+"\n" {
		t.Error("the flag chooses")
	}
	t.Setenv("TOPOLOGY_GATEWAY", a.gateway.URL)
	if r := b.run("token"); r.out != tokens[a.gateway.URL].Token+"\n" {
		t.Error("the variable chooses")
	}
	t.Setenv("TOPOLOGY_GATEWAY", "")
	s := readSessions(t)
	s.Last = ""
	raw, _ := json.Marshal(s)
	_ = os.WriteFile(sessionFile(), raw, 0o600)
	if r := a.run("token"); r.code != exitError || !strings.Contains(r.errOut, "choose a gateway") {
		t.Errorf("%+v", r)
	}
	if r := a.run("logout", "--gateway", a.gateway.URL); r.code != 0 {
		t.Errorf("%+v", r)
	}
	if r := b.run("token"); r.out != tokens[b.gateway.URL].Token+"\n" {
		t.Error("the only session left is the default")
	}
}

func TestSessionFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes and links of POSIX")
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, file string)
		code   int
		want   string
	}{
		"open to others": {func(t *testing.T, f string) { must(t, os.Chmod(f, 0o644)) }, 0, "is 0600 again"},
		"symbolic link":  {func(t *testing.T, f string) { must(t, os.Rename(f, f+"2")); must(t, os.Symlink(f+"2", f)) }, exitError, "not a regular file"},
		"damaged":        {func(t *testing.T, f string) { must(t, os.WriteFile(f, []byte(`{"gateways": {"x": "secret"`), 0o600)) }, exitLogin, "damaged"},
		"null entries": {func(t *testing.T, f string) {
			must(t, os.WriteFile(f, []byte(`{"last":"x","gateways": {"x": null}}`), 0o600))
		}, exitLogin, "topology login"},
		"newer":          {func(t *testing.T, f string) { must(t, os.WriteFile(f, []byte(`{"version": 9}`), 0o600)) }, exitError, "newer version"},
		"huge":           {func(t *testing.T, f string) { must(t, os.Truncate(f, maxFile+1)) }, exitError, "too large"},
		"open directory": {func(t *testing.T, f string) { must(t, os.Chmod(filepath.Dir(f), 0o755)) }, exitError, "chmod 700"},
		"lock is a link": {func(t *testing.T, f string) {
			l := filepath.Join(filepath.Dir(f), "lock")
			must(t, os.Remove(l))
			must(t, os.Symlink("/dev/null", l))
		}, exitError, "lock is not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			home(t)
			p := newIDP(t)
			p.login()
			if name == "lock is a link" {
				p.expire(-time.Second) // only a refresh locks
			}
			tc.change(t, sessionFile())
			r := p.run("token")
			if r.code != tc.code || (r.code != 0 && r.out != "") {
				t.Errorf("code %d", r.code)
			}
			if has(t, r.errOut, tc.want); tc.code == 0 {
				if i, _ := os.Stat(sessionFile()); i.Mode().Perm() != 0o600 {
					t.Errorf("mode %v", i.Mode())
				}
			}
			if name == "damaged" { // a login repairs it
				p.login()
				if r := p.run("token"); r.code != 0 {
					t.Errorf("%+v", r)
				}
			}
			if name == "symbolic link" {
				if r := p.run("login", "--gateway", p.gateway.URL); r.code != exitError {
					t.Error("a login wrote through a symbolic link")
				}
			}
		})
	}
	t.Run("default directory", func(t *testing.T) {
		dir := home(t)
		t.Setenv("TOPOLOGY_CONFIG_DIR", "")
		t.Setenv("XDG_CONFIG_HOME", dir)
		must(t, os.Mkdir(filepath.Join(dir, "topology"), 0o755))
		if runtime.GOOS != "linux" {
			t.Skip("another directory")
		}
		newIDP(t).login()
		if i, err := os.Stat(filepath.Join(dir, "topology")); err != nil || i.Mode().Perm() != 0o700 {
			t.Errorf("%v %v", i, err)
		}
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestLockWaits(t *testing.T) {
	st := &store{dir: t.TempDir()}
	unlock, err := st.lock(t.Context())
	must(t, err)
	got := make(chan func())
	go func() {
		u, err := st.lock(t.Context())
		if err != nil {
			t.Error(err)
		}
		got <- u
	}()
	select {
	case <-got:
		t.Fatal("two holders")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	(<-got)()
}

func TestWhoamiWithoutTheGateway(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.login()
	p.expire(-time.Hour)
	p.gateway.Close()
	r := p.run("whoami")
	has(t, r.out, "User:      u\n", "none in the claim", "in the past", "Endpoints: unknown: cannot reach")
	s := readSessions(t)
	s.Gateways[p.gateway.URL].Token = "x"
	raw, _ := json.Marshal(s)
	must(t, os.WriteFile(sessionFile(), raw, 0o600))
	if r := p.run("whoami"); r.code != exitLogin {
		t.Errorf("%+v", r)
	}
}

// A typo must not leave a refresh token on a computer that the user believes to be clean.
func TestLogoutOfAnUnknownGateway(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.login()
	r := p.run("logout", "--gateway", "https://typo.example.com")
	if has(t, r.errOut, "there is no session for https://typo.example.com", p.gateway.URL); r.code != exitError || strings.Contains(r.errOut, "Forgot") {
		t.Errorf("%+v", r)
	}
	if len(readSessions(t).Gateways) != 1 {
		t.Error("the other session is gone")
	}
	if r := p.run("logout"); r.code != 0 || len(readSessions(t).Gateways) != 0 {
		t.Errorf("%+v", r)
	}
	r = p.run("logout", "--gateway", p.gateway.URL)
	if has(t, r.errOut, "there is no session for "+p.gateway.URL); r.code != exitError {
		t.Errorf("%+v", r)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("no space left") }

func TestResultsThatCannotBeWritten(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.login()
	for _, args := range [][]string{{"token"}, {"whoami"}, {"configure", "codex"}} {
		r := p.command(t.Context(), func(a *app) { a.stdout = brokenWriter{} }, args...)
		if r.code != exitError || !strings.Contains(r.errOut, "no space left") {
			t.Errorf("%v: %+v", args, r)
		}
	}
}
