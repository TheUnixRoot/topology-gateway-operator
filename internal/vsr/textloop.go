package vsr

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reasons of a text loop.
const (
	LoopSentenceCycle = "sentence_cycle"
	LoopPeriodicBlock = "periodic_block"
)

const (
	windowSentences = 12  // recent sentences looked at
	maxDistinct     = 3   // different sentences that still make a cycle
	minRepeats      = 4   // of the most frequent one
	minWindowRunes  = 240 // of the whole window, so that short answers are never cut
	minSentence     = 12  // shorter sentences do not count: "Yes.", "}"

	rawMin    = 1200 // text without any sentence end from which a periodic tail is searched
	rawPeriod = 40   // shortest block that counts after a few repetitions
	rawTail   = 4000 // pending text kept
)

// TextLoop detects a stream that degenerated into repetition. The caller forwards each delta first and pushes a copy after, so it
// adds no latency; a push costs about as much as its own text. It keeps a few kilobytes and is not safe for concurrent use.
//
// Two shapes are detected: at least 12 consecutive sentences with 3 different ones at most, and a text without sentence ends whose
// tail is one block repeated in a row. Fenced code is not looked at: legitimate code repeats lines.
type TextLoop struct {
	pending []byte
	scanned int // bytes of pending that hold no sentence end
	window  [windowSentences]sentence
	n       int
	fenced  bool
	midLine bool // the last sentence did not end its line
	item    bool // the current line is an item of a list
	reason  string
}

type sentence struct {
	hash  uint64
	runes int
}

// NewTextLoop returns a detector for one stream of text.
func NewTextLoop() *TextLoop { return &TextLoop{} }

// Reason of the loop, or "" while there is none.
func (l *TextLoop) Reason() string { return l.reason }

// Push adds text that was just emitted. It returns true from the moment a loop is detected.
func (l *TextLoop) Push(text string) bool {
	if l.reason != "" {
		return true
	}
	l.pending = append(l.pending, text...)
	last := 0
	for i := l.scanned; ; {
		end, next := sentenceEnd(l.pending, i)
		i = next
		if end < 0 {
			l.scanned = next
			break
		}
		if l.sentence(l.pending[last:end]); l.reason != "" {
			l.pending = nil
			return true
		}
		last = end
	}
	if last > 0 {
		l.drop(last)
	}
	if len(l.pending) > rawMin && !l.fenced && periodic(l.pending) {
		l.reason, l.pending = LoopPeriodicBlock, nil
		return true
	}
	if n := len(l.pending); n > rawTail {
		l.drop(n - rawTail)
	}
	return false
}

func (l *TextLoop) drop(n int) {
	l.pending = l.pending[:copy(l.pending, l.pending[n:])]
	l.scanned = max(l.scanned-n, 0)
	if cap(l.pending) > 16*rawTail { // one huge push must not stay in memory
		l.pending = bytes.Clone(l.pending)
	}
}

// sentenceEnd returns the end of the first sentence at or after from: a line break, or . ! ? … before a blank. Without one it
// returns -1 and the position to go on from when more text arrives.
func sentenceEnd(b []byte, from int) (end, next int) {
	for i := from; i < len(b); i++ {
		w := 1
		switch b[i] {
		case '\n':
			return i + 1, i + 1
		case '.', '!', '?':
		case 0xe2: // "…"
			if i+3 > len(b) {
				return -1, i
			}
			if b[i+1] != 0x80 || b[i+2] != 0xa6 {
				continue
			}
			w = 3
		default:
			continue
		}
		if !utf8.FullRune(b[i+w:]) {
			return -1, i
		}
		if r, _ := utf8.DecodeRune(b[i+w:]); unicode.IsSpace(r) {
			return i + w, i + w
		}
		i += w - 1
	}
	return -1, len(b)
}

