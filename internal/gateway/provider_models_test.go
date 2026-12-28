package gateway

import (
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// A tool or plugin of the provider can name its models in a list, or under a longer name.
func TestToolsOfTheProviderNameNoListOfModels(t *testing.T) {
	models := []any{"dear-model"}
	plugin := chat("hi", "plugins", []any{obj{"id": "fusion", "analysis_models": models}})
	schema := obj{"type": "object", "analysis_models": "of-the-client"}
	for name, tc := range map[string]struct {
		path    string
		body    obj
		allowed bool
	}{
		"plugin":        {"/v1/chat/completions", plugin, false},
		"tool":          {"/v1/chat/completions", chat("hi", "tools", []any{obj{"type": "openrouter:fusion", "parameters": obj{"analysis_models": models}}}), false},
		"tool, on top":  {"/v1/chat/completions", chat("hi", "tools", []any{obj{"type": "vendor:x", "judge_model": "dear-model"}}), false},
		"batch":         {"/v1/batches", inlineBatch(obj{"custom_id": "1", "url": "/v1/chat/completions", "body": plugin}), false},
		"of the client": {"/v1/chat/completions", chat("hi", "tools", []any{obj{"type": "function", "function": obj{"name": "pick", "parameters": schema}}}), true},
	} {
		m := newMock(t, "cloud")
		r, p := sso(t, teams(func(_, c *config.Team) { c.AllowedEndpoints = nil }), providerBatches, backend(m))
		res := r.post(tc.path, tc.body, bearer(p, "bo", "contractors")...)
		calls := m.seen(tc.path)
		if tc.allowed {
			if res.status != 200 || len(calls) != 1 || !strings.Contains(calls[0].body, "of-the-client") {
				t.Errorf("%s: %d %s, the backend got %v", name, res.status, res.raw, calls)
			}
		} else if res.status != 403 || res.code() != "tier_not_allowed" || len(calls) != 0 {
			t.Errorf("%s: %d %s, the backend got %v", name, res.status, res.raw, calls)
		}
	}
}
