package guard

import (
	"sort"
	"strconv"
	"strings"
)

const (
	markerPrefix = "[PII:"
	maxMarker    = 32 // longest partial marker a stream holds back
)

// Redactor replaces PII with per-request markers ([PII:EMAIL_1]) and remembers how to undo it. Use one per request; it is
// not safe for concurrent use.
type Redactor struct {
	Map     map[string]string // marker -> original value, as it was written
	origins map[string]origin // of the special values
	Counts  map[string]int    // matches per type
	seen    map[string]string // type and value -> marker
	next    map[string]int
	taken   map[string]bool // markers that the client typed literally: never handed out
}

// NewRedactor returns an empty redactor.
func NewRedactor() *Redactor {
	return &Redactor{Map: map[string]string{}, origins: map[string]origin{}, Counts: map[string]int{}, seen: map[string]string{}, next: map[string]int{}, taken: map[string]bool{}}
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
	last, read, t := 0, 0, newText()
	for _, f := range fs {
		b.WriteString(s[last:f.Start])
		v := s[f.Start:f.End]
		if manyForms(v) {
			t.read(s[read:f.Start])
			read = f.Start
			b.WriteString(r.marker(f.Type, v, t))
		} else {
			b.WriteString(r.marker(f.Type, v, nil))
		}
		r.Counts[f.Type]++
		last = f.End
	}
	b.WriteString(s[last:])
	return b.String()
}

// marker returns the marker of a value. A special one gets another marker for each way in which it is written, seen at t.
func (r *Redactor) marker(typ, val string, t *text) string {
	key, o := typ+"\x00"+val, origin{}
	if t != nil {
		o = newOrigin(val, t)
		key += "\x00" + strconv.Itoa(o.depth) + strconv.FormatBool(o.quoted)
	}
	if m := r.seen[key]; m != "" {
		return m
	}
	for {
		r.next[typ]++
		m := markerPrefix + markerName(typ) + "_" + strconv.Itoa(r.next[typ]) + "]"
		if !r.taken[m] {
			val = strings.Clone(val) // not the whole text
			r.seen[key], r.Map[m] = m, val
			if t != nil {
				if o.written == val {
					o.written = val
				}
				if o.value == val {
					o.value = val
				}
				r.origins[m] = o
			}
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
func (r *Redactor) Rehydrate(s string) string { return r.expand(s, Text) }

func (r *Redactor) expand(s string, to Place) string { return r.restorer(to).expand(s) }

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
	return rehydrateTree(r, v, "", Text)
}

func rehydrateTree(r *Redactor, v any, key string, to Place) any {
	switch x := v.(type) {
	case string:
		switch {
		case key == "arguments" && looksLikeJSON(x):
			to = Document
		case key == "input" || key == "arguments": // of a tool that takes a text
			to = Argument
		}
		return r.expand(x, to)
	case []any:
		for i := range x {
			x[i] = rehydrateTree(r, x[i], "", to)
		}
	case map[string]any:
		for _, k := range sortedKeys(x) {
			at := to
			if _, isObject := x[k].(map[string]any); isObject && (k == "input" || k == "arguments" || k == "action" || k == "operation") {
				at = Argument
			}
			e := rehydrateTree(r, x[k], k, at)
			n := r.expand(k, Text)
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