func (l *TextLoop) sentence(raw []byte) {
	endsLine := bytes.HasSuffix(raw, []byte("\n"))
	raw = bytes.TrimSpace(raw)
	if !l.midLine {
		raw, l.item = listItem(raw)
	}
	l.midLine = !endsLine
	if bytes.HasPrefix(raw, []byte("```")) {
		if bytes.Count(raw, []byte("```"))%2 == 1 {
			l.fenced = !l.fenced
		}
		return
	}
	if l.fenced || len(raw) < minSentence {
		return
	}
	s := normalize(raw, l.item)
	if s.runes < minSentence {
		return
	}
	l.window[l.n%windowSentences] = s
	if l.n++; l.n < windowSentences {
		return
	}
	var seen [maxDistinct]uint64
	var counts [maxDistinct]int
	distinct, top, runes := 0, 0, 0
	for _, s := range l.window {
		i := 0
		for i < distinct && seen[i] != s.hash {
			i++
		}
		if i == distinct {
			if distinct == maxDistinct {
				return
			}
			seen[i] = s.hash
			distinct++
		}
		counts[i]++
		top = max(top, counts[i])
		runes += s.runes
	}
	if top >= minRepeats && runes >= minWindowRunes {
		l.reason = LoopSentenceCycle
	}
}

// listItem tells whether a line starts with a bullet or an ordinal, and returns the line without it.
func listItem(line []byte) (rest []byte, ok bool) {
	for _, bullet := range []string{"- ", "* ", "+ ", "• "} {
		if rest, ok = bytes.CutPrefix(line, []byte(bullet)); ok {
			return rest, true
		}
	}
	rest = bytes.TrimLeft(line, "0123456789")
	if len(rest) == len(line) || len(rest) == 0 || rest[0] != '.' && rest[0] != ')' || len(rest) > 1 && rest[1] != ' ' {
		return line, false
	}
	return rest[1:], true
}

// normalize hashes the comparable form of a sentence: lower case, without Markdown marks, single blanks and every number that
// stands alone as 0, so that a counter does not hide a cycle. A number inside a name (node-7, [PII:EMAIL_7]) tells one thing from
// another and stays. So do all the numbers of data (list items, JSON, tables, mostly digits): there they are the content.
func normalize(raw []byte, item bool) sentence {
	letters, digits := 0, 0
	for _, c := range raw {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c|0x20 >= 'a' && c|0x20 <= 'z' || c >= utf8.RuneSelf:
			letters++
		}
	}
	data := item || digits >= letters || strings.IndexByte("\"{[|<", raw[0]) >= 0
	s := sentence{hash: 14695981039346656037} // FNV-1a
	add := func(r rune) {
		s.hash = (s.hash ^ uint64(r)) * 1099511628211
		s.runes++
	}
	blank, number, name := false, false, false
	for i := 0; i < len(raw); {
		r, w := utf8.DecodeRune(raw[i:])
		i += w
		inName := name
		switch {
		case strings.ContainsRune("-_./", r): // joins the parts of a name
		case r >= 0x2E80: // written without blanks: "第3次" is a counter
			name = false
		default:
			name = unicode.IsLetter(r) || unicode.IsDigit(r)
		}
		if unicode.IsSpace(r) || strings.ContainsRune("`*_>#~", r) {
			blank, number = true, false
			continue
		}
		if blank && s.runes > 0 {
			add(' ')
		}
		blank = false
		if r >= '0' && r <= '9' && !data && (number || !inName) {
			if !number {
				add('0')
			}
			number = true
			continue
		}
		number = false
		add(unicode.ToLower(r))
	}
	return s
}

// periodic reports whether b ends in one block repeated in a row: at least three times and over minWindowRunes bytes, or nearly
// the whole tail when the block is short (a list of zeros is legitimate for a while).
func periodic(b []byte) bool {
	prev := bytes.LastIndex(b[:len(b)-1], b[len(b)-rawPeriod:])
	if prev < 0 {
		return false
	}
	period := len(b) - rawPeriod - prev
	span := max(3*period, minWindowRunes)
	if period < rawPeriod {
		span = rawTail * 9 / 10
	}
	if span > len(b) {
		return false
	}
	t := b[len(b)-span:]
	return bytes.Equal(t[period:], t[:span-period])
}
