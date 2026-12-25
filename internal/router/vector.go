package router

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxEmbedUnits bounds every embedded text. A character counts as one unit, or three in the scripts where it is about one
// token, so that the result stays under the 512-token window of small embedding models.
const maxEmbedUnits = 1500

// normalize is the form of a text that is embedded and hashed: lower case, single spaces, bounded.
func normalize(s string) string {
	var b strings.Builder
	b.Grow(min(len(s), maxEmbedUnits))
	units, space := 0, false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == utf8.RuneError {
			space = units > 0
			continue
		}
		cost := 1
		if r >= 0x2E80 {
			cost = 3
		}
		if space {
			cost++
		}
		if units += cost; units > maxEmbedUnits {
			break
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// unit returns v scaled to length 1, or nil when it has no direction: empty, all zeros, NaN or infinite.
func unit(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if !(sum > 0) || math.IsInf(sum, 0) {
		return nil
	}
	n := 1 / math.Sqrt(sum)
	u := make([]float32, len(v))
	for i, x := range v {
		u[i] = float32(float64(x) * n)
	}
	return u
}

// dot of two vectors of the same length. On unit vectors it is the cosine.
func dot(a, b []float32) float64 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+4 <= len(a); i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	for ; i < len(a); i++ {
		s0 += a[i] * b[i]
	}
	return float64(s0 + s1 + s2 + s3)
}
