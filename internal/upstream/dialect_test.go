package upstream

import (
	"context"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

func dialectCall(d string) Call {
	c := chat()
	c.Requirement.Dialect = d
	return c
}

func anthropic(b *config.Backend) {
	b.Protocol, b.Capabilities, b.Models.Messages = config.ProtocolAnthropic, []string{config.CapMessages}, "claude"
}

func TestDialectsOnTheWire(t *testing.T) {
	message := `{"type":"message","content":[{"type":"text","text":"x"}]}`
	a := serve(t, answer(200, message))
	key := func(auth, client string, edit func(*Call)) (string, string, string) {
		t.Helper()
		call := dialectCall(config.DialectMessages)
		call.ClientAuth, call.ClientKey, call.Beta = client, "", "tools-2025-01-01"
		if edit != nil {
			edit(&call)
		}
		r := must(t, client2(t, backend("a", a.URL, 0, anthropic, func(b *config.Backend) { b.Auth = auth })), call)
		h, path, body := a.last()
		if path != "/v1/messages" || body["model"] != "claude" || r.Wire != config.DialectMessages || h.Get("Anthropic-Beta") != "tools-2025-01-01" {
			t.Errorf("%s %v %+v %v", path, body, r, h)
		}
		return h.Get("X-Api-Key"), h.Get("Authorization"), h.Get("Anthropic-Version")
	}
	if k, h, v := key(config.AuthSecret, "", nil); k != secret || h != "" || v != "2023-06-01" {
		t.Errorf("secret: %q %q %q", k, h, v)
	}
	if k, h, v := key(config.AuthPassthrough, "", func(c *Call) { c.ClientKey, c.Version = "mine", "2024-01-01" }); k != "mine" || h != "" || v != "2024-01-01" {
		t.Errorf("client key: %q %q %q", k, h, v)
	}
	if k, h, _ := key(config.AuthPassthrough, "Bearer oauth", nil); k != "" && h != "" || k+h == "" {
		t.Errorf("client token: %q %q", k, h)
	}

	// An OpenAI backend gets the format it speaks, and never the headers of the other API.
	for _, tc := range []struct{ dialect, capability, path, wire, answer string }{
		{config.DialectResponses, config.CapResponses, "/v1/responses", config.DialectResponses, `{"object":"response","output":[]}`},
		{config.DialectResponses, config.CapChat, "/v1/chat/completions", config.DialectChat, okBody},
		{config.DialectMessages, config.CapChat, "/v1/chat/completions", config.DialectChat, okBody},
	} {
		o := serve(t, answer(200, tc.answer))
		call := dialectCall(tc.dialect)
		call.Version, call.Beta = "2024-01-01", "x"
		r := must(t, client2(t, backend("o", o.URL, 0, func(b *config.Backend) { b.Capabilities = []string{tc.capability} })), call)
		h, path, _ := o.last()
		if path != tc.path || r.Wire != tc.wire || h.Get("Authorization") != "Bearer "+secret || h.Get("Anthropic-Beta") != "" || h.Get("X-Api-Key") != "" {
			t.Errorf("%+v: %s %q %v", tc, path, r.Wire, h)
		}
	}
	// An Anthropic backend cannot serve the other formats.
	for _, d := range []string{config.DialectChat, config.DialectResponses} {
		if got := client2(t, backend("a", a.URL, 0, anthropic)).Candidates(Requirement{Capability: config.CapChat, Dialect: d}); len(got) != 0 {
			t.Errorf("%q: %s", d, names(got))
		}
	}
}

func client2(t *testing.T, b config.Backend) *Client { return client(t, PoolOptions{}, b) }

func dataEvents(l ...string) string { return "data: " + strings.Join(l, "\n\ndata: ") + "\n\n" }

func TestDialectStreams(t *testing.T) {
	start, delta, stop := `{"type":"message_start","message":{}}`, `{"type":"content_block_delta","delta":{"text":"x"}}`, `{"type":"message_stop"}`
	created, done := `{"type":"response.created","response":{}}`, `{"type":"response.completed","response":{}}`
	for _, tc := range []struct {
		name, dialect string
		events        []string
		n             int
		failed        bool
		message       string
	}{
		{"messages", config.DialectMessages, []string{start, `{"type":"ping"}`, delta, stop}, 4, false, ""},
		{"messages error", config.DialectMessages, []string{start, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`}, 2, true, "Overloaded"},
		{"responses", config.DialectResponses, []string{created, `{"type":"response.output_text.delta","delta":"x"}`, done}, 3, false, ""},
		{"responses failed", config.DialectResponses, []string{created, `{"type":"response.failed","response":{"error":{"code":"server_error","message":"It broke"}}}`}, 2, true, "It broke"},
		{"responses error", config.DialectResponses, []string{created, `{"type":"error","code":"server_error","message":"It broke"}`}, 2, true, "It broke"},
	} {
		capability := map[string]string{config.DialectMessages: config.CapMessages, config.DialectResponses: config.CapResponses}[tc.dialect]
		s := serve(t, sse(dataEvents(tc.events...)))
		call := dialectCall(tc.dialect)
		call.Stream = true
		r := must(t, client2(t, backend("a", s.URL, 0, func(b *config.Backend) { b.Capabilities = []string{capability} })), call)
		n, last := 0, []byte(nil)
		for {
			data, err := r.Stream.Next()
			if err != nil {
				break
			}
			n, last = n+1, data
			if r.Stream.Failed() {
				break
			}
		}
		if n != tc.n || r.Stream.Failed() != tc.failed {
			t.Errorf("%s: %d events, failed %v", tc.name, n, r.Stream.Failed())
		}
		if tc.failed && ErrorOf(last).Message != tc.message {
			t.Errorf("%s: %q", tc.name, ErrorOf(last).Message)
		}
		_ = r.Stream.Close()
	}
}

// An error as the first event is still a failure that another backend can make good.
func TestDialectStreamFailsOver(t *testing.T) {
	for d, bad := range map[string]string{config.DialectMessages: `{"type":"error","error":{"type":"overloaded_error","message":"x"}}`, config.DialectResponses: `{"type":"error","code":"server_error","message":"x"}`} {
		a, b := serve(t, sse(dataEvents(bad))), serve(t, sse(dataEvents(`{"type":"ping"}`, `{"type":"response.created"}`)))
		caps := func(b *config.Backend) { b.Capabilities = []string{config.CapMessages, config.CapResponses} }
		call := dialectCall(d)
		call.Stream = true
		if d == config.DialectResponses {
			b = serve(t, sse(dataEvents(`{"type":"response.created","response":{}}`)))
		}
		r, err := client(t, PoolOptions{}, backend("a", a.URL, 0, caps), backend("b", b.URL, 1, caps)).Do(context.Background(), call)
		if err != nil {
			t.Errorf("%s: %v", d, err)
			continue
		}
		if r.Backend.Name != "b" {
			t.Errorf("%s: answered by %s", d, r.Backend.Name)
		}
		_ = r.Stream.Close()
	}
}
