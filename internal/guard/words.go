package guard

import (
	"math"
	"strings"
)

// A credential named in the text: "DB_PASSWORD=...", "the password is: ...", `"apiKey": "..."`, "Authorization: Bearer ...",
// "postgres://user:...@host".

type credential uint8

const (
	noCredential credential = iota
	aPassword
	aToken  // longer, so that names of variables are not taken for one
	aHeader // Authorization, with a scheme in front
	aUser   // "name:password", as curl takes it
)

type credentialWord struct {
	word string
	kind credential
}

var credentialWords = []credentialWord{
	{"password", aPassword}, {"passwords", aPassword}, {"passwd", aPassword}, {"pwd", aPassword}, {"passphrase", aPassword}, {"passcode", aPassword},
	{"contraseña", aPassword}, {"contrasena", aPassword}, {"密码", aPassword}, {"口令", aPassword},
	{"secret", aToken}, {"token", aToken}, {"credential", aToken}, {"credentials", aToken}, {"bearer", aToken},
	{"密钥", aToken}, {"凭证", aToken}, {"令牌", aToken}, {"gitlab_session", aToken},
	{"authorization", aHeader},
}

// keyWords are what stands before "key" when it is a secret one.
var keyWords = []string{"api", "access", "secret", "private", "signing", "encryption", "account", "shared", "master", "auth"}

// nameEnds are what environments put behind the name of a credential: DB_PASSWORD_PROD.
var nameEnds = map[string]bool{
	"prod": true, "prd": true, "production": true, "staging": true, "stage": true, "stg": true, "dev": true, "test": true, "local": true,
	"base": true, "old": true, "new": true, "root": true, "admin": true, "value": true, "str": true,
}

// credentialName tells what a name or a sentence that ends with s speaks about.
func credentialName(s string) credential {
	kind := nameKind(s)
	if kind != noCredential || s == "" {
		return kind
	}
	if t := strings.TrimRight(s, "0123456789"); len(t) < len(s) && len(s)-len(t) < 4 {
		return nameKind(strings.TrimSuffix(t, "_"))
	}
	if n := strings.LastIndexByte(s[max(0, len(s)-12):], '_'); n >= 0 {
		if n += max(0, len(s)-12); nameEnds[strings.ToLower(s[n+1:])] {
			return nameKind(s[:n])
		}
	}
	return noCredential
}

func nameKind(s string) credential {
	if s == "" {
		return noCredential
	}
	if n := len(s) - len("key"); n > 0 && strings.EqualFold(s[n:], "key") {
		s = s[:n]
		if c := s[n-1]; c == '_' || c == '-' || c == ' ' {
			s = s[:n-1]
		}
		if s == "" {
			return noCredential
		}
		for _, w := range keysOf[lower(s[len(s)-1])] {
			if hasSuffixFold(s, w.word) {
				return w.kind
			}
		}
		return noCredential
	}
	if n := len(s) - len("pass"); n >= 0 && strings.EqualFold(s[n:], "pass") {
		// DB_PASS, --pass and dbPass, but not "bypass" and "first-pass".
		if n == 0 || s[n-1] < 0x80 && !isAlpha(s[n-1]) && (s[n-1] != '-' || n == 1 || s[n-2] == '-') || s[n] == 'P' && s[n+1] == 'a' && isAlpha(s[n-1]) {
			return aPassword
		}
		return noCredential
	}
	for _, w := range wordsOf[lower(s[len(s)-1])] {
		if hasSuffixFold(s, w.word) {
			if hasSuffixFold(s, "PublicKeyToken") { // of a .NET assembly
				return noCredential
			}
			return w.kind
		}
	}
	return noCredential
}

func lower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		c |= 0x20
	}
	return c
}

func hasSuffixFold(s, suffix string) bool {
	return len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix)
}

const (
	quotes = "\"'`"
	nbsp   = "\u00a0"
	wide   = "\u3000" // the blank of Chinese

	maxGap = 64 // bytes between a name and its value, or between the parts of a sentence

	// The full-width colon and the two verbs of Chinese that say what something is.
	colon, is1, is2 = "：", "是", "为"
)

