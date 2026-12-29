package guard

import "strings"

// PII types.
const (
	TypeDNI    = "ES_DNI_NIE"
	TypeIBAN   = "IBAN"
	TypeCard   = "CREDIT_CARD"
	TypeEmail  = "EMAIL"
	TypePhone  = "PHONE_ES_EU"
	TypeIPv4   = "IPV4"
	TypeSecret = "SECRET_KEY"

	TypeChineseID    = "CN_RESIDENT_ID"
	TypeChinesePhone = "PHONE_CN"
)

// Finding locates one PII match by byte offsets. It never carries the matched value.
type Finding struct {
	Type       string
	Start, End int
}

// The detector is a single forward scan with bounded look-ahead, not a set of regular expressions: every candidate is
// checked against its checksum (mod-23, mod-97, Luhn) and the cost is linear in the length of the text.

const dniLetters = "TRWAGMYFPDXBNJZSQVHLCKE"

// ibanLen: total IBAN length per country (SEPA area).
var ibanLen = map[string]int{
	"AD": 24, "AT": 20, "BE": 16, "BG": 22, "CH": 21, "CY": 28, "CZ": 24, "DE": 22, "DK": 18, "EE": 20, "ES": 24, "FI": 18, "FR": 27,
	"GB": 22, "GI": 23, "GR": 27, "HR": 21, "HU": 28, "IE": 22, "IS": 26, "IT": 27, "LI": 21, "LT": 20, "LU": 20, "LV": 21, "MC": 27,
	"MT": 31, "NL": 18, "NO": 15, "PL": 28, "PT": 25, "RO": 24, "SE": 24, "SI": 19, "SK": 24, "SM": 27, "VA": 22,
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isAlpha(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func isAlnum(c byte) bool { return isDigit(c) || isAlpha(c) }

// cjk tells whether c is the first byte of a Chinese, Japanese or Korean character, or of their full-width punctuation. These
// languages write no blanks: a number starts right after a word.
func cjk(c byte) bool { return c >= 0xE3 && c <= 0xED || c == 0xEF }

// isWord also counts any non-ASCII byte except NBSP as part of a word, so "ñ" is not a boundary. With asian, CJK is one.
func isWord(s string, i int, asian bool) bool {
	c := s[i]
	if asian && c >= 0x80 && (cjk(c) || i > 0 && cjk(s[i-1]) || i > 1 && cjk(s[i-2])) {
		return false
	}
	return isAlnum(c) || c == '_' || (c >= 0x80 && !nbspAt(s, i) && !(i > 0 && nbspAt(s, i-1)) && !punctAt(s, i))
}

func nbspAt(s string, i int) bool { return s[i] == 0xC2 && i+1 < len(s) && s[i+1] == 0xA0 }

// punctAt recognises the bytes of ¿ ¡ « » º ª · and general punctuation (U+2000–U+206F) as non-word.
func punctAt(s string, i int) bool {
	c := s[i]
	if c == 0xC2 || c == 0xE2 {
		return true
	}
	if i > 0 && s[i-1] == 0xC2 {
		return true
	}
	return (i > 0 && s[i-1] == 0xE2) || (i > 1 && s[i-2] == 0xE2)
}

func sep(s string, i int) int {
	if i >= len(s) {
		return 0
	}
	if s[i] == ' ' || s[i] == '-' || s[i] == '.' {
		return 1
	}
	if nbspAt(s, i) {
		return 2
	}
	return 0
}

func boundary(s string, i int, asian bool) bool { return i >= len(s) || !isWord(s, i, asian) }

// collect reads exactly n alphanumerics from i, allowing one separator between them.
func collect(s string, i, n int, digitsOnly bool, buf *[40]byte) (end int, ok bool) {
	k := 0
	for k < n {
		if k > 0 {
			i += sep(s, i)
		}
		if i >= len(s) || !isAlnum(s[i]) || (digitsOnly && !isDigit(s[i])) {
			return i, false
		}
		c := s[i]
		if isAlpha(c) {
			c &^= 0x20
		}
		buf[k] = c
		k++
		i++
	}
	return i, true
}

func matchDNI(s string, i int, asian bool) int {
	var b [40]byte
	num, j := 0, i
	n := 8
	switch s[i] | 0x20 {
	case 'x', 'y', 'z':
		num = int(s[i]|0x20) - 'x'
		n = 7
		j++
		j += sep(s, j)
	default:
		if !isDigit(s[i]) {
			return 0
		}
	}
	end, ok := collect(s, j, n, true, &b)
	if !ok {
		return 0
	}
	for k := 0; k < n; k++ {
		num = num*10 + int(b[k]-'0')
	}
	end += sep(s, end)
	if end >= len(s) || !isAlpha(s[end]) || !boundary(s, end+1, asian) {
		return 0
	}
	if dniLetters[num%23] != s[end]&^0x20 {
		return 0
	}
	return end + 1
}

func matchIBAN(s string, i int, asian bool) int {
	if i+4 > len(s) || !isAlpha(s[i]) || !isAlpha(s[i+1]) || !isDigit(s[i+2]) || !isDigit(s[i+3]) {
		return 0
	}
	n := ibanLen[string([]byte{s[i] &^ 0x20, s[i+1] &^ 0x20})]
	if n == 0 {
		return 0
	}
	var b [40]byte
	end, ok := collect(s, i, n, false, &b)
	if !ok || !boundary(s, end, asian) {
		return 0
	}
	rem := 0
	for k := 0; k < n; k++ {
		c := b[(k+4)%n]
		if isDigit(c) {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			rem = (rem*100 + int(c-'A') + 10) % 97
		}
	}
	if rem != 1 {
		return 0
	}
	return end
}

func cardLen(a, b, c, d byte) int {
	two := int(a-'0')*10 + int(b-'0')
	four := two*100 + int(c-'0')*10 + int(d-'0')
	switch {
	case a == '4', two >= 51 && two <= 55, four >= 2221 && four <= 2720, four == 6011, two == 65, two == 62:
		return 16
	case two == 34 || two == 37:
		return 15
	case two == 36 || two == 38:
		return 14
	}
	return 0
}

func matchCard(s string, i int, asian bool) int {
	var b [40]byte
	if _, ok := collect(s, i, 4, true, &b); !ok {
		return 0
	}
	n := cardLen(b[0], b[1], b[2], b[3])
	if n == 0 {
		return 0
	}
	end, ok := collect(s, i, n, true, &b)
	if !ok || !boundary(s, end, asian) {
		return 0
	}
	sum := 0
	for k := 0; k < n; k++ {
		d := int(b[n-1-k] - '0')
		if k%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	if sum%10 != 0 {
		return 0
	}
	return end
}

func matchIP(s string, i int, asian bool) int {
	if i > 1 && s[i-1] == '.' && isDigit(s[i-2]) {
		return 0 // tail of a longer dotted number
	}
	j, first := i, 0
	for part := 0; part < 4; part++ {
		v, d := 0, 0
		for j < len(s) && isDigit(s[j]) && d < 4 {
			v = v*10 + int(s[j]-'0')
			j++
			d++
		}
		if d == 0 || d > 3 || v > 255 {
			return 0
		}
		if part == 0 {
			first = v
		}
		if part < 3 {
			if j >= len(s) || s[j] != '.' {
				return 0
			}
			j++
		}
	}
	if !boundary(s, j, asian) || (j+1 < len(s) && s[j] == '.' && isDigit(s[j+1])) || first == 0 || first == 127 || first == 255 {
		return 0
	}
	return j
}

// matchPhone: Spanish numbers (9 digits starting 6-9, optional +34/0034) and other European numbers with an explicit +3x/+4x prefix.
func matchPhone(s string, i int, asian bool) int {
	var b [40]byte
	j := i
	if s[i] == '+' || strings.HasPrefix(s[i:], "00") {
		if s[i] == '+' {
			j++
		} else {
			j += 2
		}
		if j+2 > len(s) || (s[j] != '3' && s[j] != '4') || !isDigit(s[j+1]) {
			return 0
		}
		es := s[j] == '3' && s[j+1] == '4'
		j += 2
		j += sep(s, j)
		if !es {
			// 7 to 12 further digits, with up to two separators or parentheses between them.
			n, gap, last := 0, 0, j
			for j < len(s) && n < 12 {
				if isDigit(s[j]) {
					n++
					j++
					gap, last = 0, j
					continue
				}
				w := sep(s, j)
				if s[j] == '(' || s[j] == ')' {
					w = 1
				}
				if gap++; w == 0 || gap > 2 {
					break
				}
				j += w
			}
			if n < 7 || !boundary(s, last, asian) {
				return 0
			}
			return last
		}
	}
	if j >= len(s) || s[j] < '6' || s[j] > '9' {
		return 0
	}
	end, ok := collect(s, j, 9, true, &b)
	if !ok || !boundary(s, end, asian) {
		return 0
	}
	return end
}

func isTok(c byte) bool { return isAlnum(c) || c == '-' || c == '_' }

func runLen(s string, i int) int {
	j := i
	for j < len(s) && isTok(s[j]) {
		j++
	}
	return j - i
}

func matchSecret(s string, i int) int {
	r := s[i:]
	hasDigit := func(t string) bool { return strings.ContainsAny(t, "0123456789") }
	switch {
	case strings.HasPrefix(r, "sk-"), strings.HasPrefix(r, "sk_"):
		if n := runLen(s, i); n >= 23 && hasDigit(s[i:i+n]) {
			return i + n
		}
	case strings.HasPrefix(r, "ghp_"), strings.HasPrefix(r, "gho_"), strings.HasPrefix(r, "ghu_"), strings.HasPrefix(r, "ghs_"), strings.HasPrefix(r, "ghr_"), strings.HasPrefix(r, "github_pat_"):
		if n := runLen(s, i); n >= 36 {
			return i + n
		}
	case strings.HasPrefix(r, "AKIA"), strings.HasPrefix(r, "ASIA"):
		if runLen(s[:min(len(s), i+21)], i) == 20 { // bounded: this prefix can start many times inside one run
			return i + 20
		}
	case strings.HasPrefix(r, "eyJ"):
		j := i
		for part := 0; part < 3; part++ {
			n := runLen(s, j)
			if n < 8 {
				return 0
			}
			j += n
			if part < 2 {
				if j >= len(s) || s[j] != '.' {
					return 0
				}
				j++
			}
		}
		return j
	}
	return 0
}

func isLocal(c byte) bool {
	return isAlnum(c) || c == '.' || c == '_' || c == '%' || c == '+' || c == '-'
}

// matchEmail expands both sides of the '@' at i; floor is the end of the previous address.
func matchEmail(s string, i, floor int) (int, int) {
	a := i
	for a > floor && i-a < 64 && isLocal(s[a-1]) {
		a--
	}
	for a < i && !isAlnum(s[a]) {
		a++
	}
	if a == i {
		return 0, 0
	}
	// The address ends at the last "." followed by two or more letters: "ana@example.com-1" and "ana@example.com." count.
	end, dot := 0, -1
	for j := i + 1; j < len(s) && j-i <= 253; j++ {
		switch c := s[j]; {
		case c == '.':
			if s[j-1] == '.' || s[j-1] == '@' {
				j = len(s)
				break
			}
			dot = j
		case isAlpha(c):
			if dot > 0 && j-dot >= 2 {
				end = j + 1
			}
		case isDigit(c) || c == '-':
			dot = -1 // not a TLD label
		default:
			j = len(s)
		}
	}
	return a, end
}

// DetectPII returns the non-overlapping PII matches of s, in order.
func DetectPII(s string) []Finding { return appendPII(nil, s, false) }

// appendPII writes the matches of s to out, which must be empty.
func appendPII(out []Finding, s string, decoded bool) []Finding {
	out = appendPersonal(out, s, false)
	n := len(out)
	for i := range len(s) {
		if cjk(s[i]) {
			out = append(out, appendPersonal(nil, s, true)...)
			break
		}
	}
	if out = appendSecrets(out, s, decoded); len(out) > n {
		out = mergeFindings(out)
	}
	return out
}

// appendPersonal is the first pass: numbers with a checksum, addresses, phones, and the keys that most people use. asian is for
// languages without blanks.
func appendPersonal(out []Finding, s string, asian bool) []Finding {
	floor, secretFloor := 0, 0
	for i := 0; i < len(s); {
		c := s[i]
		if c == '@' {
			if a, e := matchEmail(s, i, floor); e > 0 {
				// "612345678@example.com" was first taken as a phone: the address wins, and covers all of what it replaces.
				for len(out) > 0 && out[len(out)-1].End > a {
					a = min(a, out[len(out)-1].Start)
					out = out[:len(out)-1]
				}
				out = append(out, Finding{TypeEmail, a, e})
				i, floor = e, e
				continue
			}
			i++
			continue
		}
		if !(isAlnum(c) || c == '+') || (i > 0 && isWord(s, i-1, asian)) {
			i++
			continue
		}
		typ, end := "", 0
		if isAlpha(c) {
			if i >= secretFloor && (c == 's' || c == 'g' || c == 'A' || c == 'e') {
				if end = matchSecret(s, i); end > 0 {
					typ = TypeSecret
				} else if c != 'A' {
					secretFloor = i + runLen(s, i) // never rescan the same run
				}
			}
			if end == 0 {
				if end = matchIBAN(s, i, asian); end > 0 {
					typ = TypeIBAN
				} else if end = matchDNI(s, i, asian); end > 0 {
					typ = TypeDNI
				}
			}
		} else if c == '+' {
			if end = matchPhone(s, i, asian); end > 0 {
				typ = TypePhone
			}
		} else {
			if end = matchDNI(s, i, asian); end > 0 {
				typ = TypeDNI
			} else if end = matchCard(s, i, asian); end > 0 {
				typ = TypeCard
			} else if end = matchIP(s, i, asian); end > 0 {
				typ = TypeIPv4
			} else if end = matchPhone(s, i, asian); end > 0 {
				typ = TypePhone
			}
		}
		if end > 0 {
			out = append(out, Finding{typ, i, end})
			i = end
			continue
		}
		i++
	}
	return out
}
