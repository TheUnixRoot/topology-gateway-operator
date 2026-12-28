// Package responses implements the OpenAI Responses API as a dialect of the gateway. The gateway keeps no conversations: every
// request has to bring its whole input, as coding agents do.
package responses

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/guard"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/protocol"
)

// Dialect is the Responses API.
var Dialect protocol.Dialect = dialect{}

type dialect struct{}

func (dialect) Name() string             { return config.DialectResponses }
func (dialect) Endpoint() guard.Endpoint { return guard.EndpointResponses }

// Error codes of Validate.
const (
	codePrevious   = "unsupported_previous_response_id"
	codeConv       = "unsupported_conversation"
	codeBackground = "unsupported_background"
	codeTemplate   = "unsupported_prompt_template"
	codeReference  = "unsupported_item_reference"
	codeFile       = "unsupported_file_reference"
)

func refuse(code, param, msg string) *oai.Error {
	return &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: code, Message: msg, Extra: map[string]any{"param": param}}
}

// Validate refuses a body of the wrong shape and everything that names a state or a file that only the provider can see: the
// conversation would be incomplete, and the guard could not read it.
func (dialect) Validate(body map[string]any) *oai.Error {
	for _, f := range []struct{ key, code, msg string }{
		{"previous_response_id", codePrevious, "This gateway stores no responses. Send the whole conversation in input instead of previous_response_id."},
		{"conversation", codeConv, "This gateway stores no conversations. Send the whole conversation in input."},
		{"prompt", codeTemplate, "Prompt templates are stored by the provider and cannot be inspected. Send the text in instructions or input."},
	} {
		if body[f.key] != nil {
			return refuse(f.code, f.key, f.msg)
		}
	}
	if v := body["background"]; v != nil && v != false {
		return refuse(codeBackground, "background", "This gateway stores no responses, so it cannot run them in the background.")
	}
	for _, k := range []string{"model", "instructions"} {
		if _, ok := body[k].(string); !ok && body[k] != nil {
			return refuse("invalid_"+k, k, k+" must be a string.")
		}
	}
	for _, k := range []string{"stream", "store", "parallel_tool_calls"} {
		if _, ok := body[k].(bool); !ok && body[k] != nil {
			return refuse("invalid_"+k, k, k+" must be a boolean.")
		}
	}
	// The cost guard would not see a limit in a string. For one below 1, which some servers read as "no limit", it would count the default.
	if n, ok := body["max_output_tokens"].(json.Number); body["max_output_tokens"] != nil {
		if i, err := n.Int64(); !ok || err != nil || i < 1 {
			return refuse("invalid_max_output_tokens", "max_output_tokens", "max_output_tokens must be an integer greater than 0.")
		}
	}
	for _, k := range []string{"temperature", "top_p"} {
		if _, ok := oai.Int(body[k]); !ok && body[k] != nil {
			return refuse("invalid_"+k, k, k+" must be a number.")
		}
	}
	for _, k := range []string{"text", "reasoning", "metadata"} {
		if _, ok := body[k].(map[string]any); !ok && body[k] != nil {
			return refuse("invalid_"+k, k, k+" must be an object.")
		}
	}
	switch body["tool_choice"].(type) {
	case nil, string, map[string]any:
	default:
		return refuse("invalid_tool_choice", "tool_choice", "tool_choice must be a string or an object.")
	}
	if e := validateTools(body["tools"], "tools"); e != nil {
		return e
	}
	return validateInput(body["input"])
}

func validateTools(v any, param string) *oai.Error {
	list, ok := v.([]any)
	if !ok && v != nil {
		return refuse("invalid_tools", param, "tools must be an array of tool objects.")
	}
	for _, e := range list {
		t, _ := e.(map[string]any)
		kind, _ := t["type"].(string)
		if kind == "" {
			return refuse("invalid_tools", param, "Every tool must be an object with a type.")
		}
		if name, _ := t["name"].(string); name == "" && (kind == "function" || kind == "custom" || kind == "namespace") {
			return refuse("invalid_tools", param, "Tools of the types function, custom and namespace need a name.")
		}
		if kind == "namespace" {
			if e := validateTools(t["tools"], param); e != nil {
				return e
			}
		}
	}
	return nil
}

func validateInput(v any) *oai.Error {
	list, ok := v.([]any)
	if _, text := v.(string); text {
		return nil
	}
	if !ok || len(list) == 0 {
		return refuse("invalid_input", "input", "input must be a string or a non-empty array of items.")
	}
	for _, e := range list {
		it, _ := e.(map[string]any)
		if it == nil {
			return refuse("invalid_input", "input", "Every item of input must be an object.")
		}
		kind, ok := it["type"].(string)
		if !ok && it["type"] != nil {
			return refuse("invalid_input", "input", "The type of an item must be a string.")
		}
		if kind == "item_reference" || kind == "" && it["role"] == nil && it["id"] != nil {
			return refuse(codeReference, "input", "This gateway stores no items. Send the item itself instead of a reference.")
		}
		if kind == "" || kind == "message" {
			if !slices.Contains([]string{"user", "assistant", "system", "developer"}, oai.Role(it)) {
				return refuse("invalid_input", "input", "A message needs one of the roles user, assistant, system and developer.")
			}
			switch it["content"].(type) {
			case string, []any:
			default:
				return refuse("invalid_input", "input", "The content of a message must be a string or an array of parts.")
			}
		}
		for _, k := range []string{"content", "output"} {
			if e := validateParts(it[k]); e != nil {
				return e
			}
		}
		if kind == "additional_tools" || kind == "tool_search_output" { // those of mcp_list_tools have no type
			if e := validateTools(it["tools"], "input"); e != nil {
				return e
			}
		}
	}
	return nil
}