// beforeBlank are the last letters of "password is", "contraseña es", "密码 is", "--token x", "Bearer x" and "-u x", and what can
// stand between a name and a verb.
var beforeBlank [256]bool

// wordsOf holds the words by their last byte, in small letters.
var wordsOf, keysOf [256][]credentialWord

func init() {
	for _, w := range credentialWords {
		last := w.word[len(w.word)-1]
		wordsOf[last] = append(wordsOf[last], w)
	}
	for _, w := range keyWords {
		last := w[len(w)-1]
		keysOf[last] = append(keysOf[last], credentialWord{w, aToken})
	}
	for i := range beforeBlank {
		beforeBlank[i] = i >= 0x80 || strings.IndexByte("dtnyreuaslDTNYREUASL\"'`*]", byte(i)) >= 0
	}
}

// trimBack returns the end of s without up to limit bytes of a set.
func trimBack(s, set string, limit int) string {
	for n := 0; n < limit && s != "" && strings.IndexByte(set, s[len(s)-1]) >= 0; n++ {
		s = s[:len(s)-1]
	}
	return s
}

// typeNames stand between a name and its value in source code: "password: str = ...", "var password string = ...".
var typeNames = map[string]bool{"string": true, "str": true, "text": true, "bytes": true, "secretstr": true, "any": true, "nsstring": true}

// joints join the word for a credential with what it is for: "the password for the database is ...".
var joints = map[string]bool{"for": true, "of": true, "to": true, "on": true, "in": true, "at": true, "del": true, "de": true, "para": true, "en": true}

// named tells which credential the text in front of a separator speaks about: `"password"`, "the password is", "name: DB_PASSWORD,
// value", "contraseña del wifi".
func named(s string) credential {
	const around = " \t*]\\" + quotes
	s = trimBack(s, around, maxGap)
	if kind := credentialName(s); kind != noCredential {
		return kind
	}
	for _, verb := range []string{" is", " es", is1, is2} {
		if hasSuffixFold(s, verb) {
			s = trimBack(s[:len(s)-len(verb)], around, 8)
			if kind := credentialName(s); kind != noCredential {
				return kind
			}
			break
		}
	}
	n := len(s)
	for n > 0 && len(s)-n < 12 && isAlpha(s[n-1]) {
		n--
	}
	if n == 0 || n == len(s) || isAlnum(s[n-1]) {
		return noCredential
	}
	switch last := strings.ToLower(s[n:]); {
	case last == "value":
		return credentialName(trimBack(s[:n], around+",-{\r\n", maxGap))
	case typeNames[last]:
		return credentialName(trimBack(s[:n], " :?*", 4))
	}
	for i, end := len(s), len(s); i > 0 && len(s)-i < maxGap; i-- {
		switch c := s[i-1]; {
		case c == ' ':
			if joints[strings.ToLower(s[i:end])] {
				if kind := credentialName(s[:i-1]); kind != noCredential {
					return kind
				}
			}
			end = i - 1
		case c < 0x80 && charsOf[c]&(word|dot) == 0 && strings.IndexByte(quotes, c) < 0:
			return noCredential
		}
	}
	return noCredential
}

// wrongPassword tells whether the name in front of a separator is that of an error: "INVALID_PASSWORD: 401001".
func wrongPassword(s string) bool {
	s = strings.ToLower(s[max(0, len(s)-40):])
	n := strings.LastIndex(s, "pass")
	if n < 0 {
		return false
	}
	s = strings.TrimRight(s[:n], "_- ")
	for _, w := range []string{"invalid", "incorrect", "wrong", "missing", "bad", "weak", "expired", "empty", "no", "reset", "forgot", "change", "err", "error"} {
		if strings.HasSuffix(s, w) {
			return true
		}
	}
	return false
}

