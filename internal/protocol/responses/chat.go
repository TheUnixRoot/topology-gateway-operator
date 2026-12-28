package responses

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const maxToolName = 64 // limit of chat completions

// tool is what an answer needs to know of a tool to name it as the client did.
type tool struct {
	name, namespace string
	custom          bool // its input is text, not JSON
}

// toolset translates the tools of a request and their names. Chat completions has functions only: a custom tool becomes a function
// with one string, and the tools of a namespace get its name as a prefix.
type toolset struct {
	list    []any           // for chat completions
	names   []string        // of list
	tools   map[string]tool // by their name in the chat
	chat    map[tool]string // the opposite; custom is not set
	dropped []string
}

func newToolset(body map[string]any) *toolset {
	s := &toolset{tools: map[string]tool{}, chat: map[tool]string{}}
	s.add(body["tools"], "")
	items, _ := body["input"].([]any)
	for _, e := range items { // tools that joined the conversation later
		if it, _ := e.(map[string]any); it["type"] == "additional_tools" || it["type"] == "tool_search_output" {
			s.add(it["tools"], "")
		}
	}
	return s
}

func (s *toolset) drop(kind string) {
	if kind != "" && !slices.Contains(s.dropped, kind) {
		s.dropped = append(s.dropped, kind)
	}
}

func (s *toolset) add(v any, namespace string) {
	list, _ := v.([]any)
	for _, e := range list {
		t, _ := e.(map[string]any)
		kind, _ := t["type"].(string)
		name, _ := t["name"].(string)
		if (kind == "function" || kind == "custom" || kind == "namespace") && name == "" {
			continue
		}
		switch kind {
		case "function", "custom":
			s.one(t, tool{name, namespace, kind == "custom"})
		case "namespace":
			if namespace == "" {
				s.add(t["tools"], name)
			}
		default:
			s.drop(kind)
		}
	}
}

func (s *toolset) one(t map[string]any, id tool) {
	key := tool{id.name, id.namespace, false}
	if s.chat[key] != "" {
		return // tools of an earlier turn are repeated
	}
	name := chatName(id.namespace, id.name)
	if _, taken := s.tools[name]; taken {
		name = shorten(name, id)
	}
	s.chat[key], s.tools[name] = name, id
	f := map[string]any{"name": name}
	desc, _ := t["description"].(string)
	if id.custom {
		desc = strings.TrimSpace(desc + grammar(t["format"]))
		f["parameters"] = map[string]any{"type": "object", "additionalProperties": false, "required": []any{"input"}, "properties": map[string]any{
			"input": map[string]any{"type": "string", "description": "The whole input of the tool, as plain text."}}}
	} else {
		f["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
		if p, ok := t["parameters"].(map[string]any); ok {
			f["parameters"] = oai.Clone(p)
		}
		if strict, ok := t["strict"].(bool); ok {
			f["strict"] = strict
		}
	}
	if desc != "" {
		f["description"] = desc
	}
	s.list = append(s.list, map[string]any{"type": "function", "function": f})
	s.names = append(s.names, name)
}

// grammar tells the model what the provider would have enforced.
func grammar(v any) string {
	f, _ := v.(map[string]any)
	def, _ := f["definition"].(string)
	syntax, _ := f["syntax"].(string)
	if def == "" {
		return ""
	}
	return "\n\nThe input must match this " + syntax + " grammar:\n" + def
}

// name of a tool in the chat, also of one that is not offered any more.
func (s *toolset) name(namespace, name string) string {
	if n := s.chat[tool{name, namespace, false}]; n != "" {
		return n
	}
	return chatName(namespace, name)
}

func chatName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	sep := "__"
	if strings.HasSuffix(namespace, "_") {
		sep = "" // such as "mcp__server__"
	}
	n := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, namespace+sep+name)
	if len(n) > maxToolName {
		return shorten(n, tool{name: name, namespace: namespace})
	}
	return n
}

// shorten makes room for a hash that tells tools with the same beginning apart.
func shorten(n string, id tool) string {
	h := sha256.Sum256([]byte(id.namespace + "\x00" + id.name))
	return strings.ToValidUTF8(n[:min(len(n), maxToolName-9)], "") + "_" + hex.EncodeToString(h[:4])
}

