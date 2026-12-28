package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// JSON with comments and final commas, as the agents read it. The edits only touch the bytes of the value they set, so comments,
// order and formatting of the user stay. What this parser does not understand is refused.

type jsonNode struct {
	start, end int // of the value; end is exclusive
	object     bool
	members    []jsonMember
	comma      bool // after the last member
	content    int  // end of the last thing before the closing brace, comments included
}

type jsonMember struct {
	key   string
	start int // of the key
	value *jsonNode
}

type jsonParser struct {
	src      []byte
	pos      int
	lastGone int // end of the last comment that skip passed, 0 for none
}

var (
	bom      = []byte("\xef\xbb\xbf")
	errDeep  = errors.New("it is nested too deeply")
	maxDepth = 200
)

func parseJSONC(src []byte) (*jsonNode, error) {
	p := &jsonParser{src: src}
	if bytes.HasPrefix(src, bom) {
		p.pos = len(bom)
	}
	if err := p.skip(); err != nil {
		return nil, err
	}
	n, err := p.value(0)
	if err != nil {
		return nil, err
	}
	if err := p.skip(); err != nil {
		return nil, err
	}
	if p.pos != len(src) {
		return nil, p.unexpected()
	}
	return n, nil
}

func (p *jsonParser) unexpected() error {
	return fmt.Errorf("it is not valid JSON at line %d", 1+bytes.Count(p.src[:min(p.pos, len(p.src))], []byte("\n")))
}

func (p *jsonParser) peek() byte {
	if p.pos < len(p.src) {
		return p.src[p.pos]
	}
	return 0
}

// skip passes white space and comments.
func (p *jsonParser) skip() error {
	p.lastGone = 0
	for p.pos < len(p.src) {
		rest := p.src[p.pos:]
		switch {
		case strings.IndexByte(" \t\r\n", rest[0]) >= 0:
			p.pos++
		case bytes.HasPrefix(rest, []byte("//")):
			n := bytes.IndexByte(rest, '\n')
			if n < 0 {
				n = len(rest)
			}
			p.pos += n
			p.lastGone = p.pos
			if n > 0 && rest[n-1] == '\r' {
				p.lastGone--
			}
		case bytes.HasPrefix(rest, []byte("/*")):
			n := bytes.Index(rest[2:], []byte("*/"))
			if n < 0 {
				return p.unexpected()
			}
			p.pos += n + 4
			p.lastGone = p.pos
		default:
			return nil
		}
	}
	return nil
}

func (p *jsonParser) value(depth int) (*jsonNode, error) {
	if depth > maxDepth {
		return nil, errDeep
	}
	n := &jsonNode{start: p.pos}
	switch p.peek() {
	case '{', '[':
		n.object = p.peek() == '{'
		if err := p.list(n, depth); err != nil {
			return nil, err
		}
	case '"':
		if _, err := p.text(); err != nil {
			return nil, err
		}
	default:
		for p.pos < len(p.src) && strings.IndexByte(" \t\r\n,]}/", p.src[p.pos]) < 0 {
			p.pos++
		}
		if !json.Valid(p.src[n.start:p.pos]) {
			p.pos = n.start
			return nil, p.unexpected()
		}
	}
	n.end = p.pos
	return n, nil
}

func (p *jsonParser) text() (string, error) {
	start := p.pos
	for p.pos++; p.pos < len(p.src); p.pos++ {
		switch p.src[p.pos] {
		case '\\':
			p.pos++
		case '"':
			p.pos++
			var s string
			if json.Unmarshal(p.src[start:p.pos], &s) != nil {
				return "", p.unexpected()
			}
			return s, nil
		}
	}
	return "", p.unexpected()
}

// list reads an object or an array from its opening to its closing bracket.
func (p *jsonParser) list(n *jsonNode, depth int) error {
	closing := byte(']')
	if n.object {
		closing = '}'
	}
	p.pos++
	n.content = p.pos
	for more := true; ; {
		if err := p.skip(); err != nil {
			return err
		}
		if p.lastGone > 0 {
			n.content = p.lastGone
		}
		if p.peek() == closing {
			p.pos++
			return nil
		}
		if !more || (n.comma && p.peek() == ',') {
			return p.unexpected()
		}
		m := jsonMember{start: p.pos}
		var err error
		if n.object {
			if p.peek() != '"' {
				return p.unexpected()
			}
			if m.key, err = p.text(); err != nil {
				return err
			}
			if err := p.skip(); err != nil {
				return err
			}
			if p.peek() != ':' {
				return p.unexpected()
			}
			p.pos++
			if err := p.skip(); err != nil {
				return err
			}
		}
		if m.value, err = p.value(depth + 1); err != nil {
			return err
		}
		if n.object {
			n.members = append(n.members, m)
		}
		n.content = p.pos
		if err := p.skip(); err != nil {
			return err
		}
		if p.lastGone > 0 {
			n.content = p.lastGone
		}
		if more = p.peek() == ','; more {
			p.pos++
			n.content = p.pos
		}
		n.comma = more
	}
}