// validateParts refuses files that the provider would fetch: the guard cannot read them, and they may be anything. Images by URL
// are accepted, as in chat completions, and so are the contents of files, which the guard inspects.
func validateParts(v any) *oai.Error {
	if one, ok := v.(map[string]any); ok { // the screenshot of a computer call
		v = []any{one}
	}
	list, _ := v.([]any)
	for _, e := range list {
		p, _ := e.(map[string]any)
		if p == nil {
			return refuse("invalid_input", "input", "Every part of a content must be an object.")
		}
		for _, k := range []string{"file_id", "file_url", "video_id", "video_url"} {
			if p[k] != nil {
				return refuse(codeFile, "input", "This gateway cannot inspect files that it does not get. Send the content in file_data or a data: URL.")
			}
		}
		if u, ok := p["audio_url"].(string); p["audio_url"] != nil && (!ok || len(u) < 5 || !strings.EqualFold(u[:5], "data:")) {
			return refuse(codeFile, "input", "audio_url must be a data: URL.")
		}
		data, ok := p["file_data"].(string)
		if !ok && p["type"] == "input_file" {
			return refuse(codeFile, "input", "input_file needs its content in file_data.")
		}
		if guard.UnreadableText("", data) {
			return refuse("invalid_input", "input", "The text in file_data is not valid base64, so this gateway cannot inspect it.")
		}
	}
	return nil
}

// Prepare turns off the storage of the provider, where original values and prompts of the gateway would stay for weeks. Without it
// a reasoning item is only known by its encrypted or its plain content; the provider answers 404 to the ones that have neither.
func (dialect) Prepare(body map[string]any) {
	body["store"] = false
	list, _ := body["input"].([]any)
	lost := func(e any) bool {
		it, _ := e.(map[string]any)
		if it["type"] != "reasoning" {
			return false
		}
		sealed, _ := it["encrypted_content"].(string)
		plain, _ := it["content"].([]any)
		return sealed == "" && len(plain) == 0
	}
	if slices.ContainsFunc(list, lost) {
		body["input"] = slices.DeleteFunc(slices.Clone(list), lost)
	}
}

// Compose hands the texts that open and close the prompt to cards.Compose, as the chat that they are, and puts the result back. So
// both APIs get the same prompt, and nothing is ever inserted between two items.
func (dialect) Compose(body map[string]any, p cards.Prompt, s cards.Selection) {
	instructions, ok := body["instructions"].(string)
	if !ok && body["instructions"] != nil {
		return // the backend rejects it
	}
	var list []any
	switch in := body["input"].(type) {
	case string:
		list = []any{map[string]any{"role": "user", "content": in}}
	case []any:
		list = slices.Clone(in)
	default:
		return
	}
	var msgs []any
	at := []int{} // where each message comes from; -1 is instructions
	if strings.TrimSpace(instructions) != "" {
		msgs, at = append(msgs, map[string]any{"role": "system", "content": instructions}), append(at, -1)
	}
	for i := 0; i < len(list) && isSystem(list[i]); i++ {
		msgs, at = append(msgs, list[i]), append(at, i)
	}
	for i := len(list) - 1; i >= 0; i-- {
		if m := message(list[i]); oai.Role(m) == "user" {
			msgs, at = append(msgs, m), append(at, i)
			break
		}
	}
	chat := map[string]any{"messages": msgs}
	cards.Compose(chat, p, s)
	out, _ := chat["messages"].([]any)
	if len(out) > len(at) { // a system message of its own
		at = append([]int{-1}, at...)
	}
	for i, e := range out {
		m := e.(map[string]any)
		if at[i] < 0 {
			body["instructions"] = m["content"]
			continue
		}
		if parts, ok := m["content"].([]any); ok {
			m = maps.Clone(m)
			parts = slices.Clone(parts)
			for j, e := range parts {
				if q, _ := e.(map[string]any); q["type"] == "text" {
					q = maps.Clone(q)
					q["type"] = "input_text"
					parts[j] = q
				}
			}
			m["content"] = parts
		}
		list[at[i]] = m
	}
	if _, text := body["input"].(string); text {
		body["input"] = list[0].(map[string]any)["content"]
		return
	}
	body["input"] = list
}

// message returns an item when it is a message, or nil.
func message(e any) map[string]any {
	it, _ := e.(map[string]any)
	if t := it["type"]; t != nil && t != "" && t != "message" {
		return nil
	}
	return it
}

func isSystem(e any) bool {
	r := oai.Role(message(e))
	return r == "system" || r == "developer"
}
