// Package match finds many words and phrases in a text in one pass, ignoring case and accents and matching whole words only.
package match

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

var accents = func() map[rune]string {
	m := map[rune]string{'ß': "ss", 'æ': "ae", 'œ': "oe", 'þ': "th", '‘': "'", '’': "'", '´': "'"}
	for base, variants := range map[string]string{
		"a": "àáâãäåāăąǎạảấầẩẫậắằẳẵặ", "c": "çćĉċč", "d": "ďđð", "e": "èéêëēĕėęěẹẻẽếềểễệ", "g": "ĝğġģ", "h": "ĥħ",
		"i": "ìíîïĩīĭįıǐỉị", "j": "ĵ", "k": "ķ", "l": "ĺļľŀł", "n": "ñńņňŋ", "o": "òóôõöøōŏőơǒọỏốồổỗộớờởỡợ",
		"r": "ŕŗř", "s": "śŝşšș", "t": "ţťŧț", "u": "ùúûüũūŭůűųưǔụủứừửữự", "w": "ŵ", "y": "ýÿŷỳỵỷỹ", "z": "źżž",
		"α": "ά", "ε": "έ", "η": "ή", "ι": "ίϊΐ", "ο": "ό", "υ": "ύϋΰ", "ω": "ώ", "е": "ё", "и": "й",
	} {
		for _, r := range variants {
			m[r] = base
		}
	}
	return m
}()

// asciiWord marks the ASCII letters, digits and the underscore.
var asciiWord = func() (t [utf8.RuneSelf]bool) {
	for c := range t {
		t[c] = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
	}
	return
}()

// Fold returns the comparable form of a text: lower case, no accents, single spaces, and a space for every hyphen inside a word.
func Fold(s string) string {
	b := make([]byte, 0, len(s)+utf8.UTFMax)
	space, word := false, false // a blank is pending; the last rune was part of a word
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			i++
			if c == ' ' || (c >= '\t' && c <= '\r') || (c == '-' && word && !space && startsWord(s[i:])) {
				space = true
				continue
			}
			if space && len(b) > 0 {
				b = append(b, ' ')
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b = append(b, c)
			space, word = false, asciiWord[c]
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch {
		case r >= 0x300 && r <= 0x36f, r == 0xad, r == 0x200b, r == 0x2060, r == 0xfeff: // combining accents and invisible characters
			continue
		case unicode.IsSpace(r), (r == '‐' || r == '‑') && word && !space && startsWord(s[i:]):
			space = true
			continue
		}
		if space && len(b) > 0 {
			b = append(b, ' ')
		}
		r = unicode.ToLower(r)
		space, word = false, isWord(r)
		if a, ok := accents[r]; ok {
			b = append(b, a...)
		} else {
			b = utf8.AppendRune(b, r)
		}
	}
	return string(b)
}

func startsWord(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return s != "" && isWord(r)
}

func isWord(r rune) bool {
	if r < utf8.RuneSelf {
		return asciiWord[r]
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

// unspaced scripts write without blanks between words, so every letter is taken as a word of its own.
func unspaced(r rune) bool {
	return r >= 0xe00 && unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

type pattern struct {
	id   int
	text string
	off  int  // of its first word
	open bool // the last rune does not need a word boundary after it
}

// Set of patterns. Build it with Add and then share it: Scan is safe for concurrent use.
type Set struct {
	byWord map[string][]pattern
	loose  []pattern // patterns without any letter or digit
}

// Add a word or phrase. An empty one is ignored.
func (s *Set) Add(id int, phrase string) {
	p := pattern{id: id, text: Fold(phrase)}
	if p.text == "" {
		return
	}
	last, _ := utf8.DecodeLastRuneInString(p.text)
	p.open = !isWord(last) || unspaced(last)
	start, end := nextWord(p.text, 0)
	if start < 0 {
		s.loose = append(s.loose, p)
		return
	}
	if s.byWord == nil {
		s.byWord = map[string][]pattern{}
	}
	p.off = start
	w := p.text[start:end]
	s.byWord[w] = append(s.byWord[w], p)
}

// Empty reports whether the set has no patterns.
func (s *Set) Empty() bool { return len(s.byWord) == 0 && len(s.loose) == 0 }

// Scan calls hit with the id and byte offset of every occurrence in a text returned by Fold.
func (s *Set) Scan(folded string, hit func(id, pos int)) {
	for i := range s.loose {
		if pos := strings.Index(folded, s.loose[i].text); pos >= 0 {
			hit(s.loose[i].id, pos)
		}
	}
	if len(s.byWord) == 0 {
		return
	}
	for start, end := nextWord(folded, 0); start >= 0; start, end = nextWord(folded, end) {
		l := s.byWord[folded[start:end]]
		for i := range l {
			p := &l[i]
			at := start - p.off
			if at < 0 || !strings.HasPrefix(folded[at:], p.text) {
				continue
			}
			if rest := folded[at+len(p.text):]; !p.open && startsWord(rest) {
				if r, _ := utf8.DecodeRuneInString(rest); !unspaced(r) {
					continue
				}
			}
			hit(p.id, at)
		}
	}
}

// nextWord returns the bounds of the first word at or after from, or -1.
func nextWord(s string, from int) (start, end int) {
	start = -1
	for i := from; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			if asciiWord[c] {
				if start < 0 {
					start = i
				}
			} else if start >= 0 {
				return start, i
			}
			i++
			continue
		}
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case start >= 0 && (!isWord(r) || unspaced(r)):
			return start, i
		case unspaced(r) && isWord(r):
			return i, i + n
		case start < 0 && isWord(r):
			start = i
		}
		i += n
	}
	return start, len(s)
}
