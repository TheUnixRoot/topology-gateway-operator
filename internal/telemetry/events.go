package telemetry

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	defaultBusSize   = 256
	defaultHeartbeat = 15 * time.Second
	subscriberBuffer = 64
	maxSubscribers   = 128
	maxEventString   = 256
	maxEventCards    = 64
	// sseWriteTimeout bounds one write to a client that stopped reading.
	sseWriteTimeout = 15 * time.Second
)

// Event is one entry of the live stream. It has metadata only: never put text of a request, personal data or credentials here.
// Events read from a Bus are shared: treat them as read-only.
type Event struct {
	ID          uint64    `json:"id"`
	Time        time.Time `json:"time"`
	Type        string    `json:"type"` // request|block|failover|breaker|reload
	Endpoint    string    `json:"endpoint,omitempty"`
	Team        string    `json:"team,omitempty"`
	Domain      string    `json:"domain,omitempty"`
	Subdomain   string    `json:"subdomain,omitempty"`
	Tier        string    `json:"tier,omitempty"`
	Backend     string    `json:"backend,omitempty"`
	RoutingMode string    `json:"routingMode,omitempty"`
	Mode        string    `json:"mode,omitempty"`
	Status      int       `json:"status,omitempty"`
	LatencyMS   float64   `json:"latencyMs,omitempty"`
	TTFTMS      float64   `json:"ttftMs,omitempty"`
	Cards       []string  `json:"cards,omitempty"`
	LoRA        string    `json:"lora,omitempty"`
	PIIRedacted bool      `json:"piiRedacted,omitempty"`
	GuardAction string    `json:"guardAction,omitempty"`
	Rule        string    `json:"rule,omitempty"`
	Detail      string    `json:"detail,omitempty"`
	Stream      bool      `json:"stream,omitempty"`
	From        string    `json:"from,omitempty"`
	To          string    `json:"to,omitempty"`
}

// bound limits the memory an event can hold and detaches it from the slices of the caller.
func (e *Event) bound() {
	if !wellFormed(e.Type, false) {
		e.Type = labelOther // it is written verbatim in the "event:" line
	}
	for _, s := range []*string{&e.Type, &e.Endpoint, &e.Team, &e.Domain, &e.Subdomain, &e.Tier, &e.Backend, &e.RoutingMode, &e.Mode, &e.LoRA,
		&e.GuardAction, &e.Rule, &e.Detail, &e.From, &e.To} {
		*s = cut(*s)
	}
	e.Cards = slices.Clone(e.Cards[:min(len(e.Cards), maxEventCards)])
	for i := range e.Cards {
		e.Cards[i] = cut(e.Cards[i])
	}
	for _, f := range []*float64{&e.LatencyMS, &e.TTFTMS} {
		if math.IsNaN(*f) || math.IsInf(*f, 0) {
			*f = 0 // has no JSON form
		}
	}
}

