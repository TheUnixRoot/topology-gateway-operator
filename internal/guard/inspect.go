package guard

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/unicode"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Inspection is what the guard knows about one request.
type Inspection struct {
	Redacted       map[string]any // deep copy with the PII replaced; the same content as Original when there is nothing to replace
	Original       map[string]any // the decoded body, untouched
	Redactor       *Redactor      // never nil; its Map is empty when nothing was redacted
	PII            map[string]int // findings per type, also when redaction is off
	Art9Score      float64
	Art9Categories []string // sorted
	Art9           bool     // the score reaches the threshold of the policy (threshold 0: any score above 0)
	Uninspectable  bool     // the input is made of token ids that nobody can read
}

// structural keys hold ids and enums. Their value is left alone as long as it looks like one.
var structural = map[string]bool{
	"model": true, "role": true, "type": true, "id": true, "tool_call_id": true, "tool_use_id": true, "item_id": true, "call_id": true, "object": true, "detail": true,
	"tool_choice": true, "encoding_format": true, "reasoning_effort": true, "service_tier": true, "format": true, "mime_type": true, "media_type": true,
}

// systemKeys of a request are written by the application, not by its user.
var systemKeys = map[string]bool{"instructions": true, "system": true, "tools": true, "functions": true, "response_format": true}

var mediaKeys = map[string]bool{"data": true, "b64_json": true, "file_data": true, "image": true}

// opaqueKeys hold what a provider encrypted or signed. It comes back unchanged or the provider refuses it, and its letters are no words.
var opaqueKeys = map[string]bool{"signature": true, "encrypted_content": true}

// numericParams are the numbers of a batch request that are settings, not data.
var numericParams = map[string]bool{
	"seed": true, "n": true, "best_of": true, "max_tokens": true, "max_completion_tokens": true, "max_output_tokens": true, "max_tool_calls": true,
	"temperature": true, "top_p": true, "top_k": true, "min_p": true, "logprobs": true, "top_logprobs": true, "priority": true, "created": true,
	"presence_penalty": true, "frequency_penalty": true, "repetition_penalty": true, "steps": true, "num_inference_steps": true, "guidance_scale": true,
	"width": true, "height": true, "dimensions": true,
}

const (
	minMedia = 256 // shorter base64 is also read as text
	minLine  = 60  // encoders write lines of 64 or 76 characters, longer than any account number
)

// scope of a value inside the body.
type scope struct {
	system bool // written by the application: scored on its own only
	free   bool // user-defined structure: every key, enum and number is data
	batch  bool // inline batch request: numbers are data unless they are known settings
}

// group collects the user texts of one request, to score them together.
type group struct {
	texts    []string
	escaped  bool // some text has escapes
	identity bool
}

// walker copies a JSON body and visits every text of it. It is generic on purpose: a field the guard does not know about must
// not be a way around it.
type walker struct {
	red    *Redactor // nil = inspect only
	sc     *scanner
	dec    decoder
	pii    map[string]int
	groups []group
	tokens bool
	edits  int
}

// Inspect scans the whole body. It does not modify it.
func (e *Engine) Inspect(body map[string]any, ep Endpoint) *Inspection {
	in := &Inspection{Original: body, Redactor: NewRedactor(), PII: map[string]int{}}
	w := &walker{sc: newScanner(e.lx), pii: in.PII, groups: make([]group, 1)}
	if e.policy.PII.Redact {
		w.red = in.Redactor
		if e.policy.PII.Rehydrate {
			reserveAll(w.red, body)
		}
	}
	in.Redacted = w.request(body, ep, ep == EndpointBatches || ep == EndpointBatchTask)
	// A national id in one message and a diagnosis in the next one are still about a person. System texts stay out, or every
	// health application with an e-mail in the chat would be blocked.
	for _, g := range w.groups {
		if len(g.texts) > 1 || g.identity { // the identity may come from a key or a number
			w.sc.scan(g.identity, g.texts...)
			if g.escaped {
				w.sc.start(g.identity)
				for _, t := range g.texts {
					w.sc.add(w.dec.deepest(t))
				}
				w.sc.finish()
			}
		}
	}
	in.Art9Score, in.Art9Categories = e.categories(w.sc.best)
	in.Art9 = in.Art9Score > 0 && in.Art9Score >= e.policy.Art9.Threshold
	in.Uninspectable = w.tokens
	return in
}

