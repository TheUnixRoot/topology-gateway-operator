package guard

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"sync"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Rules of a LoopHit.
const (
	RuleToolRepeats       = "max_tool_repeats"
	RuleIdenticalRequests = "max_identical_requests"
)

const (
	maxLoopEntries  = 50_000 // about 10 MB
	maxToolDepth    = 32
	toolRetryAfter  = 60 // a repeated tool call does not expire: the client has to change the conversation
	maxToolNameLen  = 64
	defaultWindowSc = 60
)

// LoopState counts identical requests. It is long-lived, bounded and safe for concurrent use.
type LoopState struct {
	mu  sync.Mutex
	max int
	now func() time.Time
	lru *list.List // of *window, most recent first
	by  map[[sha256.Size]byte]*list.Element
}

type window struct {
	key   [sha256.Size]byte
	start time.Time
	n     int
}

// NewLoopState returns an empty state.
func NewLoopState() *LoopState {
	return &LoopState{max: maxLoopEntries, now: time.Now, lru: list.New(), by: map[[sha256.Size]byte]*list.Element{}}
}

// LoopHit says which limit was exceeded.
type LoopHit struct {
	Rule       string // max_tool_repeats | max_identical_requests
	Tool       string // name of the repeated tool, redacted
	Limit      int
	Observed   int
	RetryAfter int // seconds
}

// Check counts the request and returns the limit it exceeds, or nil.
func (s *LoopState) Check(p config.LoopGuard, session string, body map[string]any) *LoopHit {
	if p.MaxToolRepeats > 0 {
		if n, tool := maxRepeats(body); n > p.MaxToolRepeats {
			return &LoopHit{Rule: RuleToolRepeats, Tool: safeName(tool), Limit: p.MaxToolRepeats, Observed: n, RetryAfter: toolRetryAfter}
		}
	}
	if p.MaxIdenticalRequests > 0 {
		win := time.Duration(p.WindowSeconds) * time.Second
		if win <= 0 {
			win = defaultWindowSc * time.Second
		}
		if n, wait := s.count(digest(session, string(oai.Encode(body))), win); n > p.MaxIdenticalRequests {
			return &LoopHit{Rule: RuleIdenticalRequests, Limit: p.MaxIdenticalRequests, Observed: n, RetryAfter: wait}
		}
	}
	return nil
}

// digest is a hash of two strings that cannot be confused by moving bytes from one to the other.
func digest(a, b string) (out [sha256.Size]byte) {
	h := sha256.New()
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(a)))
	h.Write(n[:])
	h.Write([]byte(a))
	h.Write([]byte(b))
	h.Sum(out[:0])
	return out
}

// count returns how often the key was seen in its current window, and the seconds left.
func (s *LoopState) count(key [sha256.Size]byte, win time.Duration) (n, wait int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e := s.by[key]
	if e == nil {
		if s.lru.Len() >= s.max {
			delete(s.by, s.lru.Remove(s.lru.Back()).(*window).key)
		}
		e = s.lru.PushFront(&window{key: key, start: now})
		s.by[key] = e
	} else {
		s.lru.MoveToFront(e)
	}
	w := e.Value.(*window)
	if now.Sub(w.start) >= win {
		w.start, w.n = now, 0
	}
	w.n++
	return w.n, int((win - now.Sub(w.start) + time.Second - 1) / time.Second)
}

func safeName(s string) string {
	s = NewRedactor().Redact(s)
	if len(s) > maxToolNameLen {
		s = strings.ToValidUTF8(s[:maxToolNameLen], "")
	}
	return s
}

// maxRepeats returns the tool call that the conversation repeats most often with the same arguments, since the last call that was new.
// An agent that runs its tests again after every edit is at work: each edit is a call that was not there before. One that only makes
// calls it has made already, alone or in turns, is in a loop. Results do not count, because timings make equal ones differ.
func maxRepeats(body map[string]any) (n int, name string) {
	history := body["messages"]
	if history == nil {
		history = body["input"]
	}
	type repeats struct {
		tool  string
		n     int
		since int // the number of different calls when n was last set to zero
	}
	calls := map[[sha256.Size]byte]*repeats{}
	toolCalls(history, 0, func(tool string, args any) {
		if polls(tool, args) {
			return
		}
		k := digest(tool, canonical(args))
		c := calls[k]
		if c == nil {
			c = &repeats{tool: tool}
			calls[k] = c
		}
		if c.since != len(calls) {
			c.n, c.since = 0, len(calls)
		}
		c.n++
	})
	for _, c := range calls {
		if c.since == len(calls) && (c.n > n || c.n == n && c.tool < name) { // the name must not depend on the order of a map
			n, name = c.n, c.tool
		}
	}
	return n, name
}

// polls tells whether a call only waits for the output of a running command: write_stdin of Codex without characters. Its arguments
// are always the same, so it neither counts nor is a new call.
func polls(tool string, args any) bool {
	if tool != "write_stdin" {
		return false
	}
	if s, ok := args.(string); ok {
		args, _ = oai.Decode([]byte(s))
	}
	m, ok := args.(map[string]any)
	return ok && (m["chars"] == nil || m["chars"] == "")
}

// hostedCalls are calls of tools that the provider defines and the client runs, with the field of their arguments.
var hostedCalls = map[string]string{"local_shell_call": "action", "shell_call": "action", "apply_patch_call": "operation"}

// toolCalls visits the tool calls of a conversation in the usual shapes: tool_calls, content parts and response items.
func toolCalls(v any, depth int, call func(tool string, args any)) {
	if depth > maxToolDepth {
		return
	}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			toolCalls(e, depth+1, call)
		}
	case map[string]any:
		str := func(keys ...string) string {
			for _, k := range keys {
				if s, _ := x[k].(string); s != "" {
					return s
				}
			}
			return ""
		}
		kind := str("type")
		for obj, field := range toolFields {
			if f, _ := x[obj].(map[string]any); f != nil {
				if name, _ := f["name"].(string); name != "" {
					call(name, f[field])
					return
				}
			}
		}
		name := str("name")
		if server := str("namespace", "server_name", "server_label"); server != "" && name != "" {
			name = server + "." + name // servers have tools of the same name
		}
		if hostedCalls[kind] != "" {
			name = kind
		}
		switch kind {
		case "tool_call", "tool_use", "function_call", "custom_tool_call", "server_tool_use", "mcp_tool_use", "mcp_call", "local_shell_call", "shell_call", "apply_patch_call":
			if name != "" {
				args := x["arguments"]
				for _, k := range []string{"input", hostedCalls[kind]} {
					if args == nil {
						args = x[k]
					}
				}
				call(name, args)
				return
			}
		}
		for _, k := range []string{"tool_calls", "content", "output"} {
			if x[k] != nil {
				toolCalls(x[k], depth+1, call)
			}
		}
	}
}

// canonical makes key order and whitespace of the arguments irrelevant.
func canonical(args any) string {
	if s, ok := args.(string); ok {
		if v, err := oai.Decode([]byte(s)); err == nil {
			args = v
		}
	}
	return string(oai.Encode(args))
}
