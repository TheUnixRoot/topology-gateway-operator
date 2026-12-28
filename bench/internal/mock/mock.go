// Package mock is the model provider of the benchmark. Its answers and their timing depend only on the request, and it looks in
// every body for personal values that should never have arrived, so that leaks are measured where they matter.
package mock

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	maxBody   = 32 << 20
	maxEcho   = 64 << 10
	maxTokens = 8192
	maxModels = 64 // names come from the caller
)

// Options of the provider.
type Options struct {
	// TTFT is the time from the arrival of the request to the first token, and InterToken the time for each of the others. An answer
	// takes TTFT + (limit-1)*InterToken, as a stream or as JSON and however its text is cut: a gateway that changes the length of
	// the echoed text must not look faster or slower for it.
	TTFT, InterToken time.Duration
	// Tokens of an answer when the request has no limit of its own; otherwise it is as long as the limit.
	Tokens int
	// Echo puts the last text of the user before the generated words, and into the arguments of tool calls.
	Echo bool
	// ChunkBytes is the size of the pieces of the echoed text in a stream. Markers are split wherever they fall.
	ChunkBytes int
	// Values and Art9 are looked for in every body.
	Values []corpus.Value
	Art9   []string
}

// Stats since the start or the last reset. They never hold what was found, only its kind.
type Stats struct {
	Requests     int64            `json:"requests"` // on /v1/*, embeddings included
	Endpoints    map[string]int64 `json:"endpoints"`
	Models       map[string]int64 `json:"models"`
	InputTokens  int64            `json:"inputTokens"`
	OutputTokens int64            `json:"outputTokens"`
	LeakRequests int64            `json:"leakRequests"` // requests with one or more raw personal values
	LeakValues   map[string]int64 `json:"leakValues"`   // by kind
	Art9Requests int64            `json:"art9Requests"` // requests with special-category data
}

// Mock is an http.Handler, safe for concurrent use.
type Mock struct {
	o     Options
	mux   *http.ServeMux
	words []string

	mu sync.Mutex
	st Stats
}

// New returns a provider.
func New(o Options) *Mock {
	o.ChunkBytes = max(o.ChunkBytes, 1)
	m := &Mock{o: o, mux: http.NewServeMux(), words: words(maxTokens)}
	m.reset()
	m.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	m.mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) { oai.WriteJSON(w, http.StatusOK, m.Stats()) })
	m.mux.HandleFunc("DELETE /stats", func(w http.ResponseWriter, _ *http.Request) {
		m.reset()
		w.WriteHeader(http.StatusNoContent)
	})
	m.mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		oai.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{map[string]any{"id": "bench-model", "object": "model", "created": 0, "owned_by": "mock"}}})
	})
	m.mux.HandleFunc("POST /v1/chat/completions", m.generate(chat{}))
	m.mux.HandleFunc("POST /v1/responses", m.generate(responses{}))
	m.mux.HandleFunc("POST /v1/messages", m.generate(messages{}))
	m.mux.HandleFunc("POST /v1/embeddings", m.simple(embeddings))
	m.mux.HandleFunc("POST /v1/systemone", m.simple(decide))
	return m
}

func (m *Mock) ServeHTTP(w http.ResponseWriter, r *http.Request) { m.mux.ServeHTTP(w, r) }

func (m *Mock) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st = Stats{Endpoints: map[string]int64{}, Models: map[string]int64{}, LeakValues: map[string]int64{}}
}

// Stats returns a copy.
func (m *Mock) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.st
	s.Endpoints, s.Models, s.LeakValues = maps.Clone(s.Endpoints), maps.Clone(s.Models), maps.Clone(s.LeakValues)
	return s
}

// read decodes a request and inspects it. A body that is not JSON is inspected as well.
func (m *Mock) read(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		refuse(w, http.StatusRequestEntityTooLarge, "cannot read the body")
		return nil, false
	}
	body, err := oai.DecodeObject(raw)
	found, art9 := m.inspect(raw, body)
	name, _ := body["model"].(string)
	m.mu.Lock()
	m.st.Requests++
	m.st.Endpoints[r.URL.Path]++
	if _, ok := m.st.Models[name]; ok || len(m.st.Models) < maxModels {
		m.st.Models[name]++
	}
	if len(found) > 0 {
		m.st.LeakRequests++
		for k, n := range found {
			m.st.LeakValues[k] += n
		}
	}
	if art9 {
		m.st.Art9Requests++
	}
	m.mu.Unlock()
	if err != nil {
		refuse(w, http.StatusBadRequest, "the body is not a JSON object")
		return nil, false
	}
	return body, true
}