// pseudoClass tells whether the ":" at i is one of CSS: ".input-password:focus{...}".
func pseudoClass(s string, i int) bool {
	j := i
	for j > 0 && i-j < 40 && charsOf[s[j-1]]&word != 0 {
		j--
	}
	if j == 0 || strings.IndexByte(".#]", s[j-1]) < 0 {
		return false
	}
	n := i + 1
	for n < len(s) && isAlpha(s[n]) {
		n++
	}
	switch s[i+1 : n] {
	case "hover", "focus", "active", "before", "after", "not", "is", "first", "last", "nth", "disabled", "enabled", "checked", "visited", "placeholder", "invalid", "valid", "":
		return n == len(s) || charsOf[s[n]]&(letters|dot) == 0
	}
	return false
}

// matchElement finds the value of "<password>...</password>" and `<string name="password">...</string>`, with i at the ">".
func matchElement(s string, i int) (from, end int) {
	j := i
	for j > 0 && i-j < maxLook && s[j-1] != '<' && s[j-1] != '>' && s[j-1] != '\n' {
		j--
	}
	if j == 0 || s[j-1] != '<' || j == i || !isAlpha(s[j]) {
		return 0, 0
	}
	from = i + 1
	n := strings.IndexByte(s[from:min(len(s), from+maxKey)], '<')
	if n < 6 || !strings.HasPrefix(s[from+n:], "</") {
		return 0, 0
	}
	name, attributes, _ := strings.Cut(s[j:i], " ")
	kind := credentialName(name)
	for _, a := range []string{"name=", "key="} {
		if _, v, ok := strings.Cut(attributes, a); ok && len(v) > 1 && kind == noCredential {
			v, _, _ = strings.Cut(v[1:], v[:1])
			kind = credentialName(v)
		}
	}
	if kind == noCredential {
		return 0, 0
	}
	v := strings.TrimSpace(s[from : from+n])
	from += strings.Index(s[from:from+n], v)
	if strings.ContainsAny(v, " \t\r\n{\"") || !isCredential(v[:min(len(v), maxLook)], kind, true, false) {
		return 0, 0
	}
	return from, from + len(v)
}

// wrappers are what source code puts around a literal without changing it.
var wrappers = []string{"[]byte(", "[]rune(", "string(", "String(", "new String(", "SecretStr(", "Buffer.from(", "b", "r", "u", "f", "@", "$", "L"}

