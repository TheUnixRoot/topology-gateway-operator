package charts

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// v0.1 does not know gatewayAuth.oidc. After a rollback it opens a gateway that has nothing else, but it refuses a spec with
// gatewayAuth.enabled and no key, and then leaves the pods of v0.2 alone. So every example must set both.
func TestExamplesStayClosedInV01(t *testing.T) {
	files, err := filepath.Glob("../config/samples/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	examples := map[string][]byte{}
	for _, f := range files {
		examples[f] = read(t, f)
	}
	for _, f := range []string{"../README.md", "../docs/enterprise.md"} {
		var l []string
		for _, b := range regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(string(read(t, f)), -1) {
			l = append(l, b[1])
		}
		examples[f] = []byte(strings.Join(l, "\n---\n"))
	}
	found := 0
	for f, raw := range examples {
		for _, d := range documents(t, raw) {
			spec, _ := d["spec"].(map[string]any)
			auth, _ := spec["gatewayAuth"].(map[string]any)
			oidc, _ := auth["oidc"].(map[string]any)
			if d["kind"] != "TopologyGateway" || oidc["enabled"] != true {
				continue
			}
			found++
			if auth["enabled"] != true {
				t.Errorf("%s: gatewayAuth.oidc without gatewayAuth.enabled: true", f)
			}
		}
	}
	if found < 3 {
		t.Errorf("%d examples of single sign-on, want at least 3", found)
	}
	if _, upgrade, _ := strings.Cut(string(read(t, "../docs/enterprise.md")), "## Upgrade from v0.1"); !regexp.MustCompile(`(?i)going back|roll(ing)? ?back`).MatchString(upgrade) {
		t.Error("the upgrade guide does not say what a rollback does to single sign-on")
	}
}