func reserveAll(r *Redactor, v any) {
	switch x := v.(type) {
	case string:
		r.reserve(x)
	case []any:
		for _, e := range x {
			reserveAll(r, e)
		}
	case map[string]any:
		for k, e := range x {
			r.reserve(k)
			reserveAll(r, e)
		}
	}
}

// request walks an object that is an API request, where some keys have a meaning.
func (w *walker) request(m map[string]any, ep Endpoint, batch bool) map[string]any {
	_, questions := m["questions"]
	systemOne := ep == EndpointSystemOne || batch && questions
	return w.object(m, scope{batch: batch}, func(k string, v any, c scope) any {
		list, _ := v.([]any)
		switch {
		case k == "metadata", systemOne && (k == "state" || k == "questions"):
			c.free = true
		case batch && k == "body":
			if b, ok := v.(map[string]any); ok {
				return w.request(b, EndpointBatchTask, true)
			}
		case batch && k == "requests" && list != nil:
			out := make([]any, len(list))
			for i, e := range list {
				w.groups = append(w.groups, group{})
				if b, ok := e.(map[string]any); ok {
					out[i] = w.request(b, EndpointBatchTask, true)
				} else {
					out[i] = w.walk(e, "", c)
				}
			}
			w.groups = append(w.groups, group{})
			return out
		case (k == "input" || k == "prompt") && tokenIDs(list):
			w.tokens = true // there may be texts next to them
		case (k == "messages" || k == "input") && list != nil && !systemOne:
			out := make([]any, len(list))
			for i, e := range list {
				o, _ := e.(map[string]any)
				r := oai.Role(o)
				c.system = r == "system" || r == "developer"
				out[i] = w.walk(e, k, c)
			}
			return out
		case systemKeys[k] && !systemOne:
			c.system = true
		}
		return w.walk(v, k, c)
	})
}

// tokenIDs tells whether a list, or a list inside it, contains bare numbers.
func tokenIDs(l []any) bool {
	for _, e := range l {
		if _, ok := number(e); ok {
			return true
		}
		if in, _ := e.([]any); tokenIDs(in) {
			return true
		}
	}
	return false
}

// object copies a map in key order: marker numbers must be the same for the same request, or prefix caches never hit.
func (w *walker) object(m map[string]any, c scope, value func(k string, v any, c scope) any) map[string]any {
	out := make(map[string]any, len(m))
	for _, k := range sortedKeys(m) {
		n := w.key(k, c)
		for n != k {
			_, a := m[n]
			_, b := out[n]
			if !a && !b {
				break
			}
			n += "_"
		}
		out[n] = value(k, m[k], c)
	}
	return out
}

func (w *walker) key(k string, c scope) string {
	if c.free {
		return w.plain(k, c)
	}
	fs, _, _ := w.find(k, c)
	return w.replace(k, fs)
}

func (w *walker) walk(v any, key string, c scope) any {
	switch x := v.(type) {
	case string:
		switch {
		case key == "arguments":
			return w.arguments(x, c)
		case structural[key] && !c.free && identifier(x):
			return x
		}
		return w.text(x, key, c)
	case []any:
		if structural[key] {
			key = ""
		}
		out := make([]any, len(x))
		for i := range x {
			out[i] = w.walk(x[i], key, c)
		}
		return out
	case map[string]any:
		return w.object(x, c, func(k string, v any, c scope) any {
			_, isObject := v.(map[string]any)
			_, isText := v.(string)
			c.free = c.free || k == "arguments" && !isText || k == "input" && isObject // tool arguments sent as JSON
			return w.walk(v, k, c)
		})
	}
	if s, ok := number(v); ok && (c.free || c.batch && !c.system && !numericParams[key]) {
		fs, _, _ := w.find(s, c)
		if r := w.replace(s, fs); r != s {
			return r
		}
	}
	return v
}