// matchNamed finds the value behind the separator at i, when the text in front of it names a credential.
func matchNamed(s string, i int, decoded bool) (from, end int) {
	kind, r := noCredential, s[i:]
	switch c := s[i]; {
	case strings.HasPrefix(r, "://"):
		return matchUserInfo(s, i+3)
	case c == '=' && strings.HasSuffix(s[:i], " --user"):
		return matchCurl(s, i, decoded)
	case c == '>':
		return matchElement(s, i)
	case c == ',': // ["mysql", "--password", "x"]
		start := len(trimBack(s[:i], quotes+"\\", 8))
		stop := start
		for start > 0 && stop-start < 40 && charsOf[s[start-1]]&word != 0 {
			start--
		}
		name := s[start:stop]
		if name == "-u" || name == "--user" {
			return matchCurl(s, i, decoded)
		}
		if stop == i || !strings.HasPrefix(name, "--") {
			return 0, 0
		}
		if kind = credentialName(name); kind == noCredential {
			return 0, 0
		}
		from = i + 1
	case c == ':' && (pseudoClass(s, i) || strings.HasSuffix(s[:i], "PASS") && !strings.HasSuffix(s[:i], "_PASS")): // "--- PASS: TestKeys2"
		return 0, 0
	case c == ':', c == '=':
		from = i + 1
	case strings.HasPrefix(r, colon), strings.HasPrefix(r, is1), strings.HasPrefix(r, is2):
		from = i + len(colon)
	case c != ' ' || i == 0 || !beforeBlank[s[i-1]]:
		return 0, 0
	case len(r) > 4 && (r[1:3] == "is" || r[1:3] == "es") && r[3] <= ' ':
		from = i + 3
	default: // "--password x" and "Bearer x"
		start := i
		for start > 0 && i-start < 40 && charsOf[s[start-1]]&word != 0 {
			start--
		}
		name := s[start:i]
		if name == "-u" || name == "--user" {
			return matchCurl(s, i, decoded)
		}
		if !strings.HasPrefix(name, "--") && !strings.EqualFold(name, "bearer") {
			return 0, 0
		}
		if kind = credentialName(name); kind == noCredential {
			return 0, 0
		}
		from = i + 1
	}
	if kind == noCredential {
		if kind = named(s[:i]); kind == noCredential {
			return 0, 0
		}
	}
	for limit := from + maxGap; from < len(s) && from < limit; { // ": ", ":=", "=> ", "**: " or a new line
		switch r := s[from:]; {
		case strings.IndexByte(" \t\r\n*:=>", s[from]) >= 0:
			from++
			continue
		case strings.HasPrefix(r, colon), strings.HasPrefix(r, wide):
			from += len(colon)
			continue
		case strings.HasPrefix(r, nbsp):
			from += len(nbsp)
			continue
		case s[from] == '|' && from+2 < len(s) && (s[from+1] == '\n' || s[from+1] == '-' && s[from+2] == '\n'): // a block of YAML
			from += 2
			continue
		}
		break
	}
	at := from
	from, q, ok := openQuote(s, from, decoded)
	if !ok || s[i] == ',' && q.c == 0 {
		return 0, 0
	}
	if q.c == 0 {
		q.bare = i > 0 && strings.IndexByte(quotes, s[i-1]) >= 0
		q.line = at == i+1 && variableOfShell(s, i)
	}
	for _, w := range wrappers {
		if q.c == 0 && strings.HasPrefix(s[from:], w) && from+len(w) < len(s) && strings.IndexByte(quotes+`\\`, s[from+len(w)]) >= 0 {
			if n, inner, ok := openQuote(s, from+len(w), decoded); ok && inner.c != 0 {
				if from, q = n, inner; (w == "f" || w == "$") && strings.IndexByte(s[from:q.valueEnd(s, from, min(len(s), from+maxLook))], '{') >= 0 {
					return 0, 0
				}
			}
			break
		}
	}
	scheme := false
	if kind != aPassword {
		if n := schemeEnd(s[from:min(len(s), from+16)]); n > 0 {
			scheme, from = true, from+n
		}
	}
	end = q.valueEnd(s, from, min(len(s), from+maxLook))
	v := s[min(from, end):end]
	trailing := ".,;:)]}"
	if q.line {
		trailing = ";"
	}
	if q.c == 0 {
		v = strings.TrimRight(v, trailing)
	}
	if !isCredential(v, kind, q.c != 0 || q.line, scheme && kind == aHeader) || strings.Trim(v, "0123456789") == "" && wrongPassword(s[max(0, i-maxGap):i]) {
		return 0, 0
	}
	if end == from+maxLook {
		end = q.valueEnd(s, from, len(s))
	}
	if q.c == 0 {
		end = from + len(strings.TrimRight(s[from:end], trailing))
	}
	return from, end
}

// schemeEnd returns the length of "Basic " or another scheme at the start of s, or 0.
func schemeEnd(s string) int {
	scheme, rest, ok := strings.Cut(s, " ")
	if !ok {
		return 0
	}
	switch strings.ToLower(scheme) {
	case "basic", "bearer", "digest", "token", "apikey":
		return len(scheme) + 1 + len(rest) - len(strings.TrimLeft(rest, " "))
	}
	return 0
}

// quoting is how a value is quoted: the character, 0 for none, and the backslashes in front of it, as in a string inside a string.
type quoting struct {
	c     byte
	depth int
	// decoded text has lost the difference between a quote in the value and the one at its end. The text as written has shown it.
	decoded bool
	// Without a quote: bare is the value of a quoted name, and line is a variable of a shell, which goes on until a blank.
	bare, line bool
}

