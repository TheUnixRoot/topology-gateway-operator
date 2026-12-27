package cli

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
