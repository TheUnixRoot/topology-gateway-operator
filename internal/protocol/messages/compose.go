package messages

import (
	"maps"
	"slices"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Compose lets cards.Compose work on the system prompt and on the message for the user context, whose lists of blocks have the same
// form in a chat. The blocks of the client stay as they are, with their cache_control: the texts before them only depend on the
// configuration and the domain, so a cached prefix stays valid. No marker is added, because a request may only have four.
func (dialect) Compose(body map[string]any, p cards.Prompt, s cards.Selection) {
	msgs, ok := body["messages"].([]any)
	if !ok && body["messages"] != nil {
		return
	}
	system := blocks(body["system"])
	var head []any
	if len(system) > 0 && isAttribution(system[0]) {
		head, system = system[:1], system[1:]
	}
	list := []any{map[string]any{"role": "system", "content": system}}
	at := contextMessage(msgs)
	var user []any
	if at >= 0 {
		user = blocks(msgs[at].(map[string]any)["content"])
		list = append(list, map[string]any{"role": "user", "content": user})
	}
	chat := map[string]any{"messages": list}
	cards.Compose(chat, p, s)
	list = chat["messages"].([]any)

	if l := blocks(list[0].(map[string]any)["content"]); len(l) != len(system) {
		body["system"] = slices.Concat(head, l)
	}
	if at < 0 {
		return
	}
	if l := blocks(list[1].(map[string]any)["content"]); len(l) != len(user) {
		m := maps.Clone(msgs[at].(map[string]any))
		m["content"] = l
		// The context moves on with every turn of the user. New models refuse thinking whose conversation has changed since, and
		// the thinking before this message is of that kind. What follows it was written with the context in place and is still
		// needed while tools run.
		msgs = slices.Concat(filterAnswers(msgs[:at], func(b map[string]any) bool { return !isThinking(b) }), []any{m}, msgs[at+1:])
		body["messages"] = msgs
	}
}

// contextMessage finds the last message that the user wrote. Messages with results of tools belong to the turn of the model: the
// context would move in every step of an agent. They only serve when there is no other.
func contextMessage(msgs []any) int {
	at := -1
	for i, e := range slices.Backward(msgs) {
		m, _ := e.(map[string]any)
		if oai.Role(m) != "user" {
			continue
		}
		if !slices.ContainsFunc(blocks(m["content"]), func(b any) bool { o, _ := b.(map[string]any); return o["type"] == "tool_result" }) {
			return i
		}
		at = max(at, i)
	}
	return at
}

// Prepare removes what the backend would refuse, and what would take the choice of the model and its price out of the hands of the
// gateway.
func (dialect) Prepare(body map[string]any) {
	for _, k := range []string{"fallbacks", "speed", "stream_options"} {
		delete(body, k)
	}
	if msgs, ok := body["messages"].([]any); ok {
		// Answers that were translated from a chat have thinking without a signature, and may have blank texts.
		body["messages"] = filterAnswers(msgs, func(b map[string]any) bool {
			switch b["type"] {
			case "thinking":
				return str(b, "signature") != ""
			case "text":
				return strings.TrimSpace(str(b, "text")) != ""
			}
			return true
		})
	}
}
