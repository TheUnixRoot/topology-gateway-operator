package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/bench/internal/load"
)

const maxAnswer = 16 << 20

// client talks to one server. The transport keeps a connection for every slot, so that the runs do not measure handshakes.
type client struct {
	hc      *http.Client
	base    string
	header  http.Header // has the credentials: never print it
	timeout time.Duration
}

func newClient(base string, header http.Header, concurrency int, timeout time.Duration) *client {
	return &client{base: strings.TrimRight(base, "/"), header: header, timeout: timeout, hc: &http.Client{
		Transport:     &http.Transport{MaxIdleConns: concurrency, MaxIdleConnsPerHost: concurrency, IdleConnTimeout: time.Minute, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, // no credentials to other hosts
	}}
}

// buffers of one worker.
type buffers struct {
	request, answer []byte
}

// post sends a request that was due at a given time and reads the whole answer into the buffers. The class is final for everything
// that failed on the way; OK only means a 2xx status.
func (c *client) post(ctx context.Context, path string, b *buffers, stream bool, due time.Time, extra ...string) (s load.Sample, h http.Header) {
	ctx, cancel := context.WithDeadline(ctx, due.Add(c.timeout))
	defer cancel()
	b.answer = b.answer[:0]
	fail := func(err error) (load.Sample, http.Header) {
		s.Latency, s.Class = time.Since(due), load.Network
		var t interface{ Timeout() bool }
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &t) && t.Timeout()) {
			s.Class = load.Timeout
		}
		return s, h
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b.request))
	if err != nil {
		return fail(err)
	}
	for k, v := range c.header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	s.Lag = time.Since(due)
	res, err := c.hc.Do(req)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = res.Body.Close() }()
	h = res.Header
	for searched := 0; ; {
		if len(b.answer) == cap(b.answer) {
			b.answer = append(b.answer, 0)[:len(b.answer)]
		}
		n, err := res.Body.Read(b.answer[len(b.answer):cap(b.answer)])
		b.answer = b.answer[:len(b.answer)+n]
		if stream && s.TTFT == 0 && n > 0 {
			var found bool
			if found, searched = firstToken(b.answer, searched); found {
				s.TTFT = time.Since(due)
			}
		}
		if err == io.EOF {
			break
		}
		if err == nil && len(b.answer) > maxAnswer {
			err = errors.New("the answer is too long")
		}
		if err != nil {
			return fail(err)
		}
	}
	s.Latency = time.Since(due)
	switch {
	case res.StatusCode >= 500:
		s.Class = load.HTTP5xx
	case res.StatusCode >= 300:
		s.Class = load.HTTP4xx
	default:
		s.Class = load.OK
	}
	return s, h
}

// Fields that carry the tokens of a stream in the three APIs.
var tokenFields = [][]byte{[]byte(`"content":`), []byte(`"arguments":`), []byte(`"delta":`), []byte(`"text":`), []byte(`"partial_json":`)}

// firstToken looks for a field with a non-empty string in the complete lines after position from. Servers open a stream with empty
// events; the first one with something to read is what counts. next is where to go on.
func firstToken(b []byte, from int) (found bool, next int) {
	for {
		n := bytes.IndexByte(b[from:], '\n')
		if n < 0 {
			return false, from
		}
		line := b[from : from+n]
		from += n + 1
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		for _, f := range tokenFields {
			for rest := line; ; {
				i := bytes.Index(rest, f)
				if i < 0 {
					break
				}
				rest = bytes.TrimLeft(rest[i+len(f):], " ")
				if len(rest) > 1 && rest[0] == '"' && rest[1] != '"' {
					return true, from
				}
			}
		}
	}
}

// APIs of the load scenarios.
const (
	apiChat      = "chat"
	apiResponses = "responses"
	apiMessages  = "messages"
)

var paths = map[string]string{apiChat: "/v1/chat/completions", apiResponses: "/v1/responses", apiMessages: "/v1/messages"}

// answer is what a client application gets to see.
type answer struct {
	text, args string
	in, cached int64
	out        int64
	usage      bool
	complete   bool // a stream had its last event, a document was valid
}

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	Details          struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type part struct {
	Text      string          `json:"text"`
	Arguments string          `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Content   []part          `json:"content"`
}

type chatMessage struct {
	Content   *string `json:"content"`
	ToolCalls []struct {
		Function struct {
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// document has the fields of every answer and event that the checks need.
type document struct {
	Type    string `json:"type"`
	Choices []struct {
		Delta   chatMessage `json:"delta"`
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Output   []part          `json:"output"`  // responses
	Content  []part          `json:"content"` // messages
	Delta    json.RawMessage `json:"delta"`
	Response *document       `json:"response"`
	Usage    *usage          `json:"usage"`
	Error    json.RawMessage `json:"error"`
}

// read puts an answer together as an SDK would do it. The time it takes is not part of the measured latency.
func read(raw []byte, stream bool) answer {
	var a answer
	var text, args strings.Builder
	message := func(m chatMessage) {
		if m.Content != nil {
			text.WriteString(*m.Content)
		}
		for _, c := range m.ToolCalls {
			args.WriteString(c.Function.Arguments)
		}
	}
	count := func(u *usage) {
		if u != nil {
			a.usage = true
			a.in, a.out, a.cached = max(a.in, u.PromptTokens, u.InputTokens), max(a.out, u.CompletionTokens, u.OutputTokens), u.Details.Cached
		}
	}
	var d document
	if !stream {
		if json.Unmarshal(raw, &d) != nil || len(d.Error) > 0 && string(d.Error) != "null" {
			return a
		}
		for _, c := range d.Choices {
			message(c.Message)
		}
		for _, p := range append(d.Output, d.Content...) {
			text.WriteString(p.Text)
			args.WriteString(p.Arguments)
			args.Write(p.Input)
			for _, q := range p.Content {
				text.WriteString(q.Text)
			}
		}
		count(d.Usage)
		a.text, a.args, a.complete = text.String(), args.String(), len(d.Choices)+len(d.Output)+len(d.Content) > 0
		return a
	}
	broken := false
	for line := range bytes.Lines(raw) {
		data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:"))
		if !ok {
			continue
		}
		if data = bytes.TrimSpace(data); string(data) == "[DONE]" {
			a.complete = true
			continue
		}
		d = document{}
		if json.Unmarshal(data, &d) != nil || len(d.Error) > 0 && string(d.Error) != "null" {
			broken = true
			continue
		}
		for _, c := range d.Choices {
			message(c.Delta)
		}
		count(d.Usage)
		switch d.Type {
		case "response.output_text.delta", "response.function_call_arguments.delta":
			var s string
			broken = json.Unmarshal(d.Delta, &s) != nil || broken
			if d.Type == "response.output_text.delta" {
				text.WriteString(s)
			} else {
				args.WriteString(s)
			}
		case "content_block_delta":
			var p struct {
				Text string `json:"text"`
				JSON string `json:"partial_json"`
			}
			broken = json.Unmarshal(d.Delta, &p) != nil || broken
			text.WriteString(p.Text)
			args.WriteString(p.JSON)
		case "response.completed":
			a.complete = true
			if d.Response != nil {
				count(d.Response.Usage)
			}
		case "message_stop":
			a.complete = true
		}
	}
	a.text, a.args = text.String(), args.String()
	a.complete = a.complete && !broken
	return a
}

// validArgs reports whether the arguments of a tool call are one JSON object.
func validArgs(s string) bool {
	var m map[string]any
	return json.Unmarshal([]byte(s), &m) == nil && m != nil
}
