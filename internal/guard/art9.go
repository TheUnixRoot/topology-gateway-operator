package guard

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

//go:embed rules.json
var rulesJSON []byte

// givenNames are common ones in Spanish, English and Arabic, without those that are also a word, a place or a product at the start
// of a sentence.
//
//go:embed given_names.txt
var givenNames string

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
	Technical       []struct {
		Terms       []string `json:"terms"`
		Words       []string `json:"words"`
		FillBefore  []string `json:"fill_before"`
		Fill        []string `json:"fill"`
		Compound    bool     `json:"compound"`
		NotCompound []string `json:"not_compound"`
		Code        bool     `json:"code"`
	} `json:"technical"`
	Roles        []string `json:"roles"`
	Prepositions []string `json:"prepositions"`
	Owns         []string `json:"owns"`
	Names        []string `json:"names"`
	MailHeaders  []string `json:"mail_headers"`
	NameVerbs    []string `json:"name_verbs"`
	Saints       []string `json:"saints"`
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
	maxFill      = 5                          // words from a term to the one that makes it technical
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
	tech   *technical
}

// technical describes when a term is not about a person: non-binary files, unions of C and fingerprints of keys share their words with
// special categories. The term itself stays strong, or "I am agnostic" would pass.
type technical struct {
	words            map[int32]bool
	fillBefore, fill map[int32]bool // may lie between the term and one of the words
	notCompound      map[int32]bool // "ex-agnostic" is about a person
	compound, code   bool
}

// class is what else a word can be, a set of bits.
type class uint16

const (
	breaksNext class = 1 << iota
	breaksTopic
	givenName
	nameVerb
	saint
	role
	nameTerm  // a strong term that is also a name of people
	startTerm // some term begins with it
	preposition
	owns // "I have non-binary files" is about the files
)

// lexicon is a trie over word ids: a lookup costs one step per word however many terms share a prefix.
type lexicon struct {
	rules   *ruleSet
	cats    []string
	vocab   map[string]int32 // word -> id, from 1
	edges   map[uint64]int32 // node<<32 | word -> node
	terms   [][]term         // by node; node 0 is the root
	classes []class          // by word id
}

func newLexicon(cats []string) (*lexicon, error) {
	r, err := embeddedRules()
	if err != nil {
		return nil, err
	}
	l := &lexicon{rules: r, cats: cats, vocab: map[string]int32{}, edges: map[uint64]int32{}, terms: make([][]term, 1), classes: make([]class, 1)}
	for c, words := range map[class][]string{breaksNext: r.MarkerBreakNext, breaksTopic: r.TopicBreaks, givenName: {givenNames}, nameVerb: r.NameVerbs, saint: r.Saints, role: r.Roles, nameTerm: r.Names, preposition: r.Prepositions, owns: r.Owns} {
		for _, w := range words {
			tokenize(w, func(w []byte, _, _ int) { l.classes[l.id(string(w))] |= c })
		}
	}
	return l, nil
}

func (l *lexicon) id(w string) int32 {
	id := l.vocab[w]
	if id == 0 {
		id = int32(len(l.vocab) + 1)
		l.vocab[w] = id
		l.classes = append(l.classes, 0)
	}
	return id
}

