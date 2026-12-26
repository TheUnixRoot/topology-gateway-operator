package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// batchAPI gives a mock the Batch API of a provider: one account that keeps its batches, newest last here.
type batchAPI struct {
	mu   sync.Mutex
	list []map[string]any
}

func newBatchAPI(m *mock) *batchAPI {
	p := &batchAPI{}
	m.on(p.serve)
	return p
}

func (p *batchAPI) add(m map[string]any) map[string]any {
	b := map[string]any{"id": fmt.Sprint("batch_", len(p.list)+1), "object": "batch", "status": "validating", "metadata": m}
	p.list = append(p.list, b)
	return b
}

func (p *batchAPI) serve(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/batches")
	if !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if rest == "" && r.Method == http.MethodPost {
		m, _ := body["metadata"].(map[string]any)
		oai.WriteJSON(w, 200, p.add(m))
		return true
	}
	find := func(id string) int {
		return slices.IndexFunc(p.list, func(b map[string]any) bool { return b["id"] == id })
	}
	if rest == "" {
		q := r.URL.Query()
		from, limit := 0, 20
		if after := q.Get("after"); after != "" {
			from = find(after) + 1
		}
		if n, err := strconv.Atoi(q.Get("limit")); err == nil {
			limit = n
		}
		to := min(from+limit, len(p.list))
		oai.WriteJSON(w, 200, map[string]any{"object": "list", "data": p.list[from:to], "has_more": to < len(p.list)})
		return true
	}
	id, cancel := strings.CutSuffix(strings.TrimPrefix(rest, "/"), "/cancel")
	i := find(id)
	if i < 0 {
		oai.WriteJSON(w, 404, map[string]any{"error": map[string]any{"message": "no such batch"}})
		return true
	}
	if cancel {
		p.list[i]["status"] = "cancelling"
	}
	oai.WriteJSON(w, 200, p.list[i])
	return true
}

func batchesOn(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }

// ids walks every page like the client libraries do: after = id of the last item.
func ids(t *testing.T, r *rig, limit int, headers ...string) (l []string) {
	t.Helper()
	after := ""
	for range 100 {
		res := r.get(fmt.Sprintf("/v1/batches?limit=%d%s", limit, after), headers...)
		if res.status != 200 {
			t.Fatalf("%d %s", res.status, res.raw)
		}
		data, _ := res.json["data"].([]any)
		if len(data) > limit {
			t.Errorf("%d batches on a page of %d", len(data), limit)
		}
		for _, x := range data {
			l = append(l, x.(map[string]any)["id"].(string))
		}
		if res.json["has_more"] != true {
			return l
		}
		if len(data) == 0 {
			t.Fatal("an empty page announces more")
		}
		after = "&after=" + url.QueryEscape(l[len(l)-1])
	}
	t.Fatal("endless list")
	return nil
}

func TestBatchListPagesThroughEveryProvider(t *testing.T) {
	a, b, c := newMock(t, "a"), newMock(t, "b"), newMock(t, "c")
	pa, _, pc := newBatchAPI(a), newBatchAPI(b), newBatchAPI(c)
	ba, bb, bc := backend(a), backend(b), backend(c)
	ba.Priority, bc.Priority = 300, 1 // the order of the pages does not depend on it
	r := start(t, batchesOn, ba, bb, bc)
	client := &turn{sn: r.srv.snap.Load(), tenant: tenantOf(r.cfg, httptest.NewRequest("GET", "/", nil))}
	var want []string
	for i := range 7 { // every other batch is somebody else's
		for name, p := range map[string]*batchAPI{"a": pa, "c": pc} {
			m := map[string]any{tenantTag: "somebody else"}
			if i%2 == 0 {
				m[tenantTag] = client.batchTag(r.cfg.Backend(name))
				want = append(want, name+"~batch_"+strconv.Itoa(i+1))
			}
			p.add(m)
		}
	}
	slices.Sort(want)
	for _, limit := range []int{1, 2, 3, 4, 5, 8, 100} {
		if got := ids(t, r, limit); !slices.Equal(got, want) {
			t.Errorf("limit %d: %v, want %v", limit, got, want)
		}
	}
	// A provider that is down is named and does not hide the ones after it.
	a.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool { w.WriteHeader(500); return true })
	if res := r.get("/v1/batches"); len(res.json["data"].([]any)) != 4 || fmt.Sprint(res.json["unavailable_backends"]) != "[a]" {
		t.Errorf("%s", res.raw)
	}
	for _, after := range []string{"batch_1", "nobody~batch_1", "a~", "a~x y"} {
		if res := r.get("/v1/batches?after=" + url.QueryEscape(after)); res.status != 400 || res.code() != "invalid_cursor" {
			t.Errorf("after=%s: %d %s", after, res.status, res.raw)
		}
	}
}

