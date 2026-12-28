package messages

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Validate checks what the guard, the router and the translation rely on, and leaves the rest to the backend.
//
// It refuses what lives on the servers of the provider, or is fetched by them: the guard cannot read it, any backend may get the
// next request, and the markers of redacted values only mean something inside one request. Images by URL are the exception, as in
// chat completions: nothing inspects the content of an image anyway.
func (dialect) Validate(body map[string]any) *oai.Error {
	if n, ok := body["max_tokens"].(json.Number); body["max_tokens"] == nil {
		return invalid("invalid_max_tokens", "max_tokens: Field required")
	} else if i, err := n.Int64(); !ok || err != nil || i < 1 {
		return invalid("invalid_max_tokens", "max_tokens: Input should be an integer greater than 0")
	}
	return ValidateCount(body)
}

// ValidateCount is Validate for /v1/messages/count_tokens, whose requests have no max_tokens.
func ValidateCount(body map[string]any) *oai.Error {
	if _, ok := body["stream"].(bool); !ok && body["stream"] != nil {
		return invalid("invalid_stream", "stream: Input should be a valid boolean")
	}
	for _, k := range []string{"container", "mcp_servers", "thread"} {
		if l, isList := body[k].([]any); body[k] != nil && (!isList || len(l) > 0) {
			return invalid("unsupported_field", k+": this gateway keeps no state and cannot inspect what the provider holds or fetches")
		}
	}
	if e := validContent("system", body["system"], true); e != nil {
		return e
	}
	if e := validTools(body); e != nil {
		return e
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) == 0 {
		return invalid("invalid_messages", "messages: a non-empty list of messages is required")
	}
	for i, v := range msgs {
		at := fmt.Sprintf("messages.%d", i)
		m, ok := v.(map[string]any)
		if !ok {
			return invalid("invalid_messages", at+": Input should be an object")
		}
		role := oai.Role(m)
		if role != "user" && role != "assistant" && role != "system" { // system: instructions in the middle of a conversation
			return invalid("invalid_messages", at+".role: Input should be 'user', 'assistant' or 'system'")
		}
		if m["content"] == nil && !(role == "system" && m["output_config"] != nil) {
			return invalid("invalid_messages", at+".content: Field required")
		}
		if e := validContent(at+".content", m["content"], true); e != nil {
			return e
		}
	}
	return nil
}

func invalid(code, message string) *oai.Error {
	return &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: code, Message: message}
}

// maxPath bounds the nesting of blocks: a path grows by one element per level, and real ones have three levels.
const maxPath = 200

func validTools(body map[string]any) *oai.Error {
	l, ok := body["tools"].([]any)
	if !ok && body["tools"] != nil {
		return invalid("invalid_tools", "tools: Input should be a valid list")
	}
	for i, v := range l {
		t, ok := v.(map[string]any)
		if !ok {
			return invalid("invalid_tools", fmt.Sprintf("tools.%d: Input should be an object", i))
		}
		if isCustom(t) && str(t, "name") == "" {
			return invalid("invalid_tools", fmt.Sprintf("tools.%d.name: Field required", i))
		}
	}
	if c, ok := body["tool_choice"].(map[string]any); body["tool_choice"] != nil && (!ok || str(c, "type") == "") {
		return invalid("invalid_tools", "tool_choice: Input should be an object with a type")
	}
	return nil
}

// validContent checks a string or a list of blocks. Blocks of unknown types pass: the guard reads them like everything else. need
// says that the blocks are required to have a type, which the results of server tools have not everywhere.
func validContent(at string, content any, need bool) *oai.Error {
	if len(at) > maxPath {
		return invalid("invalid_messages", at[:maxPath]+"...: content blocks are nested too deeply")
	}
	list, ok := content.([]any)
	if !ok {
		if _, isText := content.(string); isText || content == nil {
			return nil
		}
		return invalid("invalid_messages", at+": Input should be a string or a list of content blocks")
	}
	for i, v := range list {
		b, ok := v.(map[string]any)
		if ok = ok && str(b, "type") != ""; !ok && need {
			return invalid("invalid_messages", fmt.Sprintf("%s.%d: Input should be a content block with a type", at, i))
		}
		if e := validBlock(fmt.Sprintf("%s.%d", at, i), b); e != nil {
			return e
		}
	}
	return nil
}

func validBlock(at string, b map[string]any) *oai.Error {
	missing := func(key string) *oai.Error {
		return invalid("invalid_messages", at+"."+key+": Field required, with a valid value")
	}
	switch b["type"] {
	case "text":
		if _, ok := b["text"].(string); !ok {
			return missing("text")
		}
	case "tool_use":
		if str(b, "id") == "" {
			return missing("id")
		}
		if str(b, "name") == "" {
			return missing("name")
		}
		if _, ok := b["input"].(map[string]any); !ok {
			return missing("input")
		}
		return nil
	case "tool_result":
		if str(b, "tool_use_id") == "" {
			return missing("tool_use_id")
		}
		return validContent(at+".content", b["content"], true)
	case "container_upload":
		return invalid("unsupported_file", at+": this gateway cannot inspect files that the provider holds. Send the content instead")
	case "image", "document":
		return validSource(at, b)
	}
	switch c := b["content"].(type) { // the results of server tools hold documents
	case []any:
		return validContent(at+".content", c, false)
	case map[string]any:
		return validBlock(at+".content", c)
	}
	return nil
}

func validSource(at string, b map[string]any) *oai.Error {
	src, _ := b["source"].(map[string]any)
	image := b["type"] == "image"
	text := func(key string) *oai.Error {
		if str(src, key) == "" {
			return invalid("invalid_messages", at+".source."+key+": Field required")
		}
		return nil
	}
	switch kind := str(src, "type"); {
	case kind == "base64" && guard.UnreadableText(str(src, "media_type"), str(src, "data")):
		return invalid("invalid_messages", at+".source.data: this text is not valid base64, so the gateway cannot inspect it")
	case kind == "base64", kind == "text" && !image:
		return text("data")
	case kind == "url" && image:
		return text("url")
	case kind == "content" && !image:
		return validContent(at+".source.content", src["content"], true)
	case kind == "":
		return text("type")
	}
	return invalid("unsupported_file", at+".source: this gateway cannot inspect files that the provider holds or fetches. Send the content instead")
}
