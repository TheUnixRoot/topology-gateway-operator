package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func start(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(newMock("mock-test").handler())
	t.Cleanup(s.Close)
	return s
}

func do(t *testing.T, s *httptest.Server, method, path, body string, header ...string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, raw
}

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	return v
}

type completion struct {
	Model   string
	Choices []struct {
		Message, Delta struct{ Content string }
		FinishReason   *string `json:"finish_reason"`
	}
	Mock  struct{ SystemPromptChars int }
	Usage map[string]int
}

const conversation = `"messages":[{"role":"system","content":"Añade"},{"role":"user","content":"first"},{"role":"assistant","content":"x"},` +
	`{"role":"user","content":[{"type":"text","text":"id [PII:ES_DNI_NIE_1] ñ"},{"type":"image_url","image_url":{"url":"data:"}}]}]`

func TestChatJSON(t *testing.T) {
	status, raw := do(t, start(t), "POST", "/v1/chat/completions", `{"model":"m1",`+conversation+`}`)
	c := decode[completion](t, raw)
	if status != 200 || c.Model != "m1" || c.Choices[0].Message.Content != "id [PII:ES_DNI_NIE_1] ñ\n[image_url]" || c.Mock.SystemPromptChars != 5 || c.Usage["total_tokens"] == 0 {
		t.Fatalf("%d %s", status, raw)
	}
}

func TestChatStream(t *testing.T) {
	status, raw := do(t, start(t), "POST", "/v1/chat/completions", `{"model":"m1","stream":true,"stream_options":{"include_usage":true},`+conversation+`}`)
	if status != 200 {
		t.Fatal(status)
	}
	var text string
	var events, markers, finished int
	var usage, done bool
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		c := decode[completion](t, []byte(data))
		usage = usage || c.Usage != nil
		if len(c.Choices) == 0 {
			continue
		}
		events++
		text += c.Choices[0].Delta.Content
		if strings.Contains(c.Choices[0].Delta.Content, "[PII:ES_DNI_NIE_1]") {
			markers++
		}
		if c.Choices[0].FinishReason != nil {
			finished++
		}
	}
	if text != "id [PII:ES_DNI_NIE_1] ñ\n[image_url]" || events < 5 || markers != 0 || finished != 1 || !usage || !done {
		t.Fatalf("text %q, %d events, %d whole markers, %d finish, usage %v, done %v", text, events, markers, finished, usage, done)
	}
}

func TestEmbeddingsAreDeterministicAndSimilarityMakesSense(t *testing.T) {
	s := start(t)
	_, raw := do(t, s, "POST", "/v1/embeddings", `{"model":"e","input":["Why was I charged twice on my invoice?","I was charged twice, please check the invoices","The Kubernetes pod is crash looping",""]}`)
	r := decode[struct {
		Data []struct {
			Index     int
			Embedding []float64
		}
	}](t, raw)
	if len(r.Data) != 4 {
		t.Fatalf("%d vectors", len(r.Data))
	}
	cos := func(a, b []float64) (x float64) {
		for i := range a {
			x += a[i] * b[i]
		}
		return x
	}
	for i, d := range r.Data {
		if d.Index != i || len(d.Embedding) != dims || math.Abs(cos(d.Embedding, d.Embedding)-1) > 1e-9 {
			t.Fatalf("vector %d: index %d, %d dims, norm² %v", i, d.Index, len(d.Embedding), cos(d.Embedding, d.Embedding))
		}
	}
	near, far := cos(r.Data[0].Embedding, r.Data[1].Embedding), cos(r.Data[0].Embedding, r.Data[2].Embedding)
	if near < 0.6 || far > 0.2 {
		t.Fatalf("near %.3f, far %.3f", near, far)
	}
	if _, again := do(t, s, "POST", "/v1/embeddings", `{"input":"Why was I charged twice on my invoice?"}`); !strings.Contains(string(raw), string(again[strings.Index(string(again), `"embedding":[`):strings.Index(string(again), "]")])) {
		t.Fatal("not deterministic")
	}
	if status, _ := do(t, s, "POST", "/v1/embeddings", `{"input":[1,2]}`); status != 400 {
		t.Fatalf("token ids: %d", status)
	}
}

func TestDecisions(t *testing.T) {
	s := start(t)
	body := `{"state":"s","questions":{"a":{"type":"noul"},"b":{"type":"choice","criteria":{"y":null,"x":"d"}},"c":{"type":"score"},"d":{"type":"box"}}}`
	for _, path := range []string{"/v1/systemone", "/v1/decisions"} {
		status, raw := do(t, s, "POST", path, body)
		r := decode[struct{ Answers map[string]map[string]any }](t, raw)
		if status != 200 || r.Answers["a"]["noul"] != 0.9 || r.Answers["b"]["choice"] != "x" || r.Answers["c"]["score"] != 1.5 || r.Answers["d"]["type"] != "box" {
			t.Fatalf("%s: %d %s", path, status, raw)
		}
	}
	for _, bad := range []string{`{}`, `{"state":"s","questions":{}}`, `{"state":"s","questions":{"a":{"type":"other"}}}`, `{"state":"s","questions":{"a":{"type":"choice"}}}`} {
		if status, _ := do(t, s, "POST", "/v1/systemone", bad); status != 400 {
			t.Errorf("%s: %d", bad, status)
		}
	}
}