// A provider that announces more for ever must not keep the gateway busy for ever.
func TestBatchListIsBounded(t *testing.T) {
	m := newMock(t, "p")
	n := 0
	m.on(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) bool {
		n++ // the calls of one list come one after another
		oai.WriteJSON(w, 200, map[string]any{"data": []any{map[string]any{"id": fmt.Sprint("b", n)}}, "has_more": true})
		return true
	})
	r := start(t, batchesOn, backend(m))
	if res := r.get("/v1/batches"); res.json["has_more"] != false || fmt.Sprint(res.json["unavailable_backends"]) != "[p]" || len(m.seen("")) != maxListCalls {
		t.Errorf("%d calls: %s", len(m.seen("")), res.raw)
	}
}

func TestProviderBatchesAreTenantScoped(t *testing.T) {
	m := newMock(t, "p")
	p := newBatchAPI(m)
	r := start(t, func(c *config.GatewayConfig) { batchesOn(c); c.Auth.Required = true }, backend(m))
	r.file("secrets/"+config.GatewayKeysFile, "key-of-alice\nkey-of-bob\n")
	if _, err := r.srv.Reload(); err != nil {
		t.Fatal(err)
	}
	alice := []string{"Authorization", "Bearer key-of-alice", "X-Tenant-Id", "alice"}
	bob := []string{"Authorization", "Bearer key-of-bob", "X-Tenant-Id", "bob"}
	create := func(meta any, h []string) reply {
		return r.post("/v1/batches", map[string]any{"input_file_id": "file-1", "endpoint": "/v1/chat/completions", "metadata": meta}, h...)
	}
	made := create(map[string]any{"project": "alice-project", tenantTag: "forged"}, alice)
	if made.status != 200 || fmt.Sprint(made.json["metadata"]) != "map[project:alice-project]" {
		t.Fatalf("%d %s", made.status, made.raw)
	}
	if res := create(nil, bob); res.status != 200 || strings.Contains(res.raw, tenantTag) {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	if res := create("text", bob); res.status != 400 || res.code() != "invalid_metadata" {
		t.Errorf("%d %s", res.status, res.raw)
	}
	p.add(nil) // made outside the gateway

	path := "/v1/batches/p~batch_1"
	if got := ids(t, r, 5, alice...); !slices.Equal(got, []string{"p~batch_1"}) {
		t.Errorf("alice: %v", got)
	}
	if got := ids(t, r, 5, bob...); !slices.Equal(got, []string{"p~batch_2"}) {
		t.Errorf("bob: %v", got)
	}
	unknown := r.get("/v1/batches/p~batch_99", bob...)
	for name, res := range map[string]reply{"get": r.get(path, bob...), "cancel": r.post(path+"/cancel", nil, bob...), "get untagged": r.get("/v1/batches/p~batch_3", bob...)} {
		if res.status != 404 || res.raw != unknown.raw || res.code() != "batch_not_found" {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	for _, c := range m.seen("/v1/batches/batch_1/cancel") {
		t.Errorf("the provider got the cancel of another tenant: %v", c)
	}
	for name, res := range map[string]reply{"get": r.get(path, alice...), "cancel": r.post(path+"/cancel", nil, alice...)} {
		if res.status != 200 || res.json["id"] != "p~batch_1" || strings.Contains(res.raw, tenantTag) || !strings.Contains(res.raw, "alice-project") {
			t.Errorf("%s: %d %s", name, res.status, res.raw)
		}
	}
	// The provider sees neither the names of the tenants nor a digest that it could test guesses against.
	for _, c := range m.seen("") {
		contains(t, c.path, c.body, []string{"key-of", "forged", digest("t:alice"), digest("t:bob"), `"bob"`, `"alice"`})
	}
}

// The account at the provider, and its batches, stay the same when its token is replaced.
func TestProviderBatchesSurviveATokenRotation(t *testing.T) {
	m := newMock(t, "p")
	newBatchAPI(m)
	r := start(t, batchesOn, backend(m))
	h := []string{"X-Tenant-Id", "alice"}
	id := fmt.Sprint(r.post("/v1/batches", map[string]any{"input_file_id": "file-1"}, h...).json["id"])
	r.file("secrets/p", "another-"+backendToken)
	if changed, err := r.srv.Reload(); !changed || err != nil {
		t.Fatal(changed, err)
	}
	if res := r.get("/v1/batches/"+id, h...); res.status != 200 {
		t.Errorf("get: %d %s", res.status, res.raw)
	}
	if res := r.post("/v1/batches/"+id+"/cancel", nil, h...); res.status != 200 {
		t.Errorf("cancel: %d %s", res.status, res.raw)
	}
	if got := ids(t, r, 5, h...); len(got) != 1 {
		t.Errorf("list: %v", got)
	}
}

// With its own credential a client has its own account: nothing is added, and nothing is hidden.
func TestPassthroughBatchesAreNotTagged(t *testing.T) {
	m := newMock(t, "p")
	newBatchAPI(m)
	b := backend(m)
	b.Auth = config.AuthPassthrough
	r := start(t, batchesOn, b)
	h := []string{"X-Upstream-Authorization", "Bearer mine", "X-Tenant-Id", "alice"}
	r.post("/v1/batches", map[string]any{"input_file_id": "file-1"}, h...)
	if c := m.seen("/v1/batches"); len(c) != 1 || strings.Contains(c[0].body, "metadata") {
		t.Errorf("%v", c)
	}
	h[3] = "another-name"
	if res := r.post("/v1/batches/p~batch_1/cancel", nil, h...); res.status != 200 || res.json["status"] != "cancelling" || len(m.seen("")) != 2 {
		t.Errorf("%d %s", res.status, res.raw)
	}
	if got := ids(t, r, 5, h...); len(got) != 1 {
		t.Errorf("%v", got)
	}
}

// The id and the cursor end up in a URL at the provider, so they must look like ids.
func TestBatchURLsCarryNoPersonalData(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, batchesOn, backend(m))
	for _, id := range []string{dni, iban, "paciente con VIH", "a/b", "..", strings.Repeat("a", 257), email} {
		id = url.PathEscape("cloud~" + id)
		if res := r.get("/v1/batches/" + id); res.status != 404 {
			t.Errorf("get %s: %d", id, res.status)
		}
		if res := r.post("/v1/batches/"+id+"/cancel", nil); res.status != 404 {
			t.Errorf("cancel %s: %d", id, res.status)
		}
		if res := r.get("/v1/batches?after=" + id); res.status != 400 {
			t.Errorf("list after %s: %d", id, res.status)
		}
	}
	if c := m.seen(""); len(c) != 0 {
		t.Errorf("%v", c)
	}
}

func TestTaskListHasMore(t *testing.T) {
	r, _ := startBatch(t, nil, backend(newMock(t, "cloud")))
	for _, x := range []string{"one", "two"} {
		r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": chat(x)})
	}
	for limit, more := range map[int]bool{1: true, 2: false, 3: false} {
		if l := r.get(fmt.Sprint("/v1/batch/tasks?limit=", limit)); l.json["has_more"] != more {
			t.Errorf("2 tasks, limit %d: has_more = %v", limit, l.json["has_more"])
		}
	}
}

// A reload that disables the store can come after the route was checked and before the handler takes its snapshot.
func TestTaskHandlersSurviveAReloadWithoutAStore(t *testing.T) {
	r := start(t, batchesOn, backend(newMock(t, "cloud")))
	for name, h := range map[string]http.HandlerFunc{"create": r.srv.handleTaskCreate, "list": r.srv.handleTaskList, "get": r.srv.handleTaskGet, "delete": r.srv.handleTaskDelete} {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(http.MethodPost, "/v1/batch/tasks", strings.NewReader(`{"body":{"messages":[{"role":"user","content":"x"}]}}`)))
		if w.Code != 404 || !strings.Contains(w.Body.String(), "endpoint_disabled") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
