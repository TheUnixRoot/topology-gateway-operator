package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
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

// tenantTag is the metadata key that says which tenant a batch belongs to: every client shares the account of the provider.
const tenantTag = "topology_tenant"

// maxListCalls bounds the search for the batches of one tenant among those of all the others.
const maxListCalls = 50

var batchID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,256}$`)

// validBatchID keeps personal data out of the URLs sent to a provider, which are often logged.
func validBatchID(id string) bool {
	return batchID.MatchString(id) && !strings.Contains(id, "..") && len(guard.DetectPII(id)) == 0
}

func errNoBatch() *oai.Error {
	return &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "batch_not_found", Message: "Unknown batch."}
}

// batchTag is an opaque name for the tenant at one provider. Its key is the identity of the gateway and of the backend, not the
// credential: a batch must not lose its owner when that is rotated. In passthrough mode the client has an account of its own and
// there is no tag.
func (t *turn) batchTag(b *config.Backend) string {
	if b.Auth == config.AuthPassthrough {
		return ""
	}
	h := hmac.New(sha256.New, []byte(t.sn.cfg.Namespace+"/"+t.sn.cfg.Name+"/"+b.Name))
	h.Write([]byte("batch-tenant:" + t.tenant))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// tagBatch marks a new batch. A value sent by the client is replaced.
func (t *turn) tagBatch(body map[string]any, b *config.Backend) {
	tag := t.batchTag(b)
	if tag == "" {
		return
	}
	m, _ := body["metadata"].(map[string]any)
	if m == nil {
		m = map[string]any{}
		body["metadata"] = m
	}
	m[tenantTag] = tag
}

// ownsBatch is false for the batches of other tenants, and for those that were not created through the gateway.
func (t *turn) ownsBatch(batch map[string]any, b *config.Backend) bool {
	tag := t.batchTag(b)
	m, _ := batch["metadata"].(map[string]any)
	return tag == "" || m[tenantTag] == tag
}

// publicBatch makes the id routable and removes the tag.
func (t *turn) publicBatch(batch map[string]any, b *config.Backend) {
	if id, _ := batch["id"].(string); id != "" {
		batch["id"] = b.Name + idSep + id
	}
	if m, _ := batch["metadata"].(map[string]any); t.batchTag(b) != "" {
		delete(m, tenantTag)
	}
}

func (s *Server) handleBatchCreate(w http.ResponseWriter, r *http.Request) {
	t, e := s.begin(r, guard.EndpointBatches, config.CapBatch, true)
	t.mode, t.batchMode = config.ModeBatch, config.BatchProvider
	var body map[string]any
	if e == nil {
		body, e = readBody(w, r)
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	t.fromHTTP(r, body)
	t.stream, t.pin = false, ""
	if _, ok := body["metadata"].(map[string]any); !ok && body["metadata"] != nil {
		t.fail(w, &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_metadata", Message: "metadata must be an object."})
		return
	}
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	if e := t.teamBatch(body); e != nil {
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
	if t.team != nil && res.Status < 400 { // the provider bills it later and never tells the gateway
		s.metrics.CostUSD(t.cost(res.Backend), t.worstCase(res.Backend))
	}
	t.headers(w.Header(), res)
	s.relayBatch(w, t, res)
}

// teamBatch refuses the batches that would take a team past its limits: their requests are not routed one by one, and nobody can see
// what an uploaded file holds.
func (t *turn) teamBatch(body map[string]any) *oai.Error {
	for _, path := range batchPaths(body) {
		if e := t.mayUse(batchEndpoint(path)); e != nil {
			e.Message = fmt.Sprintf("A batch of your team %q may only hold requests to endpoints that the team may use, and has to name them.", t.team.Name)
			return e
		}
	}
	l, _ := body["requests"].([]any)
	for _, x := range l {
		item, _ := x.(map[string]any)
		for _, k := range []string{"body", "params"} {
			if req, ok := item[k].(map[string]any); ok {
				if e := t.checkTools(req); e != nil {
					return e
				}
			}
		}
	}
	switch {
	case t.team == nil:
	case len(t.team.AllowedDomains) > 0:
		return &oai.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "domain_not_allowed",
			Message: fmt.Sprintf("The requests of a provider batch are not routed, and your team %q is limited to some domains. Use /v1/batch/tasks instead.", t.team.Name),
			Extra:   map[string]any{"team": t.team.Name}}
	case !restricts(t.limits.maxTier) || inlineOnly(body):
	default:
		return t.overTier(fmt.Sprintf("The gateway cannot see which models an uploaded file names, and your team %q is limited to tier %q. Send the requests inline.", t.team.Name, t.limits.maxTier))
	}
	return nil
}

// inlineOnly reports a batch whose requests are all in the body. Anything else that is not a setting of the batch may name a file.
func inlineOnly(body map[string]any) bool {
	if l, _ := body["requests"].([]any); len(l) == 0 {
		return false
	}
	for k := range body {
		switch k {
		case "requests", "endpoint", "completion_window", "metadata", "model":
		default:
			return false
		}
	}
	return true
}

// batchPath is the path of an inline request: its own, or the one that the batch names once for all.
func batchPath(body, item map[string]any) string {
	for _, v := range []any{item["url"], body["endpoint"]} {
		if s, _ := v.(string); s != "" {
			return s
		}
	}
	if item["params"] != nil { // the form of the Anthropic API, which has batches of messages only
		return messagesPath
	}
	return "/v1/chat/completions"
}

// batchPaths lists the paths that a batch may reach. A file goes where the batch says, so without that its path is unknown, which is "".
func batchPaths(body map[string]any) (out []string) {
	if body["endpoint"] != nil || !inlineOnly(body) {
		s, _ := body["endpoint"].(string)
		out = append(out, s)
	}
	l, _ := body["requests"].([]any)
	for _, x := range l {
		item, _ := x.(map[string]any)
		out = append(out, batchPath(body, item))
	}
	return out
}

// batchEndpoint is the endpoint of this gateway that serves a path, or "", which no team may use. A query could hide the real path.
func batchEndpoint(path string) guard.Endpoint {
	switch {
	case strings.ContainsAny(path, "?#"):
	case strings.HasSuffix(path, "/chat/completions"):
		return guard.EndpointChat
	case strings.HasSuffix(path, "/responses"):
		return guard.EndpointResponses
	case strings.HasSuffix(path, "/messages"):
		return guard.EndpointMessages
	case strings.HasSuffix(path, "/images/generations"):
		return guard.EndpointImages
	}
	return ""
}

// batchModel is the model that a live request to that path gets from this backend, or "" when the backend has none for it.
func batchModel(b *config.Backend, path string, req map[string]any) string {
	ep := batchEndpoint(path)
	switch ep {
	case guard.EndpointChat, guard.EndpointResponses, guard.EndpointMessages:
		name, chat, capability := config.DialectChat, req, config.CapChat
		if d := dialectOf(ep); d != nil {
			name = d.Name()
			chat, _ = d.ChatRequest(req)
		}
		if isVision(chat) {
			capability = config.CapVision
		}
		return b.ModelFor(name, capability)
	case guard.EndpointImages:
		return b.Models.Diffusion
	}
	switch {
	case strings.HasSuffix(path, "/embeddings"):
		return b.Models.Embeddings
	case strings.HasSuffix(path, "/completions"): // the older API for plain text
		return b.Models.Chat
	}
	return ""
}

// setBatchModels replaces the models that the requests of a batch name, as the gateway does with live ones.
func setBatchModels(body map[string]any, b *config.Backend) {
	l, _ := body["requests"].([]any)
	for _, x := range l {
		item, _ := x.(map[string]any)
		path := batchPath(body, item)
		for _, k := range []string{"body", "params"} {
			if req, ok := item[k].(map[string]any); ok {
				dropModelLists(req)
				if m := batchModel(b, path, req); m != "" {
					req["model"] = m
				} else {
					delete(req, "model") // the backend has none for this path, so the provider refuses the request
				}
			}
		}
	}
}

// dropModelLists removes the models that some providers try after the first one: they would take the choice, and the price, out of the
// hands of the gateway.
func dropModelLists(body map[string]any) {
	delete(body, "models")
	delete(body, "fallbacks")
}

// relayBatch answers with a batch object of the provider.
func (s *Server) relayBatch(w http.ResponseWriter, t *turn, res *upstream.Result) {
	out, _ := t.rehydrate(res.Status, res.Body)
	if m, err := oai.DecodeObject(out); err == nil && res.Status < 400 {
		t.publicBatch(m, res.Backend)
		out = oai.Encode(m)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.Status)
	_, _ = w.Write(out)
	t.finish(res.Status)
}

// batchCall sends one request without a body to the Batch API of a backend.
func (t *turn) batchCall(ctx context.Context, b *config.Backend, method, path string) (*upstream.Result, *oai.Error) {
	req := t.requirement()
	req.Allow = func(c *config.Backend) bool { return c.Name == b.Name }
	res, err := t.sn.client.Do(ctx, upstream.Call{Requirement: req, Method: method, ClientAuth: t.clientAuth, Path: strings.TrimRight(b.Batch.ProviderEndpoint, "/") + path})
	if err != nil {
		if slices.ContainsFunc(res.Attempts, func(a upstream.Attempt) bool { return a.Outcome == upstream.OutcomeNotFound }) {
			return nil, errNoBatch() // the same answer as for the batch of another tenant
		}
		return nil, asError(err)
	}
	return res, nil
}

// batchTurn prepares a call about one existing batch.
func (s *Server) batchTurn(r *http.Request) (*turn, *config.Backend, string, *oai.Error) {
	t, e := s.begin(r, guard.EndpointBatches, config.CapBatch, false)
	t.mode, t.batchMode = config.ModeBatch, config.BatchProvider
	if e != nil {
		return t, nil, "", e
	}
	t.fromHTTP(r, nil)
	name, id, ok := strings.Cut(r.PathValue("id"), idSep)
	if ok && validBatchID(id) {
		for _, b := range t.candidates() {
			if b.Name == name {
				return t, b, "/" + url.PathEscape(id), nil
			}
		}
	}
	return t, nil, "", errNoBatch()
}

func (s *Server) handleBatchGet(w http.ResponseWriter, r *http.Request) { s.batchAction(w, r, false) }

func (s *Server) handleBatchCancel(w http.ResponseWriter, r *http.Request) { s.batchAction(w, r, true) }

func (s *Server) batchAction(w http.ResponseWriter, r *http.Request, cancel bool) {
	t, b, path, e := s.batchTurn(r)
	if e != nil {
		t.fail(w, e)
		return
	}
	var res *upstream.Result
	if !cancel || t.batchTag(b) != "" { // before a cancel, to see whose batch it is
		if res, e = t.batchCall(r.Context(), b, http.MethodGet, path); e == nil && res.Status < 400 {
			if m, _ := oai.DecodeObject(res.Body); !t.ownsBatch(m, b) {
				e = errNoBatch()
			}
		}
	}
	if cancel && e == nil && (res == nil || res.Status < 400) {
		res, e = t.batchCall(r.Context(), b, http.MethodPost, path+"/cancel")
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	t.ev.Backend = b.Name
	t.headers(w.Header(), res)
	s.relayBatch(w, t, res)
}

// handleBatchList walks the providers one after another, in the order of their names. The cursor says where to go on.
func (s *Server) handleBatchList(w http.ResponseWriter, r *http.Request) {
	t, e := s.begin(r, guard.EndpointBatches, config.CapBatch, false)
	t.mode, t.batchMode = config.ModeBatch, config.BatchProvider
	if e != nil {
		t.fail(w, e)
		return
	}
	t.fromHTTP(r, nil)
	bs, after := t.candidates(), ""
	slices.SortFunc(bs, func(a, b *config.Backend) int { return strings.Compare(a.Name, b.Name) })
	if cursor := r.URL.Query().Get("after"); cursor != "" {
		name, id, _ := strings.Cut(cursor, idSep)
		i := slices.IndexFunc(bs, func(b *config.Backend) bool { return b.Name == name })
		if i < 0 || !validBatchID(id) {
			t.fail(w, &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_cursor", Message: "after must be the id of a batch from a list."})
			return
		}
		bs, after = bs[i:], id
	}
	limit := pageLimit(r)
	data, unavailable, more := []any{}, []string{}, false
	for _, b := range bs {
		if more = len(data) == limit; more { // this provider may have some too
			break
		}
		page, rest, ok := t.batchPage(r.Context(), b, after, limit-len(data))
		data, after = append(data, page...), ""
		if !ok {
			unavailable = append(unavailable, b.Name)
		}
		if more = rest; more {
			break
		}
	}
	t.headers(w.Header(), nil)
	out := map[string]any{"object": "list", "data": data, "has_more": more}
	if len(unavailable) > 0 {
		out["unavailable_backends"] = unavailable
	}
	oai.WriteJSON(w, http.StatusOK, out)
	t.finish(http.StatusOK)
}

// batchPage collects up to n batches of the tenant from one provider. Those of other tenants are skipped, so it may take several
// calls. When the provider fails, more is true if the client can go on after what was found; it never comes with an empty page.
func (t *turn) batchPage(ctx context.Context, b *config.Backend, after string, n int) (page []any, more, ok bool) {
	size := n
	for range maxListCalls {
		q := url.Values{"limit": {strconv.Itoa(size)}}
		if after != "" {
			q.Set("after", after)
		}
		res, e := t.batchCall(ctx, b, http.MethodGet, "?"+q.Encode())
		if e != nil || res.Status >= 400 {
			break
		}
		m, _ := oai.DecodeObject(res.Body)
		l, _ := m["data"].([]any)
		last := ""
		for _, v := range l {
			o, isObject := v.(map[string]any)
			if !isObject {
				continue
			}
			last, _ = o["id"].(string)
			if !t.ownsBatch(o, b) {
				continue
			}
			if len(page) == n {
				return page, true, true
			}
			t.publicBatch(o, b)
			page = append(page, o)
		}
		if m["has_more"] != true || last == "" || last == after {
			return page, false, true
		}
		if len(page) == n {
			return page, true, true
		}
		after, size = last, 100
	}
	return page, len(page) > 0, false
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
	t, e := s.begin(r, guard.EndpointBatchTask, config.CapBatch, true)
	if t.sn.store == nil {
		t.fail(w, errNoStore())
		return
	}
	var envelope map[string]any
	if e == nil {
		envelope, e = readBody(w, r)
	}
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
	if e = t.mayUse(t.ep); e == nil {
		e = validateFor(t.ep, body)
	}
	if e != nil {
		t.fail(w, e)
		return
	}
	if t.ep == guard.EndpointChat && isVision(body) {
		t.capability = config.CapVision
	}
	t.fromHTTP(r, body)
	s.enqueue(w, r, t, body, int(max(min(priority, 1000), -1000)))
}

// errNoStore is for a request that met a reload: its snapshot is newer than the check of the route.
func errNoStore() *oai.Error {
	return &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "endpoint_disabled", Message: "This endpoint is disabled on this gateway."}
}

// enqueue runs the guard and stores the redacted request. The map that could undo the redaction dies with this call, so results
// come back with their markers.
func (s *Server) enqueue(w http.ResponseWriter, r *http.Request, t *turn, body map[string]any, priority int) {
	t.mode, t.batchMode, t.ev.Endpoint = config.ModeBatch, config.BatchOffpeak, string(guard.EndpointBatchTask)
	t.allow = offpeak
	if e := t.mayUse(guard.EndpointBatchTask); e != nil { // a chat can ask for it in a header
		t.fail(w, e)
		return
	}
	if e := t.guardRequest(body, true); e != nil {
		t.fail(w, e)
		return
	}
	if len(t.candidates()) == 0 {
		t.fail(w, &oai.Error{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "no_backend_available",
			Message: "No backend with the batch capability, an off-peak window and a credential of its own serves this kind of request."})
		return
	}
	payload := oai.Clone(t.insp.Redacted).(map[string]any)
	delete(payload, "stream")
	delete(payload, "stream_options")
	task, err := t.sn.store.Enqueue(t.mem.untilSent(r.Context()), batch.Task{Tenant: t.tenant, Team: t.ev.Team, Endpoint: string(t.ep), Payload: oai.Encode(payload), LocalOnly: t.localOnly, Priority: priority})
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

// taskSnapshot returns the configuration for reading stored tasks, or nil when it has answered that there is no access.
func (s *Server) taskSnapshot(w http.ResponseWriter, r *http.Request) *snapshot {
	t, e := s.begin(r, guard.EndpointBatchTask, config.CapChat, false)
	if e != nil {
		writeError(w, e)
		return nil
	}
	return t.sn
}

func (s *Server) handleTaskList(w http.ResponseWriter, r *http.Request) {
	sn := s.taskSnapshot(w, r)
	if sn == nil {
		return
	}
	if sn.store == nil {
		writeError(w, errNoStore())
		return
	}
	l, more, err := sn.store.List(r.Context(), tenantOf(sn.cfg, r), pageLimit(r), r.URL.Query().Get("after"))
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
	oai.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": more})
}

func (s *Server) handleTaskGet(w http.ResponseWriter, r *http.Request) {
	sn := s.taskSnapshot(w, r)
	if sn == nil {
		return
	}
	if sn.store == nil {
		writeError(w, errNoStore())
		return
	}
	t, err := sn.store.Get(r.Context(), tenantOf(sn.cfg, r), r.PathValue("id"))
	if err != nil {
		writeError(w, asError(err))
		return
	}
	oai.WriteJSON(w, http.StatusOK, taskView(t))
}

func (s *Server) handleTaskDelete(w http.ResponseWriter, r *http.Request) {
	sn, id := s.snap.Load(), r.PathValue("id") // people may remove what they stored, whatever their team may still use
	if sn.store == nil {
		writeError(w, errNoStore())
		return
	}
	if err := sn.store.Delete(r.Context(), tenantOf(sn.cfg, r), id); err != nil {
		writeError(w, asError(err))
		return
	}
	oai.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "object": "batch.task", "deleted": true})
}