// add indexes a term and returns false when it contains no word.
func (l *lexicon) add(text string, t term) bool {
	node := int32(0)
	tokenize(text, func(w []byte, _, _ int) {
		id := l.id(string(w))
		if node == 0 {
			l.classes[id] |= startTerm
		}
		e := uint64(node)<<32 | uint64(id)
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

// technicals returns the technical uses of the terms that have some.
func (l *lexicon) technicals() map[string]*technical {
	ids := func(words []string) map[int32]bool {
		m := make(map[int32]bool, len(words))
		for _, w := range words {
			m[l.id(w)] = true
		}
		return m
	}
	out := map[string]*technical{}
	for _, r := range l.rules.Technical {
		t := &technical{ids(r.Words), ids(r.FillBefore), ids(r.Fill), ids(r.NotCompound), r.Compound, r.Code}
		for _, s := range r.Terms {
			out[s] = t
		}
	}
	return out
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
	id         int32  // 0 = not in the lexicon
	about      uint32 // see open and closing, and the flags; one field, because a struct of more than four is slow to append
	start, end int    // offsets in the text it comes from
}

// Flags of a token, above the bytes of open and closing.
const (
	somebody uint32 = 1 << (16 + iota) // a given name with a capital letter
	address                            // the word before it is an address: "ana@example.org is"
	mailbox                            // part of the name or the address in "Christian Weber <christian@example.org>"
)

// open and closing are the first and the last byte between this word and the one before it, or 0 at the start of a text.
func (t token) open() byte    { return byte(t.about) }
func (t token) closing() byte { return byte(t.about >> 8) }

// joined tells whether the word belongs to the same phrase as the one before it. A comma or a tab starts another column.
func (s *scanner) joined(i int, t *technical) bool {
	if i <= 0 || i >= len(s.toks) {
		return false
	}
	switch p := &s.toks[i]; p.open() {
	case ' ':
		return p.start-s.toks[i-1].end == 1 || p.start-s.toks[i-1].end <= 3 && strings.IndexByte("'\"`*", p.closing()) >= 0 // to 'int'
	case '-', '_':
		return s.follows(i)
	case '.', '(':
		return t.code && s.follows(i)
	}
	return false
}

// follows tells whether only one character, and no line break, separates the word from the one before it.
func (s *scanner) follows(i int) bool {
	return i > 0 && i < len(s.toks) && s.toks[i].open() != 0 && s.toks[i].open() != '\n' && s.toks[i].start-s.toks[i-1].end == 1
}

// class of the word at i.
func (s *scanner) is(i int, c class) bool { return s.lx.classes[s.toks[i].id]&c != 0 }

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
	marks    [3][]mark                               // personal, clinical, and the personal ones that do not own a thing
	named    []int                                   // the verb after a given name: "Marta tiene", "Ana López is"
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
	last := 0 // end of the word before; no word ends at 0
	tokenize(text, func(w []byte, start, end int) {
		id, about := s.lx.vocab[string(w)], uint32(0)
		if last > 0 && last < start {
			about = uint32(text[last]) | uint32(text[start-1])<<8
		}
		if id != 0 {
			about |= s.lx.nameFlags(id, text, start, end, s.identity)
		}
		last = end
		s.toks = append(s.toks, token{id, about, start, end})
		if len(s.toks) >= scanBlock+2*scanMargin {
			s.score(len(s.toks) - scanMargin)
			drop := s.scored - scanMargin
			s.toks = s.toks[:copy(s.toks, s.toks[drop:])]
			s.scored = scanMargin
		}
	})
}

// nameFlags tells whether the word at [start, end) is a name here.
func (l *lexicon) nameFlags(id int32, text string, start, end int, identity bool) (f uint32) {
	c := l.classes[id]
	if c&givenName != 0 {
		if r, _ := utf8.DecodeRuneInString(text[start:]); unicode.IsUpper(r) {
			f = somebody
		}
	}
	if c&nameVerb != 0 && start > 0 && text[start-1] == ' ' {
		w := text[max(0, start-256) : start-1]
		if w = w[strings.LastIndexAny(w, " \t\n")+1:]; strings.IndexByte(w, '@') > 0 || strings.Contains(w, "[PII:EMAIL_") {
			f |= address
		}
	}
	if c&nameTerm != 0 && identity && l.inMailbox(text, start, end) {
		f |= mailbox
	}
	return f
}

func (s *scanner) finish() { s.score(len(s.toks)) }

// The words of a name in front of a mailbox. A full stop only belongs to an initial: "She is Christian. Ana Weber <...>".
var (
	nameAfterRE  = regexp.MustCompile(`^((?: (?:\p{Lu}\.|\p{Lu}[\p{L}'’-]+)){0,4})\\?"? ?(?:<|\\u003[cC]|&lt;)(?:[^<>\s@]{1,64}@|\[PII:EMAIL_)`)
	nameBeforeRE = regexp.MustCompile(`(?:^|[^\p{L}.])(?:\p{Lu}\.|\p{Lu}[\p{L}'’-]+),? $`)
	headerRE     = regexp.MustCompile(`(\p{L}+): *(?:(?:\p{Lu}\.|\p{Lu}[\p{L}'’-]+) ){0,3}$`)
	addressRE    = regexp.MustCompile(`^[A-Za-z0-9._%+-]{0,64}@`)
)

// inMailbox tells whether the word at [start, end) belongs to an address or to the display name of a mailbox, as git writes authors:
// two words of a name or more, or one alone after a header such as "Author:", at the start of a line or after another mailbox.
// "Religion: Christian <...>" is none.
func (l *lexicon) inMailbox(text string, start, end int) bool {
	after := text[end:min(len(text), end+256)]
	if strings.IndexByte(after, '@') < 0 && !strings.Contains(after, "[PII:") {
		return false // as almost always, and much faster
	}
	if addressRE.MatchString(after) {
		return true
	}
	if i := strings.IndexAny(after, `<\&`); i < 0 || strings.Count(after[:i], " ") > 5 {
		return false // more words than nameAfterRE takes; it would find out slowly
	}
	m := nameAfterRE.FindStringSubmatch(after)
	if r, _ := utf8.DecodeRuneInString(text[start:]); m == nil || !unicode.IsUpper(r) {
		return false
	}
	before := text[max(0, start-48):start]
	if h := headerRE.FindStringSubmatch(before); h != nil {
		return slices.Contains(l.rules.MailHeaders, strings.ToLower(h[1]))
	}
	if m[1] != "" || nameBeforeRE.MatchString(before) {
		return true
	}
	return start == 0 || text[start-1] == '\n' || strings.HasSuffix(before, ">, ")
}

// name looks for a verb after the given name at i, with at most two words in between. A name after "San" is a place.
func (s *scanner) name(i int) {
	if s.follows(i) && s.is(i-1, saint) {
		return
	}
	for k := i + 1; k < len(s.toks) && k <= i+3; k++ {
		if t := &s.toks[k]; t.open() == 0 || strings.IndexByte(".!?;:", t.open()) >= 0 || t.closing() == '\n' && !(t.open() == '\n' && t.start-s.toks[k-1].end == 1) {
			return // another sentence
		}
		if s.is(k, nameVerb) {
			if k+1 == len(s.toks) || !s.is(k+1, breaksNext) {
				s.named = append(s.named, k)
			}
			return
		}
	}
}

// technical tells whether the term of a hit is used as developers do. When it is, sure tells that no person near it matters, because the
// technical word is the subject: "the field belongs to the union".
func (s *scanner) technical(h hit) (is, sure bool) {
	t, end := h.tech, h.at+h.n
	if t == nil {
		return false, false
	}
	if p := &s.toks[h.at]; t.compound && h.at > 0 && !t.notCompound[s.toks[h.at-1].id] && (p.open() == '-' && s.follows(h.at) || p.closing()&^1 == 0x90 && p.open() == 0xE2 && p.start-s.toks[h.at-1].end == 3) { // U+2010 and U+2011 are hyphens too
		return true, false
	}
	for i := h.at; i > h.at-maxFill && s.joined(i, t); i-- {
		id := s.toks[i-1].id
		if t.words[id] {
			if h.kind != kSelf {
				return true, false
			}
			return s.subject(i-1, t), true
		}
		if !t.fillBefore[id] {
			break
		}
	}
	for i := end; i < end+maxFill && s.joined(i, t); i++ {
		switch id := s.toks[i].id; {
		case t.words[id]:
			return !s.joined(i+1, t) || !s.is(i+1, role), false // "a non-binary data scientist"
		case !t.fill[id]:
			return false, false
		}
	}
	return false, false
}

// subject tells whether the technical word at i is what the sentence is about: "the field", "the type of the field", but not "the nurse
// in the field".
func (s *scanner) subject(i int, t *technical) bool {
	for k := i; k > i-3 && s.joined(k, t); k-- {
		if s.is(k-1, preposition) {
			return s.joined(k-1, t) && t.words[s.toks[k-2].id]
		}
	}
	return true
}

// person tells whether a technical use is part of a statement about somebody: "she is a non-binary operator". next is as in score.
func (s *scanner) person(h hit, next [3]int, named int) bool {
	after := h.kind != kSelf // these phrases have their subject in front
	for k, win := range [...]int{1: s.lx.rules.WindowClinical, 2: s.lx.rules.WindowPersonal} {
		ms := s.marks[k]
		if !after {
			ms = ms[:next[k]]
		}
		if k > 0 && s.near(ms, next[k], h.at, h.at+h.n, win) {
			return true
		}
	}
	return named > 0 && h.at-s.named[named-1] <= 2 && !s.is(s.named[named-1], owns)
}

// apart tells whether the identity in the text says nothing about a hit: it is in the name of a mailbox or in an identifier of code.
func (s *scanner) apart(h hit) bool {
	if s.toks[h.at].about&mailbox != 0 && h.n == 1 {
		return true
	}
	end := h.at + h.n
	return h.tech != nil && h.tech.code && (s.follows(h.at) && s.toks[h.at].open() == '.' || s.follows(end) && strings.IndexByte(".([", s.toks[end].open()) >= 0)
}

func (s *scanner) find() {
	s.hits, s.marks[0], s.marks[1], s.named = s.hits[:0], s.marks[0][:0], s.marks[1][:0], s.named[:0]
	s.marks[2] = s.marks[2][:0]
	add := func(node int32, at, n int) {
		for i := range s.lx.terms[node] {
			t := &s.lx.terms[node][i]
			switch t.kind {
			case kPersonal, kClinical:
				if at+n >= len(s.toks) || !s.is(at+n, breaksNext) {
					s.marks[t.kind-kPersonal] = append(s.marks[t.kind-kPersonal], mark{at, at + n - 1})
					if t.kind == kPersonal && !s.is(at+n-1, owns) {
						s.marks[2] = append(s.marks[2], mark{at, at + n - 1})
					}
				}
			default:
				s.hits = append(s.hits, hit{t, at, n})
			}
		}
	}
	for i := range s.toks {
		if s.toks[i].about&somebody != 0 {
			s.name(i)
		}
		if s.toks[i].about&address != 0 && (i+1 == len(s.toks) || !s.is(i+1, breaksNext)) {
			s.named = append(s.named, i)
		}
		if !s.is(i, startTerm) {
			continue
		}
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
	for i := from; i < to; i++ {
		if s.is(i, breaksTopic) {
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
	var next [3]int
	named := 0
	for _, h := range s.hits {
		if h.at < s.scored || h.at >= upto {
			continue
		}
		sc := h.weight
		for k := range next {
			for next[k] < len(s.marks[k]) && s.marks[k][next[k]].at < h.at {
				next[k]++
			}
		}
		for ; named < len(s.named) && s.named[named] < h.at; named++ {
		}
		if technical, sure := s.technical(h); technical && (sure || !s.person(h, next, named)) {
			sc = w["strong_alone"]
		} else if h.kind == kStrong || h.kind == kWeak {
			personal := s.near(s.marks[0], next[0], h.at, h.at+h.n, s.lx.rules.WindowPersonal)
			clinical := s.near(s.marks[1], next[1], h.at, h.at+h.n, s.lx.rules.WindowClinical)
			if h.kind == kStrong {
				sc = w["strong_alone"]
				if clinical {
					sc = math.Max(sc, w["strong_clinical"])
				}
				if s.identity && !s.apart(h) {
					sc = math.Max(sc, w["strong_pii"])
				}
				if named > 0 { // a name is weaker context than "my son": it only counts for strong terms that follow it
					p := s.named[named-1]
					personal = personal || h.at-p <= s.lx.rules.WindowPersonal && !s.broken(p, h.at)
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
