package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/batch"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Synthetic personal data. None of it may ever reach an upstream.
const (
	dni    = "12345678Z"
	iban   = "ES9121000418450200051332"
	email  = "ana.perez@example.com"
	apiKey = "sk-proj-example-0123456789-not-a-real-key"

	backendToken = "backend-token-that-must-stay-secret"
	gatewayKey   = "gateway-key-that-must-stay-secret"
	adminKey     = "admin-key-that-must-stay-secret"
)

var (
	personal = []string{dni, iban, email, apiKey}
	secrets  = []string{backendToken, gatewayKey, adminKey}
	private  = fmt.Sprintf("My id is %s, my account is %s, write to %s and use the key %s for the kubernetes cluster.", dni, iban, email, apiKey)
)

type call struct {
	backend, path, method string
	header                http.Header
	body                  string
}

// mock is an OpenAI-compatible provider that records everything it receives and echoes the text back.
type mock struct {
	*httptest.Server
	name  string
	mu    sync.Mutex
	calls []call
	// handle may answer a request itself; returning false falls through to the echo.
	handle func(w http.ResponseWriter, r *http.Request, body map[string]any) bool
}

func newMock(t *testing.T, name string) *mock {
	t.Helper()
	m := &mock{name: name}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.Close)
	return m
}

func (m *mock) on(h func(w http.ResponseWriter, r *http.Request, body map[string]any) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handle = h
}

func (m *mock) seen(path string) []call {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []call
	for _, c := range m.calls {
		if path == "" || strings.HasPrefix(c.path, path) {
			out = append(out, c)
		}
	}
	return out
}

func (m *mock) forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}

func lastText(body map[string]any) string { return oai.LastUserText(oai.Messages(body)) }

func (m *mock) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.calls = append(m.calls, call{m.name, r.URL.String(), r.Method, r.Header.Clone(), string(raw)})
	h := m.handle
	m.mu.Unlock()
	body, _ := oai.DecodeObject(raw)
	if h != nil && h(w, r, body) {
		return
	}
	switch r.URL.Path {
	case "/v1/embeddings":
		in, _ := body["input"].([]any)
		if s, ok := body["input"].(string); ok {
			in = []any{s}
		}
		data := []any{}
		for i, x := range in {
			s := strings.ToLower(fmt.Sprint(x))
			v := []any{0.05, 0.05, 0.05}
			if strings.Contains(s, "kubernetes") || strings.Contains(s, "cluster") {
				v[0] = 1.0
			}
			if strings.Contains(s, "invoice") {
				v[1] = 1.0
			}
			data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": v})
		}
		oai.WriteJSON(w, 200, map[string]any{"object": "list", "data": data, "model": body["model"]})
	case "/v1/chat/completions":
		if body["stream"] == true {
			streamEcho(w, lastText(body), 1)
			return
		}
		oai.WriteJSON(w, 200, map[string]any{"id": "c1", "object": "chat.completion", "model": body["model"],
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "echo: " + lastText(body)}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150}})
	case "/v1/systemone":
		answers := map[string]any{}
		qs, _ := body["questions"].(map[string]any)
		for id := range qs {
			answers[id] = map[string]any{"type": "noul", "noul": 0.98, "echo": fmt.Sprint(body["state"])}
		}
		oai.WriteJSON(w, 200, map[string]any{"answers": answers})
	case "/v1/images/generations":
		oai.WriteJSON(w, 200, map[string]any{"created": 1, "data": []any{map[string]any{"url": "https://img.example.com/1.png", "revised_prompt": body["prompt"]}}})
	case "/v1/batches":
		oai.WriteJSON(w, 200, map[string]any{"id": "batch_1", "object": "batch", "status": "validating", "metadata": body["metadata"]})
	default:
		oai.WriteJSON(w, 200, map[string]any{"id": "batch_1", "object": "batch", "status": "completed"})
	}
}