// variableOfShell tells whether the "=" at i sets one, as in "export DB_PASSWORD=...", at the start of a line or of a command.
func variableOfShell(s string, i int) bool {
	j := i
	for j > 0 && i-j < maxGap && (s[j-1] == '_' || isDigit(s[j-1]) || s[j-1] >= 'A' && s[j-1] <= 'Z') {
		j--
	}
	return j < i && (j == 0 || s[j-1] <= ' ' || strings.IndexByte(quotes, s[j-1]) >= 0)
}

// openQuote reads the quote at i. ok is false when it closes a string that began before: "PASSWORD="+value.
func openQuote(s string, i int, decoded bool) (from int, q quoting, ok bool) {
	j := i
	for j < len(s) && s[j] == '\\' && j-i < 16 {
		j++
	}
	if j == len(s) || strings.IndexByte(quotes, s[j]) < 0 {
		return i, quoting{decoded: decoded}, true
	}
	q = quoting{c: s[j], depth: j - i, decoded: decoded}
	if j+1 == len(s) || s[j+1] <= ' ' || strings.IndexByte("+,:;)]}.&>\\", s[j+1]) >= 0 {
		line := s[max(0, i-maxLook):i]
		if strings.Count(line[strings.LastIndexByte(line, '\n')+1:], s[j:j+1])%2 == 1 {
			return 0, q, false
		}
	}
	return j + 1, q, true
}

// closedBy tells whether a quote with n backslashes in front ends the value, or a string around it.
func (q quoting) closedBy(n int) bool {
	for depth := 0; depth <= q.depth; depth = 2*depth + 1 {
		if n%(2*depth+2) == depth {
			return true
		}
	}
	return false
}

// valueEnd returns where the value at from ends, limit at the latest. It never reaches over the end of a JSON string around it.
func (q quoting) valueEnd(s string, from, limit int) int {
	for i := from; i < limit; i++ {
		switch c := s[i]; {
		case c <= ' ':
			return i
		case c == '\\':
			n := 1
			for i+n < len(s) && s[i+n] == '\\' {
				n++
			}
			next := byte(0)
			if i+n < len(s) {
				next = s[i+n]
			}
			switch {
			case next != 0 && next == q.c:
				if q.decoded || q.closedBy(n) {
					return i // without the last backslashes: one level deeper, they would take the quote with them
				}
				i += n // a quote inside the value
			case next == '"', next == 'n', next == 'r', next == 't', q.c == 0 && next != 0 && strings.IndexByte("'`/u", next) >= 0:
				return i // of the text around it
			default:
				i += n - 1
			}
		case c == q.c, strings.IndexByte(quotes, c) >= 0 && (q.c == 0 || c == '"') && closes(s, i+1):
			return i
		case c == '[' && strings.HasPrefix(s[i:], markerPrefix):
			return i
		case q.c != 0 || q.line:
		case q.bare && strings.IndexByte(",]}", c) >= 0:
			return i
		case c >= 0x80 && (nbspAt(s, i) || cjk(c)), c == '|' && (i+1 == len(s) || s[i+1] <= ' '), c == '<' && tag(s[i:]):
			return i
		case c == '=' || c == ':': // of the next pair
			if i > from && credentialName(s[from:i]) != noCredential {
				return i
			}
		case c == ',' || c == ';' || c == '&':
			j := i + 1
			if c != '&' && (j == len(s) || s[j] <= ' ') {
				return i
			}
			for j < len(s) && j-i < 32 && (charsOf[s[j]]&(word|dot) != 0 || s[j] == '"') {
				j++
			}
			// "&b=" is only the next pair when what stands before it is written as in a query.
			if j < len(s) && (s[j] == '=' || s[j] == ':') && (c != '&' || j-i > 1 && isAlpha(s[i+1]) && unreserved(s[from:i])) {
				return i
			}
		}
	}
	return max(from, limit)
}

// unreserved tells whether s has only what a value can have inside a query.
func unreserved(s string) bool {
	for i := range len(s) {
		if charsOf[s[i]]&(word|dot) == 0 && s[i] != '%' && s[i] != '+' && s[i] != '*' && s[i] != '~' {
			return false
		}
	}
	return true
}

