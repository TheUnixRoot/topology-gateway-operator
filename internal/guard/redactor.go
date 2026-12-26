package guard

import (
	"sort"
	"strconv"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	markerPrefix = "[PII:"
	maxMarker    = 32 // longest partial marker a stream holds back
)

// Redactor replaces PII with per-request markers ([PII:EMAIL_1]) and remembers how to undo it. Use one per request; it is
// not safe for concurrent use.
type Redactor struct {
	Map    map[string]string // marker -> original value
	Counts map[string]int    // matches per type
	seen   map[string]string // type and value -> marker
	next   map[string]int
	taken  map[string]bool // markers that the client typed literally: never handed out
}

// NewRedactor returns an empty redactor.
func NewRedactor() *Redactor {
	return &Redactor{Map: map[string]string{}, Counts: map[string]int{}, seen: map[string]string{}, next: map[string]int{}, taken: map[string]bool{}}
}

// Total is the number of redacted matches.
func (r *Redactor) Total() int {
	n := 0
	for _, c := range r.Counts {
		n += c
	}
	return n
}

func markerName(typ string) string {
	switch typ {
	case TypeDNI:
		return "ES_DNI"
	case TypePhone:
		return "PHONE"
	}
	return typ
}

// Redact returns s with every PII match replaced by its marker.
func (r *Redactor) Redact(s string) string {
	fs, _, _ := new(decoder).detect(s)
	return r.apply(s, fs)
}

func (r *Redactor) apply(s string, fs []Finding) string {
	if len(fs) == 0 {
		return s
	}
	r.reserve(s)
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, f := range fs {
		b.WriteString(s[last:f.Start])
		b.WriteString(r.marker(f.Type, s[f.Start:f.End]))
		r.Counts[f.Type]++
		last = f.End
	}
	b.WriteString(s[last:])
	return b.String()
}

func (r *Redactor) marker(typ, val string) string {
	key := typ + "\x00" + val
	if m := r.seen[key]; m != "" {
		return m
	}
	for {
		r.next[typ]++
		m := markerPrefix + markerName(typ) + "_" + strconv.Itoa(r.next[typ]) + "]"
		if !r.taken[m] {
			r.seen[key], r.Map[m] = m, strings.Clone(val) // not the whole text
			return m
		}
	}
}

// reserve takes the literal markers of s out of circulation, so that they are not mistaken for redacted values later.
func (r *Redactor) reserve(s string) {
	eachMarker(s, func(from, to int) { r.taken[strings.Clone(s[from:to])] = true })
}

// eachMarker calls f with the offsets of everything in s that has the shape of a marker.
func eachMarker(s string, f func(from, to int)) {
	for i := 0; ; {
		k := strings.Index(s[i:], markerPrefix)
		if k < 0 {
			return
		}
		from := i + k
		for i = from + len(markerPrefix); i < len(s) && isMarkerByte(s[i]); i++ {
		}
		if i < len(s) && s[i] == ']' {
			i++
			f(from, i)
		}
	}
}

// hasIdentityMarker tells whether s was redacted before and named somebody: a stored task, or a client that sends an answer back.
func hasIdentityMarker(s string) (found bool) {
	eachMarker(s, func(from, to int) {
		name := s[from+len(markerPrefix) : to-1]
		typ := strings.TrimRight(name, "0123456789")
		found = found || len(typ) > 1 && len(typ) < len(name) && identifies(strings.TrimSuffix(typ, "_"))
	})
	return found
}

func isMarkerByte(c byte) bool { return c >= 'A' && c <= 'Z' || isDigit(c) || c == '_' }

// Rehydrate puts the original values back, in a single pass: a value that looks like a marker is not expanded again.
func (r *Redactor) Rehydrate(s string) string { return r.expand(s, false) }

// expand rehydrates s; with escape the values are written as the inside of a JSON string.
func (r *Redactor) expand(s string, escape bool) string {
	if r == nil || len(r.Map) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	eachMarker(s, func(from, to int) {
		v, ok := r.Map[s[from:to]]
		if !ok {
			return
		}
		if escape {
			q := oai.Encode(v)
			v = string(q[1 : len(q)-1])
		}
		b.WriteString(s[last:from])
		b.WriteString(v)
		last = to
	})
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// PartialMarker returns how many trailing bytes of s could be the start of a marker, so that a stream can hold them back.
func PartialMarker(s string) int {
	i := strings.LastIndexByte(s, '[')
	if i < 0 || len(s)-i > maxMarker {
		return 0
	}
	t := s[i:]
	if len(t) <= len(markerPrefix) {
		if strings.HasPrefix(markerPrefix, t) {
			return len(t)
		}
		return 0
	}
	if !strings.HasPrefix(t, markerPrefix) {
		return 0
	}
	for k := len(markerPrefix); k < len(t); k++ {
		if !isMarkerByte(t[k]) {
			return 0
		}
	}
	return len(t)
}

// RehydrateJSON puts the original values back in a whole decoded JSON tree, object keys included. Maps and lists are
// modified in place; the result only differs from v when v is a string.
func RehydrateJSON(r *Redactor, v any) any {
	if r == nil || len(r.Map) == 0 {
		return v
	}
	return rehydrateTree(r, v, "")
}

func rehydrateTree(r *Redactor, v any, key string) any {
	switch x := v.(type) {
	case string:
		return r.expand(x, key == "arguments" && looksLikeJSON(x))
	case []any:
		for i := range x {
			x[i] = rehydrateTree(r, x[i], "")
		}
	case map[string]any:
		for _, k := range sortedKeys(x) {
			e := rehydrateTree(r, x[k], k)
			n := r.expand(k, false)
			if _, exists := x[n]; exists && n != k {
				n = k // keep both entries
			}
			if n != k {
				delete(x, k)
			}
			x[n] = e
		}
	}
	return v
}

// looksLikeJSON tells whether the document inside a string starts like JSON. It may be cut short.
func looksLikeJSON(s string) bool {
	s = strings.TrimLeft(s, " \t\r\n")
	return s != "" && strings.IndexByte(`{["`, s[0]) >= 0
}

func sortedKeys(m map[string]any) []string {
	l := make([]string, 0, len(m))
	for k := range m {
		l = append(l, k)
	}
	sort.Strings(l)
	return l
}
