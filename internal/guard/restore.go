package guard

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Passwords and private keys can hold quotes, backslashes and line breaks, which every place writes in its own way. So the redactor
// remembers how such a value was written where it was seen, and what it is, and writes it as the place needs it that it goes back to.

// Place is where a value goes back to.
type Place uint8

const (
	Text     Place = iota // an answer
	Document              // the arguments of a tool, a JSON document
	Argument              // one decoded argument of a tool, or its whole input when that is not JSON
)

// origin is how a value was seen.
type origin struct {
	depth   int    // of strings in JSON documents, one inside the other
	quoted  bool   // right behind a quote, inside the innermost of them
	shell   bool   // that of a variable or an option of a shell, "NAME="
	written string // there, without the escapes of the documents
	value   string // the value itself
}

// manyForms tells whether v can be written in more than one way.
func manyForms(v string) bool { return strings.ContainsAny(v, "\\\"\n") }

// newOrigin describes the match v, which stands where t is.
func newOrigin(v string, t *text) origin {
	depth, in := t.where()
	o := origin{depth: depth, written: v}
	for range depth {
		next, ok := unescape(o.written)
		if !ok {
			break
		}
		o.written = next
	}
	o.value = o.written
	if n := in.quote(); n >= 0 {
		o.quoted = true
		if _, o.shell = in.literal(); o.shell {
			o.value = strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(o.value)
		}
		for ; !o.shell; n = (n - 1) / 2 { // \" is inside one more string than ", and \\\" inside two
			next, ok := unescape(o.value)
			if !ok {
				break
			}
			if o.value = next; n <= 0 {
				break
			}
		}
	}
	if strings.HasPrefix(o.value, "-----BEGIN") {
		o.value = plainKey(o.value)
	}
	return o
}

func unescape(s string) (string, bool) {
	var t string
	err := json.Unmarshal([]byte(`"`+s+`"`), &t)
	return t, err == nil
}

func escape(s string) string {
	q := oai.Encode(s)
	return string(q[1 : len(q)-1])
}

// put returns what to write for a marker at t.
func (r *Redactor) put(marker string, t *text, to Place) (out string) {
	v := r.Map[marker]
	if to == Document { // the arguments were taken apart when they were redacted, so what counts is the place in one of them
		defer func() { out = escape(out) }()
	}
	o, ok := r.origins[marker]
	if !ok {
		return v
	}
	depth, in := t.where()
	if to == Document {
		depth = max(depth-1, 0)
	}
	quoted := in.quote() >= 0
	code, shell := in.literal()
	alike := o.quoted && quoted && o.shell == shell // \u0026 is nothing for a shell
	if depth == o.depth && (alike || quoted == o.quoted && (to == Text || o.value == o.written)) {
		return v
	}
	v = o.value
	switch {
	case code && alike:
		v = o.written
	case code && shell:
		v = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v)
	case code:
		v = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
	case in.blank && len(in.indent) > 0: // a block of YAML
		v = strings.ReplaceAll(v, "\n", "\n"+string(in.indent))
	}
	for range depth {
		v = escape(v)
	}
	return v
}

// text follows a text and tells whether it is inside a string of a JSON document. A document starts with a line, and can be
// a part of the text. The content of a string is a text again.
type text struct {
	doc, str, esc, whole bool   // whole is a text that is one string
	begun                bool   // there was something before
	open                 int    // brackets
	hex, code            int    // of \uXXXX
	sub                  *text  // the content of the open string
	level                int    // how many texts this one is inside of
	tail                 []byte // the last bytes
	indent               []byte // the blanks at the start of the line
	blank                bool   // so far, the line has nothing else
}

const (
	maxTail   = 16
	maxLevels = 2 * maxEscapes
)

func newText() *text { return &text{blank: true} }

// where returns the innermost text that is open, and how many strings it is inside of.
func (t *text) where() (depth int, in *text) {
	for t.str && t.sub != nil {
		depth, t = depth+1, t.sub
	}
	return depth, t
}