func cut(s string) string {
	if len(s) <= maxEventString {
		return s
	}
	n := maxEventString
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

// Bus keeps the latest events in a ring and hands them to subscribers. Safe for concurrent use.
type Bus struct {
	mu     sync.Mutex
	ring   []Event // ring[(id-1) % len] holds event id
	last   uint64
	subs   map[chan Event]struct{}
	closed bool
}

// NewBus returns a bus that remembers the last size events (256 when size is not positive).
func NewBus(size int) *Bus {
	if size <= 0 {
		size = defaultBusSize
	}
	return &Bus{ring: make([]Event, size), subs: map[chan Event]struct{}{}}
}

// Publish assigns the ID (consecutive from 1) and, when it is zero, the time. It never blocks: a subscriber whose buffer is full
// loses the event, which it can notice by the gap in the IDs.
func (b *Bus) Publish(e Event) {
	e.bound()
	b.mu.Lock()
	defer b.mu.Unlock()
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.Time = e.Time.UTC()
	b.last++
	e.ID = b.last
	b.ring[(e.ID-1)%uint64(len(b.ring))] = e
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// Recent returns up to n of the latest events, oldest first.
func (b *Bus) Recent(n int) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 {
		return nil
	}
	if uint64(n) >= b.last {
		return b.after(0)
	}
	return b.after(b.last - uint64(n))
}

// after returns the remembered events with a greater ID. The caller holds the lock.
func (b *Bus) after(id uint64) []Event {
	if size := uint64(len(b.ring)); b.last > size {
		id = max(id, b.last-size)
	}
	if id >= b.last {
		return nil
	}
	out := make([]Event, 0, b.last-id)
	for i := id + 1; i <= b.last; i++ {
		out = append(out, b.ring[(i-1)%uint64(len(b.ring))])
	}
	return out
}

// Subscribe returns the remembered events after lastID and a channel with the following ones, without gap or repetition between
// them. A lastID that this bus has not issued yet comes from another process, so everything is replayed. The channel is closed by
// cancel (idempotent), by Close, or at once when there are too many subscribers.
func (b *Bus) Subscribe(lastID uint64) (replay []Event, ch <-chan Event, cancel func()) {
	replay, ch, cancel, _ = b.subscribe(lastID)
	return replay, ch, cancel
}

func (b *Bus) subscribe(lastID uint64) ([]Event, <-chan Event, func(), bool) {
	ch := make(chan Event, subscriberBuffer)
	b.mu.Lock()
	defer b.mu.Unlock()
	if lastID > b.last {
		lastID = 0
	}
	replay := b.after(lastID)
	if b.closed || len(b.subs) >= maxSubscribers {
		close(ch)
		return replay, ch, func() {}, false
	}
	b.subs[ch] = struct{}{}
	return replay, ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
	}, true
}

// Close ends every subscription and refuses new ones; Publish and Recent keep working. Register it with
// http.Server.RegisterOnShutdown: an open event stream would otherwise hold a graceful shutdown until its deadline.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for ch := range b.subs {
		delete(b.subs, ch)
		close(ch)
	}
}

// ServeSSE streams the events until the client leaves or the bus is closed. It first replays what the client missed according to
// Last-Event-ID (header, or ?lastEventId= for clients that cannot set it); without either, everything remembered.
func (b *Bus) ServeSSE(w http.ResponseWriter, r *http.Request, heartbeat time.Duration) {
	if heartbeat <= 0 {
		heartbeat = defaultHeartbeat
	}
	last := r.Header.Get("Last-Event-ID") // the browser updates the header on reconnection, the query stays as it was
	if last == "" {
		last = r.URL.Query().Get("lastEventId")
	}
	lastID, err := strconv.ParseUint(strings.TrimSpace(last), 10, 64)
	if err != nil {
		lastID = 0
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return // writes to a HEAD response never fail, so the loop below would not notice that the client left
	}
	replay, ch, cancel, ok := b.subscribe(lastID)
	defer cancel()
	if !ok {
		w.Header().Set("Retry-After", "5")
		oai.WriteError(w, &oai.Error{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "event_stream_unavailable",
			Message: "The event stream is closing or has too many subscribers."})
		return
	}

	rc := http.NewResponseController(w)
	send := func(p []byte) bool {
		// Also overrides the WriteTimeout of the server, which would cut the stream. Not every writer supports deadlines.
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
		if _, err := w.Write(p); err != nil {
			return false
		}
		return rc.Flush() == nil
	}

	var first bytes.Buffer
	first.WriteString("retry: 3000\n\n")
	for i := range replay {
		writeEvent(&first, &replay[i])
	}
	if !send(first.Bytes()) {
		return
	}
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		var p []byte
		select {
		case <-r.Context().Done():
			return
		case e, open := <-ch:
			if !open {
				return
			}
			var one bytes.Buffer
			writeEvent(&one, &e)
			p = one.Bytes()
		case <-tick.C:
			p = []byte(": heartbeat\n\n")
		}
		if !send(p) {
			return
		}
	}
}

func writeEvent(w *bytes.Buffer, e *Event) {
	data, err := json.Marshal(e)
	if err != nil {
		return // unreachable but for a time outside the years JSON can hold
	}
	w.WriteString("id: ")
	w.WriteString(strconv.FormatUint(e.ID, 10))
	w.WriteString("\nevent: ")
	w.WriteString(e.Type)
	w.WriteString("\ndata: ")
	w.Write(data)
	w.WriteString("\n\n")
}