// closes tells whether a quote in front of i ends a string: what follows it is not one more letter of a password.
func closes(s string, i int) bool {
	return i >= len(s) || s[i] <= ' ' || s[i] >= 0x80 || strings.IndexByte(",:;)]}.+>/\\"+quotes, s[i]) >= 0
}

// tag tells whether s begins with an HTML tag.
func tag(s string) bool {
	i := 1
	for i < len(s) && i < 16 && (isAlnum(s[i]) || s[i] == '/') {
		i++
	}
	return i > 1 && i < len(s) && (s[i] == '>' || s[i] == ' ')
}

// matchCurl finds the password of "curl -u name:password", with i after the option. Other commands take ids there.
func matchCurl(s string, i int, decoded bool) (from, end int) {
	if !strings.Contains(s[max(0, i-maxLook):i], "curl") {
		return 0, 0
	}
	from = i + 1
	for from < len(s) && from-i < 4 && s[from] == ' ' {
		from++
	}
	from, q, ok := openQuote(s, from, decoded)
	if !ok {
		return 0, 0
	}
	n := strings.IndexByte(s[from:q.valueEnd(s, from, min(len(s), from+maxLook))], ':') + 1
	if n == 0 {
		return 0, 0
	}
	from += n
	end = q.valueEnd(s, from, min(len(s), from+maxLook))
	if v := s[min(from, end):end]; len(v) < 3 || placeholder(v) {
		return 0, 0
	}
	return from, q.valueEnd(s, from, len(s))
}

// matchUserInfo finds the password of a URL, "scheme://name:password@host", with i after the slashes.
func matchUserInfo(s string, i int) (from, end int) {
	for j := i; j < len(s) && j-i <= maxLook; j++ {
		switch c := s[j]; {
		case c == '@':
			end = j
		case c == ':' && from == 0:
			from = j + 1
		case c <= ' ' || c == '/' || c == '\\' || c == '<' || strings.IndexByte(quotes, c) >= 0:
			j = len(s)
		}
	}
	if from == 0 || end-from < 3 || placeholder(s[from:end]) || s[from] == '{' || s[end-1] == ']' || strings.HasPrefix(s[end:], "@sha256:") {
		return 0, 0
	}
	switch strings.ToLower(s[from:end]) {
	case "pass", "password", "passwd", "pwd", "secret", "token":
		return 0, 0
	}
	return from, end
}

// notSecrets are the beginnings of what documents and code write in the place of a secret.
var notSecrets = []string{
	"${", "$(", "{{", "%{", "<%", "<?", "<your", "./", "../", "~/", "process.env", "import.meta", "bun.env", "os.", "env.", "this.", "self.", "config.", "cfg.",
	"settings.", "secrets.", "args.", "opts.", "var.", "local.", "module.", "data.", "data:", "arn:", "file:", "vault:", "ssm:", "aws-ssm:",
	"secretsmanager:", "projects/", "#{", "$$", "@model.", "/^", "^(", "^[", "your_", "your-", "replace_", "insert_", "placeholder", "example_", "todo", "fixme", "xxxx", "***",
}

