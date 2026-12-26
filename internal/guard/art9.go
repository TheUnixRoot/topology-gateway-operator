package guard

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

//go:embed rules.json
var rulesJSON []byte

type ruleSet struct {
	Strong          map[string][]string `json:"strong"`
	Weak            map[string][]string `json:"weak"`
	Self            map[string][]string `json:"self"`
	Personal        []string            `json:"personal"`
	Clinical        []string            `json:"clinical"`
	Weights         map[string]float64  `json:"weights"`
	WindowPersonal  int                 `json:"window_personal"`
	WindowClinical  int                 `json:"window_clinical"`
	MarkerBreakNext []string            `json:"marker_break_next"`
	TopicBreaks     []string            `json:"topic_breaks"`
	BlockThreshold  float64             `json:"block_threshold"`
}

// embeddedRules is read-only once parsed; every engine builds its own lexicon from it.
var embeddedRules = sync.OnceValues(func() (*ruleSet, error) {
	var r ruleSet
	if err := json.Unmarshal(rulesJSON, &r); err != nil {
		return nil, fmt.Errorf("rules.json: %w", err)
	}
	return &r, nil
})

// flagThreshold: from this score a category is reported.
const flagThreshold = 0.4

const (
	maxTermWords = 8
	maxTermRunes = 128
	maxWord      = maxTermRunes * utf8.UTFMax // bytes; a longer word is in no lexicon
)

type termKind uint8

const (
	kStrong termKind = iota
	kWeak
	kSelf
	kExtra
	kPersonal
	kClinical
)

type term struct {
	kind   termKind
	cat    int     // index in lexicon.cats
	weight float64 // kExtra and kSelf
}

// lexicon is a trie over word ids: a lookup costs one step per word however many terms share a prefix.
type lexicon struct {
	rules      *ruleSet
	cats       []string
	vocab      map[string]int32 // word -> id, from 1
	edges      map[uint64]int32 // node<<32 | word -> node
	terms      [][]term         // by node; node 0 is the root
	breakNext  map[int32]bool
	topicBreak map[int32]bool
}

func newLexicon(cats []string) (*lexicon, error) {
	r, err := embeddedRules()
	if err != nil {
		return nil, err
	}
	return &lexicon{rules: r, cats: cats, vocab: map[string]int32{}, edges: map[uint64]int32{}, terms: make([][]term, 1),
		breakNext: map[int32]bool{}, topicBreak: map[int32]bool{}}, nil
}

func (l *lexicon) id(w string) int32 {
	id := l.vocab[w]
	if id == 0 {
		id = int32(len(l.vocab) + 1)
		l.vocab[w] = id
	}
	return id
}

// add indexes a term and returns false when it contains no word.
func (l *lexicon) add(text string, t term) bool {
	node := int32(0)
	tokenize(text, func(w []byte, _, _ int) {
		e := uint64(node)<<32 | uint64(l.id(string(w)))
		n := l.edges[e]
		if n == 0 {
			n = int32(len(l.terms))
			l.edges[e] = n
			l.terms = append(l.terms, nil)
		}
		node = n
	})
	if node == 0 {
		return false
	}
	l.terms[node] = append(l.terms[node], t)
	return true
}

// foldTable maps lower-case letters with diacritics to their base letter.
var foldTable = func() map[rune]rune {
	m := map[rune]rune{}
	for _, l := range strings.Fields("aáàäâãåāăąæ cçćĉċč dďđð eéèëêēĕėęě gĝğġģ hĥħ iíìïîĩīĭįı jĵ kķ lĺļľŀł nñńņň oóòöôõōŏőøœ rŕŗř sśŝşšșß tţťŧț uúùüûũūŭůűų wŵ yýÿŷ zźżž αά εέ ηή ιίϊΐ οό υύϋΰ ωώ σς") {
		base, n := utf8.DecodeRuneInString(l)
		for _, r := range l[n:] {
			m[r] = base
		}
	}
	return m
}()

