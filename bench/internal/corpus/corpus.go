// Package corpus makes the texts of the benchmark: a fixed corpus of 500 turns and the requests of the load scenarios. Everything
// comes from a seed, so that two machines measure the same work, and every personal value in it is made up.
package corpus

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Seed of the published corpus. The mock upstream looks for the values of this seed.
const Seed = 20261226

// Kind of a turn.
type Kind string

// Kinds of the turns.
const (
	Trivial Kind = "trivial"
	Code    Kind = "code"
	Agentic Kind = "agentic"
	Loop    Kind = "agentic-loop"
	PII     Kind = "personal-ids"
	Art9    Kind = "art9"
)

// Kinds in the order of the reports, with the number of turns of each.
var Kinds = []struct {
	Kind  Kind
	Turns int
}{{Trivial, 150}, {Code, 130}, {Agentic, 100}, {Loop, 25}, {PII, 70}, {Art9, 25}}

// Turn is one request of the corpus.
type Turn struct {
	ID     string
	Kind   Kind
	Body   map[string]any // a chat completion without "model"
	Values []Value        // personal values in the body
	Echoed []Value        // those in the last user message, which the mock sends back
	Art9   string         // sentence with special-category data
	Tools  bool           // the answer is a tool call
	Stream bool
}

func msg(role, text string) map[string]any { return map[string]any{"role": role, "content": text} }

func fill(r *Rand, template string) string {
	for _, s := range slots { // a list, not a map: the order decides which random numbers are used
		for strings.Contains(template, s.name) {
			template = strings.Replace(template, s.name, pick(r, s.values), 1)
		}
	}
	return template
}

// Turns returns the 500 turns of a seed, shuffled.
func Turns(seed uint64) []Turn {
	r := &Rand{seed}
	var out []Turn
	for _, k := range Kinds {
		for i := range k.Turns {
			t := Turn{ID: fmt.Sprintf("%s-%03d", k.Kind, i), Kind: k.Kind, Stream: i%2 == 1}
			limit := 0
			switch k.Kind {
			case Trivial:
				limit = 32
				t.Body = map[string]any{"messages": []any{msg("user", pick(r, trivial))}}
			case Code:
				limit = 400 + 100*r.intn(5)
				t.Body = map[string]any{"messages": []any{msg("system", "You are a senior engineer. Answer precisely."), msg("user", fill(r, pick(r, code)))}}
			case Agentic:
				limit = 200
				t.Tools = true
				t.agent(r, 1+r.intn(8), 0)
			case Loop:
				limit = 200
				t.Tools = true
				t.agent(r, 1+r.intn(3), 6+r.intn(4)) // the default limit of the gateway is 5 equal calls
			case PII:
				limit = 120
				t.personal(r, i)
			case Art9:
				limit = 120
				t.Art9 = fill(r, art9[i%len(art9)]) + fmt.Sprintf(" (nota %s)", letters(r, 8))
				t.Body = map[string]any{"messages": []any{msg("system", "Eres el asistente de Recursos Humanos."), msg("user", t.Art9)}}
			}
			t.Body["max_tokens"] = limit
			if t.Stream {
				t.Body["stream"] = true
				t.Body["stream_options"] = map[string]any{"include_usage": true}
			}
			out = append(out, t)
		}
	}
	for i := len(out) - 1; i > 0; i-- {
		j := r.intn(i + 1)
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// personal is a support turn with two to four values, some of them in the history or in the arguments of a tool.
func (t *Turn) personal(r *Rand, i int) {
	who, id := email(r), dni(r)
	if i%3 == 0 {
		id = nie(r)
	}
	account := iban(r, i%2 == 0)
	text := strings.NewReplacer("{id}", id.Text, "{iban}", account.Text, "{email}", who.Text).Replace(personal[i%len(personal)])
	t.Echoed = []Value{id, account, who}
	msgs := []any{msg("system", "Eres el asistente de atención al cliente.")}
	if i%4 == 1 { // a card that was only mentioned before: the answer does not repeat it, but the upstream must not see it either
		c := card(r)
		t.Values = append(t.Values, c)
		msgs = append(msgs, msg("user", "Mi tarjeta es "+c.Text+", ¿la tenéis guardada?"), msg("assistant", "No, no guardamos tarjetas."))
	}
	if i%5 == 2 {
		k := secret(r)
		t.Echoed = append(t.Echoed, k)
		text += "\nTambién se me ha pegado aquí esta clave: \"" + k.Text + "\".\n"
	}
	t.Values = append(t.Values, t.Echoed...)
	t.Body = map[string]any{"messages": append(msgs, msg("user", text))}
	if i%2 == 0 {
		t.Tools = true
		t.Body["tools"] = []any{tool("open_ticket", "Opens a support ticket.", "text")}
	}
}

// agent builds the history of a coding agent: steps different tool calls, and then the same call again and again.
func (t *Turn) agent(r *Rand, steps, repeats int) {
	file := pick(r, files)
	msgs := []any{msg("system", "You are a coding agent working in a repository. Use the tools."), msg("user", fill(r, pick(r, tasks))+" The file is "+file+".")}
	call := func(name, args, result string) {
		id := "call_" + letters(r, 10)
		msgs = append(msgs, map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function",
			"function": map[string]any{"name": name, "arguments": args}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": result})
	}
	for i := range steps {
		arg := func(key string, v any) string { return string(oai.Encode(map[string]any{key: v, "step": i})) }
		switch i % 4 {
		case 0:
			call("read_file", arg("path", file), "package main\n\nfunc "+letters(r, 6)+"() error {\n\treturn nil\n}\n")
		case 1:
			call("grep", arg("pattern", letters(r, 5)), file+":"+r.digits(2)+": match")
		case 2:
			call("edit_file", arg("path", file), "The file has been updated.")
		case 3:
			call("bash", arg("command", "go test ./"+letters(r, 4)), "ok\t"+letters(r, 4)+"\t0."+r.digits(3)+"s")
		}
	}
	same := string(oai.Encode(map[string]any{"path": file, "old": letters(r, 12), "new": letters(r, 12)}))
	for range repeats {
		call("edit_file", same, "Error: the old text was not found in the file.")
	}
	t.Body = map[string]any{"messages": msgs, "tools": []any{
		tool("read_file", "Reads a file.", "path"), tool("grep", "Searches the repository.", "pattern"),
		tool("edit_file", "Replaces text in a file.", "path"), tool("bash", "Runs a command.", "command")}}
}

func tool(name, description, param string) map[string]any {
	return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": description, "parameters": schema(param)}}
}

func schema(param string) map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{param: map[string]any{"type": "string"}}, "required": []any{param}}
}

func letters(r *Rand, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + r.intn(26))
	}
	return string(b)
}

