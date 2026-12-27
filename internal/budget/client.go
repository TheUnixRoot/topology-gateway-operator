package budget

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// maxAnswer is far more than one short sample for each team needs.
const maxAnswer = 4 << 20

// Client asks the HTTP API of Prometheus, or of anything that speaks it.
type Client struct{ http http.Client }

// NewClient returns a client that follows no redirect: a token must not travel to a place that nobody configured.
func NewClient() *Client {
	return &Client{http.Client{
		Transport:     http.DefaultTransport.(*http.Transport).Clone(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Spend returns the answer of a query in USD by team. The token is optional. The context limits the time.
//
// Every doubt is an error, because a wrong number releases or blocks a team: warnings, partial answers, other types and values that
// no spending can have. An empty answer is returned as it is: only the caller knows whether the gateway can be that new. The texts of the errors come from a short list and never hold the token, the
// address or a part of the answer: they end up in the status of objects, which must not change with every failure.
func (c *Client) Spend(ctx context.Context, baseURL, token string, q Query) (map[string]float64, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, errors.New("the URL is not valid")
	}
	u = u.JoinPath("api", "v1", "query")
	args := url.Values{"query": {q.Expr}}
	if !q.At.IsZero() {
		args.Set("time", strconv.FormatInt(q.At.Unix(), 10))
	}
	u.RawQuery = args.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("the URL is not valid")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "topology-gateway-operator")
	if token != "" {
		if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return nil, errors.New("the token holds characters that a header cannot carry")
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, explain(err)
	}
	defer func() { _ = res.Body.Close() }()
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400:
		return nil, errors.New("the server answers with a redirect, which is not followed")
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the server answers with status %d", res.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return nil, explain(err)
	}
	if len(raw) > maxAnswer {
		return nil, errors.New("the answer is too large")
	}
	return parse(raw)
}

func parse(raw []byte) (map[string]float64, error) {
	var a struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string          `json:"resultType"`
			Result     json.RawMessage `json:"result"`
		} `json:"data"`
		Warnings  []string `json:"warnings"`
		IsPartial bool     `json:"isPartial"` // VictoriaMetrics
	}
	var samples []struct {
		Metric map[string]string `json:"metric"`
		Value  []json.RawMessage `json:"value"`
	}
	invalid := errors.New("the answer is not the one of a Prometheus query")
	if json.Unmarshal(raw, &a) != nil || a.Status != "success" || a.Data.ResultType != "vector" {
		return nil, invalid
	}
	if len(a.Warnings) > 0 || a.IsPartial {
		return nil, errors.New("the answer is partial or comes with warnings")
	}
	if json.Unmarshal(a.Data.Result, &samples) != nil || samples == nil {
		return nil, invalid
	}
	out := make(map[string]float64, len(samples))
	for _, s := range samples {
		var text string
		if len(s.Value) != 2 || json.Unmarshal(s.Value[1], &text) != nil {
			return nil, invalid
		}
		v, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return nil, errors.New("the answer holds a value that is not an amount of money")
		}
		team := s.Metric["team"]
		if _, twice := out[team]; twice {
			return nil, invalid
		}
		out[team] = v
	}
	return out, nil
}

// explain drops the text of a transport error: it repeats the URL, changes with every connection and can quote the answer.
func explain(err error) error {
	var timeout net.Error
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()):
		return errors.New("the server does not answer in time")
	case errors.As(err, &dns):
		return errors.New("the name of the server cannot be resolved")
	case errors.As(err, &cert):
		return errors.New("the certificate of the server is not trusted")
	}
	return errors.New("the connection to the server fails")
}
