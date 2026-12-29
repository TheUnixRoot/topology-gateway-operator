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
	known bool      // leave out the credentials of the second pass
}

// detect finds the PII of s as it is written and also behind its escapes: a tool result is often a JSON document in a string,
// where a line break is "\n" and "ó" is "\u00f3", and "@" is "%40" in a URL. The offsets are those of s. levels is how many
// times s can be decoded; marked tells whether it holds a marker that names somebody.
func (d *decoder) detect(s string) (fs []Finding, levels int, marked bool) {
	d.view = s
	fs, marked = d.append(nil, s, false), hasIdentityMarker(s)
	for ; levels < maxEscapes && d.next(fs); levels++ {
		d.found = d.append(d.found[:0], d.view, true)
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
			m.move(i-shift, 1, 0, shift, false)
			shift += n - len(c)
		})
		m.move(len(s), 1, 0, shift, false)
	}
	return fs, levels, marked
}

func (d *decoder) append(out []Finding, s string, decoded bool) []Finding {
	if d.known {
		return appendPersonal(out, s, false)
	}
	return appendPII(out, s, decoded)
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
		m.move(i, n, len(c), w-done, n == 2 && d.view[i+1] == '"')
		w += copy(d.buf[w:], d.view[done:i]) // an escape is never shorter than its character: only what was read is overwritten
		w += copy(d.buf[w:], c)
		done = i + n
	})
	if done == 0 {
		return false
	}
	m.move(len(d.view), 1, 0, w-done, false)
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
// Only a match that ends between a backslash and its quote gives the backslash back: the quote is the end of a string.
func (m *mover) move(i, n, size, shift int, quote bool) {
	for ; m.k < 2*len(m.fs); m.k++ {
		f, end := &m.fs[m.k/2], m.k%2 == 1
		p := &f.Start
		if end {
			p = &f.End
		}
		switch {
		case *p >= i+n:
			return
		case end && *p > i && !quote:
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
	return mergeFindings(append(fs, deeper...))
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
		} else if q.blank(s, i, last) {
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
type query struct {
	open, name, value, ahead bool

	// What was found ahead: the end of the query, the next "&", and the next "=" behind it. They hold until the text gets there, so
	// that no part of it is searched again and again.
	stop, amp, equal int
}

func (q *query) read(s string) {
	from := len(s)
	for from > 0 && !ends[s[from-1]] {
		from--
	}
	if from > 0 {
		q.open, q.name, q.value, q.ahead = false, false, false, false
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

// blank tells what the "+" at i is, after the character last. In "tel=+49 30..." it belongs to the number, and in
// "total=600+345" it adds.
func (q *query) blank(s string, i int, last byte) bool {
	if q.name && !q.value && !q.ahead {
		q.ahead = true // look for another pair only once
		if q.stop <= i {
			for q.stop = i; q.stop < len(s) && !ends[s[q.stop]]; q.stop++ {
			}
			q.amp = i - 1
		}
		if q.amp < i {
			q.amp = next(s, i, q.stop, '&')
			q.equal = next(s, q.amp, q.stop, '=')
		}
		q.value = q.equal < q.stop && q.equal > q.amp+1
	}
	return q.value && (isAlnum(last) || last == ')')
}

// next returns where c is in s from i on, or stop.
func next(s string, i, stop int, c byte) int {
	if n := strings.IndexByte(s[i:stop], c); n >= 0 {
		return i + n
	}
	return stop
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
