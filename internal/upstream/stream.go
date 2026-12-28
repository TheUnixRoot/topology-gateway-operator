package upstream

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

var (
	// ErrStalled means that the backend stayed silent for longer than its timeout in the middle of a stream.
	ErrStalled = errors.New("the backend stopped sending")
	// ErrInterrupted means that the stream ended before the answer was complete.
	ErrInterrupted = errors.New("the stream was interrupted")
	// ErrBackend means that the backend reported an error in the middle of a stream. That event was returned before.
	ErrBackend = errors.New("the backend reported an error")

	errTooLarge = errors.New("event too large")
	errCut      = errors.New("event cut short")
)

const (
	maxEvent   = 8 << 20
	maxChoices = 1024
	keepBuffer = 256 << 10
)

// Stream reads the events of a committed SSE response. Next must be called from one goroutine; Close may be called from any.
type Stream struct {
	d    *deadline
	idle time.Duration
	body io.ReadCloser
	r    *bufio.Reader
	line []byte // scratch of readLine

	first   []byte // read before the call was committed
	started bool
	done    bool // [DONE] seen
	choices map[int]bool
	err     error // sticky

	auth string // Authorization value sent, to keep it out of the error events
	mode string // how the backend authenticates
	wire string // config.Dialect*

	finished atomic.Bool // every choice has a finish_reason
	once     sync.Once
	br       *breaker
	tok      token
	cfg      config.Breaker
}

func newStream(body io.ReadCloser, d *deadline, idle time.Duration, cfg config.Breaker) *Stream {
	return &Stream{d: d, idle: idle, body: body, r: bufio.NewReaderSize(body, 16<<10), cfg: cfg, choices: map[int]bool{}}
}

// Next returns the payload of the next `data:` event. It returns io.EOF after [DONE], or when the connection ends after every
// choice has finished. An event with an error is the last one: ErrBackend follows it. An event that quotes the credential is
// replaced by such an error. Other errors match ErrStalled or ErrInterrupted; when the caller's context ended they also match its
// error. Only the time spent waiting inside Next counts as silence, and comments do not break it. The caller owns the slice.
func (s *Stream) Next() ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	data := s.first
	s.first = nil
	if data == nil {
		var err error
		s.d.timer.Reset(s.idle)
		data, err = s.read()
		s.d.timer.Stop()
		if err != nil {
			s.err = s.end()
			return nil, s.err
		}
	}
	status, leak := eventError(data, s.wire), leaks(data, s.auth, or(s.wire, config.CapChat)) // only chat and the dialects are streamed
	if status == 0 && !leak {
		s.note(data)
		return data, nil
	}
	v := neutral
	if status != 0 {
		_, v, _ = classify(status, s.mode)
	}
	if leak {
		data = oai.Encode((&oai.Error{Type: "upstream_error", Code: "upstream_failed", Message: "the backend reported an error"}).Body())
	}
	s.err = ErrBackend
	s.release(v, false)
	return data, nil
}

// Failed tells that the event returned last is an error of the backend.
func (s *Stream) Failed() bool { return s.err == ErrBackend }

// end classifies the end of the stream and releases it.
func (s *Stream) end() error {
	parent := s.d.parent.Err()
	switch {
	case s.done:
		s.release(success, true)
		return io.EOF
	case parent != nil:
		s.release(neutral, false)
		return fmt.Errorf("%w: %w", ErrInterrupted, parent)
	case s.finished.Load():
		s.release(success, false)
		return io.EOF
	case s.d.expired():
		s.release(failure, false)
		return ErrStalled
	}
	s.release(failure, false) // no effect after Close
	return ErrInterrupted
}

// release reports to the breaker and frees the connection, once.
func (s *Stream) release(v verdict, clean bool) {
	s.once.Do(func() {
		s.br.done(s.tok, v, s.cfg)
		if clean { // closing first lets the transport drain the tail and reuse the connection
			_ = s.body.Close()
			s.d.release()
			return
		}
		s.d.release()
		_ = s.body.Close()
	})
}

// Close aborts the upstream request if it is still running. It is idempotent and always returns nil.
func (s *Stream) Close() error {
	v := neutral
	if s.finished.Load() {
		v = success
	}
	s.release(v, false)
	return nil
}

// note remembers which choices have finished.
func (s *Stream) note(data []byte) {
	if s.wire != config.DialectChat {
		// These formats have a last event instead of [DONE]. Some servers keep the connection open after it.
		if t := eventType(data); t == "response.completed" || t == "response.incomplete" || t == "message_stop" {
			s.done = true
			s.finished.Store(true)
		}
		return
	}
	var e struct {
		Choices []struct {
			Index  int     `json:"index"`
			Finish *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &e) != nil || len(e.Choices) == 0 {
		return
	}
	for _, c := range e.Choices {
		if _, known := s.choices[c.Index]; known || len(s.choices) < maxChoices {
			s.choices[c.Index] = s.choices[c.Index] || (c.Finish != nil && *c.Finish != "")
		}
	}
	all := true
	for _, f := range s.choices {
		all = all && f
	}
	s.finished.Store(all)
}

// read returns the next event with a payload. io.EOF means [DONE] (s.done) or the end of the connection.
func (s *Stream) read() ([]byte, error) {
	if s.done {
		return nil, io.EOF
	}
	var data []byte
	lines := 0
	for {
		line, err := s.readLine()
		if err != nil {
			if err == io.EOF && len(data) > 0 {
				if json.Valid(data) {
					return data, nil // the last event has no blank line; the next read reports the end
				}
				return nil, errCut
			}
			return nil, err
		}
		if len(line) == 0 {
			if len(data) > 0 {
				return data, nil
			}
			lines = 0
			continue
		}
		v, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue // comment, event:, id:, retry:
		}
		v = bytes.TrimPrefix(v, []byte(" "))
		if bytes.Equal(bytes.TrimSpace(v), []byte("[DONE]")) {
			s.done = true
			if len(data) > 0 {
				return data, nil
			}
			return nil, io.EOF
		}
		if len(data)+len(v) >= maxEvent {
			return nil, errTooLarge
		}
		if lines++; lines > 1 {
			data = append(data, '\n')
		}
		data = append(data, v...)
	}
}

