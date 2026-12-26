package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func TestNoHTMLOnAnyPath(t *testing.T) {
	r := start(t, func(c *config.GatewayConfig) { c.Auth.Required, c.Admin.AuthRequired = true, true }, backend(newMock(t, "cloud")))
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, port := range []struct{ url, key string }{{r.admin.URL, adminKey}, {r.data.URL, gatewayKey}} {
		for _, path := range []string{"//healthz", "/api/v1//status", "//v1/models", "/v1/./models", "/v1/x/../models", "//", "/unknown/"} {
			for key, want := range map[string]int{"": 401, port.key: 404} {
				req, _ := http.NewRequest(http.MethodGet, port.url+path, nil)
				req.Header.Set("Authorization", "Bearer "+key)
				res, err := c.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if res.StatusCode != want || res.Header.Get("Content-Type") != "application/json" || !json.Valid(raw) {
					t.Errorf("GET %s with key %q: %d %s %q, want %d", path, key, res.StatusCode, res.Header.Get("Content-Type"), raw, want)
				}
			}
		}
	}
}

// deadlineWriter records the write deadline that was in force at every write.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
	left     []time.Duration
}

func (d *deadlineWriter) SetWriteDeadline(at time.Time) error { d.deadline = at; return nil }

func (d *deadlineWriter) Write(p []byte) (int, error) {
	d.left = append(d.left, time.Until(d.deadline)) // very negative without a deadline
	return d.ResponseRecorder.Write(p)
}

// A client that stops reading must not hold the handler and the upstream connection for ever.
func TestEveryWriteHasADeadline(t *testing.T) {
	r := start(t, func(c *config.GatewayConfig) { c.Endpoints.Batch.Enabled = true }, backend(newMock(t, "cloud")))
	for _, tc := range []struct {
		h            http.Handler
		method, path string
		body         any
		status       int
		limit        time.Duration
	}{
		{r.srv.DataHandler(), "POST", "/v1/chat/completions", chat("go", "stream", true), 200, eventWriteTimeout},
		{r.srv.DataHandler(), "POST", "/v1/chat/completions", chat("go"), 200, answerWriteTimeout},
		{r.srv.DataHandler(), "POST", "/v1/chat/completions", map[string]any{}, 400, answerWriteTimeout},
		{r.srv.DataHandler(), "POST", "/v1/batches", map[string]any{"input_file_id": "f"}, 200, answerWriteTimeout},
		{r.srv.DataHandler(), "GET", "/v1/models", nil, 200, answerWriteTimeout},
		{r.srv.AdminHandler(), "GET", "/api/v1/openapi.json", nil, 200, answerWriteTimeout},
		{r.srv.AdminHandler(), "GET", "/metrics", nil, 200, answerWriteTimeout},
	} {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		tc.h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, bytes.NewReader(oai.Encode(tc.body))))
		if w.Code != tc.status || len(w.left) == 0 {
			t.Errorf("%s: %d, %d writes: %s", tc.path, w.Code, len(w.left), w.Body)
		}
		for i, left := range w.left {
			if left <= tc.limit-20*time.Second || left > tc.limit {
				t.Errorf("%s: write %d of %d may take %v, want %v", tc.path, i, len(w.left), left, tc.limit)
				break
			}
		}
	}
}

// deadlineSpy records the last read deadline that a server put on its newest connection.
type deadlineSpy struct {
	net.Listener
	mu       sync.Mutex
	accepted int
	read     time.Time
}

type spiedConn struct {
	net.Conn
	l *deadlineSpy
	n int
}

func (l *deadlineSpy) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.accepted, l.read = l.accepted+1, time.Time{}
	return spiedConn{c, l, l.accepted}, nil
}

func (c spiedConn) SetReadDeadline(t time.Time) error {
	c.l.mu.Lock()
	if c.n == c.l.accepted { // an earlier connection may still be closing
		c.l.read = t
	}
	c.l.mu.Unlock()
	return c.Conn.SetReadDeadline(t)
}

func (l *deadlineSpy) deadline() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.read
}