// quote returns how many backslashes stand in front of the quote at the end of t, -1 when there is no quote.
func (t *text) quote() int {
	head, ok := strings.CutSuffix(string(t.tail), `"`)
	if !ok {
		return -1
	}
	return len(head) - len(strings.TrimRight(head, `\`))
}

// literal tells whether t ends with the quote of a string in code, or in a command of a shell: `password = "`, `PGPASSWORD="`.
func (t *text) literal() (code, shell bool) {
	head, ok := strings.CutSuffix(string(t.tail), `"`)
	if head = strings.TrimRight(head, `\`); !ok || head == "" {
		return false, false
	}
	shell = len(head) > 1 && head[len(head)-1] == '=' && isTok(head[len(head)-2])
	head = strings.TrimRight(head, " ")
	return head != "" && strings.IndexByte(":=([{,+", head[len(head)-1]) >= 0, shell
}

func (t *text) read(s string) {
	for i := range len(s) {
		t.feed(s[i])
	}
}

func (t *text) feed(c byte) {
	first := t.blank
	switch {
	case c == '\n':
		t.blank, t.indent = true, t.indent[:0]
	case t.blank && (c == ' ' || c == '\t') && len(t.indent) < maxGap:
		t.indent = append(t.indent, c)
	default:
		t.blank = false
	}
	if len(t.tail) == maxTail {
		copy(t.tail, t.tail[1:])
		t.tail = t.tail[:maxTail-1]
	}
	t.tail = append(t.tail, c)
	switch {
	case !t.doc:
		if first && (c == '{' || c == '[') {
			t.doc, t.open = true, 1
		} else if !t.begun && c == '"' {
			t.doc, t.whole = true, true
			t.enter()
		}
	case !t.str:
		switch c {
		case '"':
			t.enter()
		case '{', '[':
			t.open++
		case '}', ']':
			t.open--
			t.doc = t.open > 0
		}
	case t.hex > 0:
		n, _ := hex(string(c), 0, 1)
		t.code = t.code<<4 | int(n)
		if t.hex--; t.hex == 0 {
			t.into(byte(min(t.code, 0x80)))
		}
	case t.esc:
		t.esc = false
		if c == 'u' {
			t.hex, t.code = 4, 0
		} else if i := strings.IndexByte("nrtbf", c); i >= 0 {
			t.into("\n\r\t\b\f"[i])
		} else {
			t.into(c)
		}
	case c == '\\':
		t.esc = true
	case c == '"':
		t.str = false
		t.doc = !t.whole
		t.whole = false
	case c == '\n': // not JSON
		t.doc, t.str, t.whole = false, false, false
	default:
		t.into(c)
	}
	t.begun = t.begun || c > ' '
}

func (t *text) enter() {
	t.str = true
	if t.sub = nil; t.level < maxLevels {
		t.sub = &text{blank: true, level: t.level + 1}
	}
}

func (t *text) into(c byte) {
	if t.whole && t.sub != nil && !t.sub.begun && c > ' ' && c != '{' && c != '[' && c != '"' {
		t.doc, t.str, t.whole = false, false, false // `"Hello", they said`
		return
	}
	if t.sub != nil {
		t.sub.feed(c)
	}
}

// restorer puts the values back into one text, which can arrive in pieces.
type restorer struct {
	r  *Redactor
	to Place
	t  *text // nil when no value needs it
}

func (r *Redactor) restorer(to Place) *restorer {
	x := &restorer{r: r, to: to}
	if r != nil && len(r.origins) > 0 {
		x.t = newText()
	}
	return x
}

func (x *restorer) expand(s string) string {
	if x.r == nil || len(x.r.Map) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	eachMarker(s, func(from, to int) {
		if _, ok := x.r.Map[s[from:to]]; !ok {
			return
		}
		b.WriteString(s[last:from])
		if x.t != nil {
			x.t.read(s[last:from])
		}
		v := x.r.put(s[from:to], x.t, x.to)
		b.WriteString(v)
		if last = to; x.t != nil {
			x.t.read(v)
		}
	})
	if x.t != nil {
		x.t.read(s[last:])
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// plainKey returns a private key without what a tool wrote in front of its lines.
func plainKey(v string) string {
	if strings.Contains(v, "%0A") || strings.Contains(v, "%0a") {
		if t, err := url.PathUnescape(v); err == nil {
			v = t
		}
	}
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' {
			b.WriteByte(v[i])
			continue
		}
		for i+1 < len(v) && v[i] == '\\' {
			i++
		}
		switch v[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
		case '\n': // the end of a line in a shell
			b.WriteByte('\n')
		default:
			b.WriteByte(v[i])
		}
	}
	lines := strings.Split(b.String(), "\n")
	for i := 1; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], " \t\r")
		if n := strings.LastIndexAny(l, quotes); n >= 0 && len(l)-n < 5 { // `" +`
			l = l[:n]
		}
		start := -1
		for _, w := range []string{"-----END", "Proc-Type:", "DEK-Info:"} {
			start = max(start, strings.Index(l, w))
		}
		if start < 0 {
			for start = len(l); start > 0 && charsOf[l[start-1]]&(letters|base64s) != 0; start-- {
			}
		}
		lines[i] = l[start:]
	}
	return strings.Join(lines, "\n")
}
