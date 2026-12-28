package authtest_test

import (
	"net/http"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth/authtest"
)

func TestProvider(t *testing.T) {
	p := authtest.New(t, "ES256", "EdDSA", "RS256")
	p.Handle("POST /token", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	p.SetMetadata("token_endpoint", p.URL+"/token")
	if r, err := http.Post(p.URL+"/token", "", nil); err != nil || r.StatusCode != http.StatusTeapot {
		t.Errorf("%v %v", r, err)
	}
	v := auth.New(p.Config(), auth.Options{})
	old := p.Issue(map[string]any{"email": "ada@example.com", "iat": nil})
	for range 2 {
		for _, token := range []string{p.Issue(map[string]any{"sub": "ada"}), p.IssueWith("EdDSA", nil, nil), p.IssueWith("RS256", map[string]any{"kid": nil}, nil)} {
			if _, err := v.Verify(t.Context(), token); err != nil {
				t.Error(err)
			}
		}
		p.Rotate()
	}
	if _, err := v.Verify(t.Context(), old); err == nil {
		t.Error("a key survives its rotation")
	}
	if p.Fetches() != 2 || p.Discoveries() != 2 {
		t.Errorf("%d fetches, %d discoveries", p.Fetches(), p.Discoveries())
	}
	p.SetDown(true)
	if r, err := http.Get(p.URL + "/keys"); err != nil || r.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("%v %v", r, err)
	}
}
