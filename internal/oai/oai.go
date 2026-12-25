// Package oai has the small helpers every package needs to handle OpenAI-style JSON: number-safe decoding, deterministic
// encoding, message access and the error envelope.
package oai

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// ErrTrailing means that something follows the JSON document.
var ErrTrailing = errors.New("trailing data after the JSON document")

// Decode parses one JSON document keeping numbers as json.Number.
func Decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, ErrTrailing
	}
	return v, nil
}

// DecodeObject parses a JSON object.
func DecodeObject(b []byte) (map[string]any, error) {
	v, err := Decode(b)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("the body must be a JSON object")
	}
	return m, nil
}

// Encode renders compact JSON with sorted keys and without HTML escaping, so that equal values give equal bytes.
func Encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n")
}

// Clone deep-copies a decoded JSON value.
func Clone(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = Clone(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = Clone(e)
		}
		return l
	}
	return v
}

// Messages returns the chat messages of a body. Entries that are not objects are skipped.
func Messages(body map[string]any) []map[string]any {
	l, _ := body["messages"].([]any)
	out := make([]map[string]any, 0, len(l))
	for _, e := range l {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// Role of a message.
func Role(m map[string]any) string { s, _ := m["role"].(string); return s }

// Text returns the plain text of a message content: a string, or the text parts of a list joined by newlines.
func Text(content any) string {
	switch x := content.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, p := range x {
			m, _ := p.(map[string]any)
			if t, ok := m["text"].(string); ok {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(t)
			}
		}
		return b.String()
	}
	return ""
}

// LastUserText returns the text of the newest user message that has any.
func LastUserText(msgs []map[string]any) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if Role(msgs[i]) == "user" {
			if t := Text(msgs[i]["content"]); strings.TrimSpace(t) != "" {
				return t
			}
		}
	}
	return ""
}

// SystemText joins the system and developer messages.
func SystemText(msgs []map[string]any) string {
	var l []string
	for _, m := range msgs {
		if r := Role(m); r == "system" || r == "developer" {
			l = append(l, Text(m["content"]))
		}
	}
	return strings.Join(l, "\n")
}

// EstimateTokens is the usual four characters per token, rounded up.
func EstimateTokens(s string) int { return (utf8.RuneCountInString(s) + 3) / 4 }

// Int reads a JSON number as an integer.
func Int(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

// WriteJSON answers with a JSON body.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(Encode(v), '\n'))
}

// Error is the OpenAI error envelope.
type Error struct {
	Status  int
	Type    string
	Code    string
	Message string
	Extra   map[string]any
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Body of the error.
func (e *Error) Body() map[string]any {
	m := map[string]any{"message": e.Message, "type": e.Type, "param": nil, "code": e.Code}
	for k, v := range e.Extra {
		m[k] = v
	}
	return map[string]any{"error": m}
}

// WriteError answers with the error envelope.
func WriteError(w http.ResponseWriter, e *Error) { WriteJSON(w, e.Status, e.Body()) }
