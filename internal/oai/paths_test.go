package oai

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestCleanPaths(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := CleanPaths(mux)
	for p, want := range map[string]int{
		"/": 204, "/v1/models": 204, "/v1/models/": 204, "/v1/a..b": 204, "/v1/a%20b": 204,
		"": 404, "//": 404, "//v1/models": 404, "/v1//models": 404, "/v1/models//": 404, "/v1/./models": 404, "/v1/../models": 404, "/v1/..": 404, "v1": 404,
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.URL = &url.URL{Path: p}
		if s, err := url.PathUnescape(p); err == nil {
			r.URL.Path = s
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%q: %d, want %d", p, w.Code, want)
		}
		if want == 404 && (w.Header().Get("Content-Type") != "application/json" || !strings.Contains(w.Body.String(), `"code":"not_found"`)) {
			t.Errorf("%q: %v %s", p, w.Header(), w.Body)
		}
	}
}