// number returns the digits of a JSON number. Fractions are returned empty: coordinates and probabilities are not phones.
func number(v any) (digits string, ok bool) {
	f := 0.0
	switch x := v.(type) {
	case json.Number:
		if _, err := x.Int64(); err == nil || !strings.ContainsAny(x.String(), ".eE") {
			return x.String(), true
		}
		f, _ = x.Float64()
	case float64:
		f = x
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	default:
		return "", false
	}
	if f != math.Trunc(f) || math.Abs(f) > 1e18 {
		return "", true
	}
	return strconv.FormatFloat(f, 'f', -1, 64), true
}

// identifier tells whether the value of a structural key is really an id or an enum.
func identifier(s string) bool {
	if len(s) > 256 {
		return false
	}
	at := false
	for i := 0; i < len(s); i++ {
		if !isAlnum(s[i]) && strings.IndexByte("_.:/@+-", s[i]) < 0 {
			return false
		}
		at = at || s[i] == '@'
	}
	if at {
		for _, f := range DetectPII(s) {
			if f.Type == TypeEmail {
				return false
			}
		}
	}
	return true
}

// arguments of a tool call are JSON inside a string: they are rewritten as JSON so that they stay valid.
func (w *walker) arguments(s string, c scope) string {
	c.free = true
	if looksLikeJSON(s) {
		if v, err := oai.Decode([]byte(s)); err == nil {
			before := w.edits
			out := w.walk(v, "", c)
			// Decoding keeps one of the values of a repeated key. The others were not inspected and must not be forwarded.
			if w.edits != before || countTokens(s) != countNodes(v) {
				return string(oai.Encode(out))
			}
			return s
		}
	}
	return w.plain(s, c)
}

func countTokens(s string) (n int) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	for {
		if _, err := d.Token(); err != nil {
			if err != io.EOF {
				return -1
			}
			return n
		}
		n++
	}
}

func countNodes(v any) int {
	n := 1
	switch x := v.(type) {
	case []any:
		n++
		for _, e := range x {
			n += countNodes(e)
		}
	case map[string]any:
		n++
		for _, e := range x {
			n += 1 + countNodes(e)
		}
	}
	return n
}

func (w *walker) text(s, key string, c scope) string {
	if mime, p, ok := dataURI(s); ok {
		if out, ok := w.payload(s, p, textual(mime), c); ok {
			return out
		}
	} else if mediaKeys[key] || opaqueKeys[key] {
		if out, ok := w.payload(s, s, false, c); ok {
			return out
		}
	}
	return w.plain(s, c)
}

