package guard

import (
	"cmp"
	"slices"
	"strings"
)

// The formats and the idea of reading credentials from the words before them come from PackyMe's privacy-filter and from the rules
// of gitleaks (both MIT, see THIRD_PARTY_NOTICES.md). They are written again for a scanner without regular expressions: one pass,
// where every candidate reads a bounded number of bytes before it is accepted.
//
// This pass only adds. appendPII merges its matches with those of the first pass, and a type that says who somebody is wins.

// chars is a set of bytes that a token may have.
type chars uint8

const (
	hexDigits chars = 1 << iota
	letters         // and digits
	dash            // - and _
	base64s         // + / =
	dot
	at
	word = letters | dash
)

var charsOf [256]chars

// keyFormat is a credential that is known by how it starts.
type keyFormat struct {
	prefix string
	after  chars
	min    int  // bytes after the prefix
	exact  bool // and no more of them
}

var keyFormats = []keyFormat{
	{"A3-", word, 36, false}, // 1Password
	{"A3T", letters, 17, true},
	{"ABIA", letters, 16, true}, // AWS, next to AKIA and ASIA
	{"ABSK", letters | base64s, 109, false},
	{"ACCA", letters, 16, true},
	{"AGE-SECRET-KEY-1", letters, 58, false},
	{"AIza", word, 35, false}, // Google
	{"AKCp", letters, 69, false},
	{"API-", letters, 26, true},
	{"AQVN", word, 35, false},              // Yandex
	{"ATATT3", word | base64s, 186, false}, // Atlassian
	{"CLOJARS_", letters, 60, false},
	{"DNKEY-", word | base64s, 78, false},
	{"EAAA", word, 22, false},
	{"EAAC", letters, 100, false},
	{"EAAM", letters, 100, false},
	{"EZAK", letters, 54, false},
	{"EZTK", letters, 54, false},
	{"FLWPUBK_TEST-", word, 12, false},
	{"FLWSECK_TEST-", word, 12, false},
	{"GR1348941", word, 20, false},
	{"HRKU-AA", word, 58, false},
	{"LS0tLS1CRUdJTiBFQyBQUklWQVRF", letters | base64s, 60, false}, // private keys in PEM, once more in base64: kubeconfig, Secret
	{"LS0tLS1CRUdJTiBPUEVOU1NIIFBSSVZBVEUg", letters | base64s, 60, false},
	{"LS0tLS1CRUdJTiBQUklWQVRF", letters | base64s, 60, false},
	{"LS0tLS1CRUdJTiBSU0EgUFJJVkFURS", letters | base64s, 60, false},
	{"LTAI", letters, 20, false},
	{"NRAK-", letters, 27, false}, // New Relic
	{"NRII-", word, 32, false},
	{"NRJS-", hexDigits, 19, false},
	{"PMAK-", word, 59, false},
	{"SG.", word | dot, 66, false},
	{"SK", hexDigits, 32, true},                          // Twilio
	{"ZXlK", letters | base64s, 60, false},               // a JWT, once more in base64
	{"access-development-", hexDigits | dash, 36, false}, // Plaid
	{"access-production-", hexDigits | dash, 36, false},
	{"access-sandbox-", hexDigits | dash, 36, false},
	{"api_org_", letters, 34, false},
	{atlas, word | base64s, 60, false},
	{"bedrock-api-key-", word | base64s, 28, false},
	{"cmVmd", letters, 59, false},
	{"dapi", hexDigits, 32, false},
	{"doo_v1_", hexDigits, 64, false},
	{"dop_v1_", hexDigits, 64, false},
	{"dor_v1_", hexDigits, 64, false},
	{"dp.pt.", letters, 43, false},
	{"dt0c01.", letters | dot, 89, false},
	{"duffel_live_", word | base64s, 43, false},
	{"duffel_test_", word | base64s, 43, false},
	{"eyJrIjoi", letters | base64s, 70, false}, // Grafana
	{"fio-u-", word | base64s, 64, false},
	{"fm1a_", letters | base64s, 100, false},
	{"fm1r_", letters | base64s, 100, false},
	{"fm2_", letters | base64s, 100, false},
	{"fo1_", word, 43, false},
	{"glagent-", word, 50, false}, // GitLab, down to glsoat
	{"glcbt-", word, 20, false},
	{"gldt-", word, 20, false},
	{"glffct-", word, 20, false},
	{"glft-", word, 20, false},
	{"glimt-", word, 25, false},
	{"gloas-", word, 64, false},
	{"glpat-", word | dot, 20, false},
	{"glptt-", hexDigits, 40, false},
	{"glrt-", word | dot, 20, false},
	{"glsoat-", word, 20, false},
	{"glc_", letters | base64s, 32, false},
	{"glsa_", word, 41, false},
	{"hf_", letters, 34, false},
	{"hooks.slack.com/", letters | base64s, 43, false},
	{"hvb.", word, 138, false},
	{"hvs.", word, 90, false},
	{"ico-", letters, 32, false},
	{"key-", hexDigits, 32, true}, // Mailgun
	{"lin_api_", letters, 40, false},
	{"npm_", letters, 36, false},
	{"ntn_", letters, 46, false},
	{"ops_eyJ", letters | base64s, 250, false},
	{"p8e-", letters, 32, false},
	{airtable, letters | dot, 79, false},
	{"pat.", word | dot, 66, false},
	{"sat.", word | dot, 66, false},
	{"pnu_", letters, 36, false},
	{"pplx-", letters, 48, false},
	{"pscale_oauth_", word | dot | base64s, 32, false},
	{"pscale_pw_", word | dot | base64s, 32, false},
	{"pscale_tkn_", word | dot | base64s, 32, false},
	{"pubkey-", hexDigits, 32, true},
	{"pul-", hexDigits, 40, false},
	{"pypi-AgEIcHlwaS5vcmc", word, 50, false},
	{"rdme_", letters, 70, false},
	{"rk_live_", letters, 10, false}, // Stripe; longer keys that start with sk_ are found by the first pass
	{"rk_prod_", letters, 10, false},
	{"rk_test_", letters, 10, false},
	{"rubygems_", hexDigits, 48, false},
	{"s-s4t2af-", hexDigits, 64, false},
	{"s-s4t2ud-", hexDigits, 64, false},
	{"sgp_", word, 40, false},
	{"sha256~", word, 43, false}, // OpenShift
	{"shippo_live_", hexDigits, 40, false},
	{"shippo_test_", hexDigits, 40, false},
	{"shpat_", hexDigits, 32, false},
	{"shpca_", hexDigits, 32, false},
	{"shppa_", hexDigits, 32, false},
	{"shpss_", hexDigits, 32, false},
	{"sk_live_", letters, 10, false},
	{"sk_prod_", letters, 10, false},
	{"sk_test_", letters, 10, false},
	{"sm_aat_", letters, 16, false},
	{"sm_pat_", letters, 16, false},
	{"sm_sat_", letters, 16, false},
	{"sntryu_", hexDigits, 64, false},
	{"sntrys_eyJ", word | base64s, 60, false},
	{"sq0atp-", word, 22, false},
	{"sqa_", letters, 40, false}, // SonarQube
	{"sqp_", letters, 40, false},
	{"squ_", letters, 40, false},
	{"tfp_", word | dot, 59, false},
	{"tk-us-", word, 48, false},
	{"v1.0-", word, 171, false}, // Cloudflare origin CA
	{"webhook.office.com/webhookb2/", word | base64s | dot | at, 100, false},
	{"xapp-", word, 20, false}, // Slack, down to xoxs
	{"xoxa-", word, 10, false},
	{"xoxb-", word, 10, false},
	{"xoxe-", word, 10, false},
	{"xoxe.", word | dot, 10, false},
	{"xoxo-", word, 10, false},
	{"xoxp-", word, 10, false},
	{"xoxr-", word, 10, false},
	{"xoxs-", word, 10, false},
	{"xkeysib-", word, 81, false},
	{"4b1d", letters, 38, true}, // ClickHouse
}

