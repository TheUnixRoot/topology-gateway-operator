package guard

import (
	"cmp"
	"html"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxEscapes is how many levels of escaping are undone: JSON inside a string of a JSON document that is itself a string...
const maxEscapes = 4

// detect finds the PII of s as it is written and also behind its escapes: a tool result is often a JSON document in a string,
// where a line break is "\n" and "ó" is "\u00f3", and "@" is "%40" in a URL. The offsets are always those of s. views holds s
// and every decoded form of it, the last one with the fewest escapes.
func detect(s string) (fs []Finding, views []string) {
	fs, views = DetectPII(s), []string{s}
	var at []int32
	for v := s; len(views) <= maxEscapes; views = append(views, v) {
		var next []int32
		if v, next = unescape(v, at); next == nil {
			break
		}
		at = next
		deeper := DetectPII(v)
		for i, f := range deeper {
			for at[f.End] == at[f.End-1] { // in the middle of an escape
				f.End++
			}
			deeper[i].Start, deeper[i].End = int(at[f.Start]), int(at[f.End])
		}
		fs = union(fs, deeper, at)
	}
	return fs, views
}

// union merges the matches of a decoded view with those found before. None is lost, but none may cut an escape in two either:
// that would break the document around it. at holds the offsets where an escape or a plain byte starts, and the end.
func union(fs, deeper []Finding, at []int32) []Finding {
	for i := range fs {
		f := &fs[i]
		if k, ok := slices.BinarySearch(at, int32(f.Start)); !ok {
			// "\nana@example.com" was read as "nana@...". The view knows better, unless it sees nothing here.
			from, to := int(at[k-1]), int(at[k])
			if j, _ := slices.BinarySearchFunc(deeper, f.Start, byStart); j < len(deeper) && deeper[j].Start >= to && deeper[j].Start < f.End {
				from = to
			}
			f.Start = from
		}
		k, _ := slices.BinarySearch(at, int32(f.End))
		f.End = int(at[k])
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

// unescape undoes one level of the escapes of JSON, URLs and HTML. to maps every byte of the result, and its end, to an offset of
// the original text; at is the same map for s, nil when s is the original. to is nil when there is nothing to undo.
func unescape(s string, at []int32) (view string, to []int32) {
	var out []byte
	var buf [8]byte
	done := 0
	offset := func(i int) int32 {
		if at == nil {
			return int32(i)
		}
		return at[i]
	}
	keep := func(until int) { // bytes that stand for themselves
		out = append(out, s[done:until]...)
		for ; done < until; done++ {
			to = append(to, offset(done))
		}
	}
	for i := 0; ; {
		k := strings.IndexAny(s[i:], `\%&`)
		if k < 0 {
			break
		}
		i += k
		b, n := appendEscape(buf[:0], s[i:])
		if n == 0 {
			i++
			continue
		}
		if to == nil {
			out, to = make([]byte, 0, len(s)), make([]int32, 0, len(s)+1)
		}
		keep(i)
		for _, c := range b {
			out, to = append(out, c), append(to, offset(i))
		}
		i += n
		done = i
	}
	if to == nil {
		return s, nil
	}
	keep(len(s))
	return string(out), append(to, offset(len(s)))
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
			if t := html.UnescapeString(s[:n]); t != s[:n] {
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

func hex(s string, from, n int) (rune, bool) {
	if len(s) < from+n {
		return 0, false
	}
	v, err := strconv.ParseUint(s[from:from+n], 16, 32)
	return rune(v), err == nil
}
