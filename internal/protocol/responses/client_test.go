package responses

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// client rebuilds an answer from its events as the official SDKs do, and is stricter about their order.
type client struct {
	id    string
	seq   int64
	items map[int64]*seenItem
	names []string // of the events, in order
	final map[string]any
	err   map[string]any
	fault error
}

type seenItem struct {
	id, typ string
	item    map[string]any
	parts   map[string]*seenPart
	done    bool
}

type seenPart struct {
	text               string
	open, said, closed bool
}

// texts of the events of each kind: key of the text, key of the index and events of the part.
var clientKinds = map[string][3]string{
	"response.output_text":             {"text", "content_index", "response.content_part"},
	"response.refusal":                 {"refusal", "content_index", "response.content_part"},
	"response.reasoning_text":          {"text", "content_index", "response.content_part"},
	"response.reasoning_summary_text":  {"text", "summary_index", "response.reasoning_summary_part"},
	"response.function_call_arguments": {"arguments", "", ""},
	"response.custom_tool_call_input":  {"input", "", ""},
}

func (c *client) read(events []protocol.Event) {
	for _, e := range events {
		if c.fault != nil {
			return
		}
		d, err := oai.DecodeObject(oai.Encode(e.Data)) // what travels
		if err == nil && d["type"] != e.Name {
			err = fmt.Errorf("event %q has the type %v", e.Name, d["type"])
		}
		if err == nil {
			err = c.event(e.Name, d)
		}
		if err != nil {
			c.fault = fmt.Errorf("event %d %s: %w (%s)", c.seq, e.Name, err, oai.Encode(d))
		}
		c.names = append(c.names, e.Name)
	}
}

func (c *client) event(name string, d map[string]any) error {
	if c.final != nil {
		return fmt.Errorf("an event after the last one")
	}
	if n, ok := oai.Int(d["sequence_number"]); !ok || n != c.seq {
		return fmt.Errorf("sequence_number %v, want %d", d["sequence_number"], c.seq)
	}
	c.seq++
	if resp, ok := d["response"].(map[string]any); ok {
		id, _ := resp["id"].(string)
		if id == "" || c.id != "" && c.id != id {
			return fmt.Errorf("the id of the response is %q, was %q", id, c.id)
		}
		c.id = id
		if _, ok := resp["output"].([]any); !ok || resp["object"] != "response" {
			return fmt.Errorf("no response object")
		}
	}
	if (c.seq == 1) != (name == "response.created") {
		return fmt.Errorf("response.created must be the first event, and only that")
	}
	if name == "error" {
		c.err = d
		return nil
	}
	index, _ := oai.Int(d["output_index"])
	it := c.items[index]
	item, _ := d["item"].(map[string]any)
	switch name {
	case "response.created", "response.in_progress", "response.queued":
		return nil
	case "response.completed", "response.incomplete", "response.failed":
		c.final = d["response"].(map[string]any)
		return nil
	case "response.output_item.added":
		if it != nil {
			return fmt.Errorf("output_index %d is taken", index)
		}
		if c.items == nil {
			c.items = map[int64]*seenItem{}
		}
		it = &seenItem{item: item, parts: map[string]*seenPart{}}
		it.id, _ = item["id"].(string)
		it.typ, _ = item["type"].(string)
		c.items[index] = it
		if it.id == "" {
			return fmt.Errorf("an item without id")
		}
		return nil
	}
	if it == nil {
		return fmt.Errorf("unknown output_index %d", index)
	}
	if it.done {
		return fmt.Errorf("item %d is done", index)
	}
	if name == "response.output_item.done" {
		for k, p := range it.parts {
			if !p.said || !p.closed && !strings.HasPrefix(k, "response.function") && !strings.HasPrefix(k, "response.custom") {
				return fmt.Errorf("%s is open", k)
			}
		}
		if item["id"] != it.id || item["type"] != it.typ || item["call_id"] != it.item["call_id"] || item["name"] != it.item["name"] {
			return fmt.Errorf("another item")
		}
		it.done, it.item = true, item
		return it.check()
	}
	if d["item_id"] != it.id {
		return fmt.Errorf("item_id %v, want %s", d["item_id"], it.id)
	}
	for event, k := range clientKinds {
		at, _ := oai.Int(d[k[1]])
		key := fmt.Sprintf("%s/%d", event, at)
		p := it.parts[key]
		part, _ := d["part"].(map[string]any)
		if k[2] != "" && strings.HasPrefix(name, k[2]+".") {
			if part[k[0]] == nil || strings.Contains(event, "reasoning_text") != (part["type"] == "reasoning_text") {
				continue // of another kind
			}
			if strings.HasSuffix(name, ".added") {
				it.parts[key] = &seenPart{open: true}
				return nil
			}
			if p == nil || !p.said || p.closed || part[k[0]] != p.text {
				return fmt.Errorf("the end of the part does not match: %+v", p)
			}
			p.closed = true
			return nil
		}
		switch name {
		case event + ".delta":
			if p == nil && k[2] == "" {
				p = &seenPart{open: true}
				it.parts[key] = p
			}
			if p == nil || p.said {
				return fmt.Errorf("%s is not open", key)
			}
			p.text += d["delta"].(string)
			return nil
		case event + ".done":
			if p == nil && k[2] == "" {
				p = &seenPart{}
				it.parts[key] = p
			}
			if p == nil || p.said || d[k[0]] != p.text {
				return fmt.Errorf("the whole text does not match: %+v", p)
			}
			p.said = true
			return nil
		}
	}
	return nil
}