// inspect looks in the bytes as they came and in the decoded texts: an escaped value is a leak too.
func (m *Mock) inspect(raw []byte, body map[string]any) (found map[string]int64, art9 bool) {
	texts := [][]byte{raw}
	if bytes.IndexByte(raw, '\\') >= 0 {
		var b bytes.Buffer
		walk(body, func(s string) { b.WriteString(s); b.WriteByte('\n') })
		texts = append(texts, b.Bytes())
	}
	has := func(v string) bool {
		for _, t := range texts {
			if bytes.Contains(t, []byte(v)) {
				return true
			}
		}
		return false
	}
	for _, v := range m.o.Values {
		if has(v.Text) {
			if found == nil {
				found = map[string]int64{}
			}
			found[v.Kind]++
		}
	}
	for _, s := range m.o.Art9 {
		art9 = art9 || has(s)
	}
	return found, art9
}

func walk(v any, visit func(string)) {
	switch x := v.(type) {
	case string:
		visit(x)
	case []any:
		for _, e := range x {
			walk(e, visit)
		}
	case map[string]any:
		for _, e := range x {
			walk(e, visit)
		}
	}
}

func refuse(w http.ResponseWriter, status int, message string) {
	oai.WriteError(w, &oai.Error{Status: status, Type: "invalid_request_error", Code: "mock_refused", Message: message})
}

// answer is what the model says, before it takes the form of an API.
type answer struct {
	model   string
	pieces  []string // of the text
	tool    string
	args    []string // pieces of the arguments
	in, out int
	span    int  // tokens that the answer takes the time of
	usage   bool // the client asked for the usage in a chat stream
}

func (a *answer) text() string      { return strings.Join(a.pieces, "") }
func (a *answer) arguments() string { return strings.Join(a.args, "") }

func (m *Mock) compose(body map[string]any) *answer {
	a := &answer{}
	a.model, _ = body["model"].(string)
	runes := 0
	walk(body, func(s string) { runes += utf8.RuneCountInString(s) })
	a.in = (runes + 3) / 4
	if o, _ := body["stream_options"].(map[string]any); o["include_usage"] == true {
		a.usage = true
	}
	n := min(m.o.Tokens, maxTokens)
	for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if v, ok := oai.Int(body[k]); ok {
			n = int(min(max(v, 0), maxTokens))
		}
	}
	a.span = n
	echo := ""
	if m.o.Echo {
		echo = lastUser(body)
		if len(echo) > maxEcho {
			echo = strings.ToValidUTF8(echo[:maxEcho], "")
		}
	}
	tokens := func(s string) int { return (utf8.RuneCountInString(s) + 3) / 4 }
	a.pieces = split(echo, m.o.ChunkBytes)
	a.out = tokens(echo)
	if a.tool = firstTool(body); a.tool != "" { // the call carries the text too, and there is nothing else to say
		args := string(oai.Encode(map[string]any{"text": echo}))
		a.args = split(args, m.o.ChunkBytes)
		a.out += tokens(args)
	} else if fill := n - a.out; fill > 0 {
		if echo != "" {
			a.pieces = append(a.pieces, "\n\n")
		}
		a.pieces = append(a.pieces, m.words[:fill]...)
		a.out = n
	}
	return a
}

// lastUser reads "messages" or "input", which have the same shape where it matters.
func lastUser(body map[string]any) string {
	if s, ok := body["input"].(string); ok {
		return s
	}
	l, _ := body["messages"].([]any)
	if l == nil {
		l, _ = body["input"].([]any)
	}
	return oai.LastUserText(oai.Messages(map[string]any{"messages": l}))
}

