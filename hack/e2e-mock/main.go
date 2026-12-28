// Command e2e-mock plays the upstreams of the end-to-end test, its identity provider and its Prometheus. It answers deterministically, records what it
// received under /__log and simulates outages through /__fail. It stores request bodies in memory: never use it with real data.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	dims       = 384
	chunkRunes = 3 // small enough to split every [PII:...] marker over several events
	maxBody    = 8 << 20
	maxEntries = 1000
	maxLogged  = 256 << 10
	maxBatches = 1000
	// A 1x1 transparent PNG.
	pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
)

// entry is one recorded request.
type entry struct {
	Method              string `json:"method"`
	Path                string `json:"path"`
	Body                string `json:"body"`
	AuthorizationSent   bool   `json:"authorizationSent"`
	AuthorizationSHA256 string `json:"authorizationSHA256,omitempty"`
	APIKeySHA256        string `json:"apiKeySHA256,omitempty"` // x-api-key
	LoRA                string `json:"lora,omitempty"`
}

type batch struct {
	ID               string `json:"id"`
	Object           string `json:"object"`
	Endpoint         any    `json:"endpoint,omitempty"`
	InputFileID      any    `json:"input_file_id,omitempty"`
	CompletionWindow any    `json:"completion_window,omitempty"`
	Metadata         any    `json:"metadata,omitempty"`
	Status           string `json:"status"`
	CreatedAt        int64  `json:"created_at"`
}

type mock struct {
	name   string
	issuer string // of the tokens

	mu      sync.Mutex
	mode    string // off | 500 | hang
	entries []entry
	batches []*batch // oldest first
	seq     int
}

func newMock(name string) *mock { return &mock{name: name, mode: "off", entries: []entry{}} }

func (m *mock) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /__log", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		out := append([]entry{}, m.entries...)
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("DELETE /__log", func(w http.ResponseWriter, _ *http.Request) {
		m.mu.Lock()
		m.entries = []entry{}
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/__fail", m.fail)
	newEnterprise(m.issuer).register(mux)
	mux.Handle("GET /v1/models", m.api(m.models))
	mux.Handle("POST /v1/chat/completions", m.api(m.chat))
	mux.Handle("POST /v1/messages", m.api(m.messages))
	mux.Handle("POST /v1/responses", m.api(m.responses))
	mux.Handle("POST /v1/embeddings", m.api(m.embeddings))
	mux.Handle("POST /v1/systemone", m.api(m.decide))
	mux.Handle("POST /v1/decisions", m.api(m.decide))
	mux.Handle("POST /v1/images/generations", m.api(m.images))
	mux.Handle("POST /v1/batches", m.api(m.createBatch))
	mux.Handle("GET /v1/batches", m.api(m.listBatches))
	mux.Handle("GET /v1/batches/{id}", m.api(m.oneBatch))
	mux.Handle("POST /v1/batches/{id}/cancel", m.api(m.oneBatch))
	mux.Handle("/", m.api(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeError(w, http.StatusNotFound, "unknown path")
	}))
	return mux
}

// api records the request, applies the simulated outage and decodes the body.
func (m *mock) api(next func(http.ResponseWriter, *http.Request, map[string]any)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "cannot read the body")
			return
		}
		e := entry{Method: r.Method, Path: r.URL.Path, Body: string(raw[:min(len(raw), maxLogged)]), LoRA: r.Header.Get("X-LoRA-Adapter")}
		if a := r.Header.Get("Authorization"); a != "" {
			sum := sha256.Sum256([]byte(a))
			e.AuthorizationSent, e.AuthorizationSHA256 = true, hex.EncodeToString(sum[:])
		}
		if k := r.Header.Get("X-Api-Key"); k != "" {
			sum := sha256.Sum256([]byte(k))
			e.APIKeySHA256 = hex.EncodeToString(sum[:])
		}
		m.mu.Lock()
		m.entries = append(m.entries, e)
		if n := len(m.entries) - maxEntries; n > 0 {
			m.entries = append([]entry{}, m.entries[n:]...)
		}
		mode := m.mode
		m.mu.Unlock()
		switch mode {
		case "500":
			writeError(w, http.StatusInternalServerError, "simulated outage")
			return
		case "hang":
			<-r.Context().Done()
			return
		}
		body := map[string]any{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeError(w, http.StatusBadRequest, "body is not a JSON object")
				return
			}
		}
		next(w, r, body)
	})
}

