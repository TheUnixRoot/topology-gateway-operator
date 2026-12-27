package upstream

// Regression tests for the findings of the adversarial reviews of v0.2.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Somebody has to pay for the attempts that a backend got and never answered.
func TestAttemptsWithoutAReport(t *testing.T) {
	gone := httptest.NewServer(nil)
	gone.Close()
	for _, tc := range []struct {
		name   string
		url    string
		stream bool
		want   bool
	}{
		{"answer", serve(t, answer(200, okBody)).URL, false, false},
		{"stream", serve(t, sse(chunk("x"), finish, done)).URL, true, false},
		{"nobody there", gone.URL, false, false},
		{"refused", serve(t, answer(400, `{"error":{"message":"no"}}`)).URL, false, false},
		{"overloaded", serve(t, answer(529, `{}`)).URL, false, false},
		{"error with status 200", serve(t, answer(200, `{"error":{"code":429}}`)).URL, false, false},
		{"error as the first event", serve(t, sse(`data: {"error":{"code":500}}`+"\n\n")).URL, true, false},
		{"timeout", serve(t, hang).URL, false, true},
		{"silent stream", serve(t, func(w http.ResponseWriter, r *http.Request) { w.(http.Flusher).Flush(); hang(w, r) }).URL, true, true},
		{"broken answer", serve(t, answer(200, `{"id":`)).URL, false, true},
		{"empty stream", serve(t, sse(done)).URL, true, true},
	} {
		call := chat()
		call.Stream = tc.stream
		r, _ := client(t, PoolOptions{Timeout: short(200 * time.Millisecond)}, backend("a", tc.url, 0)).Do(context.Background(), call)
		if len(r.Attempts) != 1 || r.Attempts[0].Unreported != tc.want {
			t.Errorf("%s: %+v", tc.name, r.Attempts)
		}
		if r.Stream != nil {
			_ = r.Stream.Close()
		}
	}
	got := make(chan struct{})
	s := serve(t, func(w http.ResponseWriter, r *http.Request) { close(got); hang(w, r) })
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-got; time.Sleep(20 * time.Millisecond); cancel() }()
	if r, _ := client(t, PoolOptions{}, backend("a", s.URL, 0)).Do(ctx, chat()); outcomes(r) != "a:canceled" || !r.Attempts[0].Unreported {
		t.Errorf("abandoned: %+v", r.Attempts)
	}
}

// Clients act on the code and the type of an error.
func TestErrorOfKeepsTheCode(t *testing.T) {
	for data, want := range map[string]struct {
		status             int
		typ, code, message string
	}{
		`{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded","message":"Too long"}}}`: {400, "upstream_error", "context_length_exceeded", "Too long"},
		`{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"Slow down"}}}`:                      {429, "upstream_error", "rate_limit_exceeded", "Slow down"},
		`{"type":"error","code":"server_error","message":"It broke"}`:                                                               {502, "upstream_error", "server_error", "It broke"},
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`:                                               {529, "overloaded_error", "upstream_failed", "Overloaded"},
		`{"error":{"code":429,"message":"Wait"}}`:                                                                                   {429, "upstream_error", "upstream_failed", "Wait"},
		`{"error":{"code":"Some words, not a code","type":"BadRequestError","message":"m"}}`:                                        {502, "upstream_error", "upstream_failed", "m"},
		`{"error":"It broke"}`:                       {502, "upstream_error", "upstream_failed", "It broke"},
		`{"detail":"Unsupported model"}`:             {502, "upstream_error", "upstream_failed", "Unsupported model"},
		`{"detail":[{"input":"the whole request"}]}`: {502, "upstream_error", "upstream_failed", "The backend reported an error."},
		`[]`: {502, "upstream_error", "upstream_failed", "The backend reported an error."},
	} {
		if e := ErrorOf([]byte(data)); e.Status != want.status || e.Type != want.typ || e.Code != want.code || e.Message != want.message {
			t.Errorf("%s: %+v", data, e)
		}
	}
}
