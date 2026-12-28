package guard

import (
	"encoding/json"
	"math"
	"unicode/utf8"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/config"
	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	defaultMaxOutput = 4096
	mediaTokens      = 1500    // rough price of one image or attachment
	maxCount         = 1 << 40 // keeps absurd limits from overflowing
)

// Usage is a number of tokens.
type Usage struct{ InputTokens, OutputTokens int64 }

// WorstCase estimates the most that a request can use: its texts at four characters per token plus the output limit for every
// answer. Batches add up their inline requests.
func WorstCase(body map[string]any, ep Endpoint) Usage {
	if ep == EndpointBatches || ep == EndpointBatchTask {
		if l, ok := body["requests"].([]any); ok {
			var u Usage
			for _, e := range l {
				if m, ok := e.(map[string]any); ok {
					v := WorstCase(m, EndpointBatchTask)
					u.InputTokens = min(u.InputTokens+v.InputTokens, maxCount)
					u.OutputTokens = min(u.OutputTokens+v.OutputTokens, maxCount)
				}
			}
			return u
		}
		if m, ok := body["body"].(map[string]any); ok {
			body = m
		}
	}
	var c counter
	c.walk(body, "")
	limit := int64(0)
	for _, k := range []string{"max_completion_tokens", "max_tokens", "max_output_tokens"} {
		limit = max(limit, count(body[k]))
	}
	if limit == 0 {
		limit = defaultMaxOutput
	}
	n := min(max(count(body["n"]), 1), maxCount/limit+1)
	return Usage{InputTokens: (c.runes+3)/4 + c.tokens, OutputTokens: min(limit*n, maxCount)}
}

// count reads a non-negative number, clamped: a huge float must not wrap around to a small limit.
func count(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err != nil && f == 0 {
			return 0
		} else if f >= maxCount {
			return maxCount
		}
	case float64:
		if x >= maxCount {
			return maxCount
		}
	}
	n, _ := oai.Int(v)
	return min(max(n, 0), maxCount)
}

type counter struct{ runes, tokens int64 }

func (c *counter) walk(v any, key string) {
	switch x := v.(type) {
	case string:
		if isMedia(x, key) {
			c.tokens += mediaTokens
			return
		}
		c.runes += int64(utf8.RuneCountInString(x))
	case []any:
		for _, e := range x {
			if _, ok := number(e); ok { // token ids
				c.tokens++
				continue
			}
			c.walk(e, key)
		}
	case map[string]any:
		mime := mediaType(x)
		for k, e := range x {
			c.runes += int64(utf8.RuneCountInString(k))
			switch {
			case k == "data" && x["type"] == "text", (k == "data" || k == "blob") && mime != "" && textual(mime): // a document, not media
				k = ""
			case k == "blob", k == "result" && x["type"] == generatedImage:
				k = "data"
			}
			c.walk(e, k)
		}
	}
}

func isMedia(s, key string) bool {
	if mime, p, ok := dataURI(s); ok {
		return !textual(mime) && isBase64(p)
	}
	return mediaKeys[key] && len(s) >= minMedia && isBase64(s)
}

func isBase64(s string) bool {
	p, enc := base64Payload(s)
	return enc != nil && evenLines(p)
}

// Cost of a usage in USD. discount multiplies the price of batch work; an invalid one counts as no discount.
func Cost(p config.Pricing, ep Endpoint, u Usage, discount float64) float64 {
	usd := (float64(u.InputTokens)*p.InputPer1M + float64(u.OutputTokens)*p.OutputPer1M) / 1e6
	if ep == EndpointSystemOne {
		usd += p.DecisionPer1KCalls / 1000
	}
	if !(discount >= 0) || math.IsInf(discount, 0) {
		discount = 1
	}
	return usd * discount
}