// ChatRequest translates the request. The names in dropped are types of tools, items and parts, or parameters.
func (dialect) ChatRequest(body map[string]any) (map[string]any, []string) {
	ts := newToolset(body)
	c := &conversation{ts: ts}
	if s, _ := body["instructions"].(string); strings.TrimSpace(s) != "" {
		c.system(s)
	}
	switch in := body["input"].(type) {
	case string:
		c.msgs = append(c.msgs, map[string]any{"role": "user", "content": in})
	case []any:
		for i, e := range in {
			if it, ok := e.(map[string]any); ok {
				c.item(i, it)
			}
		}
	}
	c.endOutputs()
	chat := map[string]any{"messages": c.msgs}
	if c.msgs == nil {
		chat["messages"] = []any{}
	}
	copyTo := func(to, from string) {
		if v := body[from]; v != nil {
			chat[to] = oai.Clone(v)
		}
	}
	for _, k := range []string{"model", "temperature", "top_p", "user", "metadata", "service_tier", "safety_identifier", "prompt_cache_key", "session_id", "conversation_id"} {
		copyTo(k, k)
	}
	copyTo("max_completion_tokens", "max_output_tokens")
	if r, _ := body["reasoning"].(map[string]any); r["effort"] != nil {
		chat["reasoning_effort"] = oai.Clone(r["effort"])
	}
	if t, _ := body["text"].(map[string]any); t != nil {
		if t["verbosity"] != nil {
			chat["verbosity"] = oai.Clone(t["verbosity"])
		}
		if f := responseFormat(t["format"]); f != nil {
			chat["response_format"] = f
		}
	}
	if stream, ok := body["stream"].(bool); ok {
		if chat["stream"] = stream; stream {
			chat["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	if n, _ := oai.Int(body["top_logprobs"]); n > 0 {
		ts.drop("top_logprobs")
	}
	if list, choice := ts.choose(body["tool_choice"]); len(list) > 0 { // the others are an error without tools
		chat["tools"] = list
		if choice != nil {
			chat["tool_choice"] = choice
		}
		copyTo("parallel_tool_calls", "parallel_tool_calls")
	}
	return chat, ts.dropped
}

func responseFormat(v any) map[string]any {
	f, _ := v.(map[string]any)
	switch f["type"] {
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		s := map[string]any{}
		for _, k := range []string{"name", "description", "schema", "strict"} {
			if f[k] != nil {
				s[k] = oai.Clone(f[k])
			}
		}
		return map[string]any{"type": "json_schema", "json_schema": s}
	}
	return nil
}

// choose returns the tools to offer and the tool_choice. Few servers know allowed_tools, so the others are left out instead.
func (s *toolset) choose(v any) (list []any, choice any) {
	named := func(o map[string]any) string {
		n, _ := o["name"].(string)
		ns, _ := o["namespace"].(string)
		if k := o["type"]; n == "" || k != "function" && k != "custom" {
			return ""
		}
		return s.name(ns, n)
	}
	switch c := v.(type) {
	case string:
		return s.list, c
	case map[string]any:
		if c["type"] != "allowed_tools" {
			if n := named(c); n != "" {
				return s.list, map[string]any{"type": "function", "function": map[string]any{"name": n}}
			}
			s.drop("tool_choice")
			return s.list, nil
		}
		allowed, _ := c["tools"].([]any)
		for i, name := range s.names {
			if slices.ContainsFunc(allowed, func(e any) bool {
				o, _ := e.(map[string]any)
				return named(o) == name || o["type"] == "namespace" && o["name"] == s.tools[name].namespace && o["name"] != ""
			}) {
				list = append(list, s.list[i])
			}
		}
		if mode, ok := c["mode"].(string); ok {
			return list, mode
		}
		return list, nil
	}
	return s.list, nil
}

// conversation collects the messages of a chat.
type conversation struct {
	ts      *toolset
	msgs    []any
	calling map[string]any // the assistant message whose calls have no output yet
	images  []any          // from outputs of tools. Only a user message can carry them, and it must wait for the last output
}

func (c *conversation) add(role string, content any) map[string]any {
	c.endOutputs()
	c.calling = nil
	m := map[string]any{"role": role, "content": content}
	c.msgs = append(c.msgs, m)
	return m
}

func (c *conversation) endOutputs() {
	if len(c.images) > 0 {
		c.msgs = append(c.msgs, map[string]any{"role": "user", "content": c.images})
		c.images = nil
	}
}

// system joins the texts that open the conversation in one message: many chat templates accept no second one.
func (c *conversation) system(content any) {
	if len(c.msgs) == 1 {
		first := c.msgs[0].(map[string]any)
		if a, b := oai.Text(first["content"]), oai.Text(content); first["role"] == "system" {
			first["content"] = strings.Trim(a+"\n\n"+b, "\n")
			return
		}
	}
	c.add("system", content)
}

// hostedCalls are calls that the client answers although the provider defines the tool: they are history like any other.
var hostedCalls = map[string]struct{ tool, args string }{
	"local_shell_call": {"local_shell", "action"}, "shell_call": {"shell", "action"}, "apply_patch_call": {"apply_patch", "operation"},
}

func (c *conversation) item(i int, it map[string]any) {
	kind, _ := it["type"].(string)
	id, _ := it["call_id"].(string)
	if id == "" {
		if id, _ = it["id"].(string); id == "" {
			id = "call_" + strconv.Itoa(i)
		}
	}
	name, _ := it["name"].(string)
	namespace, _ := it["namespace"].(string)
	switch kind {
	case "", "message":
		c.message(it)
	case "function_call":
		c.call(id, c.ts.name(namespace, name), text(it["arguments"]))
	case "custom_tool_call":
		c.call(id, c.ts.name(namespace, name), string(oai.Encode(map[string]any{"input": text(it["input"])})))
	case "local_shell_call", "shell_call", "apply_patch_call":
		h := hostedCalls[kind]
		c.call(id, h.tool, text(it[h.args]))
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "shell_call_output", "apply_patch_call_output":
		c.output(id, it["output"])
	case "reasoning": // models do not read the summary of an earlier turn
	case "additional_tools", "tool_search_output":
	default:
		c.ts.drop(kind)
	}
}

// text of a value that should be a string; anything else is given as JSON.
func text(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	}
	return string(oai.Encode(v))
}

func (c *conversation) message(it map[string]any) {
	role := oai.Role(it)
	parts := c.parts(it["content"])
	switch {
	case role == "":
		return
	case role == "assistant":
		// The guard has read each part on its own, so they must not become one word here: "12345" and "678Z" are an identifier.
		var l []string
		for _, p := range parts {
			if s, _ := p.(map[string]any)["text"].(string); s != "" {
				l = append(l, s)
			}
		}
		if l == nil {
			return
		}
		if c.calling != nil { // nothing may stand between a call and its output
			if prev, _ := c.calling["content"].(string); prev != "" {
				l = slices.Insert(l, 0, prev)
			}
			c.calling["content"] = strings.Join(l, "\n\n")
			return
		}
		c.add(role, strings.Join(l, "\n\n"))
	case len(parts) == 0:
	default:
		if role == "developer" {
			role = "system" // known to every chat template
		}
		content := any(parts)
		if t, ok := parts[0].(map[string]any)["text"].(string); ok && len(parts) == 1 {
			content = t
		}
		if role == "system" {
			c.system(content)
			return
		}
		c.add(role, content)
	}
}

func (c *conversation) call(id, name, args string) {
	if name == "" {
		return
	}
	if c.calling == nil {
		var last map[string]any
		if len(c.msgs) > 0 && len(c.images) == 0 {
			last, _ = c.msgs[len(c.msgs)-1].(map[string]any)
		}
		if last["role"] != "assistant" {
			last = c.add("assistant", nil)
		}
		c.calling = last
	}
	calls, _ := c.calling["tool_calls"].([]any)
	c.calling["tool_calls"] = append(calls, map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}})
}