// atlas is in the middle of a token of HCP Terraform, after 14 letters and a dot.
const atlas = "atlasv1."

// airtable tokens have a dot after 14 letters. Long names of functions, such as "patchNamespaced...", have none.
const airtable = "pat"

// formatsOf holds the formats by their first byte, and pairs their first two. looks tells which bytes the second pass stops at.
var (
	formatsOf [256][]keyFormat
	pairs     [256][256]bool
	looks     [256]bool
)

func init() {
	for i := range charsOf {
		c := byte(i)
		if isAlnum(c) {
			charsOf[i] |= letters
		}
		if isDigit(c) || c|0x20 >= 'a' && c|0x20 <= 'f' {
			charsOf[i] |= hexDigits
		}
		switch c {
		case '-', '_':
			charsOf[i] |= dash
		case '+', '/', '=':
			charsOf[i] |= base64s
		case '.':
			charsOf[i] |= dot
		case '@':
			charsOf[i] |= at
		}
		looks[i] = isDigit(c) || strings.IndexByte("+-~:= ,>", c) >= 0 || c == colon[0] || c == is1[0] || c == is2[0]
	}
	for _, f := range keyFormats {
		formatsOf[f.prefix[0]] = append(formatsOf[f.prefix[0]], f)
		pairs[f.prefix[0]][f.prefix[1]] = true
		looks[f.prefix[0]] = true
	}
}

