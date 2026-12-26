package upstream

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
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
// choice has finished. An event with an error is the last one: ErrBackend follows it. Other errors match ErrStalled or
// ErrInterrupted; when the caller's context ended they also match its error. Only the time spent waiting inside Next counts as silence, and comments do not break it. The caller owns the slice.
func (s *Stream) Next() ([]byte, error) {
	if s.first != nil {
		data := s.first
		s.first = nil
		return data, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	s.d.timer.Reset(s.idle)
	data, err := s.read()
	s.d.timer.Stop()
	if err != nil {
		s.err = s.end()
		return nil, s.err
	}
	if status := embeddedError(data); status != 0 {
		_, v, _ := classify(status, s.mode)
		s.err = ErrBackend
		s.release(v, false)
	} else {
		s.note(data)
	}
	return scrub(s.auth, data), nil
}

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

// embeddedError returns the status of an error sent as an event of a 200 stream, or 0. 502 when it names none. Next to choices an
// empty error is only a field that a server always sends.
func embeddedError(data []byte) int {
	var e struct {
		Error   json.RawMessage   `json:"error"`
		Choices []json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(data, &e) != nil || !present(e.Error) ||
		(len(e.Choices) > 0 && slices.Contains([]string{`""`, "{}", "[]", "false"}, string(e.Error))) {
		return 0
	}
	var d struct {
		Code   any `json:"code"`
		Status any `json:"status"`
	}
	_ = json.Unmarshal(e.Error, &d)
	for _, v := range []any{d.Code, d.Status} {
		if n, err := strconv.Atoi(fmt.Sprint(v)); err == nil && n >= 400 && n <= 599 {
			return n
		}
	}
	return 502
}
