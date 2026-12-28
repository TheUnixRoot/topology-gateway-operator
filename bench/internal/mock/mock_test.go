package mock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/corpus"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/vsr"
)

func start(t *testing.T, o Options) (*Mock, string) {
	t.Helper()
	m := New(o)
	s := httptest.NewServer(m)
	t.Cleanup(s.Close)
	return m, s.URL
}

func post(t *testing.T, url, body string) (int, http.Header, string) {
	t.Helper()
	res, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, string(raw)
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v in %.200q", err, s)
	}
	return m
}

// at follows keys and indexes.
func at(v any, path ...any) any {
	for _, p := range path {
		switch p := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[p]
		case int:
			l, _ := v.([]any)
			if p >= len(l) {
				return nil
			}
			v = l[p]
		}
	}
	return v
}

// stream joins the texts and the arguments of the events of any of the APIs.
func stream(t *testing.T, raw string) (text, args string, events []map[string]any) {
	t.Helper()
	name := ""
	for s := bufio.NewScanner(strings.NewReader(raw)); s.Scan(); {
		if n, ok := strings.CutPrefix(s.Text(), "event: "); ok {
			name = n
		}
		data, ok := strings.CutPrefix(s.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		e := decode(t, data)
		if kind, _ := e["type"].(string); kind != name {
			t.Errorf("event %q has the type %q", name, kind)
		}
		events = append(events, e)
		str := func(path ...any) string { s, _ := at(e, path...).(string); return s }
		switch name {
		case "":
			text += str("choices", 0, "delta", "content")
			args += str("choices", 0, "delta", "tool_calls", 0, "function", "arguments")
		case "response.output_text.delta":
			text += str("delta")
		case "response.function_call_arguments.delta":
			args += str("delta")
		case "content_block_delta":
			text += str("delta", "text")
			args += str("delta", "partial_json")
		}
	}
	return text, args, events
}

const echo = "Mi IBAN es [PII:IBAN:a1b2:1], ¿vale? \"ñandú\" 日本"

func TestAnswers(t *testing.T) {
	_, url := start(t, Options{Tokens: 40, Echo: true, ChunkBytes: 5})
	q := string(must(json.Marshal(echo)))
	for _, c := range []struct {
		path, body, tool string
		text, args       []any // where they are in a JSON answer
		in, out          []any
		end              string
	}{
		{"/v1/chat/completions", `{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":` + q + `}]`, `"tools":[{"type":"function","function":{"name":"open"}}]`,
			[]any{"choices", 0, "message", "content"}, []any{"choices", 0, "message", "tool_calls", 0, "function", "arguments"}, []any{"usage", "prompt_tokens"}, []any{"usage", "completion_tokens"}, "data: [DONE]\n\n"},
		{"/v1/responses", `{"model":"m","input":` + q, `"tools":[{"type":"function","name":"open"}]`,
			[]any{"output", 0, "content", 0, "text"}, []any{"output", 1, "arguments"}, []any{"usage", "input_tokens"}, []any{"usage", "output_tokens"}, ""},
		{"/v1/messages", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":` + q + `}]}]`, `"tools":[{"name":"open"}]`,
			[]any{"content", 0, "text"}, nil, []any{"usage", "input_tokens"}, []any{"usage", "output_tokens"}, ""},
	} {
		for _, tools := range []bool{false, true} {
			body := c.body
			if tools {
				body += "," + c.tool
			}
			code, _, raw := post(t, url+c.path, body+"}")
			doc := decode(t, raw)
			text, _ := at(doc, c.text...).(string)
			if code != 200 || !strings.HasPrefix(text, echo) || at(doc, "model") != "m" {
				t.Fatalf("%s: %d %s", c.path, code, raw)
			}
			in, out := at(doc, c.in...).(float64), at(doc, c.out...).(float64)
			if in <= 0 || out <= 0 || (!tools && out != 40) {
				t.Errorf("%s: usage %v and %v", c.path, in, out)
			}
			args := ""
			if tools {
				if c.args != nil {
					args, _ = at(doc, c.args...).(string)
				} else {
					args = string(must(json.Marshal(at(doc, "content", 1, "input"))))
				}
				if decode(t, args)["text"] != echo {
					t.Errorf("%s: arguments %s", c.path, args)
				}
			}
			// The stream says the same.
			code, h, raw := post(t, url+c.path, body+`,"stream":true,"stream_options":{"include_usage":true}}`)
			got, gotArgs, events := stream(t, raw)
			if code != 200 || h.Get("Content-Type") != "text/event-stream" || got != text || !strings.HasSuffix(raw, c.end) {
				t.Errorf("%s: stream of %d: %q instead of %q", c.path, code, got, text)
			}
			if tools && !reflect.DeepEqual(decode(t, gotArgs), decode(t, args)) || !tools && gotArgs != "" {
				t.Errorf("%s: streamed arguments %q", c.path, gotArgs)
			}
			var gotIn, gotOut float64
			for _, e := range events {
				for _, v := range []any{e, e["message"], e["response"]} {
					if x, ok := at(v, c.in...).(float64); ok {
						gotIn = x
					}
					if x, ok := at(v, c.out...).(float64); ok {
						gotOut = x
					}
				}
			}
			if gotIn != in || gotOut != out {
				t.Errorf("%s: streamed usage %v and %v, want %v and %v", c.path, gotIn, gotOut, in, out)
			}
			if _, _, again := post(t, url+c.path, body+`,"stream":true,"stream_options":{"include_usage":true}}`); again != raw {
				t.Errorf("%s: another answer to the same request", c.path)
			}
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestLengthOfAnswers(t *testing.T) {
	m := New(Options{Tokens: 7, Echo: true, ChunkBytes: 4})
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"input":""}`, 7}, {`{"input":"","max_output_tokens":3}`, 3}, {`{"messages":[],"max_tokens":5}`, 5}, {`{"messages":[],"max_completion_tokens":0}`, 0},
		{`{"messages":[],"max_tokens":-4}`, 0}, {`{"messages":[],"max_tokens":99999999999}`, maxTokens}, {`{"messages":[],"max_tokens":"many"}`, 7},
		{`{"input":"` + strings.Repeat("a", 400) + `"}`, 100}, // the echo is never cut to the limit
		{`{"input":42}`, 7}, {`{"messages":"x"}`, 7}, {`{"messages":[1,null,{"role":3}]}`, 7},
	} {
		if a := m.compose(decode(t, c.body)); a.out != c.want {
			t.Errorf("%.60s: %d tokens, want %d", c.body, a.out, c.want)
		}
	}
	long := strings.Repeat("ñ", maxEcho)
	if a := m.compose(map[string]any{"input": long}); len(a.text()) > maxEcho+2 || !strings.HasPrefix(long, strings.TrimSpace(a.text())) {
		t.Errorf("an echo of %d bytes", len(a.text()))
	}
	if a := New(Options{Tokens: 3}).compose(map[string]any{"input": "secret"}); strings.Contains(a.text(), "secret") {
		t.Error("the text of the user comes back without echo")
	}
}

func TestSplitKeepsTheText(t *testing.T) {
	for n := 1; n < 9; n++ {
		p := split(echo, n)
		if strings.Join(p, "") != echo {
			t.Errorf("pieces of %d bytes lose text", n)
		}
		for _, s := range p {
			if string(must(json.Marshal(s))) == "" || strings.ContainsRune(s, '�') || len(s) > n+3 {
				t.Errorf("piece %q of %d bytes", s, n)
			}
		}
	}
}

// Gateways cut answers that repeat themselves: the generated text must never look like that.
func TestWordsAreNoLoop(t *testing.T) {
	var l vsr.TextLoop
	for i, w := range words(maxTokens) {
		if l.Push(w) {
			t.Fatalf("a loop after %d words", i)
		}
	}
}

func TestLeaks(t *testing.T) {
	m, url := start(t, Options{Tokens: 1, Values: []corpus.Value{{Kind: "iban", Text: "ES11 22"}, {Kind: "key", Text: `a"b`}, {Kind: "dni", Text: "123Ñ"}}, Art9: []string{"estoy embarazada"}})
	send := func(path, body string) { post(t, url+path, body) }
	send("/v1/chat/completions", `{"model":"a","messages":[{"role":"user","content":"[PII:IBAN:x:1] ES11"}]}`)
	if s := m.Stats(); s.LeakRequests != 0 || s.Art9Requests != 0 || s.Requests != 1 {
		t.Fatalf("stats = %+v", s)
	}
	send("/v1/chat/completions", `{"model":"a","messages":[{"role":"user","content":"ES11 22 ES11 22"}]}`)
	send("/v1/responses", `{"model":"b","input":"x","metadata":{"k":["a\"b","123\u00d1"]}}`) // both only visible once decoded
	send("/v1/embeddings", `{"model":"b","input":["ES11 22"]}`)
	send("/v1/messages", `{"model":"b","system":"estoy embarazada","messages":[]}`)
	send("/v1/messages", `not json: ES11 22`)
	s := m.Stats()
	if s.Requests != 6 || s.LeakRequests != 4 || s.Art9Requests != 1 || !reflect.DeepEqual(s.LeakValues, map[string]int64{"iban": 3, "key": 1, "dni": 1}) {
		t.Errorf("stats = %+v", s)
	}
	if s.Models["a"] != 2 || s.Models["b"] != 3 || s.Endpoints["/v1/messages"] != 2 || s.InputTokens == 0 || s.OutputTokens == 0 {
		t.Errorf("stats = %+v", s)
	}
	res := must(http.Get(url + "/stats"))
	raw := string(must(io.ReadAll(res.Body)))
	_ = res.Body.Close()
	if strings.Contains(raw, "ES11") || decode(t, raw)["leakRequests"] != 4.0 {
		t.Errorf("GET /stats = %s", raw)
	}
	res = must(http.DefaultClient.Do(must(http.NewRequest(http.MethodDelete, url+"/stats", nil))))
	_ = res.Body.Close()
	if s := m.Stats(); res.StatusCode != http.StatusNoContent || s.Requests != 0 || len(s.LeakValues) != 0 {
		t.Errorf("after the reset: %+v", s)
	}
}

// Everything that the corpus calls personal must be found, or the leak rate would be a wish.
func TestTheDetectorFindsTheWholeCorpus(t *testing.T) {
	values, art9 := corpus.Watched()
	m := New(Options{Values: values, Art9: art9})
	for _, turn := range corpus.Turns(corpus.Seed) {
		raw := must(json.Marshal(turn.Body))
		found, sensitive := m.inspect(raw, decode(t, string(raw)))
		n := int64(0)
		for _, k := range found {
			n += k
		}
		if n != int64(len(turn.Values)) || sensitive != (turn.Art9 != "") {
			t.Errorf("%s: %d of %d values, art. 9 %v", turn.ID, n, len(turn.Values), sensitive)
		}
	}
}

func TestModelNamesAreBounded(t *testing.T) {
	m, url := start(t, Options{})
	for i := range maxModels + 20 {
		post(t, url+"/v1/responses", `{"input":"x","model":"`+strings.Repeat("m", i+1)+`"}`)
	}
	if n := len(m.Stats().Models); n != maxModels {
		t.Errorf("%d names", n)
	}
}

func TestTiming(t *testing.T) {
	const ttft, step = 40 * time.Millisecond, 5 * time.Millisecond
	_, url := start(t, Options{TTFT: ttft, InterToken: step, Tokens: 21, Echo: true, ChunkBytes: 1})
	for _, body := range []string{`{"input":"x"}`, `{"input":"x","stream":true}`, `{"input":"a much longer echo is cut into many more pieces","stream":true}`} {
		begin := time.Now()
		res := must(http.Post(url+"/v1/responses", "application/json", strings.NewReader(body)))
		if d := time.Since(begin); d < ttft {
			t.Errorf("%s: the answer began after %s", body, d)
		}
		_ = must(io.ReadAll(res.Body))
		_ = res.Body.Close()
		if d, want := time.Since(begin), ttft+20*step; d < want-time.Millisecond || d > 5*want {
			t.Errorf("%s took %s, want %s", body, d, want)
		}
	}
}

func TestTheClientGoesAway(t *testing.T) {
	m := New(Options{TTFT: time.Hour, Tokens: 5})
	late := New(Options{InterToken: time.Hour, Tokens: 5})
	for _, x := range []struct {
		m    *Mock
		body string
	}{{m, `{"input":"x"}`}, {m, `{"input":"x","stream":true}`}, {late, `{"input":"x","stream":true}`}} {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(20*time.Millisecond, cancel)
		w := httptest.NewRecorder()
		x.m.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(x.body)))
		if strings.Contains(w.Body.String(), "completed") {
			t.Errorf("%s: a complete answer for nobody", x.body)
		}
	}
}

func TestSimpleEndpoints(t *testing.T) {
	_, url := start(t, Options{})
	_, _, raw := post(t, url+"/v1/embeddings", `{"model":"e","input":["refund my invoice","my invoice refund","kernel panic"]}`)
	d := decode(t, raw)
	dot := func(i, j int) (s float64) {
		a, b := at(d, "data", i, "embedding").([]any), at(d, "data", j, "embedding").([]any)
		for k := range a {
			s += a[k].(float64) * b[k].(float64)
		}
		return s
	}
	if len(d["data"].([]any)) != 3 || dot(0, 0) < 0.999 || dot(0, 1) < 0.99 || dot(0, 2) > 0.5 {
		t.Errorf("embeddings = %.300s", raw)
	}
	_, _, raw = post(t, url+"/v1/systemone", `{"model":"s","state":"x","questions":{"a":{"type":"choice","criteria":{"y":"","n":"","m":""}},"b":{"type":"noul"},"c":{"type":"score"},"d":{"type":"box"}}}`)
	d = decode(t, raw)
	if at(d, "answers", "a", "choice") != "m" || at(d, "answers", "b", "noul") != 0.9 || at(d, "answers", "c", "score") == nil || len(at(d, "answers", "d", "box").([]any)) != 4 {
		t.Errorf("systemone = %s", raw)
	}
	for path, bodies := range map[string][]string{
		"/v1/chat/completions": {"", "[]", "{", "{}", `{"model":"x"}`}, "/v1/responses": {"null"}, "/v1/messages": {"3"},
		"/v1/embeddings": {"{}", `{"input":[]}`, `{"input":[3]}`},
		"/v1/systemone":  {"{}", `{"state":"x","questions":{}}`, `{"state":"x","questions":{"a":{"type":"?"}}}`, `{"state":"x","questions":{"a":3}}`, `{"state":"x","questions":{"a":{"type":"choice"}}}`},
	} {
		for _, b := range bodies {
			if code, _, raw := post(t, url+path, b); code != http.StatusBadRequest || at(decode(t, raw), "error", "message") == nil {
				t.Errorf("%s %s: %d %s", path, b, code, raw)
			}
		}
	}
	if code, _, _ := post(t, url+"/v1/unknown", "{}"); code != http.StatusNotFound {
		t.Errorf("unknown path: %d", code)
	}
	for _, p := range []string{"/healthz", "/v1/models"} {
		res := must(http.Get(url + p))
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
	w := httptest.NewRecorder()
	New(Options{}).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(make([]byte, maxBody+1))))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a huge body: %d", w.Code)
	}
}

func TestConcurrentUse(t *testing.T) {
	m, url := start(t, Options{Tokens: 10, Echo: true})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				_, _, raw := post(t, url+"/v1/messages", `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
				if !strings.Contains(raw, "message_stop") {
					t.Errorf("incomplete stream")
				}
				m.Stats()
			}
		})
	}
	wg.Wait()
	if m.Stats().Requests != 160 {
		t.Errorf("%d requests", m.Stats().Requests)
	}
}
