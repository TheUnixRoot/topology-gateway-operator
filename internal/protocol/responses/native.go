package responses

import (
	"maps"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// nativeRelay passes the events of a backend that speaks this API. It keeps their order and the fields it does not know, puts the
// original values back, and follows the output closely enough to end it when the backend does not. Events are changed in place.
type nativeRelay struct {
	a       *adapter
	r       *guard.Redactor
	w       writer
	started bool
	usage   map[string]any
}

func (n *nativeRelay) Texts() []protocol.Text { return n.w.texts }
func (n *nativeRelay) Usage() map[string]any  { return n.usage }

func (n *nativeRelay) Push(ev map[string]any) []protocol.Event {
	n.w.begin()
	typ, _ := ev["type"].(string)
	if typ == "" && ev["error"] != nil {
		typ = "error"
	}
	if n.w.over || typ == "" {
		return nil
	}
	opens := typ == "response.created" || typ == "response.queued" || typ == "response.in_progress"
	if !opens {
		n.start()
	}
	if delta, ok := ev["delta"].(string); ok {
		if event, ok := strings.CutSuffix(typ, ".delta"); ok {
			it := n.item(ev)
			n.w.add(it, find(it, event, ev), delta, ev)
			return n.w.out
		}
	}
	guard.RehydrateJSON(n.r, ev)
	switch typ {
	case "response.created", "response.queued", "response.in_progress":
		if resp, ok := ev["response"].(map[string]any); ok {
			n.adopt(resp)
		} else {
			ev["response"] = n.w.resp
		}
		n.started = true
	case "response.completed", "response.incomplete", "response.failed":
		n.last(typ, ev)
		return n.w.out
	case "error":
		n.w.closeAll(false, "incomplete")
		n.w.errored = true
		e := backendError(ev["error"])
		for k, v := range map[string]any{"message": e.Message, "code": e.Code, "param": nil} {
			if _, ok := ev[k]; !ok {
				ev[k] = v
			}
		}
	case "response.output_item.added":
		n.added(ev)
	case "response.output_item.done":
		it := n.item(ev)
		for _, p := range it.parts {
			n.w.release(it, p)
		}
		if final, ok := ev["item"].(map[string]any); ok {
			it.final, it.parts = final, nil
		}
	default:
		if part, ok := ev["part"].(map[string]any); ok && strings.HasSuffix(typ, ".added") {
			n.addedPart(ev, part)
		} else if event, ok := strings.CutSuffix(typ, ".done"); ok {
			n.done(event, ev)
		}
	}
	n.w.emit(typ, ev)
	return n.w.out
}

// start opens the stream for a backend that did not.
func (n *nativeRelay) start() {
	if !n.started {
		n.started = true
		n.w.start()
	}
}

// adopt keeps the response object for the last event, in case the gateway has to write it.
func (n *nativeRelay) adopt(resp map[string]any) {
	n.a.Restore(resp)
	if s, ok := resp["instructions"].(string); ok {
		resp["instructions"] = n.r.Rehydrate(s)
	}
	n.w.resp = maps.Clone(resp)
	delete(n.w.resp, "output")
	if u := Dialect.Usage(resp); u != nil {
		n.usage = u
		n.w.usage, _ = resp["usage"].(map[string]any)
	}
}

// item of an event. The index comes first: some proxies give every event another item_id. An item that was never announced has no
// head, and nothing is written about it.
func (n *nativeRelay) item(ev map[string]any) *item {
	id, _ := ev["item_id"].(string)
	index, ok := oai.Int(ev["output_index"])
	for _, it := range n.w.items {
		if ok && it.index == index || !ok && id != "" && it.id == id {
			if id != "" {
				it.id = id
			}
			return it
		}
	}
	if !ok {
		index = int64(len(n.w.items))
	}
	it := &item{index: index, id: id}
	n.w.items = append(n.w.items, it)
	return it
}

// find returns the part of a text event.
func find(it *item, event string, ev map[string]any) *part {
	k := &kind{event: event}
	for _, known := range kinds {
		if known.event == event {
			k = known
		}
	}
	if k.field == "" {
		for _, key := range []string{"content_index", "summary_index", "command_index"} {
			if ev[key] != nil {
				k = &kind{event: event, index: key}
				break
			}
		}
	}
	at, _ := oai.Int(ev[k.index])
	if p := it.part(k, at); p != nil {
		return p
	}
	return it.newPart(k, at)
}

func (n *nativeRelay) added(ev map[string]any) {
	it := n.item(ev)
	head, _ := ev["item"].(map[string]any)
	if head == nil || it.head != nil {
		return
	}
	it.head = maps.Clone(head)
	if id, ok := head["id"].(string); ok {
		it.id = id
	}
	for _, k := range []*kind{arguments, customInput} {
		if s, _ := head[k.field].(string); s != "" { // some servers send a call at once
			it.newPart(k, 0).text.WriteString(s)
		}
	}
}

func (n *nativeRelay) addedPart(ev, value map[string]any) {
	it := n.item(ev)
	for _, k := range kinds {
		if k.part != "" && k.part == value["type"] {
			p := find(it, k.event, ev)
			if s, _ := value[k.field].(string); s != "" {
				p.text.WriteString(s)
			}
		}
	}
}

// done releases what is held back of a text before the event that ends it, or its part.
func (n *nativeRelay) done(event string, ev map[string]any) {
	it := n.item(ev)
	for _, p := range it.parts {
		at, ok := oai.Int(ev[p.index])
		if p.event != event && p.wrapper != event || ok && at != p.at {
			continue
		}
		n.w.release(it, p)
		p.said = true
		if p.wrapper == event {
			p.closed = true
			p.final, _ = ev["part"].(map[string]any)
		}
	}
}

// last ends what the backend left open and passes its last event.
func (n *nativeRelay) last(typ string, ev map[string]any) {
	ok := typ == "response.completed"
	status := "incomplete"
	if ok {
		status = "completed"
	}
	n.w.closeAll(ok, status)
	resp, isObject := ev["response"].(map[string]any)
	if !isObject {
		resp = maps.Clone(n.w.resp)
		resp["status"] = strings.TrimPrefix(typ, "response.")
		ev["response"] = resp
	}
	n.adopt(resp)
	if l, _ := resp["output"].([]any); len(l) == 0 {
		resp["output"] = n.w.output()
	}
	n.w.over, n.w.last = true, resp
	n.w.emit(typ, ev)
}

func (n *nativeRelay) End() []protocol.Event {
	n.w.begin()
	if n.w.over {
		return nil
	}
	n.start()
	if n.w.errored {
		n.w.fail(backendError(nil))
		return n.w.out
	}
	n.settle()
	return n.w.out
}

func (n *nativeRelay) Cut() []protocol.Event {
	n.w.begin()
	if n.w.over {
		return nil
	}
	n.start()
	n.settle()
	return n.w.out
}

func (n *nativeRelay) settle() {
	reason := ""
	if n.w.closeAll(false, "completed") {
		reason = reasonLength
	}
	n.w.end(reason)
}

func (n *nativeRelay) Fail(e *oai.Error) []protocol.Event {
	n.w.begin()
	if n.w.over {
		return nil
	}
	n.start()
	n.w.fail(e)
	return n.w.out
}
