package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// The part of TOML that is needed to set keys without touching the rest of a file. It reads every construct, to know where it ends,
// and refuses what it does not understand.

type tomlItem struct {
	kind       byte // 't' table, 'a' array of tables, 'k' key
	table      []string
	path       []string // with the table
	start, end int      // whole lines
	value      [2]int
}

type tomlParser struct {
	src []byte
	pos int
}

func (p *tomlParser) unexpected() error {
	return fmt.Errorf("line %d is not TOML that topology can edit", 1+bytes.Count(p.src[:min(p.pos, len(p.src))], []byte("\n")))
}

func (p *tomlParser) at(s string) bool { return bytes.HasPrefix(p.src[p.pos:], []byte(s)) }

func (p *tomlParser) blanks() {
	for p.at(" ") || p.at("\t") {
		p.pos++
	}
}

// endLine passes a comment and the end of the line. Nothing else may be left on it.
func (p *tomlParser) endLine() error {
	p.blanks()
	if p.at("#") {
		for p.pos < len(p.src) && p.src[p.pos] != '\n' {
			p.pos++
		}
	}
	if p.at("\r\n") {
		p.pos++
	}
	if p.at("\n") {
		p.pos++
		return nil
	}
	if p.pos < len(p.src) {
		return p.unexpected()
	}
	return nil
}

func parseTOML(src []byte) ([]tomlItem, error) {
	p := &tomlParser{src: src}
	if bytes.HasPrefix(src, bom) {
		p.pos = len(bom)
	}
	var items []tomlItem
	var table []string
	for p.pos < len(src) {
		it := tomlItem{start: p.pos, table: table}
		p.blanks()
		var err error
		switch {
		case p.at("\n") || p.at("\r\n") || p.at("#") || p.pos == len(src):
			if err := p.endLine(); err != nil {
				return nil, err
			}
			continue
		case p.at("["):
			it.kind = 't'
			closing := "]"
			if p.pos++; p.at("[") {
				it.kind, closing = 'a', "]]"
				p.pos++
			}
			if it.path, err = p.key(); err != nil {
				return nil, err
			}
			if !p.at(closing) {
				return nil, p.unexpected()
			}
			p.pos += len(closing)
			table = it.path
		default:
			it.kind = 'k'
			key, err := p.key()
			if err != nil {
				return nil, err
			}
			if !p.at("=") {
				return nil, p.unexpected()
			}
			p.pos++
			p.blanks()
			it.path = slices.Concat(table, key)
			it.value[0] = p.pos
			if err := p.value(0); err != nil {
				return nil, err
			}
			it.value[1] = p.pos
		}
		if err := p.endLine(); err != nil {
			return nil, err
		}
		it.end = p.pos
		items = append(items, it)
	}
	return items, nil
}

func bareKey(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func (p *tomlParser) key() ([]string, error) {
	var path []string
	for {
		p.blanks()
		start := p.pos
		switch {
		case p.at(`"`), p.at("'"):
			if err := p.line(p.src[p.pos]); err != nil {
				return nil, err
			}
			s, ok := tomlString(p.src[start:p.pos])
			if !ok {
				return nil, p.unexpected()
			}
			path = append(path, s)
		default:
			for p.pos < len(p.src) && bareKey(p.src[p.pos]) {
				p.pos++
			}
			if p.pos == start {
				return nil, p.unexpected()
			}
			path = append(path, string(p.src[start:p.pos]))
		}
		if p.blanks(); !p.at(".") {
			return path, nil
		}
		p.pos++
	}
}

// line passes a string on one line.
func (p *tomlParser) line(quote byte) error {
	for p.pos++; p.pos < len(p.src); p.pos++ {
		switch c := p.src[p.pos]; {
		case c == '\n':
			return p.unexpected()
		case c == '\\' && quote == '"' && p.pos+1 < len(p.src) && p.src[p.pos+1] != '\n':
			p.pos++
		case c == quote:
			p.pos++
			return nil
		}
	}
	return p.unexpected()
}

// tomlString decodes a string on one line.
func tomlString(raw []byte) (string, bool) {
	if len(raw) < 2 || bytes.HasPrefix(raw, []byte(`"""`)) || bytes.HasPrefix(raw, []byte("'''")) {
		return "", false
	}
	if raw[0] == '\'' {
		return string(raw[1 : len(raw)-1]), true
	}
	var s string
	return s, raw[0] == '"' && json.Unmarshal(raw, &s) == nil
}

func (p *tomlParser) value(depth int) error {
	if depth > maxDepth {
		return errDeep
	}
	switch {
	case p.at(`"""`), p.at("'''"):
		quote := string(p.src[p.pos : p.pos+3])
		for p.pos += 3; p.pos < len(p.src); p.pos++ {
			if quote == `"""` && p.src[p.pos] == '\\' {
				p.pos++
			} else if p.at(quote) {
				p.pos += 3
				for i := 0; i < 2 && p.at(quote[:1]); i++ { // up to two quotes may touch the end
					p.pos++
				}
				return nil
			}
		}
		return p.unexpected()
	case p.at(`"`), p.at("'"):
		return p.line(p.src[p.pos])
	case p.at("["), p.at("{"):
		table, closing := p.at("{"), "]"
		if table {
			closing = "}"
		}
		p.pos++
		for {
			if p.space(); p.at(closing) {
				p.pos++
				return nil
			}
			if table {
				if _, err := p.key(); err != nil {
					return err
				}
				if !p.at("=") {
					return p.unexpected()
				}
				p.pos++
				p.blanks()
			}
			if err := p.value(depth + 1); err != nil {
				return err
			}
			if p.space(); p.at(",") {
				p.pos++
			} else if !p.at(closing) {
				return p.unexpected()
			}
		}
	}
	start := p.pos
	for p.pos < len(p.src) && (bareKey(p.src[p.pos]) || strings.IndexByte("+.:", p.src[p.pos]) >= 0 ||
		(p.src[p.pos] == ' ' && p.pos-start == 10 && p.src[start+4] == '-' && p.pos+1 < len(p.src) && p.src[p.pos+1] >= '0' && p.src[p.pos+1] <= '9')) { // a date and a time
		p.pos++
	}
	if p.pos == start {
		return p.unexpected()
	}
	return nil
}

// space passes white space, line ends and comments between the elements of a list.
func (p *tomlParser) space() {
	for p.pos < len(p.src) {
		switch c := p.src[p.pos]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			p.pos++
		case c == '#':
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
		default:
			return
		}
	}
}

