package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGatewayURL(t *testing.T) {
	for in, want := range map[string]string{
		"gw.example.com":                "https://gw.example.com",
		" https://GW.example.com:443/ ": "https://gw.example.com",
		"https://gw.example.com/a/v1//": "https://gw.example.com/a",
		"http://localhost:80":           "http://localhost",
		"http://[::1]:8080/v1":          "http://[::1]:8080",
		"http://127.9.9.9:8080":         "http://127.9.9.9:8080",
		"http://gw.example.com":         "error: --insecure-http",
		"http://localhost.example.com":  "error: --insecure-http",
		"ftp://gw.example.com":          "error: must be an https URL",
		"https://u:p@gw.example.com":    "error: credentials",
		"https://gw.example.com/?a=1":   "error: query",
		"https://gw.example.com/#a":     "error: fragment",
		"https://:80":                   "error: not a URL",
		"https://a b":                   "error: not a URL",
		"":                              "error: not a URL",
	} {
		got, err := gatewayURL(in, false)
		if e, bad := strings.CutPrefix(want, "error: "); bad {
			if err == nil || !strings.Contains(err.Error(), e) {
				t.Errorf("%q: %q %v", in, got, err)
			}
		} else if err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		} else if again, _ := gatewayURL(got, false); again != got {
			t.Errorf("%q is not stable: %q", got, again)
		}
	}
	if got, err := gatewayURL("http://gw.example.com", true); err != nil || got != "http://gw.example.com" {
		t.Errorf("%q %v", got, err)
	}
}

func TestDecodeOddTokens(t *testing.T) {
	enc := func(s string) string { return "h." + base64.RawURLEncoding.EncodeToString([]byte(s)) + ".s" }
	for _, s := range []string{"", "a.b", "a.b.c.d", ".e30.s", "h.e30.", "h.!.s", "h.e30.s\n", "h.e30.\u00e9", enc("null"), enc("[]"), enc("{")} {
		if _, ok := decode(s); ok {
			t.Errorf("accepted %q", s)
		}
	}
	a := newApp(nil, nil, "test")
	for _, s := range []string{`{}`, `{"exp":"9999999999"}`, `{"exp":-1}`, `{"exp":1e300}`, `{"exp":1}`, `{"exp":null}`} {
		if d := a.remaining(enc(s)); d != 0 {
			t.Errorf("%s is valid for %s", s, d)
		}
	}
	c, _ := decode(enc(`{"email":7,"sub":"\u001b[31mx\u202ey","groups":[1,null,"a",""],"aud":"","g":{}}`))
	if c.user() != "[31mx y" || len(c.list("groups")) != 1 || c.list("aud") != nil || c.list("g") != nil || (claims{}).user() != "unknown" {
		t.Errorf("%q %v", c.user(), c)
	}
}

// Credentials never follow a redirect, and a GET stays on its host.
func TestRedirects(t *testing.T) {
	var hits []string
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	other := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	mux.HandleFunc("/end", func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method)
		_, _ = w.Write([]byte("{}"))
	})
	mux.Handle("/same", http.RedirectHandler("/end", 307))
	mux.Handle("/other", http.RedirectHandler(other+"/end", 307))
	mux.Handle("/loop", http.RedirectHandler("/loop", 307))
	a := newApp(nil, nil, "test")
	var into map[string]any
	if err := a.getJSON(t.Context(), srv.URL+"/same", &into); err != nil || len(hits) != 1 {
		t.Errorf("%v %v", err, hits)
	}
	for _, p := range []string{"/other", "/loop"} {
		if err := a.getJSON(t.Context(), srv.URL+p, &into); err == nil {
			t.Errorf("%s was followed", p)
		}
	}
	if err := a.postForm(t.Context(), srv.URL+"/same", nil, &into); err == nil || len(hits) != 1 {
		t.Errorf("a POST was followed: %v", hits)
	}
	if a.getJSON(t.Context(), "://", &into) == nil || a.postForm(t.Context(), "://", nil, &into) == nil {
		t.Error("an invalid URL was accepted")
	}
}

func TestSelf(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links of POSIX")
	}
	exe, err := os.Executable()
	must(t, err)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if s := self(); !filepath.IsAbs(s) {
		t.Errorf("%q is not a path", s)
	}
	must(t, os.Symlink(exe, filepath.Join(dir, "topology")))
	if s := self(); s != "topology" {
		t.Errorf("%q, but it is on the PATH", s)
	}
}

