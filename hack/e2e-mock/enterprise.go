package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// enterprise plays the two services that single sign-on and budgets need: an identity provider that gives a token to everybody who
// asks, and a Prometheus that only knows what each team has spent.
type enterprise struct {
	issuer string // as the gateway reaches it
	key    *ecdsa.PrivateKey

	mu    sync.Mutex
	spent map[string]float64 // USD by team
	down  bool
	last  string // query
}

func newEnterprise(issuer string) *enterprise {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return &enterprise{issuer: issuer, key: k, spent: map[string]float64{}}
}

func (e *enterprise) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"issuer": e.issuer, "jwks_uri": e.issuer + "/keys", "id_token_signing_alg_values_supported": []string{"ES256"}})
	})
	mux.HandleFunc("GET /idp/keys", func(w http.ResponseWriter, _ *http.Request) {
		point, err := e.key.PublicKey.Bytes()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "no key")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"keys": []any{map[string]any{"kty": "EC", "crv": "P-256", "kid": "e2e", "alg": "ES256", "use": "sig",
			"x": b64(point[1:33]), "y": b64(point[33:65])}}})
	})
	// GET /__token?sub=ana&groups=a,b&ttl=60 prints a token.
	mux.HandleFunc("GET /__token", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ttl, err := strconv.Atoi(q.Get("ttl"))
		if err != nil {
			ttl = 3600
		}
		now := time.Now().Unix()
		claims, _ := json.Marshal(map[string]any{"iss": e.issuer, "aud": "topology-gateway", "sub": q.Get("sub"), "email": q.Get("sub") + "@corp.example",
			"groups": strings.Split(q.Get("groups"), ","), "iat": now, "exp": now + int64(ttl)})
		signed := b64([]byte(`{"alg":"ES256","typ":"JWT","kid":"e2e"}`)) + "." + b64(claims)
		sum := sha256.Sum256([]byte(signed))
		a, b, err := ecdsa.Sign(rand.Reader, e.key, sum[:])
		if err != nil {
			writeError(w, http.StatusInternalServerError, "cannot sign")
			return
		}
		sig := make([]byte, 64)
		a.FillBytes(sig[:32])
		b.FillBytes(sig[32:])
		_, _ = fmt.Fprint(w, signed+"."+b64(sig))
	})
	// POST /__spend?team=x&usd=42 sets the spending of a team; ?down=true stops the answers.
	mux.HandleFunc("POST /__spend", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		e.mu.Lock()
		defer e.mu.Unlock()
		e.down = q.Get("down") == "true"
		if q.Has("team") {
			usd, err := strconv.ParseFloat(q.Get("usd"), 64)
			if err != nil {
				writeError(w, http.StatusBadRequest, "usd must be a number")
				return
			}
			e.spent[q.Get("team")] = usd
		}
		writeJSON(w, http.StatusOK, map[string]any{"spent": e.spent, "lastQuery": e.last})
	})
	mux.HandleFunc("GET /api/v1/query", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.last = r.URL.Query().Get("query"); e.down || !strings.Contains(e.last, "topology_gateway_cost_usd_total{") {
			writeError(w, http.StatusServiceUnavailable, "no data")
			return
		}
		result := []any{}
		for _, team := range slices.Sorted(maps.Keys(e.spent)) {
			result = append(result, map[string]any{"metric": map[string]any{"team": team}, "value": []any{time.Now().Unix(), strconv.FormatFloat(e.spent[team], 'f', -1, 64)}})
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	})
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// messages speaks the Anthropic Messages API: it echoes the last text of the user, as text and as the input of a tool.
func (m *mock) messages(w http.ResponseWriter, r *http.Request, body map[string]any) {
	if r.Header.Get("Anthropic-Version") == "" || body["max_tokens"] == nil {
		writeError(w, http.StatusBadRequest, "anthropic-version and max_tokens are required")
		return
	}
	var user string
	msgs, _ := body["messages"].([]any)
	for _, x := range msgs {
		if msg, _ := x.(map[string]any); msg["role"] == "user" {
			user = contentText(msg["content"])
		}
	}
	input, _ := json.Marshal(map[string]any{"note": user})
	head := map[string]any{"id": "msg_e2e", "type": "message", "role": "assistant", "model": body["model"], "content": []any{}, "stop_reason": nil,
		"usage": map[string]any{"input_tokens": words(user), "output_tokens": 1}}
	if body["stream"] != true {
		head["content"] = []any{map[string]any{"type": "text", "text": user}, map[string]any{"type": "tool_use", "id": "toolu_e2e", "name": "save", "input": json.RawMessage(input)}}
		head["stop_reason"] = "tool_use"
		writeJSON(w, http.StatusOK, head)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	send := func(kind string, v map[string]any) {
		v["type"] = kind
		_, _ = fmt.Fprintf(w, "event: %s\n", kind)
		event(w, rc, v)
	}
	block := func(i int, start map[string]any, kind, field, text string) {
		send("content_block_start", map[string]any{"index": i, "content_block": start})
		for _, c := range text { // one letter at a time
			send("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": kind, field: string(c)}})
		}
		send("content_block_stop", map[string]any{"index": i})
	}
	send("message_start", map[string]any{"message": head})
	block(0, map[string]any{"type": "text", "text": ""}, "text_delta", "text", user)
	block(1, map[string]any{"type": "tool_use", "id": "toolu_e2e", "name": "save", "input": map[string]any{}}, "input_json_delta", "partial_json", string(input))
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "tool_use"}, "usage": map[string]any{"output_tokens": words(user)}})
	send("message_stop", map[string]any{})
}

// responses speaks the OpenAI Responses API: it echoes the last input.
func (m *mock) responses(w http.ResponseWriter, _ *http.Request, body map[string]any) {
	text, ok := body["input"].(string)
	if items, _ := body["input"].([]any); len(items) > 0 {
		last, _ := items[len(items)-1].(map[string]any)
		text, ok = contentText(last["content"]), true
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "input is required")
		return
	}
	part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	item := map[string]any{"type": "message", "id": "item_e2e", "role": "assistant", "status": "completed", "content": []any{part}}
	full := map[string]any{"id": "resp_e2e", "object": "response", "created_at": time.Now().Unix(), "status": "completed", "model": body["model"], "output": []any{item},
		"usage": map[string]any{"input_tokens": words(text), "output_tokens": words(text), "total_tokens": 2 * words(text)}}
	if body["stream"] != true {
		writeJSON(w, http.StatusOK, full)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	n := 0
	send := func(kind string, v map[string]any) {
		v["type"], v["sequence_number"] = kind, n
		n++
		_, _ = fmt.Fprintf(w, "event: %s\n", kind)
		event(w, rc, v)
	}
	at := func(v map[string]any) map[string]any {
		v["item_id"], v["output_index"], v["content_index"] = "item_e2e", 0, 0
		return v
	}
	send("response.created", map[string]any{"response": map[string]any{"id": "resp_e2e", "object": "response", "status": "in_progress", "output": []any{}}})
	send("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "id": "item_e2e", "role": "assistant", "status": "in_progress", "content": []any{}}})
	send("response.content_part.added", at(map[string]any{"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}))
	for _, c := range text { // one letter at a time
		send("response.output_text.delta", at(map[string]any{"delta": string(c)}))
	}
	send("response.output_text.done", at(map[string]any{"text": text}))
	send("response.content_part.done", at(map[string]any{"part": part}))
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	send("response.completed", map[string]any{"response": full})
}
