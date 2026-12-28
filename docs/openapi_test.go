package docs

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/telemetry"
)

type object = map[string]any

func load(t *testing.T) object {
	t.Helper()
	raw, err := OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc object
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// resolve follows a local JSON pointer.
func resolve(doc object, ref string) (any, error) {
	path, ok := strings.CutPrefix(ref, "#/")
	if !ok {
		return nil, fmt.Errorf("%q is not a local reference", ref)
	}
	var v any = doc
	for _, k := range strings.Split(path, "/") {
		m, _ := v.(object)
		if v, ok = m[strings.NewReplacer("~1", "/", "~0", "~").Replace(k)]; !ok {
			return nil, fmt.Errorf("%q does not resolve", ref)
		}
	}
	return v, nil
}

// deref returns the object behind a possible $ref.
func deref(t *testing.T, doc object, v any) object {
	t.Helper()
	m, _ := v.(object)
	if ref, ok := m["$ref"].(string); ok {
		r, err := resolve(doc, ref)
		if err != nil {
			t.Fatal(err)
		}
		return deref(t, doc, r)
	}
	return m
}

func walk(v any, path string, f func(path string, m object)) {
	switch x := v.(type) {
	case object:
		f(path, x)
		for k, e := range x {
			walk(e, path+"/"+k, f)
		}
	case []any:
		for i, e := range x {
			walk(e, fmt.Sprintf("%s/%d", path, i), f)
		}
	}
}

type operation struct {
	key, path string // key is "GET /path"
	op, item  object
}

func operations(doc object) (out []operation) {
	paths, _ := doc["paths"].(object)
	for p, v := range paths {
		item := v.(object)
		for m, o := range item {
			if m != "parameters" && m != "servers" {
				out = append(out, operation{strings.ToUpper(m) + " " + p, p, o.(object), item})
			}
		}
	}
	return out
}

func TestConversion(t *testing.T) {
	doc := load(t)
	if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.1") {
		t.Errorf("openapi = %q", v)
	}
	if title := doc["info"].(object)["title"]; title != "Topology Gateway API" {
		t.Errorf("title = %v", title)
	}
	var fromYAML object
	if err := yaml.Unmarshal(OpenAPIYAML(), &fromYAML); err != nil || !reflect.DeepEqual(fromYAML, doc) {
		t.Errorf("the YAML and the JSON differ (%v)", err)
	}
	a, _ := OpenAPIJSON() // a caller that edits its copy must not change the cached document
	y := OpenAPIYAML()
	a[0], y[0] = 'x', 'x'
	if b, _ := OpenAPIJSON(); b[0] != '{' || OpenAPIYAML()[0] == 'x' {
		t.Error("the cached document is shared with the callers")
	}
}

func TestReferences(t *testing.T) {
	doc := load(t)
	used := map[string]bool{}
	walk(doc, "", func(path string, m object) {
		if ref, ok := m["$ref"].(string); ok {
			used[ref] = true
			if _, err := resolve(doc, ref); err != nil {
				t.Errorf("%s: %v", path, err)
			}
		}
		for k, v := range m {
			// An unquoted comma inside {flow: text, like this} turns the rest of the text into a key without value.
			if v == nil && k != "param" {
				t.Errorf("%s: key %q has no value", path, k)
			}
		}
	})
	documented := map[string]bool{"schemas/ChatCompletionChunk": true, "schemas/Event": true} // payloads of event streams
	for kind, v := range doc["components"].(object) {
		if kind == "securitySchemes" {
			continue
		}
		for name := range v.(object) {
			if key := kind + "/" + name; !used["#/components/"+key] && !documented[key] {
				t.Errorf("component %s is not used", key)
			}
		}
	}
}

