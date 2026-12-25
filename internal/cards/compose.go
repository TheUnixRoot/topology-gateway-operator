package cards

import (
	"maps"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const separator = "\n\n"

// Prompt holds the texts of the gateway itself. Domain is the system prompt of the domain, with the ones of the secondary
// domain and the subdomain already joined.
type Prompt struct{ Identity, Domain string }

// Compose writes the prompt and the cards into body["messages"], in this order: identity, domain, system-prefix cards, client
// prompt, system-suffix cards; user-context cards go at the end of the last user message. What precedes the client prompt never
// depends on what follows it. Messages that change are replaced by copies, so that a body that shares them is not affected.
func Compose(body map[string]any, p Prompt, s Selection) {
	prefix := []string{trimBlank(p.Identity), trimBlank(p.Domain)}
	var suffix, user []string
	for i := range s.Cards {
		switch c := &s.Cards[i]; c.Slot {
		case config.SlotSystemPrefix:
			prefix = append(prefix, c.Text)
		case config.SlotUserContext:
			user = append(user, c.Text)
		default:
			suffix = append(suffix, c.Text)
		}
	}
	before, after, context := join(prefix), join(suffix), join(user)
	if before == "" && after == "" && context == "" {
		return
	}
	old, ok := body["messages"].([]any)
	if !ok && body["messages"] != nil {
		return // not a chat body; the backend rejects it
	}
	msgs := make([]any, 0, len(old)+1)
	msgs = append(msgs, old...)

	if context != "" {
		at := len(msgs) - 1
		for at >= 0 && role(msgs[at]) != "user" {
			at--
		}
		if at >= 0 {
			extend(msgs, at, "", context)
		} else {
			after = join([]string{after, context}) // no user message to carry it
		}
	}
	// The client prompt is the run of system messages that opens the conversation.
	n := 0
	for n < len(msgs) && (role(msgs[n]) == "system" || role(msgs[n]) == "developer") {
		n++
	}
	switch {
	case n > 0:
		extend(msgs, 0, before, "")
		extend(msgs, n-1, "", after)
	case before != "" || after != "":
		msgs = append([]any{map[string]any{"role": "system", "content": join([]string{before, after})}}, msgs...)
	}
	body["messages"] = msgs
}

func role(m any) string {
	o, _ := m.(map[string]any)
	return oai.Role(o)
}

// extend replaces msgs[i] by a copy with text around its content. Content parts are kept as they are (they may carry
// cache_control), with text parts around them; those include the separator because some chat templates join parts with nothing.
func extend(msgs []any, i int, before, after string) {
	if before == "" && after == "" {
		return
	}
	m := maps.Clone(msgs[i].(map[string]any))
	if parts, ok := m["content"].([]any); ok && len(parts) > 0 {
		out := make([]any, 0, len(parts)+2)
		if before != "" {
			out = append(out, textPart(before+separator))
		}
		out = append(out, parts...)
		if after != "" {
			out = append(out, textPart(separator+after))
		}
		m["content"] = out
	} else {
		text, _ := m["content"].(string)
		m["content"] = join([]string{before, text, after})
	}
	msgs[i] = m
}

func textPart(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func join(l []string) string {
	out := make([]string, 0, len(l))
	for _, s := range l {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, separator)
}
