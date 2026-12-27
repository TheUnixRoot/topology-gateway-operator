package auth

// Regression test for a finding of the second adversarial review of v0.2.

import (
	"encoding/json"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/auth/authtest"
)

// A claim that holds something nobody can read is not the same as no groups.
func TestUnreadableGroupsAreUnknown(t *testing.T) {
	p := authtest.New(t)
	for name, tc := range map[string]struct {
		claim  string
		claims obj
		want   bool
	}{
		"object":            {"groups", obj{"groups": obj{"contractors": obj{"org": "corp.example"}}}, true},
		"objects":           {"groups", obj{"groups": []any{obj{"name": "contractors"}}}, true},
		"mixed list":        {"groups", obj{"groups": []any{"eng", 7}}, true},
		"number":            {"groups", obj{"groups": 7}, true},
		"path through text": {"realm_access.roles", obj{"realm_access": "contractors"}, true},
		"list":              {"groups", obj{"groups": []any{"eng", nil, ""}}, false},
		"text":              {"groups", obj{"groups": "eng"}, false},
		"empty":             {"groups", obj{"groups": []any{}}, false},
		"null":              {"groups", obj{"groups": json.RawMessage("null")}, false},
		"missing":           {"groups", nil, false},
		"missing path":      {"realm_access.roles", obj{"realm_access": obj{}}, false},
	} {
		o := p.Config()
		o.GroupsClaim = tc.claim
		if id := expect(t, New(o, Options{Log: quiet}), p.Issue(tc.claims), ResultOK); id != nil && id.GroupsUnknown != tc.want {
			t.Errorf("%s: unknown %v, want %v", name, id.GroupsUnknown, tc.want)
		}
	}
}
