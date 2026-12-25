package gateway

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/upstream"
)

// ---- /v1/batches: the native batch API of a provider

// idSep joins the backend name and the provider's id. The gateway is stateless, so the id itself has to say who owns it.
const idSep = "~"

func (s *Server) handleBatchCreate(w http.ResponseWriter, r *http.Request) {
	t := s.newTurn(guard.EndpointBatches, config.CapBatch)
	t.mode, t.batchMode = config.ModeBatch, config.BatchProvider
	body, e := readBody(w, r)
	if e != nil {
		t.fail(w, e)
		return
	}
	t.fromHTTP(r, body)
	t.stream, t.pin = false, ""
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	if id, _ := body["input_file_id"].(string); id != "" && t.action == guard.Allow {
		t.action = actionUninspected // the file went straight to the provider, the gateway never saw it
	}
	if cs := t.candidates(); body["input_file_id"] != nil && len(cs) > 1 {
		t.allow = func(b *config.Backend) bool { return b.Name == cs[0].Name } // no other provider has that file
	}
	res, e := t.call(r.Context())
	if e != nil {
		t.fail(w, e)
		return
	}
	t.headers(w.Header(), res)
	s.relayBatch(w, t, res)
}

// relayBatch answers with a batch object of the provider, with the id made routable.
func (s *Server) relayBatch(w http.ResponseWriter, t *turn, res *upstream.Result) {
	out, _ := t.rehydrate(res.Status, res.Body)
	if m, err := oai.DecodeObject(out); err == nil && res.Status < 400 {
		ownBatch(m, res.Backend.Name)
		out = oai.Encode(m)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.Status)
	_, _ = w.Write(out)
	t.finish(res.Status)
}

func ownBatch(m map[string]any, backend string) {
	if id, _ := m["id"].(string); id != "" {
		m["id"] = backend + idSep + id
	}
}

// batchTurn prepares a call about one existing batch.
func (s *Server) batchTurn(r *http.Request) (*turn, string, *oai.Error) {
	t := s.newTurn(guard.EndpointBatches, config.CapBatch)
	t.mode, t.batchMode = config.ModeBatch, config.BatchProvider
	t.fromHTTP(r, nil)
	name, id, ok := strings.Cut(r.PathValue("id"), idSep)
	if !ok || id == "" || strings.ContainsAny(id, "/?#") || strings.Contains(id, "..") {
		return t, "", &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "batch_not_found", Message: "Unknown batch."}
	}
	t.allow = func(b *config.Backend) bool { return b.Name == name }
	if len(t.candidates()) == 0 {
		return t, "", &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "batch_not_found", Message: "Unknown batch."}
	}
	return t, id, nil
}

func (s *Server) batchAction(w http.ResponseWriter, r *http.Request, method, suffix string) {
	t, id, e := s.batchTurn(r)
	if e != nil {
		t.fail(w, e)
		return
	}
	b := t.candidates()[0]
	res, err := t.sn.client.Do(r.Context(), upstream.Call{Requirement: t.requirement(), Method: method, ClientAuth: t.clientAuth,
		Path: strings.TrimRight(b.Batch.ProviderEndpoint, "/") + "/" + url.PathEscape(id) + suffix})
	if err != nil {
		t.fail(w, asError(err))
		return
	}
	t.ev.Backend = res.Backend.Name
	t.headers(w.Header(), res)
	s.relayBatch(w, t, res)
}

func (s *Server) handleBatchGet(w http.ResponseWriter, r *http.Request) {
	s.batchAction(w, r, http.MethodGet, "")
}

func (s *Server) handleBatchCancel(w http.ResponseWriter, r *http.Request) {
	s.batchAction(w, r, http.MethodPost, "/cancel")
}

// handleBatchList merges the batches of every provider. The cursor names a backend, so a page after it stays on that backend.
func (s *Server) handleBatchList(w http.ResponseWriter, r *http.Request) {
	t := s.newTurn(guard.EndpointBatches, config.CapBatch)
	t.mode, t.batchMode = config.ModeBatch, config.BatchProvider
	t.fromHTTP(r, nil)
	limit := pageLimit(r)
	only, after, paged := strings.Cut(r.URL.Query().Get("after"), idSep)
	data, unavailable, more := []any{}, []string{}, false
	for _, b := range t.candidates() {
		if paged && b.Name != only {
			continue
		}
		q := url.Values{"limit": {strconv.Itoa(limit)}}
		if paged {
			q.Set("after", after)
		}
		name := b.Name
		req := t.requirement()
		req.Allow = func(b *config.Backend) bool { return b.Name == name }
		res, err := t.sn.client.Do(r.Context(), upstream.Call{Requirement: req, Method: http.MethodGet, ClientAuth: t.clientAuth,
			Path: strings.TrimRight(b.Batch.ProviderEndpoint, "/") + "?" + q.Encode()})
		if err != nil || res.Status >= 400 {
			unavailable = append(unavailable, name)
			continue
		}
		m, _ := oai.DecodeObject(res.Body)
		l, _ := m["data"].([]any)
		for _, e := range l {
			if o, ok := e.(map[string]any); ok {
				ownBatch(o, name)
				data = append(data, o)
			}
		}
		more = more || m["has_more"] == true
	}
	t.headers(w.Header(), nil)
	out := map[string]any{"object": "list", "data": data, "has_more": more}
	if len(unavailable) > 0 {
		out["unavailable_backends"] = unavailable
	}
	oai.WriteJSON(w, http.StatusOK, out)
	t.finish(http.StatusOK)
}

func pageLimit(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n < 1 {
		return 20
	}
	return min(n, 100)
}

