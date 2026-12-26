// Package guard is the deterministic privacy and spending guard of the gateway: PII redaction with reversible markers, the
// GDPR Art. 9 detector, loop breakers and worst-case cost. It never calls a model.
package guard

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
)

// Actions reported to clients and telemetry.
const (
	Allow     = "ALLOW"
	Redact    = "REDACT"
	BlockArt9 = "BLOCK_ART9"
	BlockLoop = "BLOCK_LOOP"
	BlockCost = "BLOCK_COST"
)

// Endpoint tells which API a body belongs to.
type Endpoint string

// Endpoints.
const (
	EndpointChat      Endpoint = "chat"
	EndpointSystemOne Endpoint = "systemone"
	EndpointImages    Endpoint = "images"
	EndpointBatches   Endpoint = "batches"
	EndpointBatchTask Endpoint = "batch_task"
	EndpointResponses Endpoint = "responses"
	EndpointMessages  Endpoint = "messages"
)

// Engine applies one policy. It is immutable and safe for concurrent use.
type Engine struct {
	policy config.Policy
	lx     *lexicon
}

// NewEngine compiles the lexicon of a policy: the embedded terms without the disabled categories, plus the extra rules (also
// those of a disabled category, since somebody wrote them on purpose).
func NewEngine(p config.Policy) (*Engine, error) {
	if !(p.Art9.Threshold >= 0 && p.Art9.Threshold <= 1) {
		return nil, errors.New("policy.art9.threshold out of range")
	}
	p.Art9.DisabledCategories = slices.Clone(p.Art9.DisabledCategories)
	p.Art9.ExtraRules = slices.Clone(p.Art9.ExtraRules)
	lx, err := newLexicon(config.Art9Categories)
	if err != nil {
		return nil, err
	}
	for _, c := range p.Art9.DisabledCategories {
		if !slices.Contains(lx.cats, c) {
			return nil, fmt.Errorf("policy.art9.disabledCategories: unknown category %q", c)
		}
	}
	for i, c := range lx.cats {
		if slices.Contains(p.Art9.DisabledCategories, c) {
			continue
		}
		for kind, l := range [][]string{kStrong: lx.rules.Strong[c], kWeak: lx.rules.Weak[c], kSelf: lx.rules.Self[c]} {
			for _, t := range l {
				lx.add(t, term{termKind(kind), i, lx.rules.Weights["strong_personal"]})
			}
		}
	}
	for _, t := range lx.rules.Personal {
		lx.add(t, term{kind: kPersonal})
	}
	for _, t := range lx.rules.Clinical {
		lx.add(t, term{kind: kClinical})
	}
	for _, w := range lx.rules.MarkerBreakNext {
		lx.breakNext[lx.id(w)] = true
	}
	for _, w := range lx.rules.TopicBreaks {
		lx.topicBreak[lx.id(w)] = true
	}
	for i, r := range p.Art9.ExtraRules {
		at := fmt.Sprintf("policy.art9.extraRules[%d]", i)
		cat := slices.Index(lx.cats, r.Category)
		switch {
		case cat < 0:
			return nil, fmt.Errorf("%s: unknown category %q", at, r.Category)
		case !(r.Weight >= 0 && r.Weight <= 1):
			return nil, fmt.Errorf("%s: weight out of range", at)
		case len(strings.Fields(r.Term)) > maxTermWords || utf8.RuneCountInString(r.Term) > maxTermRunes:
			return nil, fmt.Errorf("%s: term over %d words or %d characters", at, maxTermWords, maxTermRunes)
		case !lx.add(r.Term, term{kExtra, cat, r.Weight}):
			return nil, fmt.Errorf("%s: term without letters or digits", at)
		}
	}
	return &Engine{policy: p, lx: lx}, nil
}

// Policy returns the policy of the engine. Its lists must not be modified.
func (e *Engine) Policy() config.Policy { return e.policy }

// categories returns the sorted names of the categories worth reporting, and the highest score.
func (e *Engine) categories(best []float64) (score float64, cats []string) {
	flag := math.Min(flagThreshold, e.policy.Art9.Threshold)
	for i, b := range best {
		score = math.Max(score, b)
		if b > 0 && b >= flag {
			cats = append(cats, e.lx.cats[i])
		}
	}
	slices.Sort(cats)
	return score, cats
}

// identifies tells whether a type of PII says who the text is about.
func identifies(typ string) bool { return typ != TypeIPv4 && typ != TypeSecret }

func hasIdentity(fs []Finding) bool {
	return slices.ContainsFunc(fs, func(f Finding) bool { return identifies(f.Type) })
}
