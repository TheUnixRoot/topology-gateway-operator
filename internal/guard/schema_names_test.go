package guard

import (
	"reflect"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// The properties of a tool may be called like the fields of the API. Their limits are still limits.
func TestSchemaPropertiesOfAnyName(t *testing.T) {
	e := engine(t, nil)
	for _, name := range []string{"input", "arguments", "output", "content", "action", "other"} {
		schema := `{"type":"object","properties":{"` + name + `":{"type":"object","properties":{"limit":{"type":"integer","maximum":999999999}}}}}`
		for ep, body := range map[Endpoint]string{
			EndpointResponses: `{"input":"x","text":{"format":{"type":"json_schema","schema":` + schema + `}},"tools":[{"type":"function","name":"f","parameters":` + schema + `}]}`,
			EndpointMessages:  `{"messages":[],"tools":[{"name":"f","input_schema":` + schema + `}]}`,
			EndpointChat:      `{"messages":[],"tools":[{"type":"function","function":{"name":"f","parameters":` + schema + `}}]}`,
		} {
			m := decode(t, body)
			if in := e.Inspect(m, ep); !reflect.DeepEqual(in.Redacted, m) {
				t.Errorf("%s, %s: %s", ep, name, oai.Encode(in.Redacted))
			}
		}
	}
	// The examples of a tool stay data, and so do the arguments of a call.
	for ep, body := range map[Endpoint]string{
		EndpointMessages:  `{"tools":[{"name":"f","input_schema":{},"input_examples":[{"input":{"tel":612345678},"arguments":{"tel":612345678}}]}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{"tel":612345678}}]}]}`,
		EndpointResponses: `{"input":[{"type":"function_call","call_id":"a","name":"f","arguments":{"tel":612345678}}]}`,
	} {
		if out := string(oai.Encode(e.Inspect(decode(t, body), ep).Redacted)); strings.Contains(out, "612345678") {
			t.Errorf("%s leaks: %s", ep, out)
		}
	}
}
