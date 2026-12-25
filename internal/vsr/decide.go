// Package vsr picks the tier of a request from signals of its own text and history: a weighted sum of cheap, deterministic
// signals gives a difficulty between 0 and 1, and a few floors (domain, agentic session, repeated tool calls) can only raise the
// result. No model is ever called.
package vsr

import (
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// DefaultSafePromptTokens is the prompt size from which the small tiers are no longer trusted to hold the conversation.
const DefaultSafePromptTokens = 200_000

// Difficulty thresholds, in hundredths.
const (
	minBase = 20
	minXL   = 55
	minXXL  = 75
)

// Reasons of a decision. CeilingSuffix is added when the wanted tier has no backend.
const (
	ReasonExplicit        = "explicit"
	ReasonDomainPreferred = "domain_preferred" // router disabled
	ReasonDefault         = "default"          // router disabled
	ReasonSignal          = "signal"
	ReasonReask           = "reask"
	ReasonOverflow        = "context_overflow"
	ReasonDomainFloor     = "domain_floor"
	ReasonAgenticFloor    = "agentic_floor"
	ReasonSticky          = "agentic_sticky"
	ReasonToolLoop        = "tool_loop"
	CeilingSuffix         = "_ceiling"
)

// Input of Decide.
type Input struct {
	Body          map[string]any // redacted
	RequestedTier string         // explicit tier or ""
	Domain        string
	DomainTier    string  // preferredTier of the domain
	Margin        float64 // distance between the best domain and the next one
	Matched       bool    // a domain matched
	Sticky        string  // highest tier this session already had
	Ceiling       string  // highest tier with a backend; "" means no limit
	Enabled       bool
}

// Decision is the chosen tier and why.
type Decision struct {
	Tier    string
	Reason  string
	Score   float64 // difficulty, 0 to 1
	Vision  bool    // the conversation has images or video
	Agentic bool    // a coding agent with its tools active
	Reask   bool    // the user corrects the previous answer
	// Signals that contributed to the score, for the dry run.
	Signals map[string]float64
	// Loop of tool calls in progress, if any.
	Loop *ToolLoop
}

// Decide returns the tier of a request. An explicit tier always wins and is never moved; the ceiling limits automatic tiers only.
func Decide(in Input) Decision {
	d := Decision{Vision: Vision(in.Body), Signals: map[string]float64{}}
	requested := config.TierRank(in.RequestedTier) >= 0
	if !in.Enabled {
		switch {
		case requested:
			d.Tier, d.Reason = in.RequestedTier, ReasonExplicit
		case config.TierRank(in.DomainTier) >= 0:
			d.Tier, d.Reason = in.DomainTier, ReasonDomainPreferred
		default:
			d.Tier, d.Reason = config.TierBase, ReasonDefault
		}
		return d
	}

	msgs := oai.Messages(in.Body)
	text, followUp := userTexts(msgs)
	sig := readSignals(text)
	d.Reask = followUp && sig.has(clsReask)
	points := 0
	for name, p := range contributions(&sig, in, d.Reask) {
		if p != 0 {
			points += p
			d.Signals[name] = float64(p) / 100
		}
	}
	points = min(max(points, 0), 100)
	d.Score = float64(points) / 100
	session := readSession(in.Body, msgs)
	d.Agentic = session.coding
	d.Loop = findToolLoop(msgs)
	if requested {
		d.Tier, d.Reason = in.RequestedTier, ReasonExplicit
		return d
	}

	rank := bandRank(points)
	d.Reason = ReasonSignal
	raise := func(to int, reason string) {
		if to > rank {
			rank, d.Reason = to, reason
		}
	}
	if d.Reask {
		if points < minBase {
			raise(rankBase, ReasonReask)
		} else {
			raise(rankXL, ReasonReask)
		}
	}
	if promptTokens(in.Body, msgs) > DefaultSafePromptTokens {
		if points >= minXL {
			raise(rankXXL, ReasonOverflow)
		} else {
			raise(rankXL, ReasonOverflow)
		}
	}
	raise(config.TierRank(in.DomainTier), ReasonDomainFloor)
	if d.Agentic {
		start := rank // of the session when the repetition began: the repeated turns must not count twice
		raise(session.floor(session.toolTurns), ReasonAgenticFloor)
		raise(config.TierRank(in.Sticky), ReasonSticky)
		if l := d.Loop; l != nil {
			raise(min(max(start, session.floor(session.toolTurns-l.span))+l.level, rankXXL), ReasonToolLoop)
		}
	}
	if c := config.TierRank(in.Ceiling); c >= 0 && rank > c {
		rank, d.Reason = c, d.Reason+CeilingSuffix
	}
	d.Tier = config.Tiers[rank]
	return d
}

// Positions of the tiers in config.Tiers.
var (
	rankBase = config.TierRank(config.TierBase)
	rankXL   = config.TierRank(config.TierXL)
	rankXXL  = config.TierRank(config.TierXXL)
)

func bandRank(points int) int {
	switch {
	case points >= minXXL:
		return rankXXL
	case points >= minXL:
		return rankXL
	case points >= minBase:
		return rankBase
	}
	return 0
}

// contributions of every signal in hundredths, so that the sum is exact.
func contributions(s *signals, in Input, reask bool) map[string]int {
	c := map[string]int{}
	switch {
	case !in.Matched:
	case in.Margin < 0.04: // two domains collide
		c["domain"] = 35
	case in.Margin < 0.08:
		c["domain"] = 25
	default:
		c["domain"] = 20
	}
	if s.technical {
		c["technical"] = 25
	}
	if s.has(clsDeep) {
		c["reasoning"] = 25
	}
	switch {
	case s.runes > 3000:
		c["length"] = 30
	case s.runes > 1200:
		c["length"] = 20
	case s.runes > 500:
		c["length"] = 10
	}
	if s.runes < shortTurn && !s.technical && !s.has(clsDeep) {
		c["short_turn"] = -25
	}
	switch s.intent() {
	case clsDesign:
		c["intent"] = 20
	case clsDebug:
		c["intent"] = 10
	case clsChitchat:
		c["intent"] = -15
	}
	if s.constraintDensity() > 0.4 {
		c["constraints"] = 10
	}
	if reask {
		c["reask"] = 35
	}
	return c
}

// Vision reports whether any message carries an image or a video.
func Vision(body map[string]any) bool {
	for _, m := range oai.Messages(body) {
		parts, _ := m["content"].([]any)
		for _, e := range parts {
			p, _ := e.(map[string]any)
			switch p["type"] {
			case "image_url", "input_image", "image", "video_url", "input_video":
				return true
			}
			if p["image_url"] != nil || p["video_url"] != nil {
				return true
			}
		}
	}
	return false
}

// promptTokens estimates the whole prompt: texts, tool calls and tool definitions. Media is not counted.
func promptTokens(body map[string]any, msgs []map[string]any) int {
	n := 0
	for _, m := range msgs {
		switch c := m["content"].(type) {
		case string:
			n += utf8.RuneCountInString(c)
		case []any:
			for _, e := range c {
				p, _ := e.(map[string]any)
				t, _ := p["text"].(string)
				n += utf8.RuneCountInString(t)
			}
		}
		n += countText(m["tool_calls"])
	}
	return (n + countText(body["tools"])) / 4
}

func countText(v any) int {
	n := 0
	switch x := v.(type) {
	case string:
		n = utf8.RuneCountInString(x)
	case map[string]any:
		for k, e := range x {
			n += len(k) + countText(e)
		}
	case []any:
		for _, e := range x {
			n += countText(e)
		}
	}
	return n
}
