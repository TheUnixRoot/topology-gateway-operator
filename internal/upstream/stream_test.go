package upstream

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func open(t *testing.T, o PoolOptions, h http.HandlerFunc) (*Client, *Stream) {
	t.Helper()
	c := client(t, o, backend("a", serve(t, h).URL, 0))
	s := must(t, c, streaming()).Stream
	t.Cleanup(func() { _ = s.Close() })
	return c, s
}

func TestStream(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	twoChoices := `data: {"choices":[{"index":0,"delta":{"content":"a"}},{"index":1,"delta":{"content":"b"}}]}` + "\n\n"
	for _, tc := range []struct {
		name, body, text string
		err              error
		counted          bool
	}{
		{"plain", chunk("he") + chunk("llo") + finish + done, "hello", io.EOF, false},
		{"done without finish_reason", chunk("a") + done, "a", io.EOF, false},
		{"finish_reason without done", chunk("a") + finish, "a", io.EOF, false},
		{"cut", chunk("a") + chunk("b"), "ab", ErrInterrupted, true},
		{"cut in an event", chunk("a") + `data: {"choices":[{"index":0,"del`, "a", ErrInterrupted, true},
		{"one of two choices finished", twoChoices + finish, "a", ErrInterrupted, true},
		{"CRLF", strings.ReplaceAll(chunk("a")+finish+done, "\n", "\r\n"), "a", io.EOF, false},
		{"no space after the colon", strings.ReplaceAll(chunk("a")+finish+done, "data: ", "data:"), "a", io.EOF, false},
		{"BOM, comments and other fields", "\xef\xbb\xbf" + chunk("a") + ": ping\n\nevent: message\nid: 4\nretry: 5\n" + chunk("b") + "data:\n\n" + done, "ab", io.EOF, false},
		{"last line without its end", chunk("a") + "data: [DONE]", "a", io.EOF, false},
		{"last event without a blank line", chunk("a") + strings.TrimRight(finish, "\n"), "a", io.EOF, false},
		{"done right after an event", strings.TrimRight(chunk("a"), "\n") + "\n" + done, "a", io.EOF, false},
		{"event in several data lines", "data: {\"choices\":\ndata: [{\"index\":0,\"delta\":{\"content\":\"a\"}}]}\n\n" + done, "a", io.EOF, false},
		{"huge line", chunk(big) + done, big, io.EOF, false},
		{"line over the cap", chunk("a") + "data: {\"x\":\"" + strings.Repeat("x", maxEvent) + "\"}\n\n" + done, "a", ErrInterrupted, true},
		{"nothing is read after done", chunk("a") + done + chunk("b"), "a", io.EOF, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := open(t, PoolOptions{}, sse(tc.body))
			text, err := drain(s)
			if text != tc.text || !errors.Is(err, tc.err) {
				t.Fatalf("got %d bytes, %v", len(text), err)
			}
			if _, again := s.Next(); !errors.Is(again, tc.err) {
				t.Errorf("not sticky: %v", again)
			}
			_, _ = s.Close(), s.Close()
			if st := breakerOf(c, "a"); (st.Failures == 1) != tc.counted || st.Requests != 1 {
				t.Errorf("%+v", st)
			}
		})
	}
}

func TestStreamByteByByte(t *testing.T) {
	_, s := open(t, PoolOptions{}, func(w http.ResponseWriter, _ *http.Request) {
		for _, b := range []byte(strings.ReplaceAll(chunk("añ€")+chunk("🙂")+finish+done, "\n", "\r\n")) {
			_, _ = w.Write([]byte{b})
			w.(http.Flusher).Flush()
		}
	})
	if text, err := drain(s); text != "añ€🙂" || err != io.EOF {
		t.Fatalf("%q %v", text, err)
	}
}