func TestOperations(t *testing.T) {
	doc := load(t)
	admin := []string{"GET /healthz", "GET /readyz", "GET /metrics", "GET /api/v1/openapi.json", "GET /api/v1/status", "GET /api/v1/backends",
		"GET /api/v1/domains", "GET /api/v1/cards", "GET /api/v1/loras", "GET /api/v1/guard", "GET /api/v1/batch/stats", "GET /api/v1/teams",
		"GET /api/v1/events/stream", "POST /api/v1/reload"}
	want := append([]string{"POST /v1/chat/completions", "POST /v1/chat/routing-preview", "GET /v1/models",
		"POST /v1/responses", "POST /v1/messages", "POST /v1/messages/count_tokens", "GET /.well-known/topology-auth", "POST /v1/systemone",
		"POST /v1/decisions", "POST /v1/images/generations", "POST /v1/batches", "GET /v1/batches", "GET /v1/batches/{id}",
		"POST /v1/batches/{id}/cancel", "POST /v1/batch/tasks", "GET /v1/batch/tasks", "GET /v1/batch/tasks/{id}", "DELETE /v1/batch/tasks/{id}"}, admin...)

	tags := map[string]bool{}
	for _, v := range doc["tags"].([]any) {
		tags[v.(object)["name"].(string)] = true
	}
	var got []string
	ids := map[string]string{}
	for _, o := range operations(doc) {
		got = append(got, o.key)
		id, _ := o.op["operationId"].(string)
		if id == "" || ids[id] != "" {
			t.Errorf("%s: operationId %q is empty or also used by %q", o.key, id, ids[id])
		}
		ids[id] = o.key
		if s, _ := o.op["summary"].(string); s == "" {
			t.Errorf("%s: no summary", o.key)
		}
		l, _ := o.op["tags"].([]any)
		if len(l) == 0 {
			t.Errorf("%s: no tags", o.key)
		}
		tag, port := "Data plane", ":8080"
		if slices.Contains(admin, o.key) {
			tag, port = "Admin", ":9090"
		}
		for _, x := range l {
			if x != tag || !tags[tag] {
				t.Errorf("%s: tag %v, want %s", o.key, x, tag)
			}
		}
		servers, ok := o.item["servers"].([]any)
		if !ok {
			servers, _ = doc["servers"].([]any)
		}
		if len(servers) != 1 || !strings.HasSuffix(servers[0].(object)["url"].(string), port) {
			t.Errorf("%s: servers %v, want port %s", o.key, servers, port)
		}

		res, _ := o.op["responses"].(object)
		ok = false
		for code, r := range res {
			ok = ok || code[0] == '2'
			if d, _ := deref(t, doc, r)["description"].(string); d == "" {
				t.Errorf("%s: response %s has no description", o.key, code)
			}
		}
		if !ok {
			t.Errorf("%s: no successful response", o.key)
		}

		// Every variable of the path is a required path parameter and nothing else is.
		var vars, params []string
		for _, m := range regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(o.path, -1) {
			vars = append(vars, m[1])
		}
		shared, _ := o.item["parameters"].([]any)
		own, _ := o.op["parameters"].([]any)
		for _, p := range slices.Concat(shared, own) {
			if p := deref(t, doc, p); p["in"] == "path" {
				if p["required"] != true {
					t.Errorf("%s: path parameter %v is not required", o.key, p["name"])
				}
				params = append(params, p["name"].(string))
			}
		}
		if !slices.Equal(vars, params) {
			t.Errorf("%s: path variables %v, parameters %v", o.key, vars, params)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("operations\n got %v\nwant %v", got, want)
	}
}

func TestChatContract(t *testing.T) {
	doc := load(t)
	op := doc["paths"].(object)["/v1/chat/completions"].(object)["post"].(object)
	var params []string
	for _, p := range op["parameters"].([]any) {
		params = append(params, deref(t, doc, p)["name"].(string))
	}
	if want := []string{"X-Dry-Run", "X-Tenant-Id", "X-Session-Id", "X-Execution-Mode", "X-Upstream-Authorization"}; !slices.Equal(params, want) {
		t.Errorf("headers %v, want %v", params, want)
	}
	res := op["responses"].(object)
	ok := res["200"].(object)
	for _, ct := range []string{"application/json", "text/event-stream"} {
		if _, found := ok["content"].(object)[ct]; !found {
			t.Errorf("200 has no %s", ct)
		}
	}
	for _, h := range []string{"Domain", "Subdomain", "Tier", "Backend", "LoRA", "Cards", "Fallback", "Routing-Mode", "PII-Redacted", "Guard-Action", "Config-Hash"} {
		if deref(t, doc, ok["headers"].(object)["X-Topology-"+h])["schema"] == nil {
			t.Errorf("header X-Topology-%s is not documented", h)
		}
	}
	for _, code := range strings.Fields("400 401 404 413 415 429 451 502 503 504") {
		c, _ := deref(t, doc, res[code])["content"].(object)
		j, _ := c["application/json"].(object)
		if s, _ := j["schema"].(object); s["$ref"] != "#/components/schemas/Error" {
			t.Errorf("%s does not use the error envelope", code)
		}
	}
}

func TestErrorCodes(t *testing.T) {
	doc := load(t)
	examples := map[string]bool{} // codes shown in the examples of the error responses
	walk(doc["components"].(object)["responses"], "", func(path string, m object) {
		if c, ok := m["code"].(string); ok {
			examples[c] = true
			if m["message"] == nil || m["type"] == nil {
				t.Errorf("%s: incomplete envelope", path)
			}
			if _, ok := m["param"]; !ok {
				t.Errorf("%s: incomplete envelope", path)
			}
		}
	})
	code := deref(t, doc, object{"$ref": "#/components/schemas/Error"})["properties"].(object)["error"].(object)["properties"].(object)["code"].(object)
	for _, c := range strings.Fields(`invalid_json unauthorized request_too_large unsupported_encoding gdpr_art9_blocked tool_loop_detected
		identical_request_loop request_cost_exceeded no_backend_available backends_unavailable upstream_failed upstream_timeout
		lora_adapter_unavailable endpoint_disabled task_not_found batch_store_unavailable
		endpoint_not_allowed budget_exceeded`) {
		if !examples[c] {
			t.Errorf("no example for %s", c)
		}
		if !slices.Contains(code["examples"].([]any), any(c)) || !strings.Contains(code["description"].(string), "`"+c+"`") {
			t.Errorf("%s is not listed in the Error schema", c)
		}
	}
}

// The admin schemas are the contract of dashboards: a field that appears, disappears or changes its name must be deliberate.
func TestAdminSchemas(t *testing.T) {
	doc := load(t)
	for path, want := range map[string]string{
		"Status":                    "name namespace version configHash loadedAt uptimeSeconds routing endpoints counts cache requests lastReload degraded",
		"Status.routing":            "mode effectiveMode embeddingBackend embeddingModel vsrEnabled centroidsReady centroidsTotal",
		"Status.endpoints":          "chat responses messages systemOne images batch offpeak",
		"Status.counts":             "backends domains cards loras teams",
		"Status.cache":              "hits misses entries pins",
		"Status.requests":           "total byStatus",
		"Status.lastReload":         "ok time error",
		"BackendList":               "items",
		"BackendList.items":         "name host local tier priority protocol auth capabilities models credentialReady breaker requests failures failoversFrom",
		"Backend.models":            "chat vision diffusion embeddings decision responses messages",
		"Backend.breaker":           "state consecutiveFailures openUntil",
		"DomainList":                "defaultDomain items",
		"DomainList.items":          "name description keywords preferredTier lora centroid requests subdomains",
		"Domain.centroid":           "ready dimensions",
		"Domain.subdomains":         "name description keywords lora centroid",
		"Subdomain.centroid":        "ready dimensions",
		"CardList":                  "maxTokensPerRequest items",
		"CardList.items":            "name scope trigger slot priority maxTokenBudget estimatedTokens contentHash centroid activations",
		"Card.scope":                "domains subdomains tiers executionModes",
		"Card.trigger":              "mode keywords minScore examples",
		"Card.centroid":             "ready dimensions",
		"LoRAList.items":            "name backend adapterName injectionMode headerName version fallbackPolicy uses fallbacks",
		"Guard":                     "name failMode pii art9 finops loopGuard counters",
		"Guard.pii":                 "redact rehydrateResponse skipForLocalBackends",
		"Guard.art9":                "block threshold allowOnLocalBackends disabledCategories extraRules",
		"Guard.finops":              "maxReqCostUSD",
		"Guard.loopGuard":           "maxToolRepeats maxIdenticalRequests windowSeconds detectTextStreamLoops",
		"Guard.counters":            "piiRedactions art9Blocks blocks streamLoops",
		"BatchStats":                "enabled offpeak available pending running completed failed oldestPendingSeconds lastDrain draining windowOpen",
		"TeamList":                  "oidc items",
		"TeamList.items":            "name priority match access budget",
		"Team.match":                "oidcGroups oidcSubjects default",
		"Team.access":               "maxTier allowedDomains allowedEndpoints maxReqCostUSD",
		"Team.budget":               "state action maxTier window limitUSD spendUSD utilizationPct",
		"ReloadResult":              "ok changed configHash error",
		"RoutingPreview":            "domain subdomain secondary hybrid tier tierReason difficultyScore signals routingMode routingFallback score margin pinned cache vision agentic backend model candidates lora cards cardsDropped cardTokens guard estimatedCostUSD messages configHash",
		"RoutingPreview.candidates": "backend tier local breaker",
		"RoutingPreview.cards":      "name slot tokens truncated reason",
		"RoutingPreview.guard":      "action piiRedacted pii art9 art9Categories localOnly",
	} {
		name, field, _ := strings.Cut(path, ".")
		s := deref(t, doc, object{"$ref": "#/components/schemas/" + name})
		if field != "" {
			s = deref(t, doc, s["properties"].(object)[field])
			if items, ok := s["items"]; ok {
				s = deref(t, doc, items)
			}
		}
		checkFields(t, path, s, strings.Fields(want))
	}
}

func TestEventSchemaMatchesTheBus(t *testing.T) {
	doc := load(t)
	var want []string
	typ := reflect.TypeFor[telemetry.Event]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		want = append(want, name)
	}
	checkFields(t, "Event", deref(t, doc, object{"$ref": "#/components/schemas/Event"}), want)
}

func checkFields(t *testing.T, name string, schema object, want []string) {
	t.Helper()
	props, _ := schema["properties"].(object)
	var got []string
	for k := range props {
		got = append(got, k)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s has the fields\n     %v\nwant %v", name, got, want)
	}
	required, _ := schema["required"].([]any)
	for _, r := range required {
		if _, ok := props[r.(string)]; !ok {
			t.Errorf("%s: required field %v is not a property", name, r)
		}
	}
}
