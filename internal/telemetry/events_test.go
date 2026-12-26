package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
)

func ids(l []Event) []uint64 {
	out := []uint64{}
	for _, e := range l {
		out = append(out, e.ID)
	}
	return out
}

func publish(b *Bus, n int) {
	for range n {
		b.Publish(Event{Type: "request"})
	}
}

func TestBusRecentAndReplay(t *testing.T) {
	b := NewBus(4)
	if got := b.Recent(10); len(got) != 0 {
		t.Fatalf("empty bus: %v", got)
	}
	publish(b, 3)
	for _, c := range []struct {
		n    int
		want []uint64
	}{{-1, []uint64{}}, {0, []uint64{}}, {2, []uint64{2, 3}}, {3, []uint64{1, 2, 3}}, {99, []uint64{1, 2, 3}}} {
		if got := ids(b.Recent(c.n)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("Recent(%d) = %v, want %v", c.n, got, c.want)
		}
	}
	publish(b, 7) // 1..10, the ring keeps 7..10
	if got := ids(b.Recent(99)); !reflect.DeepEqual(got, []uint64{7, 8, 9, 10}) {
		t.Errorf("after the wrap: %v", got)
	}
	for _, c := range []struct {
		last uint64
		want []uint64
	}{
		{0, []uint64{7, 8, 9, 10}}, {3, []uint64{7, 8, 9, 10}}, {8, []uint64{9, 10}}, {10, []uint64{}},
		{11, []uint64{7, 8, 9, 10}}, {math.MaxUint64, []uint64{7, 8, 9, 10}}, // issued by another process
	} {
		replay, _, cancel := b.Subscribe(c.last)
		cancel()
		if got := ids(replay); !reflect.DeepEqual(got, c.want) {
			t.Errorf("Subscribe(%d) replays %v, want %v", c.last, got, c.want)
		}
	}
}

func TestPublishSanitizes(t *testing.T) {
	b := NewBus(0)
	cards := make([]string, maxEventCards+10)
	cards[0] = "a"
	b.Publish(Event{Type: "request\ndata: forged", Detail: strings.Repeat("é", 1000), Cards: cards, LatencyMS: math.NaN(), TTFTMS: math.Inf(1), ID: 99})
	cards[0] = "changed"
	e := b.Recent(1)[0]
	if e.ID != 1 || e.Type != labelOther || e.Time.IsZero() || e.Time.Location() != time.UTC {
		t.Errorf("event %+v", e)
	}
	if len(e.Detail) > maxEventString || !utf8.ValidString(e.Detail) || e.Detail == "" {
		t.Errorf("detail has %d bytes", len(e.Detail))
	}
	if len(e.Cards) != maxEventCards || e.Cards[0] != "a" {
		t.Errorf("cards %v", e.Cards)
	}
	if e.LatencyMS != 0 || e.TTFTMS != 0 {
		t.Errorf("latencies %v %v", e.LatencyMS, e.TTFTMS)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	b.Publish(Event{Type: "block", Time: at})
	if got := b.Recent(1)[0].Time; !got.Equal(at) {
		t.Errorf("time %v", got)
	}
}

func TestEventJSON(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	full, _ := json.Marshal(Event{ID: 1, Time: at, Type: "request", Endpoint: "chat", Domain: "d", Subdomain: "s", Tier: "xl", Backend: "b",
		RoutingMode: "semantic", Mode: "live", Status: 200, LatencyMS: 1.5, TTFTMS: 0.5, Cards: []string{"c"}, LoRA: "l", PIIRedacted: true,
		GuardAction: "REDACT", Rule: "r", Detail: "x", Stream: true, From: "f", To: "t"})
	const exp = `{"id":1,"time":"2026-01-02T03:04:05Z","type":"request","endpoint":"chat","domain":"d","subdomain":"s","tier":"xl","backend":"b",` +
		`"routingMode":"semantic","mode":"live","status":200,"latencyMs":1.5,"ttftMs":0.5,"cards":["c"],"lora":"l","piiRedacted":true,` +
		`"guardAction":"REDACT","rule":"r","detail":"x","stream":true,"from":"f","to":"t"}`
	if string(full) != exp {
		t.Errorf("got  %s\nwant %s", full, exp)
	}
	if min, _ := json.Marshal(Event{ID: 1, Time: at, Type: "reload"}); string(min) != `{"id":1,"time":"2026-01-02T03:04:05Z","type":"reload"}` {
		t.Errorf("minimal event: %s", min)
	}
}

func TestStuckSubscriberNeverBlocksPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // a blocked Publish is a deadlock, which synctest reports
		b := NewBus(8)
		_, stuck, cancelStuck := b.Subscribe(0)
		_, live, cancelLive := b.Subscribe(0)
		const n = 10 * subscriberBuffer
		for i := range n {
			publish(b, 1)
			if e := <-live; e.ID != uint64(i+1) {
				t.Fatalf("the healthy subscriber got %d, want %d", e.ID, i+1)
			}
		}
		cancelStuck()
		cancelStuck() // idempotent
		var got []Event
		for e := range stuck { // buffered events stay readable, then the channel is closed
			got = append(got, e)
		}
		if len(got) != subscriberBuffer || got[0].ID != 1 {
			t.Errorf("the stuck subscriber kept %d events", len(got))
		}
		cancelLive()
		publish(b, 1)
		if len(b.subs) != 0 {
			t.Errorf("%d subscribers leaked", len(b.subs))
		}
	})
}

