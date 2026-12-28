package gateway

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/docs"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

type spec map[string]any

func at(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

func (s spec) resolve(v any) map[string]any {
	m, _ := v.(map[string]any)
	for {
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		m, _ = at(map[string]any(s), strings.Split(strings.TrimPrefix(ref, "#/"), "/")...).(map[string]any)
	}
}

// check validates the subset of JSON Schema that docs/openapi.yaml uses. It is stricter than the standard: a property that the
// schema does not name is an error, so the document cannot fall behind the code.
func (s spec) check(schema, v any, where string) (errs []string) {
	sc := s.resolve(schema)
	bad := func(f string, a ...any) { errs = append(errs, where+": "+fmt.Sprintf(f, a...)) }
	for _, k := range []string{"oneOf", "anyOf"} {
		if l, ok := sc[k].([]any); ok {
			var all []string
			for _, o := range l {
				e := s.check(o, v, where)
				if len(e) == 0 {
					return nil
				}
				all = append(all, e...)
			}
			return all
		}
	}
	if l, ok := sc["allOf"].([]any); ok {
		merged := map[string]any{"type": "object", "properties": map[string]any{}, "required": []any{}}
		for _, o := range append(l, map[string]any{"properties": sc["properties"], "required": sc["required"]}) {
			r := s.resolve(o)
			if p, ok := r["properties"].(map[string]any); ok {
				for k, x := range p {
					merged["properties"].(map[string]any)[k] = x
				}
			}
			if q, ok := r["required"].([]any); ok {
				merged["required"] = append(merged["required"].([]any), q...)
			}
			if a, ok := r["additionalProperties"]; ok {
				merged["additionalProperties"] = a
			}
		}
		sc = merged
	}
	var kinds []any
	switch x := sc["type"].(type) {
	case string:
		kinds = []any{x}
	case []any:
		kinds = x
	}
	kind := "null"
	switch x := v.(type) {
	case bool:
		kind = "boolean"
	case string:
		kind = "string"
	case []any:
		kind = "array"
	case map[string]any:
		kind = "object"
	case float64:
		if kind = "number"; x == math.Trunc(x) && !slices.Contains(kinds, "number") {
			kind = "integer"
		}
	}
	if len(kinds) > 0 && !slices.Contains(kinds, any(kind)) {
		bad("is %s, want %v", kind, kinds)
		return errs
	}
	if en, ok := sc["enum"].([]any); ok && !slices.Contains(en, v) {
		bad("%v is not one of %v", v, en)
	}
	switch x := v.(type) {
	case []any:
		for i, e := range x {
			errs = append(errs, s.check(sc["items"], e, fmt.Sprintf("%s[%d]", where, i))...)
		}
	case map[string]any:
		props, _ := sc["properties"].(map[string]any)
		req, _ := sc["required"].([]any)
		for _, k := range req {
			if _, ok := x[k.(string)]; !ok {
				bad("lacks %s", k)
			}
		}
		for k, e := range x {
			if p, ok := props[k]; ok {
				errs = append(errs, s.check(p, e, where+"."+k)...)
			} else if add, isSchema := sc["additionalProperties"].(map[string]any); isSchema {
				errs = append(errs, s.check(add, e, where+"."+k)...)
			} else if len(props) > 0 && sc["additionalProperties"] != true {
				bad("has the undocumented property %s", k)
			}
		}
	}
	return errs
}

// Every answer the gateway builds itself must match the published contract.
func TestAnswersMatchTheOpenAPIDocument(t *testing.T) {
	raw, err := docs.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var s spec
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	m, broken := newMock(t, "cloud"), newMock(t, "broken")
	bb := backend(broken, "chat")
	bb.Priority = 1
	broken.on(func(w writer, _ *request, _ map[string]any) bool { w.WriteHeader(500); return true })
	r, _ := startBatch(t, func(c *config.GatewayConfig) {
		c.LoRAs = []config.LoRA{{Name: "sre", Backend: "cloud", AdapterName: "sre-v1"}}
		c.Domains[0].Subdomains = []config.Subdomain{{Name: "gpu", Keywords: []string{"xid"}, LoRA: "sre"}}
		c.Policy.LoopGuard.MaxIdenticalRequests = 3
	}, backend(m), bb)
	task := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat("later")})
	id, _ := task.json["id"].(string)
	for range 4 {
		r.post("/v1/chat/completions", chat("kubernetes xid "+email))
	}
	r.post("/v1/chat/completions", chat(health))
	s.match(t, id, []exchange{
		{"GET", r.admin.URL, "/api/v1/status", "200", nil},
		{"GET", r.admin.URL, "/api/v1/backends", "200", nil},
		{"GET", r.admin.URL, "/api/v1/domains", "200", nil},
		{"GET", r.admin.URL, "/api/v1/cards", "200", nil},
		{"GET", r.admin.URL, "/api/v1/loras", "200", nil},
		{"GET", r.admin.URL, "/api/v1/guard", "200", nil},
		{"GET", r.admin.URL, "/api/v1/batch/stats", "200", nil},
		{"POST", r.admin.URL, "/api/v1/reload", "200", nil},
		{"GET", r.admin.URL, "/healthz", "200", nil},
		{"GET", r.admin.URL, "/readyz", "200", nil},
		{"GET", r.data.URL, "/v1/models", "200", nil},
		{"POST", r.data.URL, "/v1/chat/routing-preview", "200", chat("kubernetes xid 79 " + email)},
		{"POST", r.data.URL, "/v1/chat/completions", "200", chat("first")},
		{"POST", r.data.URL, "/v1/chat/completions", "400", map[string]any{}},
		{"POST", r.data.URL, "/v1/chat/completions", "451", chat(health)},
		{"POST", r.data.URL, "/v1/chat/completions", "429", chat("costly", "max_tokens", 1e9)},
		{"POST", r.data.URL, "/v1/systemone", "200", decision("x")},
		{"POST", r.data.URL, "/v1/images/generations", "200", map[string]any{"prompt": "a cat"}},
		{"POST", r.data.URL, "/v1/batch/tasks", "202", map[string]any{"endpoint": "images", "body": map[string]any{"prompt": "a cat"}}},
		{"GET", r.data.URL, "/v1/batch/tasks", "200", nil},
		{"GET", r.data.URL, "/v1/batch/tasks/{id}", "200", nil},
		{"GET", r.data.URL, "/v1/batches", "200", nil},
		{"DELETE", r.data.URL, "/v1/batch/tasks/{id}", "200", nil},
		{"GET", r.data.URL, "/v1/batch/tasks/{id}", "404", nil},
	})
	s.events(t, r)
}