// ---- /v1/batch/tasks: the light off-peak queue

// taskEndpoints maps what a client may name to the inner endpoint of a task.
var taskEndpoints = map[string]struct {
	ep         guard.Endpoint
	capability string
}{
	"chat": {guard.EndpointChat, config.CapChat}, "/v1/chat/completions": {guard.EndpointChat, config.CapChat},
	"systemone": {guard.EndpointSystemOne, config.CapDecision}, "/v1/systemone": {guard.EndpointSystemOne, config.CapDecision}, "/v1/decisions": {guard.EndpointSystemOne, config.CapDecision},
	"images": {guard.EndpointImages, config.CapDiffusion}, "/v1/images/generations": {guard.EndpointImages, config.CapDiffusion},
}

func validateFor(ep guard.Endpoint, body map[string]any) *oai.Error {
	switch ep {
	case guard.EndpointSystemOne:
		return asError(upstream.ValidateDecision(body))
	case guard.EndpointImages:
		return validateImage(body)
	}
	return validateChat(body)
}

func (s *Server) handleTaskCreate(w http.ResponseWriter, r *http.Request) {
	t := s.newTurn(guard.EndpointBatchTask, config.CapBatch)
	envelope, e := readBody(w, r)
	if e != nil {
		t.fail(w, e)
		return
	}
	bad := func(msg string) {
		t.fail(w, &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_task", Message: msg})
	}
	name, _ := envelope["endpoint"].(string)
	if name == "" {
		name, _ = envelope["url"].(string)
	}
	if name == "" {
		name = "chat"
	}
	kind, ok := taskEndpoints[name]
	if !ok {
		bad("endpoint must be one of chat, systemone, images.")
		return
	}
	body, ok := envelope["body"].(map[string]any)
	if !ok {
		bad("body must be the JSON object of the request to run.")
		return
	}
	for k := range envelope {
		if k != "endpoint" && k != "url" && k != "body" && k != "priority" {
			bad("Only endpoint, url, body and priority are accepted.") // anything else would be stored or dropped without a check
			return
		}
	}
	priority, _ := oai.Int(envelope["priority"])
	t.ep, t.capability = kind.ep, kind.capability
	if e := validateFor(t.ep, body); e != nil {
		t.fail(w, e)
		return
	}
	if t.ep == guard.EndpointChat && isVision(body) {
		t.capability = config.CapVision
	}
	t.fromHTTP(r, body)
	s.enqueue(w, r, t, body, int(max(min(priority, 1000), -1000)))
}

// enqueue runs the guard and stores the redacted request. The map that could undo the redaction dies with this call, so results
// come back with their markers.
func (s *Server) enqueue(w http.ResponseWriter, r *http.Request, t *turn, body map[string]any, priority int) {
	t.mode, t.batchMode, t.ev.Endpoint = config.ModeBatch, config.BatchOffpeak, string(guard.EndpointBatchTask)
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	if len(t.candidates()) == 0 {
		t.fail(w, &oai.Error{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "no_backend_available",
			Message: "No backend with the batch capability and an off-peak window serves this kind of request."})
		return
	}
	payload := oai.Clone(t.insp.Redacted).(map[string]any)
	delete(payload, "stream")
	delete(payload, "stream_options")
	task, err := t.sn.store.Enqueue(r.Context(), batch.Task{Tenant: t.tenant, Endpoint: string(t.ep), Payload: oai.Encode(payload), LocalOnly: t.localOnly, Priority: priority})
	if err != nil {
		t.fail(w, asError(err))
		return
	}
	t.headers(w.Header(), nil)
	w.Header().Set("Location", "/v1/batch/tasks/"+task.ID)
	oai.WriteJSON(w, http.StatusAccepted, taskView(task))
	t.finish(http.StatusAccepted)
}

// taskView is the public form of a task. The tenant digest stays inside.
func taskView(t batch.Task) map[string]any {
	m := map[string]any{"id": t.ID, "object": "batch.task", "endpoint": t.Endpoint, "status": t.Status, "priority": t.Priority, "attempts": t.Attempts, "createdAt": t.CreatedAt}
	if t.StartedAt != nil {
		m["startedAt"] = t.StartedAt
	}
	if t.FinishedAt != nil {
		m["finishedAt"] = t.FinishedAt
	}
	if len(t.Result) > 0 {
		m["result"] = t.Result
	}
	if t.HTTPStatus != 0 {
		m["httpStatus"] = t.HTTPStatus
	}
	if t.Backend != "" {
		m["backend"] = t.Backend
	}
	if t.Error != "" {
		m["error"] = t.Error
	}
	return m
}

func (s *Server) handleTaskList(w http.ResponseWriter, r *http.Request) {
	sn, limit := s.snap.Load(), pageLimit(r)
	l, err := sn.store.List(r.Context(), tenantOf(r), limit, r.URL.Query().Get("after"))
	if err != nil {
		writeError(w, asError(err))
		return
	}
	data := make([]any, 0, len(l))
	for _, t := range l {
		v := taskView(t)
		delete(v, "result")
		data = append(data, v)
	}
	oai.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": len(l) == limit})
}

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	t, err := s.snap.Load().store.Get(r.Context(), tenantOf(r), r.PathValue("id"))
	if err != nil {
		writeError(w, asError(err))
		return
	}
	oai.WriteJSON(w, http.StatusOK, taskView(t))
}

func (s *Server) handleTaskDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.snap.Load().store.Delete(r.Context(), tenantOf(r), id); err != nil {
		writeError(w, asError(err))
		return
	}
	oai.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "object": "batch.task", "deleted": true})
}
