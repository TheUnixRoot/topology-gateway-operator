// Package cards selects the FactualCards of a request and composes them into its messages. Everything here is deterministic
// and works on text that was already redacted; no model is ever called.
package cards

import (
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/cards/match"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Reasons of a selected card.
const (
	ReasonAlways   = "always"
	ReasonKeyword  = "keyword"
	ReasonSemantic = "semantic"
)

type card struct {
	config.Card
	text      string // cut to its own budget
	tokens    int
	truncated bool
}

// Engine holds the cards of one configuration. It is immutable and safe for concurrent use.
type Engine struct {
	cards    []card
	keywords match.Set // ids are indexes of cards
	budget   int
}

// New prepares the cards once: ordering, individual budgets and the keyword index. A shared budget of 0 admits no cards.
func New(cards []config.Card, maxTokensPerRequest int) *Engine {
	e := &Engine{budget: maxTokensPerRequest}
	for _, c := range cards {
		content := trimBlank(c.Content)
		text := cut(content, c.MaxTokens)
		if text == "" {
			continue
		}
		e.cards = append(e.cards, card{Card: c, text: text, tokens: oai.EstimateTokens(text), truncated: len(text) < len(content)})
	}
	sort.SliceStable(e.cards, func(i, j int) bool {
		a, b := &e.cards[i], &e.cards[j]
		return a.Priority < b.Priority || (a.Priority == b.Priority && a.Name < b.Name)
	})
	for i := range e.cards {
		if c := &e.cards[i]; c.Trigger == config.TriggerKeyword || c.Trigger == config.TriggerHybrid {
			for _, k := range c.Keywords {
				e.keywords.Add(i, k)
			}
		}
	}
	return e
}

// trimBlank removes the line breaks around a text and the blanks at its end; the rest is kept verbatim.
func trimBlank(s string) string {
	return strings.TrimRightFunc(strings.TrimLeft(s, "\r\n"), unicode.IsSpace)
}

// cut shortens a text to a budget at the last word boundary, or inside the word when a single one is longer than the budget.
func cut(s string, tokens int) string {
	if tokens <= 0 {
		return ""
	}
	end := len(s)
	if oai.EstimateTokens(s) > tokens {
		end = 0
		for n := tokens * 4; n > 0; n-- { // EstimateTokens counts four runes per token
			_, w := utf8.DecodeRuneInString(s[end:])
			end += w
		}
	}
	if end == len(s) {
		return s
	}
	if next, _ := utf8.DecodeRuneInString(s[end:]); !unicode.IsSpace(next) {
		if i := strings.LastIndexFunc(s[:end], unicode.IsSpace); i >= 0 && strings.TrimSpace(s[:i]) != "" {
			end = i
		} else {
			end = graphemeStart(s, end)
		}
	}
	return trimBlank(s[:end])
}

// graphemeStart moves a cut back so that it does not separate a character from its combining marks or a joined emoji.
func graphemeStart(s string, end int) int {
	const joiner = '\u200d'
	for i := end; i > 0; {
		next, _ := utf8.DecodeRuneInString(s[i:])
		prev, w := utf8.DecodeLastRuneInString(s[:i])
		if !unicode.IsMark(next) && next != joiner && prev != joiner && (next < 0x1f3fb || next > 0x1f3ff) {
			return i
		}
		i -= w
	}
	return end
}

// Context of one request.
type Context struct {
	Domain, Secondary, Subdomain string
	Tier                         string
	Mode                         string // live | batch; empty means live
	Text                         string // redacted
	// Score is the similarity between the text and the examples of a card. Nil in lexical mode.
	Score func(card string) (float64, bool)
}

// Selected is a card that goes into the prompt.
type Selected struct {
	Name, Slot string
	Tokens     int
	Truncated  bool
	Reason     string // always | keyword | semantic
	Text       string
}

// Selection is the result of Select.
type Selection struct {
	Cards   []Selected // in (priority, name) order
	Dropped []string   // matched, but over the shared budget
	Tokens  int
}

// Names of the selected cards.
func (s Selection) Names() []string {
	out := make([]string, len(s.Cards))
	for i := range s.Cards {
		out[i] = s.Cards[i].Name
	}
	return out
}

// Select returns the cards in scope whose trigger fires, within the shared budget. System-prefix cards are admitted before
// the others: otherwise a suffix card that appears on some turns could evict one of them and break the cached prefix.
func (e *Engine) Select(c Context) Selection {
	var sel Selection
	if len(e.cards) == 0 {
		return sel
	}
	if c.Mode == "" {
		c.Mode = config.ModeLive
	}
	reasons := make([]string, len(e.cards))
	lexical, scored := false, false
	for i := range e.cards {
		k := &e.cards[i]
		if !k.inScope(&c) {
			continue
		}
		switch k.Trigger {
		case config.TriggerAlways:
			reasons[i] = ReasonAlways
		case config.TriggerKeyword, config.TriggerHybrid, config.TriggerSemantic:
			reasons[i] = "?"
			lexical = lexical || k.Trigger != config.TriggerSemantic
			scored = scored || k.Trigger != config.TriggerKeyword
		}
	}
	if lexical && !e.keywords.Empty() && c.Text != "" {
		e.keywords.Scan(match.Fold(c.Text), func(i, _ int) {
			if reasons[i] == "?" {
				reasons[i] = ReasonKeyword
			}
		})
	}
	for i := range reasons {
		if reasons[i] != "?" {
			continue
		}
		reasons[i] = ""
		if k := &e.cards[i]; scored && c.Score != nil && k.Trigger != config.TriggerKeyword {
			if v, ok := c.Score(k.Name); ok && v >= k.MinScore {
				reasons[i] = ReasonSemantic
			}
		}
	}

	admitted := make([]bool, len(e.cards))
	admit := func(prefix bool) {
		for i := range e.cards {
			k := &e.cards[i]
			if reasons[i] != "" && (k.Slot == config.SlotSystemPrefix) == prefix && k.tokens <= e.budget-sel.Tokens {
				admitted[i] = true
				sel.Tokens += k.tokens
			}
		}
	}
	admit(true)
	admit(false)
	for i := range e.cards {
		switch k := &e.cards[i]; {
		case admitted[i]:
			sel.Cards = append(sel.Cards, Selected{Name: k.Name, Slot: k.Slot, Tokens: k.tokens, Truncated: k.truncated, Reason: reasons[i], Text: k.text})
		case reasons[i] != "":
			sel.Dropped = append(sel.Dropped, k.Name)
		}
	}
	return sel
}

func (k *card) inScope(c *Context) bool {
	domain := slices.ContainsFunc(k.Domains, func(d string) bool {
		return d == "*" || (d != "" && (d == c.Domain || d == c.Secondary))
	})
	return domain && allows(k.Subdomains, c.Subdomain) && allows(k.Tiers, c.Tier) && allows(k.ExecutionModes, c.Mode)
}

func allows(list []string, v string) bool {
	return len(list) == 0 || (v != "" && slices.Contains(list, v))
}