// foldRune lowercases and strips accents; 0 drops the rune (combining marks, invisible characters), -1 ends the word.
func foldRune(r rune) rune {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return r
	case r >= 'A' && r <= 'Z':
		return r + 32
	case r < 0x80:
		if r == '\'' {
			return 0
		}
		return -1
	case r == 0xAA, r == 0xBA: // ordinal indicators
		return -1
	case r == 0x2019, r == 0xAD, r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF, unicode.IsMark(r):
		return 0
	case r >= 0xFF01 && r <= 0xFF5E: // full-width ASCII
		return foldRune(r - 0xFEE0)
	}
	r = unicode.ToLower(r)
	if b, ok := foldTable[r]; ok {
		return b
	}
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return r
	}
	return -1
}

func ideograph(r rune) bool {
	return r >= 0x2E80 && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

// tokenize calls emit with every folded word and its byte offsets. The word is only valid during the call. A change between
// Latin and other scripts ends a word, and scripts written without spaces give one word per character.
func tokenize(s string, emit func(w []byte, start, end int)) {
	buf := make([]byte, 0, maxWord+utf8.UTFMax)
	start, latin := -1, false
	flush := func(end int) {
		if len(buf) > 0 {
			emit(buf, start, end)
		}
		buf, start = buf[:0], -1
	}
	for i := 0; i < len(s); {
		r, n := rune(s[i]), 1
		if r >= utf8.RuneSelf {
			r, n = utf8.DecodeRuneInString(s[i:])
		}
		f := foldRune(r)
		switch {
		case f < 0:
			flush(i)
		case f == 0:
		case ideograph(f):
			flush(i)
			buf, start = utf8.AppendRune(buf, f), i
			flush(i + n)
		default:
			if l := f < utf8.RuneSelf; l != latin {
				flush(i)
				latin = l
			}
			if start < 0 {
				start = i
			}
			if len(buf) <= maxWord {
				buf = utf8.AppendRune(buf, f)
			}
		}
		i += n
	}
	flush(len(s))
}

type token struct {
	id         int32 // 0 = not in the lexicon
	start, end int   // offsets in the text it comes from
}

type hit struct {
	*term
	at, n int
}

type mark struct{ at, last int }

// The scanner scores blocks of words, each with enough context on both sides for the longest term plus the widest window, so
// that its memory does not depend on the length of the text.
const (
	scanBlock  = 4096
	scanMargin = 256
)

// scanner combines the lexicon with the context around each term: a disease on its own is a topic, the same disease next to
// "mi hijo" / "patient" / a national id is special-category data about a person.
type scanner struct {
	lx       *lexicon
	best     []float64 // highest score per category, over every scan
	identity bool      // the text also identifies somebody
	toks     []token
	scored   int     // tokens before this one are only context
	weak     []int32 // per category: first weak term seen in context
	hits     []hit
	marks    [2][]mark                               // personal, clinical
	match    func(cat int, sc float64, from, to int) // optional; called for every scored term
}

func newScanner(lx *lexicon) *scanner {
	return &scanner{lx: lx, best: make([]float64, len(lx.cats)), weak: make([]int32, len(lx.cats))}
}

// scan scores the texts as if they were one, separated by line breaks.
func (s *scanner) scan(identity bool, texts ...string) {
	s.start(identity)
	for _, t := range texts {
		s.add(t)
	}
	s.finish()
}

func (s *scanner) start(identity bool) {
	s.identity, s.toks, s.scored = identity, s.toks[:0], 0
	clear(s.weak)
}

func (s *scanner) add(text string) {
	tokenize(text, func(w []byte, start, end int) {
		s.toks = append(s.toks, token{s.lx.vocab[string(w)], start, end})
		if len(s.toks) >= scanBlock+2*scanMargin {
			s.score(len(s.toks) - scanMargin)
			drop := s.scored - scanMargin
			s.toks = s.toks[:copy(s.toks, s.toks[drop:])]
			s.scored = scanMargin
		}
	})
}

func (s *scanner) finish() { s.score(len(s.toks)) }

func (s *scanner) find() {
	s.hits, s.marks[0], s.marks[1] = s.hits[:0], s.marks[0][:0], s.marks[1][:0]
	add := func(node int32, at, n int) {
		for i := range s.lx.terms[node] {
			t := &s.lx.terms[node][i]
			switch t.kind {
			case kPersonal, kClinical:
				if at+n >= len(s.toks) || !s.lx.breakNext[s.toks[at+n].id] {
					s.marks[t.kind-kPersonal] = append(s.marks[t.kind-kPersonal], mark{at, at + n - 1})
				}
			default:
				s.hits = append(s.hits, hit{t, at, n})
			}
		}
	}
	for i := range s.toks {
		first, node := int32(0), int32(0)
		for k := i; k < len(s.toks) && s.toks[k].id != 0; k++ {
			if node = s.lx.edges[uint64(node)<<32|uint64(s.toks[k].id)]; node == 0 {
				break
			}
			if k == i {
				first = node
			} else {
				add(node, i, k-i+1)
			}
		}
		add(first, i, 1) // after the longer ones; the root has no terms
	}
}

// broken tells whether a topic word lies in [from, to): "mi hijo escribe un ensayo sobre la epilepsia".
func (s *scanner) broken(from, to int) bool {
	if from > to {
		from, to = to, from
	}
	for _, t := range s.toks[from:to] {
		if t.id != 0 && s.lx.topicBreak[t.id] {
			return true
		}
	}
	return false
}

// near looks at the closest marker on each side of the words [at, end); i is the first marker that starts at or after at.
func (s *scanner) near(ms []mark, i, at, end, win int) bool {
	if i > 0 {
		if p := ms[i-1].last; at-p <= win && !s.broken(p, at) {
			return true
		}
	}
	for ; i < len(ms); i++ {
		if n := ms[i].at; n >= end {
			return n-end < win && !s.broken(end, n)
		}
	}
	return false
}

func (s *scanner) score(upto int) {
	s.find()
	w := s.lx.rules.Weights
	var next [2]int
	for _, h := range s.hits {
		if h.at < s.scored || h.at >= upto {
			continue
		}
		sc := h.weight
		if h.kind == kStrong || h.kind == kWeak {
			for k := range next {
				for next[k] < len(s.marks[k]) && s.marks[k][next[k]].at < h.at {
					next[k]++
				}
			}
			personal := s.near(s.marks[0], next[0], h.at, h.at+h.n, s.lx.rules.WindowPersonal)
			clinical := s.near(s.marks[1], next[1], h.at, h.at+h.n, s.lx.rules.WindowClinical)
			if h.kind == kStrong {
				sc = w["strong_alone"]
				if clinical {
					sc = math.Max(sc, w["strong_clinical"])
				}
				if s.identity {
					sc = math.Max(sc, w["strong_pii"])
				}
				if personal {
					sc = math.Max(sc, w["strong_personal"])
				}
			} else {
				context := personal || clinical
				switch {
				case context && s.identity:
					sc = w["weak_context_pii"]
				case s.identity:
					sc = w["weak_pii"]
				case context:
					sc = w["weak_context"]
				default:
					sc = w["weak_alone"]
				}
				if context {
					if first := s.toks[h.at].id; s.weak[h.cat] == 0 {
						s.weak[h.cat] = first
					} else if s.weak[h.cat] != first {
						sc = math.Max(sc, w["weak_multi_context"])
					}
				}
			}
		}
		s.best[h.cat] = math.Max(s.best[h.cat], sc)
		if s.match != nil {
			s.match(h.cat, sc, s.toks[h.at].start, s.toks[h.at+h.n-1].end)
		}
	}
	s.scored = upto
}
