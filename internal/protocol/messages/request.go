package messages

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// noEquivalent are the fields that chat completions lack, or that some servers of that API refuse: vLLM takes top_k and
// reasoning_effort, OpenAI rejects the first always and the second for models that do not reason. metadata identifies the user, and
// only the provider that asked for it may have it.
var noEquivalent = []string{"compaction", "context_management", "fallbacks", "inference_geo", "metadata", "safeguards", "service_tier", "speed", "thinking", "top_k"}

// providerTools are the families of tools that run on the servers of the provider, or that only its models know how to use. Their
// types end in a date. The names in the list are ours: a type is text of the client.
var providerTools = []string{"advisor", "browser", "code_execution", "computer", "mcp_toolset", "tool_search", "wait", "web_fetch", "web_search"}

// translation of one request.
type translation struct {
	msgs    []any
	system  []string
	dropped map[string]bool
}

func (dialect) ChatRequest(body map[string]any) (chat map[string]any, dropped []string) {
	t := &translation{msgs: []any{}, dropped: map[string]bool{}}
	chat = map[string]any{}
	if v, ok := body["model"].(string); ok {
		chat["model"] = v
	}
	for _, k := range []string{"max_tokens", "temperature", "top_p"} {
		if n, ok := body[k].(json.Number); ok {
			chat[k] = n
		}
	}
	for _, k := range noEquivalent {
		if body[k] != nil {
			t.dropped[k] = true
		}
	}
	if v, ok := body["stream"].(bool); ok {
		chat["stream"] = v
		if v {
			chat["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	if l, _ := body["stop_sequences"].([]any); len(l) > 0 {
		stop := make([]any, 0, len(l))
		for _, s := range l {
			if s, ok := s.(string); ok {
				stop = append(stop, s)
			}
		}
		chat["stop"] = stop
	}
	t.tools(body, chat)
	t.output(body, chat)
	t.messages(body)
	chat["messages"] = t.msgs
	return chat, slices.Sorted(maps.Keys(t.dropped))
}

// output translates the format of the answer.
func (t *translation) output(body, chat map[string]any) {
	o, _ := body["output_config"].(map[string]any)
	if o["effort"] != nil {
		t.dropped["effort"] = true
	}
	f, _ := o["format"].(map[string]any)
	if f == nil {
		f, _ = body["output_format"].(map[string]any) // its name during the beta
	}
	if schema, ok := f["schema"].(map[string]any); ok && f["type"] == "json_schema" {
		// Without "strict": OpenAI then refuses optional properties, which are fine here.
		chat["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "schema": oai.Clone(schema)}}
	}
}

func isCustom(tool map[string]any) bool { return tool["type"] == nil || tool["type"] == "custom" }

func (t *translation) tools(body, chat map[string]any) {
	l, _ := body["tools"].([]any)
	var out []any
	names := map[string]bool{}
	for _, v := range l {
		tool, _ := v.(map[string]any)
		f := t.function(tool)
		if f == nil {
			continue
		}
		names[f["name"].(string)] = true
		out = append(out, map[string]any{"type": "function", "function": f})
	}
	if len(out) == 0 {
		return // tool_choice without tools is an error
	}
	chat["tools"] = out
	c, _ := body["tool_choice"].(map[string]any)
	switch c["type"] {
	case "auto", "none":
		chat["tool_choice"] = c["type"]
	case "any":
		chat["tool_choice"] = "required"
	case "tool":
		if n := chatName(str(c, "name")); names[n] {
			chat["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": n}}
		}
	}
	if c["disable_parallel_tool_use"] == true {
		chat["parallel_tool_calls"] = false
	}
}

// function returns the definition of a tool, or nil when it cannot be offered to other models.
func (t *translation) function(tool map[string]any) map[string]any {
	name, kind := str(tool, "name"), str(tool, "type")
	f := map[string]any{"name": chatName(name)}
	if isCustom(tool) {
		if name == "" {
			t.dropped["tool"] = true
			return nil
		}
		if d := str(tool, "description"); d != "" {
			f["description"] = d
		}
		schema, _ := oai.Clone(tool["input_schema"]).(map[string]any)
		if schema == nil {
			schema = map[string]any{}
		}
		if schema["type"] == nil {
			schema["type"] = "object"
		}
		if schema["properties"] == nil {
			schema["properties"] = map[string]any{}
		}
		f["parameters"] = schema
		return f
	}
	// Tools that the client runs, and whose schema only Claude knows.
	for prefix, own := range clientTools {
		if strings.HasPrefix(kind, prefix) && name != "" {
			f["description"], f["parameters"] = own.description, own.parameters()
			return f
		}
	}
	for _, family := range providerTools {
		if strings.HasPrefix(kind, family) {
			t.dropped[family] = true
			return nil
		}
	}
	t.dropped["tool"] = true
	return nil
}

type clientTool struct {
	description string
	required    []any
	properties  map[string]string // name: type, and a description
	commands    []any
}

var clientTools = map[string]clientTool{
	"bash_": {
		description: "Run a command in a persistent bash session and return its output.",
		properties:  map[string]string{"command": "string: The command to run. Required unless restart is true.", "restart": "boolean: Set to true to restart the session."},
	},
	"text_editor_": {
		description: "View and edit text files. view shows a file with line numbers, or lists a directory; create writes a new file; " +
			"str_replace replaces a text that occurs exactly once; insert adds text after a line.",
		required: []any{"command", "path"},
		commands: []any{"view", "create", "str_replace", "insert"},
		properties: map[string]string{
			"path": "string: The file or directory.", "view_range": "array: The first and the last line to view, from 1. -1 is the end of the file.",
			"file_text": "string: The content of the new file, for create.", "old_str": "string: The text to replace, exactly as it is in the file.",
			"new_str": "string: The text to put in its place.", "insert_line": "integer: The line after which to insert. 0 is the beginning.", "insert_text": "string: The text to insert.",
		},
	},
	"memory_": {
		description: "Read and write files below /memories, which persist between conversations. Look there before you start a task.",
		required:    []any{"command"},
		commands:    []any{"view", "create", "str_replace", "insert", "delete", "rename"},
		properties: map[string]string{
			"path": "string: The file or directory, for every command but rename.", "view_range": "array: The first and the last line to view.",
			"file_text": "string: The content of the new file, for create.", "old_str": "string: The text to replace.", "new_str": "string: The text to put in its place.",
			"insert_line": "integer: The line after which to insert.", "insert_text": "string: The text to insert.",
			"old_path": "string: The current path, for rename.", "new_path": "string: The new path, for rename.",
		},
	},
}

func (c clientTool) parameters() map[string]any {
	props := map[string]any{}
	for name, p := range c.properties {
		kind, description, _ := strings.Cut(p, ": ")
		props[name] = map[string]any{"type": kind, "description": description}
		if kind == "array" {
			props[name].(map[string]any)["items"] = map[string]any{"type": "integer"}
		}
	}
	if c.commands != nil {
		props["command"] = map[string]any{"type": "string", "enum": slices.Clone(c.commands)}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if c.required != nil {
		schema["required"] = slices.Clone(c.required)
	}
	return schema
}

// maxName is the longest name of a function in the OpenAI API. Here names have up to 128 characters, and those of MCP tools use
// them. The adapter knows the way back.
const maxName = 64

func chatName(name string) string {
	if len(name) <= maxName {
		return name
	}
	h := sha256.Sum256([]byte(name))
	return strings.ToValidUTF8(name[:maxName-9], "") + "_" + hex.EncodeToString(h[:4])
}

func (t *translation) messages(body map[string]any) {
	for _, b := range blocks(body["system"]) {
		if !isAttribution(b) { // meant for Anthropic, and in some versions different in every request
			t.system = append(t.system, texts(t.parts(b)))
		}
	}
	msgs := oai.Messages(body)
	lastUser := -1
	for i, m := range msgs {
		if oai.Role(m) == "user" {
			lastUser = i
		}
	}
	for i, m := range msgs {
		switch oai.Role(m) {
		case "user":
			t.user(m["content"])
		case "assistant":
			t.assistant(m["content"])
		case "system":
			s := texts(t.parts(blocks(m["content"])...))
			switch {
			case s == "", m["clear_at"] == "next_user_message" && i < lastUser: // no longer in force
			case len(t.msgs) == 0:
				t.system = append(t.system, s)
			default:
				// The templates of some models fail for a system message that is not the first one. Claude Code does the same for
				// servers that refuse it.
				t.say("user", []any{textBlock("<system-reminder>\n" + s + "\n</system-reminder>")})
			}
		}
	}
	if last, ok := at(t.msgs, -1); ok && last["role"] == "assistant" {
		t.dropped["prefill"] = true // servers start a new answer instead of continuing this one
	}
	if s := join(t.system); s != "" {
		t.msgs = slices.Insert(t.msgs, 0, any(map[string]any{"role": "system", "content": s}))
	}
}

func at(msgs []any, i int) (map[string]any, bool) {
	if i += len(msgs); i < 0 {
		return nil, false
	}
	m, ok := msgs[i].(map[string]any)
	return m, ok
}

// user puts the results of tools first, as messages of their own that directly follow the calls.
func (t *translation) user(content any) {
	var rest, results []any
	for _, v := range blocks(content) {
		b, _ := v.(map[string]any)
		if b["type"] != "tool_result" {
			rest = append(rest, t.parts(b)...)
			continue
		}
		var text, images []any
		for _, p := range t.parts(blocks(b["content"])...) {
			if p.(map[string]any)["type"] == "text" {
				text = append(text, p)
			} else {
				images = append(images, p)
			}
		}
		s := texts(text)
		if b["is_error"] == true || b["status"] == "failed" {
			s = strings.TrimSpace("The tool failed. " + s)
		}
		if len(images) > 0 { // most servers only take text from tools
			s = join([]string{s, "The images of this result are in the next message of the user."})
			results = append(append(results, textBlock("Images of the tool result "+str(b, "tool_use_id")+":")), images...)
		}
		n := len(t.msgs)
		if last, _ := at(t.msgs, -1); n > 1 && last["role"] == "user" { // results of one turn in several messages
			if prev, _ := at(t.msgs, -2); prev["role"] == "tool" {
				n--
			}
		}
		t.msgs = slices.Insert(t.msgs, n, any(map[string]any{"role": "tool", "tool_call_id": str(b, "tool_use_id"), "content": s}))
	}
	t.say("user", append(results, rest...))
}

func (t *translation) assistant(content any) {
	var parts, calls []any
	for _, v := range blocks(content) {
		b, _ := v.(map[string]any)
		if b["type"] != "tool_use" {
			parts = append(parts, t.parts(b)...)
			continue
		}
		args := "{}"
		if b["input"] != nil {
			args = string(oai.Encode(b["input"]))
		}
		calls = append(calls, map[string]any{"id": str(b, "id"), "type": "function", "function": map[string]any{"name": chatName(str(b, "name")), "arguments": args}})
	}
	if s := texts(parts); s != "" || calls != nil {
		m := map[string]any{"role": "assistant", "content": s}
		if calls != nil {
			m["tool_calls"] = calls
		}
		if prev, ok := at(t.msgs, -1); ok && prev["role"] == "assistant" && prev["tool_calls"] == nil {
			m["content"] = join([]string{str(prev, "content"), s})
			t.msgs = t.msgs[:len(t.msgs)-1]
		}
		t.msgs = append(t.msgs, m)
	}
}

// say adds a message of the user. Consecutive ones are one turn, and some templates insist on that.
func (t *translation) say(role string, parts []any) {
	if len(parts) == 0 {
		return
	}
	m := map[string]any{"role": role}
	if prev, ok := at(t.msgs, -1); ok && prev["role"] == role {
		parts = append(blocks(prev["content"]), parts...)
		m = prev
	} else {
		t.msgs = append(t.msgs, m)
	}
	m["content"] = parts
	if !slices.ContainsFunc(parts, func(p any) bool { return p.(map[string]any)["type"] != "text" }) {
		m["content"] = texts(parts)
	}
}

// texts joins the text parts of a content.
func texts(parts []any) string {
	l := make([]string, 0, len(parts))
	for _, p := range parts {
		if m := p.(map[string]any); m["type"] == "text" {
			l = append(l, str(m, "text"))
		}
	}
	return join(l)
}

func join(l []string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(l), func(s string) bool { return s == "" }), "\n\n")
}

// parts translates blocks to new parts of type text and image_url.
func (t *translation) parts(list ...any) (out []any) {
	text := func(s ...string) {
		if s := join(s); s != "" {
			out = append(out, textBlock(s))
		}
	}
	for _, v := range list {
		b, _ := v.(map[string]any)
		src, _ := b["source"].(map[string]any)
		switch b["type"] {
		case "text":
			text(str(b, "text"))
		case "thinking", "redacted_thinking": // only for the model that wrote them
		case "image":
			url := str(src, "url")
			if data := str(src, "data"); src["type"] == "base64" && data != "" {
				url = "data:" + str(src, "media_type") + ";base64," + data
			}
			if url == "" {
				t.dropped["image"] = true
				continue
			}
			out = append(out, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		case "document":
			text(str(b, "title"), str(b, "context"))
			switch src["type"] {
			case "text":
				text(str(src, "data"))
			case "content":
				out = append(out, t.parts(blocks(src["content"])...)...)
			default: // PDF: servers of open models refuse the request
				t.dropped["document"] = true
				text("(This document has a format that cannot be read here.)")
			}
		case "search_result":
			text(str(b, "title"), str(b, "source"))
			out = append(out, t.parts(blocks(b["content"])...)...)
		case "tool_reference":
			text("The tool " + chatName(str(b, "tool_name")) + " is available.")
		case "compaction": // the summary of what came before
			text(str(b, "content"))
		default: // what server tools did in an earlier turn, and blocks from the future
			t.dropped["content_block"] = true
			text(readable(b)...)
		}
	}
	return out
}

// readable collects the texts of a block that has no translation.
func readable(v any) (l []string) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			l = append(l, readable(e)...)
		}
	case map[string]any:
		for _, k := range []string{"title", "url", "query", "code", "command", "text", "stdout", "stderr"} {
			if s := str(x, k); s != "" {
				l = append(l, s)
			}
		}
		for _, k := range []string{"input", "content", "source"} {
			if s, ok := x[k].(string); ok && k == "content" {
				l = append(l, s)
			}
			l = append(l, readable(x[k])...)
		}
		if x["type"] == "text" { // the source of a document
			l = append(l, str(x, "data"))
		}
	}
	return l
}
