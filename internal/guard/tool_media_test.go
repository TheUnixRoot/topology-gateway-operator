package guard

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// The letters of this image contain "hiv" as a word, as those of about every third image of 1 MB do, and an account number.
var wordyPNG = b64("\x89PNG\r\n\x1a\n\x00\x00\x00\x00") + strings.Repeat("AP8H", 100) + "/hiv+/ES9121000418450200051332+" + strings.Repeat("AP8H", 100) + "A"

// The image that the image generation tool of the Responses API made comes back in the history.
func TestGeneratedImagesAreNotReadAsText(t *testing.T) {
	if _, enc := base64Payload(wordyPNG); enc == nil {
		t.Fatal("the image is no base64")
	}
	e := engine(t, nil)
	body := func(typ, result string) map[string]any {
		return map[string]any{"input": []any{map[string]any{"role": "user", "content": "Mail it to ana@example.com"}, map[string]any{"type": typ, "id": "ig_1", "status": "completed", "result": result}}}
	}
	in := e.Inspect(body("image_generation_call", wordyPNG), EndpointResponses)
	if got := in.Redacted["input"].([]any)[1].(map[string]any)["result"]; in.Art9 || got != wordyPNG || !reflect.DeepEqual(in.PII, map[string]int{TypeEmail: 1}) {
		t.Errorf("Art. 9 score %.2f %v, PII %v, changed %v", in.Art9Score, in.Art9Categories, in.PII, got != wordyPNG)
	}
	if n := WorstCase(body("image_generation_call", wordyPNG+strings.Repeat("AP8H", 250_000)), EndpointResponses).InputTokens; n > 2*mediaTokens {
		t.Errorf("the image counts as %d tokens", n)
	}
	// A result of any other kind, or without the bytes of an image, is text.
	path := "customers/12345678Z/paciente/con/vih" + strings.Repeat("/reports/for/the/year", 12)
	path += strings.Repeat("a", (4-len(path)%4)%4)
	for _, typ := range []string{"image_generation_call", "other_call"} {
		if in := e.Inspect(body(typ, "The patient 12345678Z has HIV."), EndpointResponses); !in.Art9 || in.PII[TypeDNI] != 1 {
			t.Errorf("%s: %.2f %v", typ, in.Art9Score, in.PII)
		}
	}
	if in := e.Inspect(body("other_call", path), EndpointResponses); !in.Art9 || in.PII[TypeDNI] != 1 {
		t.Errorf("path: %.2f %v", in.Art9Score, in.PII)
	}
}

// MCP servers send an image as {"type":"image","data":...} and a file as {"blob":...}. Agents often put that into the output as a string.
func TestImagesOfMCPAreNotReadAsText(t *testing.T) {
	e := engine(t, nil)
	image := []any{map[string]any{"type": "image", "data": wordyPNG, "mimeType": "image/png"}}
	blob := []any{map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///a.png", "blob": wordyPNG, "mimeType": "image/png"}}}
	for name, output := range map[string]any{
		"image": image, "blob": blob, "image as a string": string(oai.Encode(image)), "blob as a string": string(oai.Encode(blob)),
	} {
		for ep, body := range map[Endpoint]map[string]any{
			EndpointResponses: {"input": []any{map[string]any{"role": "user", "content": "Mail it to ana@example.com"}, map[string]any{"type": "function_call_output", "call_id": "c", "output": output}}},
			EndpointMessages:  {"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Mail it to ana@example.com"}, map[string]any{"type": "tool_result", "tool_use_id": "c", "content": output}}}}},
		} {
			in := e.Inspect(body, ep)
			if in.Art9 || !strings.Contains(string(oai.Encode(in.Redacted)), wordyPNG) || !reflect.DeepEqual(in.PII, map[string]int{TypeEmail: 1}) {
				t.Errorf("%s, %s: Art. 9 score %.2f %v, PII %v", ep, name, in.Art9Score, in.Art9Categories, in.PII)
			}
		}
	}
	// What is no media is read, also in the same places.
	path := "customers/12345678Z/paciente/con/vih" + strings.Repeat("/reports/for/the/year", 12)
	path += strings.Repeat("a", (4-len(path)%4)%4)
	for _, key := range []string{"data", "blob"} {
		for _, output := range []any{map[string]any{key: path}, fmt.Sprintf(`{"%s":"%s"}`, key, path)} {
			in := e.Inspect(map[string]any{"input": []any{map[string]any{"type": "function_call_output", "call_id": "c", "output": output}}}, EndpointResponses)
			if !in.Art9 || in.PII[TypeDNI] != 1 {
				t.Errorf("%s, %T: %.2f %v", key, output, in.Art9Score, in.PII)
			}
		}
	}
}