func TestUnreadBodiesHaveADeadline(t *testing.T) {
	r := start(t, func(c *config.GatewayConfig) { c.Auth.Required = true }, backend(newMock(t, "cloud")))
	listen := func() *deadlineSpy {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return &deadlineSpy{Listener: l}
	}
	data, admin := listen(), listen()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = r.srv.Serve(ctx, data, admin, 0, 0, time.Second) }()
	defer func() { cancel(); <-done }()
	const auth = "Authorization: Bearer " + gatewayKey + "\r\n"
	for name, tc := range map[string]struct {
		l             *deadlineSpy
		headers, body string
	}{
		"data port without a key": {data, "Content-Length: 1000\r\n", ""},
		"data port, chunked":      {data, "Transfer-Encoding: chunked\r\n", ""},
		"refused encoding":        {data, auth + "Content-Encoding: gzip\r\nContent-Length: 1000\r\n", ""},
		"half a body":             {data, auth + "Content-Length: 1000\r\n", "{"},
		"admin port":              {admin, "Content-Length: 1000\r\n", ""},
	} {
		c, err := net.Dial("tcp", tc.l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n%s\r\n%s", tc.headers, tc.body)
		eventually(t, "a read deadline for "+name, func() bool {
			left := time.Until(tc.l.deadline())
			return left > bodyReadTimeout-10*time.Second && left <= bodyReadTimeout
		})
		_ = c.Close()
	}

	// The event stream has no deadline, even when the client sent a body; the same connection serves several requests.
	c, err := net.Dial("tcp", admin.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprint(c, "POST /healthz HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}GET /api/v1/events/stream HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	var got []byte
	for buf := make([]byte, 4096); !bytes.Contains(got, []byte("retry: 3000")); {
		n, err := c.Read(buf)
		if got = append(got, buf[:n]...); err != nil {
			t.Fatalf("%v after %s", err, got)
		}
	}
	if d := admin.deadline(); !d.IsZero() {
		t.Errorf("the event stream ends in %v", time.Until(d))
	}
}

func TestBodyBudget(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m, "chat"))
	if err := r.srv.bodies.Acquire(context.Background(), bodyBudget-1000); err != nil {
		t.Fatal(err)
	}
	big, dense := chat(strings.Repeat("a", 2000)), `{"messages":[{"role":"user","content":"x"}],"x":[0,0,0,0]}`
	for name, body := range map[string]any{"large": big, "many values": dense} {
		res := r.post("/v1/chat/completions", body)
		if res.status != 503 || res.code() != "gateway_busy" || res.header.Get("Retry-After") == "" {
			t.Errorf("%s: %d %v %s", name, res.status, res.header, res.raw)
		}
	}
	if len(m.seen("")) != 0 {
		t.Error("a refused request reached the backend")
	}
	r.srv.bodies.Release(bodyBudget - 1000)
	entered, release := make(chan struct{}), make(chan struct{})
	m.on(func(writer, *request, map[string]any) bool { entered <- struct{}{}; <-release; return false })
	got := make(chan int, 1)
	go func() { got <- r.post("/v1/chat/completions", big).status }()
	<-entered
	if r.srv.bodies.TryAcquire(bodyBudget - 2000) {
		t.Error("a request in progress does not count")
	}
	close(release)
	if s := <-got; s != 200 {
		t.Errorf("status %d", s)
	}
	eventually(t, "the budget to be whole again", func() bool { return r.srv.bodies.TryAcquire(bodyBudget) })
}

// Clients that announce a large body and do not send it must not keep the others out.
func TestAnnouncedBodiesTakeNoBudget(t *testing.T) {
	r := start(t, nil, backend(newMock(t, "cloud"), "chat"))
	for range 12 {
		c, err := net.Dial("tcp", r.data.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n{", 30<<20)
	}
	if res := r.post("/v1/chat/completions", chat("hello")); res.status != 200 {
		t.Errorf("%d %s", res.status, res.raw)
	}
}

func TestBodiesOfManyValuesAreRefused(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m, "chat"))
	list := "[" + strings.Repeat("{},", maxValues) + "{}]"
	quoted, _ := json.Marshal(list)
	for name, body := range map[string]string{
		"values":              `{"messages":[{"role":"user","content":"x"}],"x":` + list + `}`,
		"tool call arguments": `{"messages":[{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":` + string(quoted) + `}}]}]}`,
	} {
		if res := r.post("/v1/chat/completions", body); res.status != 413 || res.code() != "request_too_large" {
			t.Errorf("%s: %d %.200s", name, res.status, res.raw)
		}
	}
	if len(m.seen("")) != 0 {
		t.Error("a refused request reached the backend")
	}
}

func TestCountValues(t *testing.T) {
	for doc, want := range map[string]int{
		`{}`: 1, ` [ ] `: 1, `1`: 1, `{"a":1}`: 2, `[1,2,3]`: 4, `{"a":{"b":[1,{}]},"c":"x"}`: 6, `[[],[],[[]]]`: 5,
		`{"a":"1,2,[3],{4}"}`: 2, `["a\\",1]`: 3, `["a\",[1,2",1]`: 3, `["\\\"",1]`: 3, `["a`: 2, `["`: 2, `["a\`: 2, ``: 1,
		`["{}"]`: 3, `["[1,2]"]`: 4, `["  \n[1,2]"]`: 4, `["\u005b1\u002C2]"]`: 4, `["plain, text"]`: 2,
	} {
		if got := countValues([]byte(doc)); got != want {
			t.Errorf("%s: %d, want %d", doc, got, want)
		}
	}
}