func TestImages(t *testing.T) {
	_, raw := do(t, start(t), "POST", "/v1/images/generations", `{"prompt":"a cat","n":2}`)
	r := decode[struct {
		Data []struct {
			B64 string `json:"b64_json"`
		}
	}](t, raw)
	if len(r.Data) != 2 {
		t.Fatalf("%s", raw)
	}
	b, err := base64.StdEncoding.DecodeString(r.Data[0].B64)
	if err != nil {
		t.Fatal(err)
	}
	if img, err := png.Decode(bytes.NewReader(b)); err != nil || img.Bounds().Dx() != 1 || img.Bounds().Dy() != 1 {
		t.Fatalf("not a 1x1 png: %v", err)
	}
}

func TestBatches(t *testing.T) {
	s := start(t)
	_, raw := do(t, s, "POST", "/v1/batches", `{"input_file_id":"file-1","endpoint":"/v1/chat/completions","completion_window":"24h"}`)
	id := decode[batch](t, raw).ID
	do(t, s, "POST", "/v1/batches", `{"input_file_id":"file-2"}`)
	if _, raw = do(t, s, "GET", "/v1/batches/"+id, ""); decode[batch](t, raw).Status != "in_progress" {
		t.Fatalf("%s", raw)
	}
	if _, raw = do(t, s, "POST", "/v1/batches/"+id+"/cancel", ""); decode[batch](t, raw).Status != "cancelled" {
		t.Fatalf("%s", raw)
	}
	_, raw = do(t, s, "GET", "/v1/batches", "")
	if l := decode[struct{ Data []batch }](t, raw).Data; len(l) != 2 || l[1].ID != id || l[1].Status != "cancelled" {
		t.Fatalf("%s", raw)
	}
	if status, _ := do(t, s, "GET", "/v1/batches/none", ""); status != 404 {
		t.Fatal(status)
	}
}

func TestLog(t *testing.T) {
	s := start(t)
	do(t, s, "POST", "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, "Authorization", "Bearer abc", "X-LoRA-Adapter", "tone")
	do(t, s, "GET", "/v1/models", "")
	do(t, s, "GET", "/v1/nothing", "")
	_, raw := do(t, s, "GET", "/__log", "")
	l := decode[[]entry](t, raw)
	sum := sha256.Sum256([]byte("Bearer abc"))
	if len(l) != 3 || l[0].Path != "/v1/chat/completions" || !strings.Contains(l[0].Body, "hi") || !l[0].AuthorizationSent || l[0].AuthorizationSHA256 != hex.EncodeToString(sum[:]) ||
		l[0].LoRA != "tone" || l[1].AuthorizationSent || l[2].Path != "/v1/nothing" || strings.Contains(string(raw), "Bearer") {
		t.Fatalf("%s", raw)
	}
	do(t, s, "DELETE", "/__log", "")
	if _, raw = do(t, s, "GET", "/__log", ""); strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("%s", raw)
	}
}

func TestLogIsBounded(t *testing.T) {
	m := newMock("m")
	h := m.handler()
	for range maxEntries + 5 {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/models", nil))
	}
	if len(m.entries) != maxEntries {
		t.Fatal(len(m.entries))
	}
}

func TestOutages(t *testing.T) {
	s := start(t)
	if status, _ := do(t, s, "POST", "/__fail?mode=500", ""); status != 200 {
		t.Fatal(status)
	}
	if status, _ := do(t, s, "GET", "/v1/models", ""); status != 500 {
		t.Fatal(status)
	}
	if status, _ := do(t, s, "GET", "/healthz", ""); status != 200 {
		t.Fatal("the probe must survive an outage")
	}
	do(t, s, "POST", "/__fail?mode=hang", "")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", s.URL+"/v1/models", nil)
	if res, err := s.Client().Do(req); !errors.Is(err, context.DeadlineExceeded) {
		if err == nil {
			res.Body.Close()
		}
		t.Fatalf("answered: %v", err)
	}
	do(t, s, "POST", "/__fail?mode=off", "")
	if status, _ := do(t, s, "GET", "/v1/models", ""); status != 200 {
		t.Fatal(status)
	}
	if status, _ := do(t, s, "POST", "/__fail?mode=boom", ""); status != 400 {
		t.Fatal(status)
	}
}