func (m *mock) fail(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q := r.URL.Query(); q.Has("mode") {
		switch mode := q.Get("mode"); mode {
		case "500", "hang", "off":
			m.mode = mode
		default:
			writeError(w, http.StatusBadRequest, "mode must be 500, hang or off")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"mode": m.mode})
}

func (m *mock) models(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{
		map[string]any{"id": "mock-model", "object": "model", "created": 0, "owned_by": m.name}}})
}

func (m *mock) chat(w http.ResponseWriter, r *http.Request, body map[string]any) {
	msgs, _ := body["messages"].([]any)
	if len(msgs) == 0 {
		writeError(w, http.StatusBadRequest, "messages is required")
		return
	}
	var system, user string
	for _, x := range msgs {
		msg, _ := x.(map[string]any)
		switch msg["role"] {
		case "system", "developer":
			system += contentText(msg["content"])
		case "user":
			user = contentText(msg["content"])
		}
	}
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("chatcmpl-%s-%d", m.name, m.seq)
	m.mu.Unlock()
	usage := map[string]any{"prompt_tokens": words(system) + words(user), "completion_tokens": words(user), "total_tokens": words(system) + 2*words(user)}
	report := map[string]any{"name": m.name, "systemPromptChars": utf8.RuneCountInString(system)}
	base := func(object string, choices []any) map[string]any {
		return map[string]any{"id": id, "object": object, "created": time.Now().Unix(), "model": body["model"], "choices": choices, "mock": report}
	}
	if stream, _ := body["stream"].(bool); !stream {
		out := base("chat.completion", []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": user}}})
		out["usage"] = usage
		writeJSON(w, http.StatusOK, out)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)
	send := func(delta map[string]any, finish any) bool {
		return event(w, rc, base("chat.completion.chunk", []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}))
	}
	if !send(map[string]any{"role": "assistant", "content": ""}, nil) {
		return
	}
	for text := []rune(user); len(text) > 0; {
		n := min(chunkRunes, len(text))
		if r.Context().Err() != nil || !send(map[string]any{"content": string(text[:n])}, nil) {
			return
		}
		text = text[n:]
	}
	if !send(map[string]any{}, "stop") {
		return
	}
	if o, _ := body["stream_options"].(map[string]any); o["include_usage"] == true {
		last := base("chat.completion.chunk", []any{})
		last["usage"] = usage
		if !event(w, rc, last) {
			return
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	_ = rc.Flush()
}

func event(w io.Writer, rc *http.ResponseController, v any) bool {
	raw, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
		return false
	}
	return rc.Flush() == nil
}

func (m *mock) embeddings(w http.ResponseWriter, _ *http.Request, body map[string]any) {
	var texts []string
	switch in := body["input"].(type) {
	case string:
		texts = []string{in}
	case []any:
		for _, x := range in {
			s, ok := x.(string)
			if !ok {
				writeError(w, http.StatusBadRequest, "input must hold strings")
				return
			}
			texts = append(texts, s)
		}
	}
	if len(texts) == 0 {
		writeError(w, http.StatusBadRequest, "input is required")
		return
	}
	data, n := make([]any, len(texts)), 0
	for i, t := range texts {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": embed(t)}
		n += words(t)
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "model": body["model"], "data": data,
		"usage": map[string]any{"prompt_tokens": n, "total_tokens": n}})
}

// Words that say nothing about the topic would make every pair of texts look alike.
var stopWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields("a an and are as at be but by can could do does for from had has have how i in is it its me my of on or our " +
		"please so that the their them then there this to was we were what when where which who why will with would you your") {
		stopWords[w] = true
	}
}

// embed hashes the words of a text, and their stems at half the weight, into a unit vector.
func embed(text string) []float64 {
	v := make([]float64, dims)
	add := func(token string, weight float64) {
		h := fnv.New32a()
		_, _ = io.WriteString(h, token)
		sum := h.Sum32()
		if sum&(1<<31) != 0 {
			weight = -weight
		}
		v[sum%dims] += weight
	}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if stopWords[w] {
			continue
		}
		add(w, 1)
		if r := []rune(w); len(r) > 4 {
			add("stem:"+string(r[:4]), 0.5)
		}
	}
	norm := 0.0
	for _, x := range v {
		norm += x * x
	}
	if norm == 0 {
		v[0] = 1
		return v
	}
	norm = math.Sqrt(norm)
	for i := range v {
		v[i] /= norm
	}
	return v
}

