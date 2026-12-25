package upstream

import (
	"fmt"
	"strings"
	"testing"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

func TestValidateDecision(t *testing.T) {
	list := func(n int, f string) string {
		l := make([]string, n)
		for i := range l {
			l[i] = strings.ReplaceAll(f, "#", fmt.Sprint(i))
		}
		return strings.Join(l, ",")
	}
	q := func(id, body string) string { return `{"state":"s","questions":{"` + id + `":` + body + `}}` }
	const noul = `{"type":"noul","instructions":"i"}`
	choice := func(criteria string) string {
		return q("a", `{"type":"choice","instructions":"i","criteria":`+criteria+`}`)
	}
	score := func(criteria string) string {
		return q("a", `{"type":"score","instructions":"i","criteria":`+criteria+`}`)
	}
	for name, body := range map[string]string{
		"noul":             q("a", noul),
		"noul criteria":    q("a", `{"type":"noul","instructions":"i","criteria":["x"],"extra":1}`),
		"box":              q("a", `{"type":"box","instructions":"i","criteria":7}`),
		"object state":     `{"model":"m","state":{"k":1},"questions":{"a":` + noul + `},"temperature":0}`,
		"empty list state": `{"state":[],"questions":{"a":` + noul + `}}`,
		"choice":           choice(`{"x":"d","y":null}`),
		"255 options":      choice(`{` + list(255, `"o#":null`) + `}`),
		"score":            q("a", `{"type":"score","instructions":"i"}`),
		"score list":       score(`["lo","hi"]`),
		"score object":     score(`{"1":"lo"}`),
		"longest id":       q(strings.Repeat("a", 64), noul),
		"redacted id":      q("user-[PII:EMAIL_1]."+strings.Repeat("a", 60), noul),
		"256 questions":    `{"state":"s","questions":{` + list(256, `"q#":`+noul) + `}}`,
	} {
		m, err := oai.DecodeObject([]byte(body))
		if err != nil {
			t.Fatal(name, err)
		}
		if err := ValidateDecision(m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, body := range map[string]string{
		"empty":                `{}`,
		"no state":             `{"questions":{"a":` + noul + `}}`,
		"null state":           `{"state":null,"questions":{"a":` + noul + `}}`,
		"no questions":         `{"state":"s"}`,
		"empty questions":      `{"state":"s","questions":{}}`,
		"list of questions":    `{"state":"s","questions":[` + noul + `]}`,
		"257 questions":        `{"state":"s","questions":{` + list(257, `"q#":`+noul) + `}}`,
		"id with a space":      q("john doe", noul),
		"empty id":             q("", noul),
		"long id":              q(strings.Repeat("a", 65), noul),
		"brackets, no marker":  q("a[0]", noul),
		"question no object":   q("a", `"x"`),
		"no type":              q("a", `{"instructions":"i"}`),
		"unknown type":         q("a", `{"type":"essay","instructions":"i"}`),
		"no instructions":      q("a", `{"type":"noul"}`),
		"blank instructions":   q("a", `{"type":"box","instructions":"  "}`),
		"choice, no criteria":  q("a", `{"type":"choice","instructions":"i"}`),
		"choice list":          choice(`["x","y"]`),
		"one option":           choice(`{"x":"d"}`),
		"256 options":          choice(`{` + list(256, `"o#":null`) + `}`),
		"option not a string":  choice(`{"x":"d","y":3}`),
		"option without id":    choice(`{"x":"d","":"e"}`),
		"score, one level":     score(`["lo"]`),
		"score, eleven levels": score(`[` + list(11, `"#"`) + `]`),
		"score, not strings":   score(`["lo",2]`),
		"score, scalar":        score(`5`),
	} {
		m, err := oai.DecodeObject([]byte(body))
		if err != nil {
			t.Fatal(name, err)
		}
		err = ValidateDecision(m)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		wantErr(t, err, 400, "invalid_request")
		if strings.Contains(err.Error(), "john doe") {
			t.Errorf("%s: the error quotes the client: %v", name, err)
		}
	}
	if ValidateDecision(nil) == nil {
		t.Error("nil body accepted")
	}
}
