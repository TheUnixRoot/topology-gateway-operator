package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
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
	idle(t, r)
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
	for doc, want := range map[string][2]int{
		`{}`: {1}, ` [ ] `: {1}, `1`: {1}, `{"a":1}`: {2}, `[1,2,3]`: {4}, `{"a":{"b":[1,{}]},"c":"x"}`: {6}, `[[],[],[[]]]`: {5},
		`{"a":"1,2,[3],{4}"}`: {2}, `["a\\",1]`: {3}, `["a\",[1,2",1]`: {3}, `["\\\"",1]`: {3}, `["a`: {2}, `["`: {2}, `["a\`: {2}, ``: {1}, `]}`: {1},
		// Only the arguments of tool calls are decoded again.
		`["[1,2]"]`: {2}, `{"content":"[1,2]"}`: {2}, `{"arguments":"plain, text"}`: {2}, `{"arguments":"{}"}`: {2, 1}, `{"arguments" : "[1,2]"}`: {2, 2},
		`{"input":"  \n[1,2]"}`: {2, 2}, `{"arguments":"\u005b1\u002C2]"}`: {2, 2}, `{"\u0061rguments":"[1,2]"}`: {2, 2},
		`{"arguments":[{"a":"[1,2]"},"[1,2]"],"b":"[1,2]"}`: {6, 2}, `{"arguments":{},"b":["[1,2]"]}`: {4},
	} {
		if values, embedded := countValues([]byte(doc)); values != want[0] || embedded != want[1] {
			t.Errorf("%s: %d and %d, want %v", doc, values, embedded, want)
		}
	}
}

// heapInUse without garbage.
func heapInUse() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC() // pools survive the first one
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// The budgets are about memory, not about the size of the bodies: reading and inspecting a text takes many times its size.
func TestLargeTextsStayInTheBudget(t *testing.T) {
	r := start(t, nil, backend(newMock(t, "cloud"), "chat"))
	body := `{"messages":[{"role":"user","content":"` + strings.Repeat("a%20%25 b", (30<<20)/9) + `"}]}`
	defer debug.SetGCPercent(debug.SetGCPercent(20)) // garbage would hide what the requests hold
	before, done := heapInUse(), make(chan struct{})
	var served atomic.Int32
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				switch res := post(t, r.data.URL+"/v1/chat/routing-preview", body); {
				case res.StatusCode == 200:
					served.Add(1)
				case res.StatusCode != 503 || res.Header.Get("Retry-After") == "":
					t.Errorf("%d %v", res.StatusCode, res.Header)
				}
			})
		}
		wg.Wait()
	}()
	peak := int64(0)
	for running := true; running; {
		select {
		case <-done:
			running = false
		case <-time.After(5 * time.Millisecond):
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, int64(m.HeapInuse)-before)
		}
	}
	if t.Logf("%d of 8 requests served with %d MB of heap", served.Load(), peak/1e6); peak > (bodyBudget+workBudget)*5/4 || served.Load() == 0 {
		t.Error("too much memory, or nobody was served")
	}
	idle(t, r)
}

// Many clients only look for an answer when they have sent everything. A connection that breaks before tells them nothing.
func TestRefusedClientsCanReadTheAnswer(t *testing.T) {
	r := start(t, nil, backend(newMock(t, "cloud"), "chat"))
	if !r.srv.bodies.TryAcquire(bodyBudget) {
		t.Fatal("the budget is not whole")
	}
	defer r.srv.bodies.Release(bodyBudget)
	c, err := net.Dial("tcp", r.data.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	const blocks = 20
	block := bytes.Repeat([]byte("a"), 1<<20)
	fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", blocks*len(block))
	for i := range blocks {
		if i == 2 {
			time.Sleep(time.Second) // net/http keeps a refused connection for half a second
		}
		if _, err := c.Write(block); err != nil {
			t.Fatalf("block %d: %v", i, err)
		}
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 503 || res.Header.Get("Retry-After") == "" {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}
}

// Clients that all stop in the middle of a large body: some are refused at once, so that the others can go on.
func TestUnfinishedBodiesStayInTheBudget(t *testing.T) {
	r := start(t, nil, backend(newMock(t, "cloud"), "chat"))
	const size = 30 << 20
	block, before := bytes.Repeat([]byte("a"), 1<<20), heapInUse()
	var wg sync.WaitGroup
	for range 12 {
		c, err := net.Dial("tcp", r.data.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		wg.Go(func() {
			fmt.Fprintf(c, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size+1)
			for range size >> 20 {
				if _, err := c.Write(block); err != nil {
					return // refused
				}
			}
		})
	}
	wg.Wait()
	eventually(t, "some bodies to be complete", func() bool {
		if r.srv.bodies.TryAcquire(bodyBudget - 2*size*textHeld) {
			r.srv.bodies.Release(bodyBudget - 2*size*textHeld)
			return false
		}
		return true
	})
	if held := heapInUse() - before; held > bodyBudget {
		t.Errorf("unfinished requests hold %d MiB of heap", held>>20)
	}
}

// The largest request that is allowed passes on an idle gateway.
func TestLargestRequestPasses(t *testing.T) {
	b := backend(newMock(t, "cloud"), "chat")
	b.TimeoutSeconds = 60
	r := start(t, nil, b)
	body := `{"messages":[{"role":"user","content":"x"}],"x":[` + strings.Repeat("0,", maxValues-10) + `0],"y":"`
	body += strings.Repeat("a", maxRequestBytes-len(body)-2) + `"}`
	if res := post(t, r.data.URL+"/v1/chat/completions", body); res.StatusCode != 200 {
		t.Errorf("%d", res.StatusCode)
	}
	idle(t, r)
}