// payload inspects the base64 at the end of s: its content when that is text, whatever its label says. Media is returned as it is.
// ok is false when the letters themselves must be read as text: they are not base64, or they may only look like it because they
// are few or in lines of words.
func (w *walker) payload(s, payload string, isText bool, c scope) (out string, ok bool) {
	p, enc := base64Payload(payload)
	if enc == nil {
		return s, false
	}
	ok = len(p) >= minMedia && evenLines(p)
	head, _ := enc.DecodeString(p[:min(len(p), 1024)]) // an error at the cut does not matter
	wide := utf16Text(string(head))
	if !isText && wide == nil && !printable(string(head)) {
		return s, ok
	}
	var b strings.Builder // it makes no second copy of a large file
	b.Grow(enc.DecodedLen(len(p)))
	_, err := io.Copy(&b, base64.NewDecoder(enc, strings.NewReader(p)))
	t := b.String()
	if wide != nil && err == nil {
		t, err = wide.NewDecoder().String(t)
	}
	if err != nil || !isText && !printable(t) {
		return s, ok
	}
	r := w.plain(t, c)
	if !utf8.ValidString(t) { // Latin-1, as spreadsheets on Windows write CSV files: only the letters outside ASCII differ
		w.latin1(t, c)
	}
	if r == t {
		return s, ok
	}
	if wide != nil {
		r, _ = wide.NewEncoder().String(r) // the decoder left nothing that has no form in UTF-16
	}
	b.Reset()
	b.Grow(len(s) - len(payload) + enc.EncodedLen(len(r)))
	b.WriteString(s[:len(s)-len(payload)])
	e := base64.NewEncoder(enc, &b)
	_, _ = io.WriteString(e, r) // a Builder never fails
	_ = e.Close()
	return b.String(), true
}

// latin1 looks for special categories in a text of one byte per character. plain has found the rest.
func (w *walker) latin1(s string, c scope) {
	var b strings.Builder
	b.Grow(len(s) + len(s)/8)
	for i := range len(s) {
		b.WriteRune(rune(s[i]))
	}
	_, _, id := w.find(s, c)
	w.sc.scan(id, b.String())
	if !c.system {
		g := &w.groups[len(w.groups)-1]
		g.texts = append(g.texts, b.String())
	}
}

// utf16Text returns the encoding of a text whose first bytes look like UTF-16, as Windows tools write it: with a byte order mark,
// or as mostly ASCII characters with a zero byte each. Both directions keep the mark.
func utf16Text(head string) encoding.Encoding {
	le, be := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM), unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM)
	switch {
	case strings.HasPrefix(head, "\xff\xfe"):
		return le
	case strings.HasPrefix(head, "\xfe\xff"):
		return be
	}
	ascii := func(b byte) bool { return b >= ' ' && b < 0x7f || b == '\n' || b == '\r' || b == '\t' }
	var plain [2]int // characters of ASCII text, by the position of their byte
	for i := 0; i+1 < len(head); i += 2 {
		if a, b := head[i], head[i+1]; b == 0 && ascii(a) {
			plain[0]++
		} else if a == 0 && ascii(b) {
			plain[1]++
		}
	}
	switch half := len(head) / 4; {
	case plain[0] > half:
		return le
	case plain[1] > half:
		return be
	}
	return nil
}

func printable(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 && !strings.ContainsRune("\t\n\r\f\v\x1b", r) || r == 0x7f })
}

// dataURI splits a base64 data: URI.
func dataURI(s string) (mime, payload string, ok bool) {
	if len(s) < 5 || !strings.EqualFold(s[:5], "data:") {
		return "", "", false
	}
	i := strings.IndexByte(s[:min(len(s), 512)], ',')
	if i < 0 {
		return "", "", false
	}
	meta := strings.ToLower(s[5:i])
	meta, ok = strings.CutSuffix(meta, ";base64")
	mime, _, _ = strings.Cut(meta, ";")
	return mime, s[i+1:], ok
}

func textual(mime string) bool { return mime == "" || strings.HasPrefix(mime, "text/") }

// base64Payload undoes the escapes of a URL, where "=" is "%3D", and returns the encoding, or nil when p is not base64. p may
// have line breaks, as encoders for files and mail write them and decoders ignore them.
func base64Payload(s string) (p string, enc *base64.Encoding) {
	d := decoder{view: s}
	d.next(nil)
	p = strings.Trim(d.view, "\r\n")
	n, pad, std, url := 0, 0, false, false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\n' || c == '\r' {
			continue
		}
		n++
		switch {
		case c == '=':
			pad++
			continue
		case isAlnum(c):
		case c == '+' || c == '/':
			std = true
		case c == '-' || c == '_':
			url = true
		default:
			return p, nil
		}
		if pad > 0 {
			return p, nil
		}
	}
	if pad > 2 || std && url || (n-pad)%4 == 1 || pad > 0 && n%4 != 0 {
		return p, nil
	}
	switch raw := pad == 0 && n%4 != 0; {
	case url && raw:
		return p, base64.RawURLEncoding
	case url:
		return p, base64.URLEncoding
	case raw:
		return p, base64.RawStdEncoding
	}
	return p, base64.StdEncoding
}