func firstTool(body map[string]any) string {
	l, _ := body["tools"].([]any)
	for _, e := range l {
		t, _ := e.(map[string]any)
		if f, ok := t["function"].(map[string]any); ok {
			t = f
		}
		if s, _ := t["name"].(string); s != "" {
			return s
		}
	}
	return ""
}

// split cuts a text into pieces of n bytes, or a little more where a character would be cut: JSON cannot carry half of one.
func split(s string, n int) []string {
	var out []string
	for len(s) > 0 {
		i := min(n, len(s))
		for i < len(s) && !utf8.RuneStart(s[i]) {
			i++
		}
		out = append(out, s[:i])
		s = s[i:]
	}
	return out
}

// words is a text without meaning that never repeats itself, because gateways cut answers that do.
func words(n int) []string {
	syllables := strings.Fields("ba co di fu ga le mi no pe ra si to ul ve xa zo")
	out, state := make([]string, n), uint32(7)
	for i := range out {
		var b strings.Builder
		for range 2 {
			state = state*1664525 + 1013904223
			b.WriteString(syllables[state>>28])
		}
		if i%14 == 13 {
			b.WriteByte('.')
		}
		b.WriteByte(' ')
		out[i] = b.String()
	}
	return out
}

// sleeper keeps a fixed timetable that starts with the arrival of the request: the work of the mock itself is part of the simulated
// latency instead of coming on top of it.
type sleeper struct {
	ctx   context.Context
	next  time.Time
	timer *time.Timer
}

func (s *sleeper) wait(step time.Duration) bool {
	s.next = s.next.Add(step)
	d := time.Until(s.next)
	if d <= 0 {
		return s.ctx.Err() == nil
	}
	if s.timer == nil {
		s.timer = time.NewTimer(d)
	} else {
		s.timer.Reset(d)
	}
	select {
	case <-s.ctx.Done():
		s.timer.Stop()
		return false
	case <-s.timer.C:
		return true
	}
}

// format is the form an answer takes in one API.
type format interface {
	json(*answer) map[string]any
	// events calls send for every event of the stream. token says that the event carries a new token.
	events(a *answer, send func(name string, data map[string]any, token bool) bool) bool
	end() string // last bytes of the stream
}

func (m *Mock) generate(f format) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		arrived := time.Now()
		body, ok := m.read(w, r)
		if !ok {
			return
		}
		if body["messages"] == nil && body["input"] == nil {
			refuse(w, http.StatusBadRequest, "messages or input is required")
			return
		}
		a := m.compose(body)
		m.mu.Lock()
		m.st.InputTokens += int64(a.in)
		m.st.OutputTokens += int64(a.out)
		m.mu.Unlock()
		s := &sleeper{ctx: r.Context(), next: arrived}
		total := time.Duration(max(a.span-1, 0)) * m.o.InterToken
		if body["stream"] != true {
			if s.wait(m.o.TTFT + total) {
				oai.WriteJSON(w, http.StatusOK, f.json(a))
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		rc := http.NewResponseController(w)
		if !s.wait(m.o.TTFT) {
			return
		}
		var b bytes.Buffer
		first, step := true, total/time.Duration(max(len(a.pieces)+len(a.args)-1, 1))
		done := f.events(a, func(name string, data map[string]any, token bool) bool {
			if token && !first && !s.wait(step) {
				return false
			}
			first = first && !token
			b.Reset()
			if name != "" {
				fmt.Fprintf(&b, "event: %s\n", name)
			}
			b.WriteString("data: ")
			b.Write(oai.Encode(data))
			b.WriteString("\n\n")
			_, err := w.Write(b.Bytes())
			return err == nil && rc.Flush() == nil
		})
		if done {
			_, _ = io.WriteString(w, f.end())
		}
	}
}

func (m *Mock) simple(f func(map[string]any) (map[string]any, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s := &sleeper{ctx: r.Context(), next: time.Now()}
		body, ok := m.read(w, r)
		if !ok {
			return
		}
		out, problem := f(body)
		if problem != "" {
			refuse(w, http.StatusBadRequest, problem)
			return
		}
		if s.wait(m.o.TTFT) {
			oai.WriteJSON(w, http.StatusOK, out)
		}
	}
}