func (c *conversation) output(id string, v any) {
	c.calling = nil
	out := ""
	if list, ok := v.([]any); ok {
		var l []string
		for _, e := range list {
			o, _ := e.(map[string]any)
			if s, ok := o["text"].(string); ok {
				l = append(l, s)
				continue
			}
			switch p := c.part(e).(type) {
			case map[string]any:
				c.images = append(c.images, p)
				l = append(l, "[attachment "+strconv.Itoa(len(c.images))+" of the next message]")
			default:
				if kind, _ := o["type"].(string); kind == "" {
					l = append(l, text(e)) // the streams of a shell
				}
			}
		}
		out = strings.Join(l, "\n")
	} else {
		out = text(v)
	}
	c.msgs = append(c.msgs, map[string]any{"role": "tool", "tool_call_id": id, "content": out})
}

func (c *conversation) parts(v any) []any {
	if s, ok := v.(string); ok {
		return []any{textPart(s)}
	}
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, e := range list {
		if p := c.part(e); p != nil {
			out = append(out, p)
		}
	}
	return out
}

func textPart(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// part translates one part of a content. It returns nil, without a type, for what a chat cannot carry.
func (c *conversation) part(e any) any {
	p, _ := e.(map[string]any)
	if s, ok := p["text"].(string); ok {
		return textPart(s)
	}
	if s, ok := p["refusal"].(string); ok {
		return textPart(s)
	}
	kind, _ := p["type"].(string)
	switch kind {
	case "input_image":
		url, _ := p["image_url"].(string)
		if o, ok := p["image_url"].(map[string]any); ok {
			url, _ = o["url"].(string)
		}
		if url != "" {
			img := map[string]any{"url": url}
			switch p["detail"] {
			case "low", "high", "auto":
				img["detail"] = p["detail"]
			case "original":
				img["detail"] = "high"
			}
			return map[string]any{"type": "image_url", "image_url": img}
		}
	case "input_file":
		if data, _ := p["file_data"].(string); data != "" {
			f := map[string]any{"file_data": data}
			if n, ok := p["filename"].(string); ok {
				f["filename"] = n
			}
			return map[string]any{"type": "file", "file": f}
		}
	case "input_audio":
		if a, ok := p["input_audio"].(map[string]any); ok {
			return map[string]any{"type": kind, kind: oai.Clone(a)}
		}
		url, _ := p["audio_url"].(string)
		if meta, data, ok := strings.Cut(url, ";base64,"); ok {
			format, _, _ := strings.Cut(meta[strings.LastIndexByte(meta, '/')+1:], ";")
			switch format {
			case "mpeg":
				format = "mp3"
			case "x-wav", "wave":
				format = "wav"
			}
			return map[string]any{"type": kind, kind: map[string]any{"data": data, "format": format}}
		}
	}
	c.ts.drop(kind)
	return nil
}
