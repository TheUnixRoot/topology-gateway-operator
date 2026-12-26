package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// toolResult is the turn after a tool call. Its content is usually a JSON document in a string, with the letters outside ASCII escaped.
func toolResult(content string) map[string]any {
	return map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "Summarise the record for the kubernetes cluster"},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "a", "type": "function", "function": map[string]any{"name": "read", "arguments": "{}"}}}},
		map[string]any{"role": "tool", "tool_call_id": "a", "content": content}}}
}

func TestEscapedTextIsInspected(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, nil, backend(m))
	if err := r.srv.snap.Load().router.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.forget()
	pii := `{"note": "Customer:\n` + dni + `\n` + iban + `\t` + apiKey + `\n` + email + `"}`
	for path, body := range map[string]any{
		"/v1/chat/completions":   toolResult(pii),
		"/v1/systemone":          decision(pii),
		"/v1/images/generations": map[string]any{"prompt": pii},
		"/v1/batches":            map[string]any{"input_file_id": "f", "metadata": map[string]any{"note": pii}},
	} {
		if res := r.post(path, body); res.status != 200 {
			t.Errorf("%s: %d %s", path, res.status, res.raw)
		}
	}
	m.clean(t)
	var sent struct{ Messages []struct{ Content string } }
	if err := json.Unmarshal([]byte(m.seen("/v1/chat")[0].body), &sent); err != nil {
		t.Fatal(err)
	}
	if doc := sent.Messages[len(sent.Messages)-1].Content; !json.Valid([]byte(doc)) {
		t.Errorf("the document is broken: %s", doc)
	}
	res := r.post("/v1/chat/completions", chat(pii))
	if got := res.json["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "echo: "+pii {
		t.Errorf("rehydrated as %s", got)
	}

	m.forget()
	art9 := `{"note": "El paciente es al\u00e9rgico; diagn\u00f3stico: depresi\u00f3n"}`
	for path, body := range map[string]any{
		"/v1/chat/completions": toolResult(art9), "/v1/systemone": decision(art9), "/v1/batch/tasks": map[string]any{"endpoint": "chat", "body": toolResult(art9)},
	} {
		if res := r.post(path, body); res.status != 451 {
			t.Errorf("Art. 9 on %s: status %d, want 451", path, res.status)
		}
	}
	for _, c := range m.seen("") {
		t.Errorf("Art. 9 text sent to %s %s: %.300s", c.backend, c.path, c.body)
	}
}

func TestPercentEncodedURLIsRedacted(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	u := "https://files.example.com/scan.png?" + url.Values{"owner": {email}, "tel": {"+34612345678"}}.Encode()
	r.post("/v1/chat/completions", map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "Describe it"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}}}}}})
	contains(t, "vision request", m.seen("/v1/chat")[0].body, []string{"ana.perez", "612345678"})
}

func TestTextFilesInBase64AreInspected(t *testing.T) {
	m := newMock(t, "cloud")
	r := start(t, nil, backend(m))
	file := func(data string) map[string]any {
		return map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Summarise the file"},
			map[string]any{"type": "file", "file": map[string]any{"filename": "a.txt", "file_data": data}}}}}}
	}
	wrapped := func(text string) string { // like the base64 command and MIME encoders
		b, w := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("filler text ", 10)+text)), ""
		for len(b) > 76 {
			w, b = w+b[:76]+"\n", b[76:]
		}
		return "data:text/plain;base64," + w + b
	}
	for name, data := range map[string]string{"wrapped": wrapped(private), "short, without a prefix": base64.StdEncoding.EncodeToString([]byte("DNI " + dni + ", " + email))} {
		m.forget()
		if res := r.post("/v1/chat/completions", file(data)); res.header.Get("X-Topology-PII-Redacted") != "true" {
			t.Errorf("%s: status %d, guard %s, sent upstream: %s", name, res.status, res.header.Get("X-Topology-Guard-Action"), m.seen("/v1/chat")[0].body)
		}
	}
	if res := r.post("/v1/chat/completions", file(wrapped(healthS))); res.status != 451 {
		t.Errorf("Art. 9 file: status %d, guard %s", res.status, res.header.Get("X-Topology-Guard-Action"))
	}
}

// Redaction replaces the identity with a marker, but the text is still about a person when the task runs.
func TestStoredTaskKeepsItsIdentityForArt9(t *testing.T) {
	m := newMock(t, "cloud")
	r, _ := startBatch(t, func(c *config.GatewayConfig) { c.Policy.Art9.Block = false }, backend(m))
	body := chat("Ana, DNI " + dni + ". Epilepsia, resumen.")
	if res := r.post("/v1/batch/tasks", map[string]any{"endpoint": "chat", "body": body}); res.status != 202 {
		t.Fatalf("%d %s", res.status, res.raw)
	}
	r.cfg.Policy.Art9.Block = true
	r.write(r.cfg)
	if changed, err := r.srv.Reload(); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if res := r.post("/v1/chat/completions", body); res.status != 451 { // the new policy refuses this text
		t.Fatalf("live: %d %s", res.status, res.raw)
	}
	m.forget()
	if _, err := r.srv.snap.Load().store.Drain(context.Background(), true, true); err != nil {
		t.Fatal(err)
	}
	for _, c := range m.seen("") {
		t.Errorf("Art. 9 task sent to the remote backend %s %s: %s", c.backend, c.path, c.body)
	}
}