func (s spec) events(t *testing.T, r *rig) {
	t.Helper()
	for _, e := range r.srv.bus.Recent(100) {
		b, _ := json.Marshal(e)
		var v any
		_ = json.Unmarshal(b, &v)
		for _, x := range s.check(map[string]any{"$ref": "#/components/schemas/Event"}, v, "event "+e.Type) {
			t.Error(x)
		}
	}
}

type exchange struct {
	method, url, path, status string
	body                      any
}

// match sends the requests and compares the answers with the document.
func (s spec) match(t *testing.T, id string, l []exchange, send ...string) {
	t.Helper()
	documented, _ := json.Marshal(at(map[string]any(s), "components", "headers"))
	headers := strings.ToLower(string(documented))
	for _, tc := range l {
		name := tc.method + " " + tc.path + " " + tc.status
		op := at(map[string]any(s), "paths", tc.path, strings.ToLower(tc.method))
		if op == nil {
			t.Errorf("%s is not documented", name)
			continue
		}
		schema := at(s.resolve(at(op, "responses", tc.status)), "content", "application/json", "schema")
		if schema == nil {
			t.Errorf("%s: no JSON schema", name)
			continue
		}
		res := do(t, tc.method, tc.url+strings.Replace(tc.path, "{id}", id, 1), tc.body, send...)
		if fmt.Sprint(res.status) != tc.status {
			t.Errorf("%s: got %d %s", name, res.status, res.raw)
			continue
		}
		for _, e := range s.check(schema, res.json, name) {
			t.Error(e)
		}
		for h := range res.header {
			if strings.HasPrefix(h, "X-Topology-") && !strings.Contains(headers, strings.ToLower(h)) {
				t.Errorf("%s: header %s is not documented", name, h)
			}
		}
	}
}

func TestV2AnswersMatchTheOpenAPIDocument(t *testing.T) {
	raw, err := docs.OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var s spec
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	l := teams(func(e, _ *config.Team) { e.Budget = budgetOf(config.BudgetSoft, config.ActionDowngrade, "base") })
	r, p := sso(t, l, nil, agentBackend(newAgentMock(t, "cloud"), "/v1/chat/completions"))
	resp, msg := agentBody("/v1/responses", "hello"), agentBody("/v1/messages", "hello")
	s.match(t, "", []exchange{
		{"GET", r.admin.URL, "/api/v1/teams", "200", nil},
		{"GET", r.admin.URL, "/api/v1/status", "200", nil},
		{"GET", r.data.URL, "/.well-known/topology-auth", "200", nil},
		{"POST", r.data.URL, "/v1/responses", "200", resp},
		{"POST", r.data.URL, "/v1/responses", "400", map[string]any{}},
		{"POST", r.data.URL, "/v1/messages", "200", msg},
		{"POST", r.data.URL, "/v1/messages", "400", map[string]any{}},
		{"POST", r.data.URL, "/v1/messages", "451", agentBody("/v1/messages", health)},
		{"POST", r.data.URL, "/v1/messages/count_tokens", "200", msg},
	}, bearer(p, "ana", "eng")...)
	s.match(t, "", []exchange{
		{"POST", r.data.URL, "/v1/responses", "403", resp},
		{"POST", r.data.URL, "/v1/messages", "403", msg},
	}, bearer(p, "bo", "contractors")...)
	s.match(t, "", []exchange{
		{"POST", r.data.URL, "/v1/responses", "401", resp},
		{"POST", r.data.URL, "/v1/messages", "401", msg},
	})
	s.events(t, r)
}