// The host of a URL becomes part of command lines and of messages, and net/url lets quotes, shell characters and any script through.
func TestHostsAreASCII(t *testing.T) {
	for _, h := range []string{`gw"x`, "a$(id)b", "a&b", "a;b", "a'b", "a`b", "a,b", "a%b", "g\u00e4teway.example.com", "\u009b2J\u202emoc", "[fe80::1%25eth0]"} {
		if got, err := gatewayURL("https://"+h, false); err == nil {
			t.Errorf("%q is taken as %q", h, got)
		}
	}
	for _, h := range []string{"xn--gteway-bua.example.com", "a_b-c.d:8443", "[2001:db8::1]:8443"} {
		if got, err := gatewayURL(h, false); err != nil || got != "https://"+h {
			t.Errorf("%q is taken as %q: %v", h, got, err)
		}
	}
	const idn = "https://\u009b2J\u202eelpmaxe.b\u00fccher"
	for name, change := range map[string]func(*idp){
		"the issuer":                 func(p *idp) { p.info["issuer"] = idn },
		"the token endpoint":         func(p *idp) { p.discovery["token_endpoint"] = idn + "/token" },
		"the authorization endpoint": func(p *idp) { p.discovery["authorization_endpoint"] = idn },
		"the device endpoint":        func(p *idp) { p.discovery["device_authorization_endpoint"] = idn },
	} {
		home(t)
		p := newIDP(t)
		change(p)
		r := p.run("login", "--gateway", p.gateway.URL, "--timeout", "1s")
		if has(t, r.errOut, "error: "+name, "xn--"); r.code != exitError {
			t.Errorf("%s: %+v", name, r)
		}
		plain(t, r.errOut)
	}
}

// The gateway is part of the commands that are printed for pasting, without quotes.
func TestGatewayPathNeedsNoQuotes(t *testing.T) {
	const canonical = "https://gw.example.com/%3Bid%26%24IFS%2Cb%27%28c%29%22%60"
	for _, s := range []string{"https://gw.example.com/;id&$IFS,b'(c)\"`", canonical} {
		if got, err := gatewayURL(s, false); err != nil || got != canonical {
			t.Errorf("%q is taken as %q: %v", s, got, err)
		}
	}
}

// White space around a URL is no part of it, and an endpoint that cannot be parsed is no reason to crash.
func TestEndpointsWithWhiteSpace(t *testing.T) {
	for _, k := range []string{"token_endpoint", "authorization_endpoint", "device_authorization_endpoint"} {
		home(t)
		p := newIDP(t)
		p.discovery[k] = " " + p.issuer() + "/x\n"
		if r := p.run("login", "--gateway", p.gateway.URL, "--timeout", "1s"); r.code != exitError || !strings.Contains(r.errOut, "is not a URL") {
			t.Errorf("%s: %+v", k, r)
		}
	}
}

func plain(t *testing.T, s string) {
	t.Helper()
	if strings.ContainsFunc(s, func(r rune) bool { return r != '\n' && !printable(r) }) {
		t.Errorf("control characters in %q", s)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Nothing a server says may control the terminal, not even through the text of a network error.
func TestNetworkErrorsAreCleaned(t *testing.T) {
	fail := func(path string) func(*app) {
		now := time.Now()
		return func(a *app) {
			a.now, a.sleep = func() time.Time { return now }, func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
			a.http.Transport = transport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, path) {
					return nil, errors.New("bad\x1b[2J\u009b1m\u202ename")
				}
				return http.DefaultTransport.RoundTrip(r)
			})
		}
	}
	for name, tc := range map[string]struct {
		left time.Duration
		path string
		args []string
		code int
	}{
		"login":                {time.Hour, "/openid-configuration", []string{"login"}, exitError},
		"warning of token":     {30 * time.Second, "/token", []string{"token"}, 0},
		"token":                {-time.Hour, "/token", []string{"token"}, exitError},
		"warning of configure": {time.Hour, "/topology-auth", []string{"configure", "codex"}, 0},
		"whoami":               {time.Hour, "/topology-auth", []string{"whoami"}, 0},
		"device flow":          {time.Hour, "/token", []string{"login", "--device-flow"}, exitError},
	} {
		t.Run(name, func(t *testing.T) {
			home(t)
			p := newIDP(t)
			p.login()
			p.expire(tc.left)
			r := p.command(t.Context(), fail(tc.path), append(tc.args, "--gateway", p.gateway.URL)...)
			if has(t, r.out+r.errOut, "cannot reach", "bad [2J 1m name"); r.code != tc.code {
				t.Errorf("%+v", r)
			}
			plain(t, r.out+r.errOut)
		})
	}

	// The host names of a certificate are compared, and quoted in the error, before anybody asks who signed it. With roots of its own Go
	// does that itself on every system; macOS and Windows refuse such a certificate in words of their own.
	home(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"XXXXevil.example"}}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	must(t, err)
	der = bytes.Replace(der, []byte("XXXX"), []byte("\x1b[2J"), 1)
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	defer srv.Close()
	r := newIDP(t).command(t.Context(), func(a *app) {
		a.http.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}
	}, "login", "--gateway", strings.Replace(srv.URL, "127.0.0.1", "localhost", 1))
	if r.code != exitError || !strings.Contains(r.errOut, "evil.example") {
		t.Errorf("the certificate was not looked at: %+v", r)
	}
	plain(t, r.errOut)
}

// net/http quotes an answer that it cannot read, and a provider may repeat there what it was sent.
func TestNetworkErrorsHoldNoSecret(t *testing.T) {
	home(t)
	p := newIDP(t)
	p.login()
	p.expire(-time.Second)
	p.tokenHandler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://[x/?a b="+r.PostFormValue("refresh_token"))
		w.WriteHeader(http.StatusFound)
	}
	r := p.run("token") // looks for the secrets itself
	if has(t, r.errOut, "cannot reach", "Location"); r.code != exitError {
		t.Errorf("%+v", r)
	}
}