// maxLook is how many bytes of a candidate decide whether it is a secret. The rest of an accepted one is taken with it.
const maxLook = 256

// appendSecrets writes the credentials of s, and the Chinese numbers, to out. They can overlap, and those already there too. decoded
// tells that s was escaped before.
func appendSecrets(out []Finding, s string, decoded bool) []Finding {
	keys := keyBlocks{decoded: decoded}
	for i := 0; i < len(s); {
		c := s[i]
		if !looks[c] {
			i++
			continue
		}
		typ, from, end := TypeSecret, i, 0
		if i == 0 || !isAlnum(s[i-1]) && s[i-1] != '_' {
			switch {
			case c == '-':
				end = keys.match(s, i)
			case isDigit(c) || c == '+':
				if end = matchChineseID(s, i); end > 0 {
					typ = TypeChineseID
				} else if end = matchChinesePhone(s, i); end > 0 {
					typ = TypeChinesePhone
				} else {
					end = matchBot(s, i)
				}
			}
			if end == 0 {
				from, end = matchFormat(s, i)
			}
		}
		if end == 0 && c == '~' {
			from, end = matchAzure(s, i)
		}
		if end == 0 && !isAlnum(c) {
			from, end = matchNamed(s, i, decoded)
			for j := i + 1; j < from; j++ { // "curl -u key:x"
				if f, e := matchFormat(s, j); e > 0 && !isAlnum(s[j-1]) {
					out = append(out, Finding{TypeSecret, f, e})
					j = e
				}
			}
		}
		if end == 0 {
			i++
			continue
		}
		out = append(out, Finding{typ, from, end})
		i = max(end, i+1)
	}
	return out
}

// matchFormat finds a key of a known format at i. One of them starts before its prefix.
func matchFormat(s string, i int) (from, end int) {
	if i+1 >= len(s) || !pairs[s[i]][s[i+1]] {
		return 0, 0
	}
	for _, f := range formatsOf[s[i]] {
		if !strings.HasPrefix(s[i:], f.prefix) || f.prefix == airtable && (i+17 >= len(s) || s[i+17] != '.') {
			continue
		}
		if end = f.match(s, i); end > 0 {
			from = i
			for f.prefix == atlas && from > 0 && i-from < 15 && charsOf[s[from-1]]&(letters|dot) != 0 {
				from--
			}
			return from, end
		}
	}
	return 0, 0
}