func hasPrefix(path, prefix []string) bool {
	return len(path) >= len(prefix) && slices.Equal(path[:len(prefix)], prefix)
}

// setTOML sets a key of a table. No table means the top of the file. The table must be written as [a.b.c] or not at all: the other
// ways to write it cannot be mixed with that one.
func (d *document) setTOML(table []string, key string, value any) {
	if d.err == nil {
		d.err = d.putTOML(table, key, value)
	}
}

func (d *document) putTOML(table []string, key string, value any) error {
	items, err := parseTOML(d.src)
	if err != nil {
		return err
	}
	want, err := marshal(value, "", "") // strings, numbers and lists of strings look the same in TOML, but for U+007F
	if err != nil {
		return err
	}
	if s, ok := value.([]string); ok {
		want = nil
		for _, x := range s {
			q, err := marshal(x, "", "")
			if err != nil {
				return err
			}
			want = append(append(want, ", "...), q...)
		}
		want = slices.Concat([]byte("["), want[2:], []byte("]"))
	}
	want = bytes.ReplaceAll(want, []byte("\x7f"), []byte(`\u007f`))
	name := strings.Join(append(slices.Clone(table), key), ".")
	header, last := -1, -1 // items
	var found *tomlItem
	for i := range items {
		it := &items[i]
		same := slices.Equal(it.table, table)
		switch {
		case it.kind == 't' && slices.Equal(it.path, table):
			if header >= 0 {
				return fmt.Errorf("it has the table [%s] twice", strings.Join(table, "."))
			}
			header, last = i, i
		case it.kind == 'a' && hasPrefix(table, it.path):
			return fmt.Errorf("[[%s]] is a list of tables", strings.Join(it.path, "."))
		case it.kind != 'k' && hasPrefix(it.path, append(slices.Clone(table), key)):
			return fmt.Errorf("%s is not a simple value", name)
		case it.kind != 'k':
		case !same && len(it.table) < len(table) && (hasPrefix(table, it.path) || hasPrefix(it.path, table)):
			return fmt.Errorf("%s is not written as a table of its own", strings.Join(table, "."))
		case same && slices.Equal(it.path, append(slices.Clone(table), key)):
			if found != nil {
				return fmt.Errorf("it has the key %s twice", name)
			}
			found, last = it, i
		case same && hasPrefix(it.path, append(slices.Clone(table), key)):
			return fmt.Errorf("%s is not a simple value", name)
		case same:
			last = i
		}
	}
	src, nl := d.src, "\n"
	if bytes.Contains(src, []byte("\r\n")) {
		nl = "\r\n"
	}
	entry := key + " = " + string(want)
	switch {
	case found != nil:
		raw := src[found.value[0]:found.value[1]]
		if s, ok := tomlString(raw); bytes.Equal(raw, want) || (ok && s == value) {
			return nil
		}
		d.replaced = append(d.replaced, name)
		d.src = slices.Concat(src[:found.value[0]], want, src[found.value[1]:])
	case last >= 0:
		at := items[last].end
		if !bytes.HasSuffix(src[:at], []byte("\n")) {
			entry = nl + entry
		}
		d.src = slices.Concat(src[:at], []byte(entry+nl), src[at:])
	case len(table) == 0: // before the first table. A schema line stays the first one.
		at := 0
		if bytes.HasPrefix(src, bom) {
			at = len(bom)
		}
		if bytes.HasPrefix(src[at:], []byte("#:")) {
			if n := bytes.IndexByte(src[at:], '\n'); n >= 0 {
				at += n + 1
			} else {
				at, entry = len(src), nl+entry
			}
		}
		if len(bytes.TrimSpace(src[at:])) > 0 {
			entry += nl
		}
		d.src = slices.Concat(src[:at], []byte(entry+nl), src[at:])
	default:
		gap := ""
		if len(src) > 0 {
			gap = nl
			if !bytes.HasSuffix(src, []byte("\n")) {
				gap += nl
			}
		}
		d.src = slices.Concat(src, []byte(gap+"["+strings.Join(table, ".")+"]"+nl+entry+nl))
	}
	return nil
}

// hasTOML tells whether a key of a table is set, in any form.
func (d *document) hasTOML(path ...string) bool {
	items, err := parseTOML(d.src)
	d.err = cmp.Or(d.err, err)
	return slices.ContainsFunc(items, func(it tomlItem) bool { return hasPrefix(it.path, path) })
}

// textTOML returns the string of a key, "" when there is none and the source of a value that is not a string on one line.
func (d *document) textTOML(path ...string) string {
	items, err := parseTOML(d.src)
	d.err = cmp.Or(d.err, err)
	for _, it := range items {
		if it.kind == 'k' && slices.Equal(it.path, path) {
			raw := d.src[it.value[0]:it.value[1]]
			if s, ok := tomlString(raw); ok {
				return s
			}
			return string(raw)
		}
	}
	return ""
}
