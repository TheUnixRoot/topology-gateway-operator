package upstream

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	maxQuestions = 256
	minOptions   = 2
	maxOptions   = 255
	maxLevels    = 10
)

var (
	questionID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	// A redaction marker makes an id longer and adds its own characters.
	redactedID = regexp.MustCompile(`^[A-Za-z0-9_.\[\]:-]{1,256}$`)
)

// ValidateDecision checks a System 1 request. The error is *oai.Error with status 400; it names a question by its position in
// key order and never by its id, which is client text.
func ValidateDecision(body map[string]any) error {
	bad := func(param, format string, a ...any) error {
		return &oai.Error{Status: 400, Type: "invalid_request_error", Code: "invalid_request", Message: fmt.Sprintf(format, a...),
			Extra: map[string]any{"param": param}}
	}
	if body["state"] == nil {
		return bad("state", "state is required")
	}
	qs, ok := body["questions"].(map[string]any)
	if !ok || len(qs) == 0 || len(qs) > maxQuestions {
		return bad("questions", "questions must be an object with 1 to %d entries", maxQuestions)
	}
	for i, id := range slices.Sorted(maps.Keys(qs)) {
		n := i + 1
		if !questionID.MatchString(id) && (!strings.Contains(id, "[PII:") || !redactedID.MatchString(id)) {
			return bad("questions", "question %d: the id must match %s", n, questionID)
		}
		q, ok := qs[id].(map[string]any)
		if !ok {
			return bad("questions", "question %d must be an object", n)
		}
		typ, _ := q["type"].(string)
		if !slices.Contains([]string{"choice", "score", "noul", "box"}, typ) {
			return bad("questions", "question %d: type must be choice, score, noul or box", n)
		}
		if s, _ := q["instructions"].(string); strings.TrimSpace(s) == "" {
			return bad("questions", "question %d: instructions must be a non-empty string", n)
		}
		switch typ {
		case "choice":
			opts, ok := q["criteria"].(map[string]any)
			if !ok || len(opts) < minOptions || len(opts) > maxOptions {
				return bad("questions", "question %d: criteria must be an object with %d to %d options", n, minOptions, maxOptions)
			}
			for o, d := range opts {
				if _, ok := d.(string); strings.TrimSpace(o) == "" || (d != nil && !ok) {
					return bad("questions", "question %d: every option needs an id and a description that is a string or null", n)
				}
			}
		case "score":
			switch cr := q["criteria"].(type) {
			case nil, map[string]any:
			case []any:
				if len(cr) < minOptions || len(cr) > maxLevels || slices.ContainsFunc(cr, func(v any) bool { _, ok := v.(string); return !ok }) {
					return bad("questions", "question %d: criteria must be a list of %d to %d strings, or an object", n, minOptions, maxLevels)
				}
			default:
				return bad("questions", "question %d: criteria must be a list or an object", n)
			}
		}
	}
	return nil
}