func (f keyFormat) match(s string, i int) int {
	from := i + len(f.prefix)
	end := from
	for end < len(s) && charsOf[s[end]]&f.after != 0 && end-from <= maxLook {
		end++
	}
	if n := end - from; n < f.min || f.exact && n != f.min || !strong(s[from:end]) {
		return 0
	}
	if end-from > maxLook { // no name is that long
		for end < len(s) && charsOf[s[end]]&f.after != 0 {
			end++
		}
	} else if f.after&(letters|dash) == letters && end < len(s) && s[end] == '_' || f.after == hexDigits && end < len(s) && isAlnum(s[end]) {
		return 0 // the beginning of a longer name
	}
	return len(strings.TrimRight(s[:end], "."))
}

// strong tells random letters from words: they have digits, or capitals among small letters.
func strong(s string) bool {
	upper, lower := false, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case isDigit(c):
			return true
		case isAlpha(c):
			upper, lower = upper || c < 'a', lower || c >= 'a'
		}
	}
	return upper && lower
}

// keyBlocks finds private keys in PEM. They span lines, so the next end line is only looked for once.
type keyBlocks struct {
	stop    int // the next end line, and the next begin line
	begin   int
	decoded bool
}

const (
	maxKey  = 64 << 10 // bytes of a private key
	maxHead = 1 << 10  // bytes in front of its first long line
	keyLine = 40       // bytes that make a line long
)

func (k *keyBlocks) match(s string, i int) int {
	const begin, stop = "-----BEGIN", "-----END"
	if !strings.HasPrefix(s[i:], begin) {
		return 0
	}
	from := labelEnd(s, i+len(begin), "PRIVATE KEY")
	if from == 0 {
		return 0
	}
	for _, m := range []struct {
		at    *int
		label string
	}{{&k.stop, stop}, {&k.begin, begin}} {
		if *m.at < from {
			if n := strings.Index(s[from:], m.label); n >= 0 {
				*m.at = from + n
			} else {
				*m.at = len(s)
			}
		}
	}
	first, prefixed := k.firstLine(s, from), false
	if first == 0 {
		first, prefixed = k.linesEnd(s, from, 4), true
	}
	if first == 0 || first > k.stop || first > k.begin {
		return 0 // only the name of the format
	}
	limit := min(len(s), from+maxKey, k.begin)
	last := 0 // the end of the whole block, when it is all there
	if k.stop < limit {
		limit = k.stop
		if last = labelEnd(s, limit+len(stop), "KEY"); last == 0 && len(s)-limit < 40 && !strings.Contains(s[limit+len(stop):], "--") {
			last = limit + len(stop)
		}
	}
	if prefixed && last == 0 {
		for end := first; ; first = end {
			if end = k.linesEnd(s, first, 1); end == 0 || end > limit {
				return first
			}
		}
	}
	// Without an end line the key was cut, and ends with the last of its lines.
	end := first
	for j := first; j < limit; {
		run := keyRun(s, j)
		switch {
		case run-j >= 16 || run > j && (run == len(s) && strong(s[j:run]) || s[run-1] == '='):
			end = run
		case run > j && last == 0 && !lineNumber(s[j:run]):
			return end
		case run == j && s[j] == '"' && stringEnds(s, j, k.decoded):
			return end
		}
		j = max(run, j+1)
	}
	return max(end, last)
}

