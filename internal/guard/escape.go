package guard

import (
	"cmp"
	"html"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// maxEscapes is how many levels of escaping are undone: JSON inside a string of a JSON document that is itself a string...
const maxEscapes = 4

// decoder undoes the escapes of a text level by level. Every level overwrites the one before, so a large text needs one more copy
// of itself, however deep it is escaped. The buffers are kept for the next text.
type decoder struct {
	view  string // the text decoded so far, in buf: only valid until the next level
	buf   []byte
	found []Finding // in the view
}

// detect finds the PII of s as it is written and also behind its escapes: a tool result is often a JSON document in a string,
// where a line break is "\n" and "ó" is "\u00f3", and "@" is "%40" in a URL. The offsets are those of s. levels is how many
// times s can be decoded; marked tells whether it holds a marker that names somebody.
func (d *decoder) detect(s string) (fs []Finding, levels int, marked bool) {
	d.view = s
	fs, marked = DetectPII(s), hasIdentityMarker(s)
	for ; levels < maxEscapes && d.next(fs); levels++ {
		d.found = appendPII(d.found[:0], d.view)
		fs = union(fs, d.found, d.view)
		marked = marked || hasIdentityMarker(d.view)
	}
	for level := levels - 1; level >= 0 && len(fs) > 0; level-- { // back to the offsets of s
		d.view = s
		for range level {
			d.next(nil)
		}
		m, shift := mover{fs: fs}, 0
		escapes(d.view, func(i, n int, c []byte) {
			m.move(i-shift, 1, 0, shift)
			shift += n - len(c)
		})
		m.move(len(s), 1, 0, shift)
	}
	return fs, levels, marked
}

// deepest returns s without its escapes. The result is only valid until the next text.
func (d *decoder) deepest(s string) string {
	d.view = s
	for level := 0; level < maxEscapes && d.next(nil); level++ {
	}
	return d.view
}

// next undoes one level of the escapes of the view, and moves the matches found so far with the text. It returns false when there
// is nothing to undo.
func (d *decoder) next(fs []Finding) bool {
	m, done, w := mover{fs: fs}, 0, 0
	escapes(d.view, func(i, n int, c []byte) {
		if len(d.buf) < len(d.view) {
			d.buf = make([]byte, len(d.view))
		}
		m.move(i, n, len(c), w-done)
		w += copy(d.buf[w:], d.view[done:i]) // an escape is never shorter than its character: only what was read is overwritten
		w += copy(d.buf[w:], c)
		done = i + n
	})
	if done == 0 {
		return false
	}
	m.move(len(d.view), 1, 0, w-done)
	w += copy(d.buf[w:], d.view[done:])
	d.view = unsafe.String(&d.buf[0], w) // a string without a copy
	return true
}

// mover changes the offsets of sorted matches in one pass over their text.
type mover struct {
	fs []Finding
	k  int // starts and ends, in turn
}

// move shifts the offsets up to i. n bytes from there on become size bytes: a match that begins or ends inside takes all of them.
func (m *mover) move(i, n, size, shift int) {
	for ; m.k < 2*len(m.fs); m.k++ {
		f, end := &m.fs[m.k/2], m.k%2 == 1
		p := &f.Start
		if end {
			p = &f.End
		}
		switch {
		case *p >= i+n:
			return
		case end && *p > i:
			*p = i + size + shift
		default:
			*p = min(*p, i) + shift
		}
	}
}

// union merges the matches of a decoded view with those found before. None is lost, and none cuts an escape in two: that would
// break the document around it.
func union(fs, deeper []Finding, view string) []Finding {
	for i := range fs {
		// "\nana@example.com" was read as "nana@...". The view knows better, unless it sees nothing here.
		f := &fs[i]
		if isAlnum(view[f.Start]) {
			continue
		}
		_, n := utf8.DecodeRuneInString(view[f.Start:])
		if j, _ := slices.BinarySearchFunc(deeper, f.Start+n, byStart); j < len(deeper) && deeper[j].Start < f.End {
			f.Start += n
		}
	}
	if slices.Equal(fs, deeper) {
		return fs
	}
	all := append(fs, deeper...)
	slices.SortStableFunc(all, func(a, b Finding) int { return byStart(a, b.Start) })
	out := all[:0]
	for _, f := range all {
		if len(out) == 0 || out[len(out)-1].End <= f.Start {
			out = append(out, f)
			continue
		}
		last := &out[len(out)-1]
		if id := identifies(f.Type); id && !identifies(last.Type) || id == identifies(last.Type) && f.End-f.Start > last.End-last.Start {
			last.Type = f.Type
		}
		last.End = max(last.End, f.End)
	}
	return out
}

func byStart(f Finding, start int) int { return cmp.Compare(f.Start, start) }

// escapes calls f with every escape of JSON, URLs and HTML in s, one level deep: where it is, its length, and the character or
// byte it stands for. f may overwrite s up to the end of the escape.
func escapes(s string, f func(i, n int, c []byte)) {
	var buf [utf8.UTFMax]byte
	var q query
	last := byte(0) // before i, already decoded
	for i := 0; ; {
		from := i
		for i < len(s) && !special[s[i]] {
			i++
		}
		if i == len(s) {
			return
		}
		if i > from {
			q.read(s[from:i])
			last = s[i-1]
		}
		c, b, n := s[i], buf[:0], 0
		if c != '+' {
			b, n = appendEscape(b, s[i:])
		} else if q.blank(s[i:], last) {
			b, n = append(b, ' '), 1
		}
		if n == 0 {
			b, n = append(b, c), 1
		} else {
			f(i, n, b)
		}
		if c == '\\' || c == '&' { // "%26" is not the end of a value, but "\u0026" is
			q.read(string(b))
		}
		last = b[len(b)-1]
		i += n
	}
}

// query recognises the values of "?a=1&b=2" and of "a=1&b=2", where libraries write a blank as "+". It ends at a blank or a
// quote, which they never leave as they are.
type query struct{ open, name, value, ahead bool }

func (q *query) read(s string) {
	from := len(s)
	for from > 0 && !ends[s[from-1]] {
		from--
	}
	if from > 0 {
		*q = query{}
	}
	for ; from < len(s); from++ {
		switch s[from] {
		case '?', '&':
			q.open = true
		case '=':
			q.name, q.value = true, q.value || q.open
		}
	}
}

// special bytes may start an escape, and ends are never part of a query.
var special, ends [256]bool

func init() {
	for c := range 256 {
		special[c] = strings.IndexByte(`\%&+`, byte(c)) >= 0
		ends[c] = c <= ' ' || strings.IndexByte("\"'`<>\\", byte(c)) >= 0
	}
}

// blank tells what the "+" at the start of s is, after the character last. In "tel=+49 30..." it belongs to the number, and in
// "total=600+345" it adds.
func (q *query) blank(s string, last byte) bool {
	if q.name && !q.value && !q.ahead {
		q.ahead = true // look for another pair only once
		if i := strings.IndexFunc(s, func(r rune) bool { return r < utf8.RuneSelf && ends[r] }); i >= 0 {
			s = s[:i]
		}
		_, pair, _ := strings.Cut(s, "&")
		q.value = strings.IndexByte(pair, '=') > 0
	}
	return q.value && (isAlnum(last) || last == ')')
}

// appendEscape decodes the escape at the start of s and returns its length, 0 when there is none.
func appendEscape(b []byte, s string) ([]byte, int) {
	if len(s) < 2 {
		return b, 0
	}
	switch s[0] {
	case '%':
		if c, ok := hex(s, 1, 2); ok {
			return append(b, byte(c)), 3
		}
	case '&':
		if n := strings.IndexByte(s[:min(len(s), 10)], ';') + 1; n > 0 {
			t := html.UnescapeString(s[:n])
			if _, size := utf8.DecodeRuneInString(t); size == len(t) { // the few entities of two characters are symbols
				return append(b, t...), n
			}
		}
	case '\\':
		if i := strings.IndexByte(`nrtbf"\/`, s[1]); i >= 0 {
			return append(b, "\n\r\t\b\f\"\\/"[i]), 2
		}
		if s[1] != 'u' {
			break
		}
		r, ok := hex(s, 2, 4)
		if !ok {
			break
		}
		if utf16.IsSurrogate(r) && len(s) > 7 && s[6:8] == `\u` {
			if low, ok := hex(s, 8, 4); ok {
				if r := utf16.DecodeRune(r, low); r != utf8.RuneError {
					return utf8.AppendRune(b, r), 12
				}
			}
		}
		return utf8.AppendRune(b, r), 6
	}
	return b, 0
}

func hex(s string, from, n int) (v rune, ok bool) {
	if len(s) < from+n {
		return 0, false
	}
	for _, c := range []byte(s[from : from+n]) {
		switch {
		case isDigit(c):
			c -= '0'
		case c|0x20 >= 'a' && c|0x20 <= 'f':
			c = (c | 0x20) - 'a' + 10
		default:
			return 0, false
		}
		v = v<<4 | rune(c)
	}
	return v, true
}