// readLine returns a line without its end. The slice is valid until the next call.
func (s *Stream) readLine() ([]byte, error) {
	if cap(s.line) > keepBuffer {
		s.line = nil
	}
	s.line = s.line[:0]
	for {
		frag, err := s.r.ReadSlice('\n')
		if len(s.line)+len(frag) > maxEvent {
			return nil, errTooLarge
		}
		line := frag
		if len(s.line) > 0 || err == bufio.ErrBufferFull {
			s.line = append(s.line, frag...)
			line = s.line
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && (err != io.EOF || len(line) == 0) {
			return nil, err
		}
		if !s.started {
			s.started = true
			line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
		}
		return bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r")), nil
	}
}

func eventType(data []byte) string {
	var e struct{ Type string }
	_ = json.Unmarshal(data, &e)
	return e.Type
}

// eventError is embeddedError for an event of any wire format. The Responses API has two more forms: an event that is the error
// itself, and a final response that holds it.
func eventError(data []byte, wire string) int {
	status := embeddedError(data)
	if status != 0 || wire != config.DialectResponses {
		return status
	}
	var e struct {
		Type     string
		Response struct{ Error json.RawMessage }
	}
	if json.Unmarshal(data, &e) != nil || (e.Type != "error" && e.Type != "response.failed") {
		return 0
	}
	if inner := e.Response.Error; len(inner) > 0 {
		data = inner
	}
	if status = embeddedError(oai.Encode(map[string]any{"error": json.RawMessage(data)})); status == 0 {
		status = 502
	}
	return status
}

// errorName is a code or a type that programs compare. Anything else may be text.
var errorName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// ErrorOf reads the error in an event that Failed reports, or in the body of a refused call, for clients that get it in another format.
// They act on its code and its status: a coding agent shortens a conversation that is too long, and waits when there are too many requests.
func ErrorOf(data []byte) *oai.Error {
	e := &oai.Error{Status: 502, Type: "upstream_error", Code: "upstream_failed", Message: "The backend reported an error."}
	type body struct {
		Message, Code, Detail, Error any // the texts may also be numbers, lists or missing
	}
	var b struct {
		body
		Response body
	}
	if json.Unmarshal(data, &b) != nil {
		return e
	}
	if status := eventError(data, config.DialectResponses); status != 0 { // it knows the forms of every format
		e.Status = status
	}
	set := func(field *string, v any, valid func(string) bool) {
		if s, ok := v.(string); ok && valid(s) {
			*field = s
		}
	}
	text := func(s string) bool { s = strings.TrimSpace(s); return s != "" && len(s) <= 1024 }
	set(&e.Message, b.Detail, text) // of FastAPI. A list there quotes the request
	set(&e.Message, b.Message, text)
	set(&e.Code, b.Code, errorName.MatchString)
	for _, v := range []any{b.Response.Error, b.Error} {
		set(&e.Message, v, text)
		in, _ := v.(map[string]any)
		set(&e.Message, in["message"], text)
		set(&e.Type, in["type"], errorName.MatchString)
		set(&e.Code, in["code"], errorName.MatchString)
	}
	e.Message = strings.TrimSpace(e.Message)
	return e
}

// errorNames are the codes and types without a number that decide more than "the backend failed": who is to blame, and whether
// another backend may do better.
var errorNames = map[string]int{
	"invalid_request_error": 400, "context_length_exceeded": 400, "content_filter": 400, "content_policy_violation": 400, "tool_use_failed": 400,
	"authentication_error": 401, "invalid_api_key": 401, "billing_error": 402, "permission_error": 403,
	"model_not_found": 404, "not_found_error": 404, "request_too_large": 413,
	"rate_limit_error": 429, "rate_limit_exceeded": 429, "insufficient_quota": 429,
	"api_error": 500, "overloaded_error": 529,
}

// embeddedError returns the HTTP status that fits an error sent as an event of a stream or as a JSON 200, or 0 when there is no
// error. 502 when it names none. Next to other fields an empty error is only a field that a server always sends.
func embeddedError(data []byte) int {
	var m, e map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || !present(m["error"]) || (len(m) > 1 && empty(m["error"])) {
		return 0
	}
	_ = json.Unmarshal(m["error"], &e) // it may also be a string
	var said []string
	for _, v := range []json.RawMessage{e["code"], e["status"], e["status_code"], m["code"], m["status"], m["status_code"], e["type"], m["type"], m["error"]} {
		said = append(said, strings.ToLower(strings.Trim(string(v), `"`)))
	}
	for _, v := range said {
		if n, err := strconv.Atoi(v); err == nil && n >= 400 && n <= 599 {
			return n
		}
	}
	for _, v := range said {
		if n := errorNames[v]; n != 0 {
			return n
		}
	}
	return 502
}