// linesEnd returns the end of the next key line within some lines, when tools write a file name, a time or a comment in front of
// each. i is at the end of a line before them.
func (k *keyBlocks) linesEnd(s string, i, lines int) int {
	for ; lines >= 0; lines-- {
		stop := i
		for stop < len(s) && stop-i <= maxLook && s[stop] != '\n' && (s[stop] != '\\' || stop+1 == len(s) || s[stop+1] != 'n') && !strings.HasPrefix(s[stop:], "<br") {
			stop++
		}
		if stop-i > maxLook {
			return 0
		}
		end := i + len(strings.TrimRight(s[i:stop], " \t\r\\\"'`,;"))
		from := end
		for from > i && charsOf[s[from-1]]&(letters|base64s) != 0 {
			from--
		}
		for j := i; j < stop; j++ {
			if s[j] == '"' && (j < from || end-from < keyLine) && stringEnds(s, j, k.decoded) {
				return 0
			}
		}
		if end-from >= keyLine && strong(s[from:end]) && (from == i || strings.IndexByte(" \t:-|>\"'`", s[from-1]) >= 0 || s[from-1] >= 0x80) {
			return end
		}
		if stop == len(s) {
			return 0
		}
		i = stop + 1
		if s[stop] == '\\' {
			i++
		} else if s[stop] == '<' {
			n := strings.IndexByte(s[stop:min(len(s), stop+maxLook)], '>')
			if n < 0 {
				return 0
			}
			i = stop + n + 1
		}
	}
	return 0
}

// stringEnds tells whether the quote at i ends a string of JSON, and not one line of a key in source code or in a list. In decoded
// text, a quote of a string can look like the end of it, so a list ends there.
func stringEnds(s string, i int, decoded bool) bool {
	next := func(i int) int {
		for n := i + maxHead; i < len(s) && i < n && (s[i] <= ' ' || s[i] == '\\'); i++ {
		}
		return i
	}
	depth := i - len(strings.TrimRight(s[max(0, i-maxLook):i], "\\")) - max(0, i-maxLook)
	if i = next(i + 1); i == len(s) || strings.IndexByte(":]}", s[i]) >= 0 {
		return true
	}
	if s[i] != ',' {
		return decoded
	}
	// The next string has to be one more line, with the same quotes, and not the name of a field.
	if i = next(i + 1); decoded || i == len(s) || s[i] != '"' {
		return true
	}
	body, _, ok := strings.Cut(s[i+1:min(len(s), i+1+maxLook)], `"`)
	line := strings.TrimRight(body, "\\")
	if !ok || len(body)-len(line) != depth {
		return true
	}
	i += 1 + len(body)
	line = strings.TrimRight(strings.TrimSuffix(strings.TrimSuffix(line, `\n`), `\r`), "\\")
	if keyRun(line, 0) < len(line) && (!strings.HasPrefix(line, "-----END") || strings.Trim(line[5:], "ABCDEFGHIJKLMNOPQRSTUVWXYZ -") != "") {
		return true
	}
	i = next(i + 1)
	return i == len(s) || s[i] != ',' && s[i] != ']'
}

func keyRun(s string, i int) int {
	for i < len(s) && charsOf[s[i]]&(letters|base64s) != 0 {
		i++
	}
	return i
}

func lineNumber(s string) bool { return len(s) <= 6 && strings.Trim(s, "0123456789") == "" }

// firstLine returns the end of the first line of a key after its label at i, or 0 when something else follows. There can be line
// breaks, also escaped ones, "Name: value" lines, and what tools and languages write around lines.
func (k *keyBlocks) firstLine(s string, i int) int {
	for j := i; j < len(s) && j-i < maxHead; {
		run := keyRun(s, j)
		switch {
		case s[j] == '\\' && j+1 < len(s) && strings.IndexByte("nrt", s[j+1]) >= 0:
			j += 2
		case s[j] == '"' && stringEnds(s, j, k.decoded):
			return 0
		case run == j && (s[j] <= ' ' || s[j] >= 0x80 || strings.IndexByte("\\\"'`|:>#-,", s[j]) >= 0):
			j++
		case run == j:
			return 0
		case run-j >= keyLine:
			if !strong(s[j:run]) {
				return 0
			}
			return run
		case lineNumber(s[j:run]) || strings.Trim(s[j:run], "+") == "":
			j = run
		default:
			for run < len(s) && charsOf[s[run]]&word != 0 {
				run++
			}
			if !strings.HasPrefix(s[run:], ": ") {
				return 0
			}
			for j = run; j < len(s) && j-i < maxHead && s[j] != '\n' && !strings.HasPrefix(s[j:], `\n`) && !strings.HasPrefix(s[j:], `\r`); j++ {
			}
		}
	}
	return 0
}