// evenLines tells whether base64 is in one line, or in long lines that all have the same length but the last one. People do not
// write like that, and the letters of an image, read as text, contain short words such as "hiv".
func evenLines(p string) bool {
	width := strings.IndexByte(p, '\n')
	if width < 0 {
		return true
	}
	for ; len(p) > width; p = p[width+1:] {
		if strings.IndexByte(p[:width+1], '\n') != width {
			return false
		}
	}
	return width >= minLine && !strings.Contains(p, "\n")
}

// plain inspects one text and returns it redacted.
func (w *walker) plain(s string, c scope) string {
	if s == "" {
		return s
	}
	text, cuts := withoutMedia(s)
	fs, levels, id := w.find(text, c)
	w.sc.scan(id, text)
	w.dec.view = text
	for range levels {
		w.dec.next(nil)
		w.sc.scan(id, w.dec.view)
	}
	if !c.system {
		g := &w.groups[len(w.groups)-1]
		g.texts, g.escaped = append(g.texts, text), g.escaped || levels > 0
	}
	shift := 0
	for i := range fs { // back to the offsets of s. No match reaches over the comma in front of a cut
		for ; len(cuts) > 0 && cuts[0].at <= fs[i].Start; cuts = cuts[1:] {
			shift += cuts[0].n
		}
		fs[i].Start, fs[i].End = fs[i].Start+shift, fs[i].End+shift
	}
	return w.replace(s, fs)
}

// cut is a piece of a text that was left out: n bytes at this offset of the rest.
type cut struct{ at, n int }

// withoutMedia leaves out the images and other media inside a text, such as a screenshot in the JSON result of a tool or in
// Markdown. Like a value that is only an image, their letters are no words.
func withoutMedia(s string) (string, []cut) {
	const mark = ";base64,"
	var b strings.Builder
	var cuts []cut
	done := 0
	for i := 0; ; {
		k := strings.Index(s[i:], mark)
		if k < 0 {
			break
		}
		from := i + k + len(mark)
		for i = from; i < len(s) && (isAlnum(s[i]) || strings.IndexByte("+/=-_", s[i]) >= 0 || strings.HasPrefix(s[i:], `\/`)); i++ {
		}
		if i-from < minMedia {
			continue
		}
		p, enc := base64Payload(s[from:i])
		if enc == nil {
			continue
		}
		if head, _ := enc.DecodeString(p[:min(len(p), 1024)]); printable(string(head)) {
			continue
		}
		b.WriteString(s[done:from])
		cuts, done = append(cuts, cut{b.Len(), i - from}), i
	}
	if done == 0 {
		return s, nil
	}
	b.WriteString(s[done:])
	return b.String(), cuts
}

// find looks for PII in one text or key, and notes when a user names somebody. A marker counts as the value it stands for.
func (w *walker) find(s string, c scope) (fs []Finding, levels int, identity bool) {
	fs, levels, identity = w.dec.detect(s)
	identity = identity || hasIdentity(fs)
	if identity && !c.system {
		w.groups[len(w.groups)-1].identity = true
	}
	return fs, levels, identity
}

func (w *walker) replace(s string, fs []Finding) string {
	if len(fs) == 0 {
		return s
	}
	for _, f := range fs {
		w.pii[f.Type]++
	}
	if w.red == nil {
		return s
	}
	w.edits++
	return w.red.apply(s, fs)
}
