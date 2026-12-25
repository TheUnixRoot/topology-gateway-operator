package router

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// The lexical router reads the beginning and the end of very long texts, where the request usually is.
const (
	lexicalHead = 12 << 10
	lexicalTail = 4 << 10
)

// lexicon finds every keyword of the configuration in one pass over the words of a text: a trie keyed by word.
type lexicon struct {
	root  trie
	slots int
}

type trie struct {
	next   map[string]*trie
	slots  []int // who owns the phrase that ends here
	weight float64
}

// newLexicon gives slots 0..len(domains)-1 to the domains and subBase[d]+i to subdomain i of domain d. Keywords of a
// subdomain are also evidence for its domain, otherwise a domain described only through its subdomains could not be reached.
func newLexicon(cfg *config.GatewayConfig) (lx *lexicon, subBase []int) {
	lx = &lexicon{slots: len(cfg.Domains)}
	for d := range cfg.Domains {
		dom := &cfg.Domains[d]
		subBase = append(subBase, lx.slots)
		// The default domain is what remains when nothing matches: "general" in a sentence says nothing.
		if dom.Name != cfg.Routing.DefaultDomain {
			lx.add(dom.Name, d)
		}
		for _, k := range dom.Keywords {
			lx.add(k, d)
		}
		for i := range dom.Subdomains {
			sub := &dom.Subdomains[i]
			lx.add(sub.Name, lx.slots)
			for _, k := range sub.Keywords {
				lx.add(k, d, lx.slots)
			}
			lx.slots++
		}
	}
	return lx, subBase
}

func (lx *lexicon) add(phrase string, slots ...int) {
	ws := words(phrase)
	if len(ws) == 0 {
		return
	}
	n := &lx.root
	for _, w := range ws {
		c := n.next[w]
		if c == nil {
			if n.next == nil {
				n.next = map[string]*trie{}
			}
			c = &trie{}
			n.next[w] = c
		}
		n = c
	}
	// A phrase is more specific than a word: 1 point, 1.5 for two words, 2 from three on.
	n.weight = min(2, 1+0.5*float64(len(ws)-1))
	for _, s := range slots {
		if !slices.Contains(n.slots, s) {
			n.slots = append(n.slots, s)
		}
	}
}

// match returns the points of every slot: the weights of the distinct phrases found.
func (lx *lexicon) match(text string) []float64 {
	points := make([]float64, lx.slots)
	if lx.root.next == nil {
		return points
	}
	var seen map[*trie]struct{}
	ws := words(text)
	for i := range ws {
		n := &lx.root
		for j := i; j < len(ws); j++ {
			if n = n.next[ws[j]]; n == nil {
				break
			}
			if len(n.slots) == 0 {
				continue
			}
			if _, dup := seen[n]; dup {
				continue
			}
			if seen == nil {
				seen = map[*trie]struct{}{}
			}
			seen[n] = struct{}{}
			for _, s := range n.slots {
				points[s] += n.weight
			}
		}
	}
	return points
}

// unspaced scripts have no word boundaries: every character is a word, so that keywords match as phrases.
var unspaced = []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar}

// letters without a Unicode decomposition that people do type without the accent.
var plain = map[rune]string{'ß': "ss", 'æ': "ae", 'œ': "oe", 'ø': "o", 'đ': "d", 'ł': "l", 'ı': "i", 'ς': "σ"}

// words folds case and accents and splits a text into words. "+" and "#" stay at the end of a word (c++, c#). Redaction
// markers are skipped: the type in [PII:EMAIL_1] is not something the user wrote.
func words(s string) []string {
	if len(s) > lexicalHead+lexicalTail {
		head, tail := lexicalHead, len(s)-lexicalTail
		for head > 0 && !utf8.RuneStart(s[head]) {
			head--
		}
		for tail < len(s) && !utf8.RuneStart(s[tail]) {
			tail++
		}
		s = s[:head] + "\n" + s[tail:]
	}
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if !ascii {
		s = norm.NFKD.String(s)
	}

	buf := make([]byte, 0, len(s))
	var out []span
	start := 0
	cut := func() {
		if len(buf) > start {
			out = append(out, span{start, len(buf)})
		}
		start = len(buf)
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z' || '0' <= c && c <= '9':
			buf = append(buf, c)
			i++
			continue
		case 'A' <= c && c <= 'Z':
			buf = append(buf, c+'a'-'A')
			i++
			continue
		case c == '[' && strings.HasPrefix(s[i:], "[PII:"):
			cut()
			if end := strings.IndexByte(s[i:min(len(s), i+64)], ']'); end > 0 {
				i += end
			}
			i++
			continue
		case (c == '+' || c == '#') && len(buf) > start:
			j := i
			for j < len(s) && (s[j] == '+' || s[j] == '#') {
				j++
			}
			if r, _ := utf8.DecodeRuneInString(s[j:]); j-i <= 2 && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				buf = append(buf, s[i:j]...)
			}
			cut()
			i = j
			continue
		case c < utf8.RuneSelf:
			cut()
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case 0x300 <= r && r <= 0x36F, r == 0x3099, r == 0x309A, unicode.Is(unicode.Cf, r): // accents, soft hyphens, joiners
		case unicode.In(r, unspaced...):
			cut()
			buf = utf8.AppendRune(buf, r)
			cut()
		case unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r):
			r = unicode.ToLower(r)
			if p, ok := plain[r]; ok {
				buf = append(buf, p...)
			} else {
				buf = utf8.AppendRune(buf, r)
			}
		default:
			cut()
		}
	}
	cut()
	all := string(buf)
	ws := make([]string, len(out))
	for i, p := range out {
		ws[i] = all[p.from:p.to]
	}
	return ws
}

type span struct{ from, to int }