// labelEnd returns the end of a line such as " RSA PRIVATE KEY-----" at i, or 0 when it does not have that label.
func labelEnd(s string, i int, label string) int {
	head := s[i:min(len(s), i+100)]
	n := strings.Index(head, label)
	if n < 0 || strings.Contains(head[:n], "--") {
		return 0
	}
	rest := strings.TrimPrefix(head[n+len(label):], " BLOCK")
	return i + len(head) - len(strings.TrimPrefix(rest, "-----"))
}

// matchBot finds the token of a Telegram bot: its number, a colon, an "A" and 34 more.
func matchBot(s string, i int) int {
	j := i
	for j < len(s) && j-i <= 16 && isDigit(s[j]) {
		j++
	}
	if j-i < 5 || j+36 > len(s) || s[j] != ':' || s[j+1] != 'A' {
		return 0
	}
	end := j + 1
	for end < len(s) && end-j <= 36 && charsOf[s[end]]&word != 0 {
		end++
	}
	if end-j != 36 || !strong(s[j+1:end]) {
		return 0
	}
	return end
}

// matchAzure finds the client secret of Entra ID around the "~" at i: three characters, a digit, "Q~" and 31 to 34 more.
func matchAzure(s string, i int) (from, end int) {
	allowed := func(c byte) bool { return charsOf[c]&(word|dot) != 0 || c == '~' }
	if from = i - 5; from < 0 || s[i-1] != 'Q' || !isDigit(s[i-2]) || from > 0 && allowed(s[from-1]) {
		return 0, 0
	}
	for j := from; j < i; j++ {
		if !allowed(s[j]) {
			return 0, 0
		}
	}
	for end = i + 1; end < len(s) && end-i <= 40 && allowed(s[end]); end++ {
	}
	end = len(strings.TrimRight(s[:end], "."))
	if n := end - i - 1; n < 31 || n > 34 {
		return 0, 0
	}
	return from, end
}

// matchChineseID: 17 digits and a check character (ISO 7064 mod 11-2), with a date of birth inside.
func matchChineseID(s string, i int) int {
	end := i + 18
	if end > len(s) || s[i] == '0' || end < len(s) && (isAlnum(s[end]) || s[end] == '_') {
		return 0
	}
	sum, weight := 0, 1
	for k := 16; k >= 0; k-- {
		if !isDigit(s[i+k]) {
			return 0
		}
		weight = weight * 2 % 11
		sum += int(s[i+k]-'0') * weight
	}
	if s[i+17]&^0x20 != "10X98765432"[sum%11]&^0x20 {
		return 0
	}
	n := func(from, to int) (v int) {
		for _, c := range []byte(s[i+from : i+to]) {
			v = v*10 + int(c-'0')
		}
		return v
	}
	if y, m, d := n(6, 10), n(10, 12), n(12, 14); y < 1900 || y > 2099 || m < 1 || m > 12 || d < 1 || d > 31 {
		return 0
	}
	return end
}

// matchChinesePhone: a mobile number with its country code. Without it, eleven digits can be anything.
func matchChinesePhone(s string, i int) int {
	j := i
	switch {
	case strings.HasPrefix(s[i:], "+86"):
		j += 3
	case strings.HasPrefix(s[i:], "0086"):
		j += 4
	default:
		return 0
	}
	j += sep(s, j)
	var b [40]byte
	end, ok := collect(s, j, 11, true, &b)
	if !ok || b[0] != '1' || b[1] < '3' || !boundary(s, end, true) {
		return 0
	}
	return end
}

// mergeFindings sorts the matches and joins those that overlap. None is lost: a type that says who somebody is wins, then the longest.
func mergeFindings(all []Finding) []Finding {
	slices.SortStableFunc(all, func(a, b Finding) int { return cmp.Compare(a.Start, b.Start) })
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