func (m *mock) decide(w http.ResponseWriter, _ *http.Request, body map[string]any) {
	questions, _ := body["questions"].(map[string]any)
	if body["state"] == nil || len(questions) == 0 {
		writeError(w, http.StatusBadRequest, "state and questions are required")
		return
	}
	answers := map[string]any{}
	for id, x := range questions {
		q, _ := x.(map[string]any)
		switch q["type"] {
		case "noul":
			answers[id] = map[string]any{"type": "noul", "noul": 0.9}
		case "score":
			answers[id] = map[string]any{"type": "score", "score": 1.5}
		case "box":
			answers[id] = map[string]any{"type": "box", "box": []float64{0.1, 0.1, 0.9, 0.9}}
		case "choice":
			options, _ := q["criteria"].(map[string]any)
			if len(options) < 2 {
				writeError(w, http.StatusBadRequest, "choice needs at least two criteria")
				return
			}
			names := make([]string, 0, len(options))
			for o := range options {
				names = append(names, o)
			}
			sort.Strings(names)
			p := map[string]float64{}
			for _, o := range names[1:] {
				p[o] = 0.1 / float64(len(names)-1)
			}
			p[names[0]] = 0.9
			answers[id] = map[string]any{"type": "choice", "choice": names[0], "confidence": 0.9, "probabilities": p}
		default:
			writeError(w, http.StatusBadRequest, "unknown question type")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"answers": answers, "model": body["model"], "usage": map[string]any{"prompt_tokens": len(questions), "total_tokens": len(questions)}})
}

func (m *mock) images(w http.ResponseWriter, _ *http.Request, body map[string]any) {
	if p, _ := body["prompt"].(string); p == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	n := 1
	if x, ok := body["n"].(float64); ok && x > 1 {
		n = int(min(x, 10))
	}
	data := make([]any, n)
	for i := range data {
		data[i] = map[string]any{"b64_json": pixel}
	}
	writeJSON(w, http.StatusOK, map[string]any{"created": time.Now().Unix(), "data": data})
}

func (m *mock) createBatch(w http.ResponseWriter, _ *http.Request, body map[string]any) {
	m.mu.Lock()
	m.seq++
	b := &batch{ID: fmt.Sprintf("batch_%d", m.seq), Object: "batch", Endpoint: body["endpoint"], InputFileID: body["input_file_id"],
		CompletionWindow: body["completion_window"], Metadata: body["metadata"], Status: "in_progress", CreatedAt: time.Now().Unix()}
	m.batches = append(m.batches, b)
	if n := len(m.batches) - maxBatches; n > 0 {
		m.batches = append([]*batch{}, m.batches[n:]...)
	}
	out := *b
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

func (m *mock) listBatches(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	out := []batch{}
	m.mu.Lock()
	for i := len(m.batches) - 1; i >= 0; i-- {
		out = append(out, *m.batches[i])
	}
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out, "has_more": false})
}

// oneBatch serves both GET and cancel.
func (m *mock) oneBatch(w http.ResponseWriter, r *http.Request, _ map[string]any) {
	m.mu.Lock()
	for _, b := range m.batches {
		if b.ID == r.PathValue("id") {
			if r.Method == http.MethodPost {
				b.Status = "cancelled"
			}
			out := *b
			m.mu.Unlock()
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	m.mu.Unlock()
	writeError(w, http.StatusNotFound, "no such batch")
}

// contentText joins the text of a message whose content is a string or a list of parts.
func contentText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var out []string
	parts, _ := v.([]any)
	for _, x := range parts {
		p, _ := x.(map[string]any)
		if s, ok := p["text"].(string); ok {
			out = append(out, s)
		} else if t, ok := p["type"].(string); ok {
			out = append(out, "["+t+"]")
		}
	}
	return strings.Join(out, "\n")
}

func words(s string) int { return len(strings.Fields(s)) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": "mock_error"}})
}

func main() {
	addr, name := os.Getenv("ADDR"), os.Getenv("MOCK_NAME")
	if addr == "" {
		addr = ":8080"
	}
	if name == "" {
		name = "mock"
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	m := newMock(name)
	m.issuer = os.Getenv("MOCK_ISSUER")
	srv := &http.Server{Addr: addr, Handler: m.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close() // also ends requests held by mode=hang
	}()
	log.Printf("%s listens on %s", name, addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