func TestStreamFirstEventFailover(t *testing.T) {
	flushed := func(w http.ResponseWriter, body string) { sse(body)(w, nil) }
	for _, tc := range []struct {
		name, outcome string
		counted       bool
		h             http.HandlerFunc
	}{
		{"dies after the headers", "network", true, func(w http.ResponseWriter, _ *http.Request) { flushed(w, ""); panic(http.ErrAbortHandler) }},
		{"ends without events", "invalid_response", true, sse(": hello\n\n")},
		{"only done", "invalid_response", true, sse(done)},
		{"stalls after the headers", "timeout", true, func(w http.ResponseWriter, r *http.Request) { flushed(w, ""); hang(w, r) }},
		{"only comments", "timeout", true, func(w http.ResponseWriter, r *http.Request) {
			for r.Context().Err() == nil {
				flushed(w, ": keep-alive\n\n")
				time.Sleep(5 * time.Millisecond)
			}
		}},
		{"JSON instead of a stream", "invalid_response", true, answer(200, okBody)},
		{"event that is not JSON", "invalid_response", true, sse("data: oops\n\n")},
		{"error as the first event", "http_5xx", true, sse("data: {\"error\":{\"message\":\"overloaded\"}}\n\n")},
		{"rate limit as the first event", "rate_limited", true, sse("data: {\"error\":{\"code\":\"429\"},\"choices\":[]}\n\n")},
		{"error with choices as the first event", "http_5xx", true, sse("data: {\"error\":{\"message\":\"dead\"},\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"error\"}]}\n\n")},
		{"500", "http_5xx", true, answer(500, "{}")},
		{"404", "not_found", false, answer(404, "{}")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad, good := serve(t, tc.h), serve(t, sse(chunk("ok"), finish, done))
			c := client(t, PoolOptions{Timeout: func(b *config.Backend, _ string) time.Duration {
				if b.Name == "bad" {
					return 400 * time.Millisecond
				}
				return 10 * time.Second
			}}, backend("bad", bad.URL, 0), backend("good", good.URL, 1))
			r := must(t, c, streaming())
			if outcomes(r) != "bad:"+tc.outcome+" good:ok" || r.Status != 200 {
				t.Fatal(outcomes(r))
			}
			if text, err := drain(r.Stream); text != "ok" || err != io.EOF {
				t.Fatal(text, err)
			}
			if h, _, _ := good.last(); h.Get("Accept") != "text/event-stream" {
				t.Error(h)
			}
			if s := breakerOf(c, "bad"); (s.Failures == 1) != tc.counted {
				t.Errorf("%+v", s)
			}
		})
	}
	// An error event that blames the client goes back to it.
	c := client(t, PoolOptions{}, backend("a", serve(t, sse("data: {\"error\":{\"code\":400,\"message\":\"too long\"}}\n\n")).URL, 0))
	if r := must(t, c, streaming()); r.Status != 400 || r.Stream != nil || !json.Valid(r.Body) || breakerOf(c, "a").Failures != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestStreamStall(t *testing.T) {
	left := make(chan struct{})
	c, s := open(t, PoolOptions{Timeout: short(300 * time.Millisecond)}, func(w http.ResponseWriter, r *http.Request) {
		sse(chunk("a"))(w, r)
		for r.Context().Err() == nil { // comments are not events
			sse(": keep-alive\n\n")(w, r)
			time.Sleep(5 * time.Millisecond)
		}
		close(left)
	})
	if text, err := drain(s); text != "a" || !errors.Is(err, ErrStalled) {
		t.Fatal(text, err)
	}
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream connection stayed open")
	}
	if breakerOf(c, "a").Failures != 1 {
		t.Error("a stall must count")
	}
	// The answer was complete: a backend that does not hang up is not an error.
	c, s = open(t, PoolOptions{Timeout: short(300 * time.Millisecond)}, func(w http.ResponseWriter, r *http.Request) { sse(chunk("a"), finish)(w, r); hang(w, r) })
	if text, err := drain(s); text != "a" || err != io.EOF || breakerOf(c, "a").Failures != 0 {
		t.Fatal(text, err)
	}
}

func TestSlowReaderIsNotAStall(t *testing.T) {
	const idle = 250 * time.Millisecond
	gate := make(chan struct{})
	_, s := open(t, PoolOptions{Timeout: short(idle)}, func(w http.ResponseWriter, r *http.Request) {
		sse(chunk("a"), chunk("b"))(w, r)
		<-gate
		sse(chunk("c"), finish, done)(w, r)
	})
	for range 2 {
		if _, err := s.Next(); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * idle) // the time the client takes between two reads
	close(gate)
	if text, err := drain(s); text != "c" || err != io.EOF {
		t.Fatal(text, err)
	}
}

func TestMidStreamFailuresOpenTheBreaker(t *testing.T) {
	a := serve(t, sse(chunk("a")))
	ck := newClock()
	c := client(t, PoolOptions{Now: ck.now}, backend("a", a.URL, 0))
	for range 3 {
		_, _ = drain(must(t, c, streaming()).Stream)
	}
	if s := breakerOf(c, "a"); s.Breaker != StateOpen {
		t.Fatalf("%+v", s)
	}
	// A stream as the probe closes the circuit as soon as it starts, so that others do not wait for its end.
	ck.add(30 * time.Second)
	s := must(t, c, streaming()).Stream
	if breakerOf(c, "a").Breaker != StateClosed {
		t.Fatal("still half-open")
	}
	_, _ = drain(s)
	if st := breakerOf(c, "a"); st.ConsecutiveFailures != 1 {
		t.Fatalf("%+v", st)
	}
}