func TestSubscriberLimitAndClose(t *testing.T) {
	b := NewBus(8)
	publish(b, 1)
	var chans []<-chan Event
	var cancels []func()
	for range maxSubscribers {
		_, ch, cancel := b.Subscribe(0)
		chans, cancels = append(chans, ch), append(cancels, cancel)
	}
	replay, over, cancel := b.Subscribe(0)
	if _, open := <-over; open || len(replay) != 1 {
		t.Error("a subscription over the limit must be closed")
	}
	cancel()
	w := httptest.NewRecorder()
	b.ServeSSE(w, httptest.NewRequest("GET", "/", nil), 0)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "event_stream_unavailable") {
		t.Errorf("over the limit: %d %s", w.Code, w.Body)
	}
	cancels[0]()
	_, ch, _ := b.Subscribe(0)
	b.Close()
	b.Close()
	for _, c := range append(chans, ch) {
		if _, open := <-c; open {
			t.Fatal("Close must end every subscription")
		}
	}
	for _, c := range cancels {
		c()
	}
	publish(b, 1)
	if got := b.Recent(9); len(got) != 2 {
		t.Errorf("a closed bus still remembers: %v", ids(got))
	}
}

// No event is lost or repeated between the replay and the channel, whatever the interleaving.
func TestSubscribeIsAtomic(t *testing.T) {
	b := NewBus(4096)
	var pubs, subs sync.WaitGroup
	for range 4 {
		pubs.Go(func() { publish(b, 50) })
	}
	for range 16 {
		subs.Go(func() {
			replay, ch, cancel := b.Subscribe(0)
			defer cancel()
			next := uint64(1)
			for _, e := range replay {
				if e.ID != next {
					t.Errorf("replay: got %d, want %d", e.ID, next)
				}
				next++
			}
			select {
			case e := <-ch:
				if e.ID != next {
					t.Errorf("first live event %d, want %d", e.ID, next)
				}
			default:
			}
		})
	}
	pubs.Wait()
	subs.Wait()
	if l := b.Recent(4096); len(l) != 200 || l[199].ID != 200 {
		t.Errorf("%d events", len(l))
	}
}

// frame is one SSE block.
type frame struct{ id, event, data, comment string }

func readFrame(t *testing.T, r *bufio.Reader) frame {
	t.Helper()
	var f frame
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v", err)
		}
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			return f
		}
		switch k, v, _ := strings.Cut(line, ": "); k {
		case "id":
			f.id = v
		case "event":
			f.event = v
		case "data":
			f.data = v
		case "":
			f.comment = v
		}
	}
}