// A request that waits for the model holds what it holds, and nothing of what the inspection took. Text that looks like JSON is
// text: agents with tool results in JSON must not fill the budget.
func TestWaitingRequestsHoldLittle(t *testing.T) {
	m := newMock(t, "cloud")
	b := backend(m, "chat")
	b.TimeoutSeconds = 60 // a timeout would give everything back
	r := start(t, nil, b)
	row := `{"id":1234,"ns":"prod","pod":"api-7f","cpu":12,"mem":300,"ready":true},`
	body := func(stream bool) string {
		return string(oai.Encode(map[string]any{"stream": stream, "messages": []any{map[string]any{"role": "user", "content": "go"},
			map[string]any{"role": "tool", "tool_call_id": "a", "content": "[" + strings.Repeat(row, 900_000/len(row)) + "{}]"}}}))
	}
	entered, release, failed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(failed)
	const n = 6
	for _, stream := range []bool{false, true} {
		doc := body(stream)
		m.on(func(w writer, _ *request, _ map[string]any) bool {
			if stream { // the first event ends the wait for the backend
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[]}\n\n")
				_ = http.NewResponseController(w).Flush()
			}
			entered <- struct{}{}
			select {
			case <-release:
			case <-failed:
			}
			return stream
		})
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				if res := post(t, r.data.URL+"/v1/chat/completions", doc); res.StatusCode != 200 {
					t.Errorf("stream %v: %d", stream, res.StatusCode)
				}
			})
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the request did not reach the backend")
			}
		}
		copies := int64(textHeld)
		if stream {
			copies = 1
		}
		free := bodyBudget - n*copies*int64(len(doc)) - n*100*valueMemory
		eventually(t, "the memory of the inspection", func() bool {
			if !r.srv.work.TryAcquire(workBudget) {
				return false
			}
			r.srv.work.Release(workBudget)
			if !r.srv.bodies.TryAcquire(free) {
				return false
			}
			r.srv.bodies.Release(free)
			return true
		})
		for range n {
			release <- struct{}{}
		}
		wg.Wait()
	}
	idle(t, r)
}

// While the model answers, a request keeps the redacted text for a failover and the encoded one, and a stream only the latter.
func TestWaitingRequestsDropTheirCopies(t *testing.T) {
	const size = 8 << 20
	entered, release, failed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // the mock would keep the body
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[]}\n\n")
			_ = http.NewResponseController(w).Flush()
		}
		entered <- struct{}{}
		select {
		case <-release:
		case <-failed:
		}
	}))
	defer up.Close()
	defer close(failed)
	b := backend(newMock(t, "cloud"), "chat")
	b.BaseURL, b.TimeoutSeconds = up.URL, 60
	r := start(t, nil, b)
	for stream, copies := range map[bool]int64{false: 2, true: 1} {
		body := string(oai.Encode(chat(email+strings.Repeat(" the cluster", size/12), "stream", stream)))
		before, done := heapInUse(), make(chan struct{})
		go func() { defer close(done); post(t, r.data.URL+"/v1/chat/completions", body) }()
		<-entered
		eventually(t, fmt.Sprintf("%d copies of the text with stream %v", copies, stream), func() bool {
			return heapInUse()-before < copies*size+size/2
		})
		release <- struct{}{}
		<-done
		runtime.KeepAlive(body)
	}
}

// The work on a large request waits for its turn, small requests pass meanwhile, and a failover needs the memory again.
func TestWorkBudget(t *testing.T) {
	first, second := newMock(t, "first"), newMock(t, "second")
	r := start(t, nil, backend(first, "chat"), backend(second, "chat"))
	const taken = workBudget - 8<<20
	if err := r.srv.work.Acquire(context.Background(), taken); err != nil {
		t.Fatal(err)
	}
	large := string(oai.Encode(chat(strings.Repeat("a ", 1<<20))))
	send := func() int { return post(t, r.data.URL+"/v1/chat/completions", large).StatusCode }
	got := make(chan int, 1)
	go func() { got <- send() }()
	eventually(t, "the large body", func() bool {
		if r.srv.bodies.TryAcquire(bodyBudget - 4<<20) {
			r.srv.bodies.Release(bodyBudget - 4<<20)
			return false
		}
		return true
	})
	if res := r.post("/v1/chat/completions", chat("hello")); res.status != 200 {
		t.Errorf("a small request next to a large one: %d %s", res.status, res.raw)
	}
	if s := <-got; s != 503 {
		t.Errorf("without memory for the work: %d", s)
	}
	r.srv.work.Release(taken)

	given := false
	first.on(func(w writer, _ *request, _ map[string]any) bool {
		given = r.srv.work.TryAcquire(workBudget) // the first call gave it back
		w.WriteHeader(500)
		return true
	})
	if s := send(); s != 503 || !given || len(second.seen("")) != 0 {
		t.Errorf("failover without memory: %d, given back %v, %d calls", s, given, len(second.seen("")))
	}
	r.srv.work.Release(workBudget)
	first.on(func(w writer, _ *request, _ map[string]any) bool { w.WriteHeader(500); return true })
	if s := send(); s != 200 {
		t.Errorf("failover: %d", s)
	}
	idle(t, r)
}

func post(t *testing.T, url, body string) *http.Response {
	res, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return &http.Response{}
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res
}

// idle waits until every request gave its memory back.
func idle(t *testing.T, r *rig) {
	t.Helper()
	eventually(t, "the budgets to be whole again", func() bool {
		return r.srv.bodies.TryAcquire(bodyBudget) && r.srv.work.TryAcquire(workBudget)
	})
}