func (n *jsonNode) find(key string) (*jsonNode, error) {
	var found *jsonNode
	for _, m := range n.members {
		if m.key == key {
			if found != nil {
				return nil, fmt.Errorf("it has the key %q twice", key)
			}
			found = m.value
		}
	}
	return found, nil
}

// document is a file being edited: JSON with comments, or TOML.
type document struct {
	src      []byte
	replaced []string // settings that had another value
	err      error    // the first one; later edits do nothing
}

func (d *document) fail(format string, args ...any) {
	d.err = cmp.Or(d.err, fmt.Errorf(format, args...))
}

// get returns the source of the value at a path, nil when there is none. A document that leaves this open, as with a key that is there
// twice, is not edited: an agent may read it in another way.
func (d *document) get(path ...string) []byte {
	if d.empty() {
		return nil
	}
	n, err := parseJSONC(d.src)
	for _, k := range path {
		if err != nil || n == nil {
			break
		}
		n, err = n.find(k)
	}
	if err != nil {
		d.err = cmp.Or(d.err, err)
		return nil
	}
	if n == nil {
		return nil
	}
	return d.src[n.start:n.end]
}

// text returns the string at a path, "" when there is none.
func (d *document) text(path ...string) string {
	var s string
	if json.Unmarshal(d.get(path...), &s) != nil {
		return ""
	}
	return s
}

// has tells whether there is a value at a path, of any type but not empty.
func (d *document) has(path ...string) bool {
	raw := string(d.get(path...))
	return raw != "" && raw != `""` && raw != "null"
}

func (d *document) empty() bool { return len(bytes.TrimSpace(bytes.TrimPrefix(d.src, bom))) == 0 }

// set puts a scalar at a path and creates the objects on the way.
func (d *document) set(value any, path ...string) {
	if d.err == nil {
		d.err = d.put(value, false, path)
	}
}

// init is set for a value that the user may have chosen already.
func (d *document) init(value any, path ...string) {
	if d.err == nil {
		d.err = d.put(value, true, path)
	}
}

func (d *document) put(value any, keep bool, path []string) error {
	if d.empty() {
		d.src = []byte("{}\n")
	}
	root, err := parseJSONC(d.src)
	if err != nil {
		return err
	}
	n := root
	for i, k := range path {
		if !n.object {
			return fmt.Errorf("%s is not an object", dotted(path[:i]))
		}
		next, err := n.find(k)
		if err != nil {
			return err
		}
		if next == nil {
			return d.insert(root, n, path[i:], value)
		}
		n = next
	}
	if keep {
		return nil
	}
	if n.object || d.src[n.start] == '[' {
		return fmt.Errorf("%s is not a simple value", dotted(path))
	}
	want, err := marshal(value, "", "")
	if err != nil {
		return err
	}
	var old, now any
	if json.Unmarshal(d.src[n.start:n.end], &old) == nil && json.Unmarshal(want, &now) == nil && reflect.DeepEqual(old, now) {
		return nil
	}
	d.replaced = append(d.replaced, dotted(path))
	d.src = slices.Concat(d.src[:n.start], want, d.src[n.end:])
	return nil
}

func dotted(path []string) string {
	if len(path) == 0 {
		return "the document"
	}
	return strings.Join(path, ".")
}

func marshal(v any, prefix, indent string) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent(prefix, indent)
	err := e.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n"), err
}

// insert adds path to the object n, as its last member.
func (d *document) insert(root, n *jsonNode, path []string, value any) error {
	src, nl, unit := d.src, "\n", "  "
	if bytes.Contains(src, []byte("\r\n")) {
		nl = "\r\n"
	}
	if len(root.members) > 0 {
		if in, alone := indentAt(src, root.members[0].start); alone && in != "" {
			unit = in
		}
	}
	outer, _ := indentAt(src, n.start)
	inner := outer + unit
	if len(n.members) > 0 {
		if in, alone := indentAt(src, n.members[0].start); alone {
			inner = in
		}
	}
	for i := len(path) - 1; i > 0; i-- {
		value = map[string]any{path[i]: value}
	}
	key, err := marshal(path[0], "", "")
	if err != nil {
		return err
	}
	val, err := marshal(value, inner, unit)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	from := 0
	if len(n.members) > 0 && !n.comma {
		// The comma goes right behind the value and the member behind the comments, which so keep their place.
		from = n.members[len(n.members)-1].value.end
		out.Write(src[:from])
		out.WriteByte(',')
	}
	out.Write(src[from:n.content])
	out.WriteString(nl + inner)
	out.Write(key)
	out.WriteString(": ")
	out.WriteString(strings.ReplaceAll(string(val), "\n", nl))
	if !bytes.Contains(src[n.content:n.end], []byte("\n")) {
		out.WriteString(nl + outer)
		out.Write(src[n.end-1:])
	} else {
		out.Write(src[n.content:])
	}
	d.src = out.Bytes()
	return nil
}

// indentAt returns the white space at the start of the line of pos, and whether nothing else is before pos.
func indentAt(src []byte, pos int) (string, bool) {
	start := bytes.LastIndexByte(src[:pos], '\n') + 1
	if start == 0 && bytes.HasPrefix(src, bom) {
		start = len(bom)
	}
	end := start
	for end < pos && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[start:end]), end == pos
}