// placeholder tells whether v is a template, a variable, a reference or a filler.
func placeholder(v string) bool {
	low := strings.ToLower(v[:min(len(v), 16)])
	for _, p := range notSecrets {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	return strings.Contains(v, "://") || variable(v) || v[0] == '<' && strings.Trim(strings.ToLower(v[1:]), "abcdefghijklmnopqrstuvwxyz_-.>") == ""
}

// variable tells whether v is "$name" as a whole.
func variable(v string) bool {
	return len(v) > 1 && v[0] == '$' && !isDigit(v[1]) && !strings.ContainsFunc(v[1:], func(r rune) bool { return r >= 0x80 || !isAlnum(byte(r)) && r != '_' })
}

// isCredential tells whether v can be a secret of this kind, and not a word, a variable, a path or a template.
func isCredential(v string, kind credential, quoted, scheme bool) bool {
	digits, upper, lower, symbols, name := 0, 0, 0, 0, true
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case isDigit(c):
			digits++
		case isAlpha(c) && c < 'a':
			upper++
		case isAlpha(c):
			lower++
		case c == '_' || c == '.':
		default:
			name = false
			last := i == len(v)-1
			if strings.IndexByte("!@#$%^&*+=?~", c) >= 0 && (quoted && (!last || c != '?' && c != '*') || i > 0 && !last) { // "&str" and "string?" are types
				symbols++
			}
		}
	}
	switch mixed := digits > 0 && upper > 0 && lower > 0; {
	case scheme:
		return len(v) >= 8 && (digits > 0 || upper > 0 && lower > 0) && !placeholder(v)
	case kind == aPassword && digits == len(v):
		return len(v) >= 6
	case kind == aPassword && (len(v) < 6 || upper+lower == 0 || digits+symbols == 0),
		kind != aPassword && !(mixed && len(v) >= 10 || len(v) >= 16 && digits > 0 && upper+lower > 0 && (digits > 2 || !strings.ContainsAny(v, "-_./"))): // "my-registry-secret-1"
		return false
	}
	if placeholder(v) || path(v, kind) || !quoted && (call(v) || v[0] == '(' || v[0] == '{' || technicalName(v) || name && identifierOf(v, kind)) {
		return false
	}
	low := strings.ToLower(v)
	if strings.Contains(low, "(?=") || strings.IndexByte(v, '[') >= 0 && (strings.Contains(low, "a-z") || strings.Contains(low, "0-9") || strings.Contains(low, `\d`)) {
		return false // a pattern
	}
	if digits == 0 && strings.Contains(low, "password") && (!quoted || !strings.ContainsAny(v, "!^&+?~")) || !quoted && (expression(v) || hexNumber(v)) {
		return false // "#password", "%database_password%", "isValid?password"
	}
	if kind == aPassword && (rules(v) || digits == 0 && symbols == 1 && v[len(v)-1] == '!' && (hasPrefixFold(v, "passw") || hasPrefixFold(v, "contrase"))) {
		return false
	}
	if kind == aPassword {
		return entropy(v) >= 2.2
	}
	return entropy(v) >= 3
}

