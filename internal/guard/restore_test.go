package guard

import (
	"encoding/json"
	"math/rand"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Whatever is redacted comes back byte by byte in an answer, and arguments that a client sent before come back as they were.
// In a new document, the value itself arrives, whole or in pieces.
func TestRestoreIsExact(t *testing.T) {
	words := []string{
		"password", "DB_PASSWORD=", "pass: ", "Abc12345", `Xy9"Kd72mQ`, `Xy9\Kd72mQ`, `Xy9\u0026Kd72mQ`, `\"`, `\\`, `\n`, "\n", " ", "    ", `"`, "'", ":", "{", "}", "[", "]", ",", "=", "é", "\u00a0", "ana@example.com", "612\u00a0345\u00a0678",
		"-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("aB3+", 16) + "\nshort==\n-----END PRIVATE KEY-----", "<", "&",
	}
	seed, n := int64(3), 8000
	if v, err := strconv.Atoi(os.Getenv("SEED")); err == nil {
		seed, n = int64(v), 150000
	}
	r := rand.New(rand.NewSource(seed))
	text := func() string {
		var b strings.Builder
		for range r.Intn(9) {
			b.WriteString(words[r.Intn(len(words))])
		}
		return b.String()
	}
	nest := func(s string) string {
		for range r.Intn(3) {
			raw, _ := json.Marshal(map[string]any{"password": text(), "a": s, "l": []any{s, 1}})
			s = string(raw)
		}
		return s
	}
	e := engine(t, nil)
	for range n {
		s := nest(text())
		redacted(t, s)

		args, _ := json.Marshal(map[string]any{"password": text(), "content": nest(text())})
		body := map[string]any{"messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "x", "type": "function", "function": map[string]any{"name": "f", "arguments": string(args)}}}}}}
		in := e.Inspect(body, EndpointChat)
		sent := in.Redacted["messages"].([]any)[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		p, got := NewPieces(in.Redactor), ""
		for i := range len(sent) {
			got += p.Add("a", sent[i:i+1], Document)
		}
		got += p.Rest("a")
		if whole := in.Redactor.expand(sent, Document); whole != got {
			t.Fatalf("in pieces %q\n   whole %q", got, whole)
		}
		var a, b any
		if json.Unmarshal(args, &a) != nil || json.Unmarshal([]byte(got), &b) != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("sent %s\n  as %s\n got %s", args, sent, got)
		}

		// The model writes what it saw into a new document.
		red := NewRedactor()
		red.Redact(s)
		for m, v := range red.Map {
			want := v
			if o, ok := red.origins[m]; ok {
				want = o.value
				if _, valid := unescape(v); o.depth > 0 && !valid {
					continue // it was in something that only looked like a document, and goes back to such a place as it was
				}
			}
			raw, _ := json.Marshal(map[string]any{"k": m, "x": []any{map[string]any{"y": m}}})
			outer, _ := json.Marshal(map[string]any{"content": string(raw)})
			var x struct{ Content string }
			var y struct{ K string }
			out := red.expand(string(outer), Document)
			if json.Unmarshal([]byte(out), &x) != nil || json.Unmarshal([]byte(x.Content), &y) != nil || y.K != want {
				t.Fatalf("%q in %s", want, out)
			}
			if json.Unmarshal([]byte(red.expand(string(raw), Text)), &y) != nil || y.K != want {
				t.Fatalf("%q in %s", want, red.expand(string(raw), Text))
			}
		}
	}
}
