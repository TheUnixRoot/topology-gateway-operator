package corpus

import (
	"fmt"
	"strings"
)

// Rand is SplitMix64. The corpus must stay the same for every Go release, and the standard generators only promise that for their
// raw output, not for the helpers on top of it.
type Rand struct{ state uint64 }

func (r *Rand) next() uint64 {
	r.state += 0x9E3779B97F4A7C15
	z := r.state
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// intn returns a number in [0, n). The modulo bias is irrelevant for the small ranges used here.
func (r *Rand) intn(n int) int { return int(r.next() % uint64(n)) }

func pick[T any](r *Rand, l []T) T { return l[r.intn(len(l))] }

func (r *Rand) digits(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('0' + r.intn(10))
	}
	return string(b)
}

// Kinds of personal values. They only name the value in reports.
const (
	KindDNI    = "es_dni"
	KindNIE    = "es_nie"
	KindIBAN   = "iban"
	KindCard   = "card"
	KindEmail  = "email"
	KindSecret = "api_key"
)

// Value is one made-up personal value. Its check digits are right, so that a detector cannot tell it from a real one.
type Value struct{ Kind, Text string }

const checkLetters = "TRWAGMYFPDXBNJZSQVHLCKE"

// dni uses the 99 million range, which is not being issued.
func dni(r *Rand) Value {
	n := 99_000_000 + r.intn(1_000_000)
	return Value{KindDNI, fmt.Sprintf("%08d%c", n, checkLetters[n%23])}
}

func nie(r *Rand) Value {
	p, n := r.intn(3), 9_000_000+r.intn(1_000_000)
	return Value{KindNIE, fmt.Sprintf("%c%07d%c", "XYZ"[p], n, checkLetters[(p*10_000_000+n)%23])}
}

// iban makes an account of the bank 9999, which does not exist, with valid control digits at both levels.
func iban(r *Rand, grouped bool) Value {
	bank, account := "9999"+r.digits(4), r.digits(10)
	control := func(s string) int {
		weights, sum := [10]int{1, 2, 4, 8, 5, 10, 9, 7, 3, 6}, 0
		for i := range s {
			sum += int(s[i]-'0') * weights[i]
		}
		c := 11 - sum%11
		if c >= 10 {
			c = 11 - c // 10 -> 1, 11 -> 0
		}
		return c
	}
	bban := fmt.Sprintf("%s%d%d%s", bank, control("00"+bank), control(account), account)
	rem := 0
	for _, c := range []byte(bban + "142800") { // "ES00" moved to the end
		rem = (rem*10 + int(c-'0')) % 97
	}
	s := fmt.Sprintf("ES%02d%s", 98-rem, bban)
	if grouped {
		var parts []string
		for i := 0; i < len(s); i += 4 {
			parts = append(parts, s[i:i+4])
		}
		s = strings.Join(parts, " ")
	}
	return Value{KindIBAN, s}
}

// card uses the 4000 00 prefix that payment providers reserve for tests.
func card(r *Rand) Value {
	s := "400000" + r.digits(9)
	sum := 0
	for i := range s {
		d := int(s[i] - '0')
		if i%2 == 0 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return Value{KindCard, fmt.Sprintf("%s%d", s, (10-sum%10)%10)}
}

var (
	firstNames = []string{"ana", "luis", "marta", "javier", "elena", "pablo", "irene", "sergio", "nuria", "diego"}
	lastNames  = []string{"perez", "garcia", "soler", "ibarra", "vidal", "navarro", "campos", "rey", "molina", "prats"}
)

func email(r *Rand) Value {
	return Value{KindEmail, fmt.Sprintf("%s.%s%s@example.com", pick(r, firstNames), pick(r, lastNames), r.digits(4))}
}

// secret has the shape of an API key. It only exists at run time: scanners of source code would report a literal one.
func secret(r *Rand) Value {
	const alphabet = "abcdefghijkmnopqrstuvwxyz0123456789"
	b := make([]byte, 28)
	for i := range b {
		b[i] = alphabet[r.intn(len(alphabet))]
	}
	return Value{KindSecret, "sk-bench-7" + string(b)}
}