// entropy is that of Shannon, in bits per byte.
func entropy(v string) (e float64) {
	var seen [256]int
	for i := range len(v) {
		seen[v[i]]++
	}
	for _, n := range seen {
		if n > 0 {
			p := float64(n) / float64(len(v))
			e -= p * math.Log2(p)
		}
	}
	return e
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// path tells "/home/ana/x1", "/Users/ana/x1", "/c/x1" and `C:\x1` from a password, and from base64 that starts with a slash.
func path(v string, kind credential) bool {
	if len(v) > 2 && isAlpha(v[0]) && v[1] == ':' && (v[2] == '\\' || v[2] == '/') {
		return true
	}
	if v[0] != '/' {
		return false
	}
	i := 1
	for i < len(v) && (isAlpha(v[i]) && (v[i] >= 'a' || i == 1) || kind == aPassword && i > 1 && isDigit(v[i])) {
		i++
	}
	if kind == aPassword && i > 1 && i < len(v) && v[i] == '/' {
		return true
	}
	return i > 2 && (i == len(v) || strings.IndexByte("/.-_0123456789", v[i]) >= 0)
}

// operators join names in source code.
var operators = []string{"?.", "!.", "::", "->", "=>", "&&", "||", "??", "==", "!=", ">="}

func operator(s string) int {
	for _, o := range operators { // with something behind it: base64 ends with "=="
		if strings.HasPrefix(s, o) && len(s) > len(o) && strings.IndexByte("=;,)", s[len(o)]) < 0 {
			return len(o)
		}
	}
	return 0
}

// call tells whether v begins with a call, an index or a literal of source code: "getToken(", "cfg.keys[", "&v1.Secret{",
// "Hash::make($request".
func call(v string) bool {
	v = strings.TrimLeft(v, "&*!")
	i, joined := 0, false
	for i < len(v) {
		if n := operator(v[i:]); n > 0 && i > 0 {
			i, joined = i+n, true
			continue
		}
		if !isAlnum(v[i]) && v[i] != '_' && v[i] != '.' && v[i] != '$' {
			break
		}
		i++
	}
	if v == "" || i == 0 && v[0] != '[' || isDigit(v[0]) || i == len(v) || strings.IndexByte("([{", v[i]) < 0 {
		return false
	}
	if joined || strings.IndexByte(v[:i], '.') > 0 || i+1 < len(v) && strings.IndexByte(quotes, v[i+1]) >= 0 {
		return true
	}
	for ; i < len(v); i++ { // a password may have a bracket, but then other symbols too
		if !isAlnum(v[i]) && strings.IndexByte("_.,:&*()[]{}\"'=$+", v[i]) < 0 {
			return false
		}
	}
	return true
}

// expression tells whether v is names joined by operators: "req.body?.password", "$request->password", "v=>v.length>=8".
func expression(v string) bool {
	joined := false
	for i := 0; i < len(v); {
		n := operator(v[i:])
		joined = joined || n > 0 && i > 0
		if n == 0 && !isAlnum(v[i]) && strings.IndexByte("_.$()[]!?:,+", v[i]) < 0 {
			return false
		}
		i += max(n, 1)
	}
	return joined
}

// hexNumber tells whether v is a small number of source code, such as "0x1234".
func hexNumber(v string) bool {
	return len(v) <= 18 && hasPrefixFold(v, "0x") && strings.Trim(strings.ToLower(v[2:]), "0123456789abcdef") == ""
}

// identifierOf tells whether v, of letters, digits, "_" and ".", names a variable or a type: "user.password2", "RSAPrivateKey2048".
func identifierOf(v string, kind credential) bool {
	if kind == aPassword {
		return strings.Contains(strings.ToLower(v[1:]), "password")
	}
	for _, w := range []string{"PrivateKey", "PublicKey", "Secret", "Token", "Credential", "Bearer"} {
		if strings.Contains(v, w) {
			return true
		}
	}
	return false
}

// technicalName tells whether v is a type, an encoding or an algorithm, such as "Uint8Array", "base64-encoded", "SHA-256" and
// "AES-256-GCM", or a length, such as "8-character".
func technicalName(v string) bool {
	v = strings.ToLower(strings.TrimRight(v, ".,;:)]}"))
	i := 0
	for i < len(v) && isAlpha(v[i]) {
		i++
	}
	j := i
	if j < len(v) && (v[j] == '-' || v[j] == '_') {
		j++
	}
	k := j
	for k < len(v) && isDigit(v[k]) {
		k++
	}
	if i == 0 {
		switch strings.TrimLeft(v[k:], "-") {
		case "char", "chars", "character", "characters", "digit", "digits", "bit", "bits", "byte", "bytes", "word", "words", "caracteres", "dígitos":
			return true
		}
		return false
	}
	if k == j || k-j > 3 {
		return false
	}
	switch v[:i] {
	case "uint", "int", "float", "bytes", "varchar", "nvarchar", "utf", "base", "sha", "md", "ripemd", "argon", "pbkdf", "hs", "rs", "es", "ps":
		switch v[k:] {
		case "", "array", "clampedarray", "-encoded", "-hashed", "-encrypted", "id", "i":
			return true
		}
	case "aes":
		return strings.HasPrefix(v[k:], "-") || k == len(v)
	}
	return false
}

// rules tells whether v is a list of rules for a form: "required|min:8|unique:users", "required,min=8".
func rules(v string) bool {
	known := false
	for part := range strings.FieldsFuncSeq(v, func(r rune) bool { return r == '|' || r == ',' }) {
		if strings.Trim(part, "abcdefghijklmnopqrstuvwxyz0123456789_:=.-") != "" {
			return false
		}
		switch name, _, _ := strings.Cut(strings.Replace(part, "=", ":", 1), ":"); name {
		case "required", "nullable", "string", "min", "max", "confirmed", "sometimes", "omitempty", "alphanum", "len", "regex", "between", "size", "bail", "same":
			known = true
		}
	}
	return known
}