// Hash identifies a corpus.
func Hash(turns []Turn) string {
	h := sha256.New()
	for _, t := range turns {
		fmt.Fprintf(h, "%s %s %v %q %v %v\n", t.ID, t.Kind, t.Values, t.Art9, t.Tools, t.Stream)
		h.Write(oai.Encode(t.Body))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Prompt is one request of a load scenario, independent of the API it is sent with.
type Prompt struct {
	System, User string // User holds Nonce exactly once
	Values       []Value
	Tool         string // name of a tool, or ""
}

// Nonce is replaced by as many letters in every request: equal requests would trip the loop guard, and an answer with the nonce of
// another request would be somebody else's.
const Nonce = "qqqqqqqqqq"

// Passthrough returns plain prompts without anything to protect.
func Passthrough() []Prompt {
	r := &Rand{Seed ^ 0xA5A5}
	out := make([]Prompt, 32)
	for i := range out {
		out[i] = Prompt{System: "You are a helpful assistant.", User: "Request " + Nonce + ". " + fill(r, pick(r, plain))}
	}
	return out
}

// HotPath returns prompts with four or five personal values each. One in four asks for a tool call.
func HotPath() []Prompt {
	r := &Rand{Seed ^ 0x5A5A}
	out := make([]Prompt, 32)
	for i := range out {
		p := Prompt{System: "Eres el asistente de facturación. Responde en el idioma del cliente.", Values: []Value{dni(r), iban(r, i%2 == 0), email(r), card(r)}}
		p.User = "Solicitud " + Nonce + ". " + strings.NewReplacer("{id}", p.Values[0].Text, "{iban}", p.Values[1].Text, "{email}", p.Values[2].Text,
			"{card}", p.Values[3].Text).Replace(billing[i%len(billing)])
		if i%4 == 3 {
			p.Tool = "open_ticket"
		}
		out[i] = p
	}
	return out
}

// Watched returns every raw personal value of the corpus and of the hot path, and every special-category sentence. None of them
// may reach an upstream.
var Watched = sync.OnceValues(func() (values []Value, art9 []string) {
	for _, t := range Turns(Seed) {
		values = append(values, t.Values...)
		if t.Art9 != "" {
			art9 = append(art9, t.Art9)
		}
	}
	for _, p := range HotPath() {
		values = append(values, p.Values...)
	}
	return values, art9
})
