package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/budget"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// The real verifier and the real PromQL client accept what the mock says.
func TestEnterpriseServices(t *testing.T) {
	m := newMock("idp")
	srv := httptest.NewUnstartedServer(nil)
	m.issuer = "http://" + srv.Listener.Addr().String() + "/idp"
	srv.Config.Handler = m.handler()
	srv.Start()
	defer srv.Close()

	_, token := do(t, srv, "GET", "/__token?sub=ana&groups=eng,ops", "")
	v := auth.New(config.OIDC{IssuerURL: m.issuer, Audience: "topology-gateway", AllowedAlgorithms: []string{"ES256"}, UsernameClaim: "email", GroupsClaim: "groups"}, auth.Options{})
	id, err := v.Verify(context.Background(), string(token))
	if err != nil || id.User != "ana@corp.example" || strings.Join(id.Groups, " ") != "eng ops" {
		t.Errorf("%+v %v", id, err)
	}
	_, token = do(t, srv, "GET", "/__token?sub=ana&ttl=-3600", "")
	if _, err := v.Verify(context.Background(), string(token)); err == nil {
		t.Error("an expired token is accepted")
	}

	do(t, srv, "POST", "/__spend?team=eng&usd=42.5", "")
	q := budget.Query{Expr: "sum(increase(topology_gateway_cost_usd_total{}[24h]))"}
	if got, err := budget.NewClient().Spend(context.Background(), srv.URL, "", q); err != nil || got["eng"] != 42.5 {
		t.Errorf("%v %v", got, err)
	}
	do(t, srv, "POST", "/__spend?down=true", "")
	if _, err := budget.NewClient().Spend(context.Background(), srv.URL, "", q); err == nil {
		t.Error("down")
	}
	if status, raw := do(t, srv, "POST", "/v1/responses", `{"stream":true,"input":[{"role":"user","content":"hi"}]}`); status != 200 || !strings.Contains(string(raw), `"response.completed"`) {
		t.Errorf("%d %s", status, raw)
	}
	if status, raw := do(t, srv, "POST", "/v1/messages", `{"max_tokens":1,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "Anthropic-Version", "2023-06-01"); status != 200 || !strings.Contains(string(raw), "message_stop") {
		t.Errorf("%d %s", status, raw)
	}
}