func TestServeSSEOverHTTP(t *testing.T) {
	for _, c := range []struct {
		name, header, query string
		first               int // first replayed id
	}{
		{"fresh client", "", "", 1},
		{"header", "3", "", 4},
		{"query", "", "?lastEventId=4", 5},
		{"header wins over query", "4", "?lastEventId=1", 5},
		{"garbage", "x'; DROP", "", 1},
		{"id of a previous process", "900", "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := NewBus(16)
			publish(b, 5)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { b.ServeSSE(w, r, time.Hour) }))
			srv.Config.RegisterOnShutdown(b.Close)
			srv.Start()
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+c.query, nil)
			if c.header != "" {
				req.Header.Set("Last-Event-ID", c.header)
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if ct := res.Header.Get("Content-Type"); res.StatusCode != 200 || ct != "text/event-stream" {
				t.Fatalf("%d %s", res.StatusCode, ct)
			}
			r := bufio.NewReader(res.Body)
			readFrame(t, r) // retry:
			for id := c.first; id <= 5; id++ {
				if f := readFrame(t, r); f.id != fmt.Sprint(id) || f.event != "request" {
					t.Fatalf("replayed %+v, want id %d", f, id)
				}
			}
			b.Publish(Event{Type: "failover", From: "a", To: "b"})
			f := readFrame(t, r)
			var e Event
			if err := json.Unmarshal([]byte(f.data), &e); err != nil || f.id != "6" || f.event != "failover" || e.ID != 6 || e.From != "a" || e.To != "b" {
				t.Errorf("live event %+v (%v)", f, err)
			}
			// A graceful shutdown must not wait for the open stream.
			if err := srv.Config.Shutdown(ctx); err != nil {
				t.Errorf("shutdown: %v", err)
			}
		})
	}
}

// fakeWriter is a ResponseWriter whose client may stop reading: then Write blocks until the write deadline.
type fakeWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	header   http.Header
	deadline time.Time
	stuck    bool
}

func (w *fakeWriter) Header() http.Header { return w.header }
func (w *fakeWriter) WriteHeader(int)     {}
func (w *fakeWriter) Flush()              {}
func (w *fakeWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = t
	return nil
}
func (w *fakeWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	stuck, d := w.stuck, time.Until(w.deadline)
	if !stuck {
		w.buf.Write(p)
	}
	w.mu.Unlock()
	if stuck {
		time.Sleep(d)
		return 0, errors.New("i/o timeout")
	}
	return len(p), nil
}
func (w *fakeWriter) take() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.buf.Reset()
	return w.buf.String()
}

func TestServeSSEHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(8)
		w := &fakeWriter{header: http.Header{}}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.ServeSSE(w, httptest.NewRequest("GET", "/", nil).WithContext(ctx), 10*time.Second)
		}()
		synctest.Wait()
		if got := w.take(); got != "retry: 3000\n\n" { // the headers leave at once, even without events
			t.Fatalf("preamble %q", got)
		}
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if got := w.take(); got != ": heartbeat\n\n: heartbeat\n\n" {
			t.Errorf("after 25 s: %q", got)
		}
		if w.deadline.Before(time.Now()) {
			t.Error("the write deadline is not renewed")
		}
		publish(b, 1)
		synctest.Wait()
		if got := w.take(); !strings.HasPrefix(got, "id: 1\nevent: request\ndata: {") || !strings.HasSuffix(got, "}\n\n") {
			t.Errorf("event %q", got)
		}
		cancel()
		<-done
		if len(b.subs) != 0 {
			t.Error("the subscription leaked")
		}
	})
}

func TestServeSSEDropsAClientThatStopsReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(8)
		w := &fakeWriter{header: http.Header{}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.ServeSSE(w, httptest.NewRequest("GET", "/", nil).WithContext(t.Context()), time.Hour)
		}()
		synctest.Wait()
		w.mu.Lock()
		w.stuck = true
		w.mu.Unlock()
		start := time.Now()
		publish(b, 10*subscriberBuffer)
		if d := time.Since(start); d != 0 {
			t.Errorf("Publish waited %v", d)
		}
		<-done
		if d := time.Since(start); d != sseWriteTimeout {
			t.Errorf("the client was dropped after %v", d)
		}
		if len(b.subs) != 0 {
			t.Error("the subscription leaked")
		}
	})
}

// The writes to a HEAD response never fail, so the handler would stay after the client left.
func TestServeSSEAnswersHeadAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, w, done := NewBus(4), httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		b.ServeSSE(w, httptest.NewRequest(http.MethodHead, "/", nil).WithContext(ctx), time.Hour)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("HEAD keeps the handler, its connection and a subscription")
	}
	if ct := w.Header().Get("Content-Type"); w.Code != 200 || ct != "text/event-stream" || w.Body.Len() != 0 {
		t.Errorf("%d %q %q", w.Code, ct, w.Body)
	}
}