// Servers report a dead engine as an event when the 200 is already on the wire.
func TestErrorEventInTheMiddleOfAStream(t *testing.T) {
	pass := func(b *config.Backend) { b.Auth = config.AuthPassthrough }
	secret := func(*config.Backend) {}
	for _, tc := range []struct {
		name, event string
		auth        func(*config.Backend)
		failed      bool
	}{
		{"5xx", `{"error":{"message":"engine died","code":500}}`, secret, true},
		{"no status", `{"error":{"message":"engine died"}}`, secret, true},
		{"with choices", `{"error":{"message":"engine died","code":"server_error"},"choices":[{"index":0,"delta":{},"finish_reason":"error"}]}`, secret, true},
		{"rate limit", `{"error":{"code":429}}`, secret, true},
		{"quota of the client", `{"error":{"code":429}}`, pass, false},
		{"quota of the client by name", `{"error":{"code":"insufficient_quota"}}`, pass, false},
		{"refused by a filter", `{"error":{"code":400}}`, secret, false},
		{"refused with status_code", `{"error":{"code":"bad_tool","status_code":400}}`, secret, false},
		{"refused with a type", `{"error":{"type":"invalid_request_error","code":"tool_use_failed","param":null}}`, secret, false},
		{"refused with a code", `{"error":{"type":null,"code":"context_length_exceeded"}}`, secret, false},
		{"status next to the error", `{"error":"too long","status":400}`, secret, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := serve(t, sse(chunk("a"), "data: "+tc.event+"\n\n", chunk("b"), done))
			c := client(t, PoolOptions{}, backend("a", a.URL, 0, tc.auth))
			for range 3 {
				s := must(t, c, streaming()).Stream
				_, _ = s.Next()
				if data, err := s.Next(); err != nil || string(data) != tc.event {
					t.Fatalf("%s %v", data, err)
				}
				for range 2 {
					if _, err := s.Next(); err != ErrBackend {
						t.Fatal(err)
					}
				}
				_ = s.Close()
			}
			if s := breakerOf(c, "a"); (s.Breaker == StateOpen) != tc.failed || (s.Failures == 3) != tc.failed {
				t.Errorf("%+v", s)
			}
		})
	}
	// Some servers send the field with every event.
	for _, empty := range []string{"null", `""`, "{}", "[]", "false"} {
		c, s := open(t, PoolOptions{}, sse(strings.ReplaceAll(chunk("a")+chunk("b")+finish+"data: {\"choices\":[],\"usage\":{}}\n\n"+done, `{"choices"`, `{"error":`+empty+`,"choices"`)))
		if text, err := drain(s); text != "ab" || err != io.EOF || breakerOf(c, "a").Failures != 0 {
			t.Errorf("%s: %q %v", empty, text, err)
		}
	}
}

func TestStreamCancelAndClose(t *testing.T) {
	for _, how := range []string{"cancel", "close", "close while reading"} {
		t.Run(how, func(t *testing.T) {
			left := make(chan struct{})
			a := serve(t, func(w http.ResponseWriter, r *http.Request) { sse(chunk("a"))(w, r); hang(w, r); close(left) })
			c := client(t, PoolOptions{}, backend("a", a.URL, 0))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, err := c.Do(ctx, streaming())
			if err != nil {
				t.Fatal(err)
			}
			_, _ = r.Stream.Next()
			switch how {
			case "cancel":
				cancel()
			case "close":
				_ = r.Stream.Close()
			default:
				time.AfterFunc(20*time.Millisecond, func() { _ = r.Stream.Close() })
			}
			_, err = r.Stream.Next()
			if !errors.Is(err, ErrInterrupted) || errors.Is(err, context.Canceled) != (how == "cancel") {
				t.Fatal(err)
			}
			select {
			case <-left:
			case <-time.After(5 * time.Second):
				t.Fatal("the upstream connection stayed open")
			}
			if s := breakerOf(c, "a"); s.Failures != 0 || s.ConsecutiveFailures != 0 {
				t.Errorf("%+v", s)
			}
		})
	}
}

func TestConnectionIsReused(t *testing.T) {
	var mu sync.Mutex
	addrs, calls := map[string]bool{}, 0
	a := serve(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs[r.RemoteAddr] = true
		calls++
		mu.Unlock()
		sse(chunk("a"), finish, done)(w, r)
	})
	c := client(t, PoolOptions{}, backend("a", a.URL, 0))
	// The transport takes the connection back in the background, so the very next stream may still need a new one.
	eventually(t, "a stream uses the connection of an earlier one", func() bool {
		_, _ = drain(must(t, c, streaming()).Stream)
		mu.Lock()
		defer mu.Unlock()
		return len(addrs) < calls
	})
}

func TestHTTP2(t *testing.T) {
	left := make(chan int, 1)
	u := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "application/json" {
			answer(200, okBody)(w, r)
			return
		}
		sse(chunk("a"))(w, r)
		hang(w, r)
		left <- r.ProtoMajor
	}))
	u.EnableHTTP2 = true
	u.StartTLS()
	t.Cleanup(u.Close)
	tr := newTransport()
	tr.TLSClientConfig = &tls.Config{RootCAs: u.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	c := client(t, PoolOptions{Transport: tr}, backend("a", u.URL, 0))
	must(t, c, chat())
	s := must(t, c, streaming()).Stream
	_, _ = s.Next()
	_ = s.Close()
	select {
	case major := <-left:
		if major != 2 {
			t.Errorf("HTTP/%d", major)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream stream stayed open")
	}
}