// streamEcho sends text n runes at a time, once as content and once as the arguments of a tool call.
func streamEcho(w http.ResponseWriter, text string, n int) {
	w.Header().Set("Content-Type", "text/event-stream")
	ev := func(delta map[string]any, finish any) {
		fmt.Fprintf(w, "data: %s\n\n", oai.Encode(map[string]any{"id": "s1", "object": "chat.completion.chunk", "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}))
		_ = http.NewResponseController(w).Flush()
	}
	ev(map[string]any{"role": "assistant", "content": ""}, nil)
	r := []rune(text)
	for i := 0; i < len(r); i += n {
		ev(map[string]any{"content": string(r[i:min(len(r), i+n)])}, nil)
	}
	ev(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "t1", "type": "function", "function": map[string]any{"name": "save", "arguments": ""}}}}, nil)
	args := []rune(string(oai.Encode(map[string]any{"note": text})))
	for i := 0; i < len(args); i += n {
		ev(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": string(args[i:min(len(args), i+n)])}}}}, nil)
	}
	ev(map[string]any{}, "tool_calls")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

type rig struct {
	t           *testing.T
	srv         *Server
	data, admin *httptest.Server
	dir         string
	cfg         *config.GatewayConfig
	logs        *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// backend returns a backend with every capability.
func backend(m *mock, caps ...string) config.Backend {
	if len(caps) == 0 {
		caps = []string{"chat", "vision", "diffusion", "embeddings", "decision", "batch"}
	}
	return config.Backend{Name: m.name, BaseURL: m.URL + "/v1", Auth: config.AuthSecret, Tier: "base", Priority: 100, Capabilities: caps, TimeoutSeconds: 5,
		Models: config.Models{Chat: "chat-model", Vision: "vision-model", Diffusion: "image-model", Embeddings: "embed-model", Decision: "decision-model"},
		Batch:  config.Batch{Mode: config.BatchBoth, WindowUTC: "00:00-00:00", MaxConcurrency: 2}, Pricing: config.Pricing{InputPer1M: 0.1, OutputPer1M: 0.2}}
}

func (r *rig) write(cfg *config.GatewayConfig) {
	r.t.Helper()
	raw, err := config.Marshal(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, s := range append([]string{backendToken}, gatewayKey, adminKey) {
		if bytes.Contains(raw, []byte(s)) {
			r.t.Fatalf("gateway.yaml holds a token")
		}
	}
	sec := filepath.Join(r.dir, "secrets")
	if err := os.MkdirAll(sec, 0o700); err != nil {
		r.t.Fatal(err)
	}
	for i := range cfg.Backends {
		r.file("secrets/"+cfg.Backends[i].Name, backendToken)
	}
	r.file("secrets/"+config.GatewayKeysFile, gatewayKey)
	r.file("secrets/"+config.AdminKeyFile, adminKey)
	tmp := filepath.Join(r.dir, "tmp.yaml")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(r.dir, "gateway.yaml")); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) file(name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// start runs a gateway over the mocks. The configuration has an infra and a billing domain.
func start(t *testing.T, edit func(*config.GatewayConfig), backends ...config.Backend) *rig {
	t.Helper()
	cfg := config.Default()
	cfg.Name, cfg.Backends = "test", backends
	cfg.Domains = []config.Domain{
		{Name: "infra", Keywords: []string{"kubernetes", "cluster"}, Examples: []string{"kubernetes cluster is down"}, SystemPrompt: "You are an SRE."},
		{Name: "billing", Keywords: []string{"invoice"}, Examples: []string{"invoice is wrong"}, SystemPrompt: "You handle invoices."},
	}
	cfg.Cards = []config.Card{{Name: "runbook", Domains: []string{"infra"}, Trigger: "always", Slot: "system-suffix", MaxTokens: 50, Content: "Drain the node first."}}
	cfg.Policy.LoopGuard.MaxIdenticalRequests = 0 // the tests repeat themselves
	cfg.Policy.LoopGuard.DetectTextStreamLoops = true
	if edit != nil {
		edit(&cfg)
	}
	r := &rig{t: t, dir: t.TempDir(), cfg: &cfg, logs: &lockedBuffer{}}
	r.write(&cfg)
	s, err := New(Options{ConfigPath: filepath.Join(r.dir, "gateway.yaml"), SecretsDir: filepath.Join(r.dir, "secrets"), Version: "test",
		Logger: slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	r.srv, r.data, r.admin = s, httptest.NewServer(s.DataHandler()), httptest.NewServer(s.AdminHandler())
	t.Cleanup(func() { r.data.CloseClientConnections(); r.data.Close() })
	t.Cleanup(func() { r.admin.CloseClientConnections(); r.admin.Close() })
	return r
}

// startBatch adds a real batch store that runs its tasks through a gateway with the same configuration.
func startBatch(t *testing.T, edit func(*config.GatewayConfig), backends ...config.Backend) (*rig, string) {
	t.Helper()
	var h http.Handler
	var mu sync.Mutex
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		x := h
		mu.Unlock()
		x.ServeHTTP(w, r)
	}))
	t.Cleanup(store.Close)
	r := start(t, func(c *config.GatewayConfig) {
		c.Endpoints.Batch = config.BatchService{Enabled: true, StoreURL: store.URL}
		if edit != nil {
			edit(c)
		}
	}, backends...)
	db := filepath.Join(t.TempDir(), "tasks.db")
	st, err := batch.Open(db, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	bs := batch.NewServer(batch.ServerOptions{Store: st, Executor: NewExecutor(r.srv), Keys: r.srv.StoreKeys, Logger: slog.New(slog.DiscardHandler), Now: time.Now})
	mu.Lock()
	h = bs.Handler()
	mu.Unlock()
	t.Cleanup(func() { bs.Close(); _ = st.Close() })
	return r, db
}

type reply struct {
	status int
	header http.Header
	raw    string
	json   map[string]any
}

func (r reply) code() string {
	e, _ := r.json["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func do(t *testing.T, method, url string, body any, headers ...string) reply {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := reply{status: res.StatusCode, header: res.Header, raw: string(raw)}
	_ = json.Unmarshal(raw, &out.json)
	return out
}

func (r *rig) post(path string, body any, headers ...string) reply {
	r.t.Helper()
	return do(r.t, http.MethodPost, r.data.URL+path, body, headers...)
}

func (r *rig) get(path string, headers ...string) reply {
	r.t.Helper()
	return do(r.t, http.MethodGet, r.data.URL+path, nil, headers...)
}

func chat(text string, more ...any) map[string]any {
	b := map[string]any{"model": "topology-auto", "messages": []any{map[string]any{"role": "user", "content": text}}}
	for i := 0; i+1 < len(more); i += 2 {
		b[more[i].(string)] = more[i+1]
	}
	return b
}

// sse joins the text and the tool arguments of a chat stream.
func sse(t *testing.T, raw string) (content, args string, events []map[string]any, done bool) {
	t.Helper()
	sc := bufio.NewScanner(strings.NewReader(raw))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if d == "[DONE]" {
			done = true
			continue
		}
		var c map[string]any
		if err := json.Unmarshal([]byte(d), &c); err != nil {
			t.Fatalf("invalid event %q: %v", d, err)
		}
		events = append(events, c)
		cs, _ := c["choices"].([]any)
		for _, x := range cs {
			delta, _ := x.(map[string]any)["delta"].(map[string]any)
			s, _ := delta["content"].(string)
			content += s
			tcs, _ := delta["tool_calls"].([]any)
			for _, tc := range tcs {
				f, _ := tc.(map[string]any)["function"].(map[string]any)
				a, _ := f["arguments"].(string)
				args += a
			}
		}
	}
	return
}

func contains(t *testing.T, where, s string, forbidden []string) {
	t.Helper()
	for _, f := range forbidden {
		if strings.Contains(s, f) {
			t.Errorf("%s holds %q:\n%.600s", where, f, s)
		}
	}
}

// clean checks that no upstream saw personal data, in any part of any request.
func (m *mock) clean(t *testing.T) {
	t.Helper()
	for _, c := range m.seen("") {
		contains(t, m.name+" "+c.path, c.path+fmt.Sprint(c.header)+c.body, personal)
	}
}