// check compares a finished item with its texts.
func (it *seenItem) check() error {
	for key, p := range it.parts {
		var event string
		var at int
		i := strings.LastIndexByte(key, '/')
		event = key[:i]
		_, _ = fmt.Sscan(key[i+1:], &at)
		k := clientKinds[event]
		got := it.item[k[0]]
		if k[1] != "" {
			list, _ := it.item[strings.TrimSuffix(k[1], "_index")].([]any)
			if at >= len(list) {
				return fmt.Errorf("%s is missing in the item", key)
			}
			got = list[at].(map[string]any)[k[0]]
		}
		if got != p.text {
			return fmt.Errorf("%s: the item has %q, the events %q", key, got, p.text)
		}
	}
	return nil
}

// finish checks the last response object against the items. open is the number of items that may stay open.
func (c *client) finish(t testing.TB, open int) {
	t.Helper()
	if c.fault != nil {
		t.Fatal(c.fault)
	}
	if c.final == nil {
		t.Fatalf("no last event after %v", c.names)
	}
	out := c.final["output"].([]any)
	if len(out) != len(c.items) {
		t.Fatalf("%d items in the last event, %d before: %s", len(out), len(c.items), oai.Encode(out))
	}
	for i := range int64(len(out)) {
		it := c.items[i]
		if it == nil {
			t.Fatalf("no item %d", i)
		}
		if !it.done {
			open--
			continue
		}
		if !reflect.DeepEqual(out[i], any(it.item)) {
			t.Fatalf("item %d differs:\n%s\n%s", i, oai.Encode(out[i]), oai.Encode(it.item))
		}
	}
	if open != 0 {
		t.Fatalf("unexpected number of open items (%d): %v", open, c.names)
	}
}

// outline of an answer: one line per item.
func outline(resp map[string]any) string {
	var l []string
	for _, e := range resp["output"].([]any) {
		it := e.(map[string]any)
		switch it["type"] {
		case "message", "reasoning":
			for _, k := range []string{"content", "summary"} {
				parts, _ := it[k].([]any)
				for _, p := range parts {
					m := p.(map[string]any)
					l = append(l, fmt.Sprintf("%s:%s%s", m["type"], text(m["text"]), text(m["refusal"])))
				}
			}
		default:
			l = append(l, fmt.Sprintf("%s:%s%s(%s%s)", it["type"], text(it["namespace"]), it["name"], text(it["arguments"]), text(it["input"])))
		}
	}
	return strings.Join(l, "\n")
}

func object(t testing.TB, s string) map[string]any {
	t.Helper()
	m, err := oai.DecodeObject([]byte(s))
	if err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return m
}

// run feeds a relay and ends it.
func run(t testing.TB, r protocol.Relay, events []map[string]any, end func() []protocol.Event) *client {
	t.Helper()
	c := &client{}
	for _, e := range events {
		out := r.Push(e)
		c.read(out)
		if c.fault != nil {
			t.Fatal(c.fault)
		}
	}
	c.read(end())
	if out := append(append(append(r.Push(map[string]any{"type": "response.created"}), r.End()...), r.Cut()...), r.Fail(&oai.Error{})...); len(out) > 0 {
		t.Fatalf("events after the end: %v", out)
	}
	return c
}
