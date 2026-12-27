package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	requestTimeout = 20 * time.Second
	maxBody        = 1 << 20
	maxQuoted      = 40 // longer words of a server may be a credential and are not repeated
)

func printable(r rune) bool { return unicode.IsPrint(r) && r != unicode.ReplacementChar }

// newClient respects the proxy variables. Redirects stay on the host and never reach a POST: its body has credentials.
func newClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout = 10*time.Second, requestTimeout
	return &http.Client{Transport: tr, Timeout: requestTimeout, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		first := via[0]
		if first.Method != http.MethodGet || len(via) > 5 || !strings.EqualFold(r.URL.Hostname(), first.URL.Hostname()) ||
			(first.URL.Scheme == "https" && r.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

// httpError is an answer that is not a success. OAuth holds the error code of the provider, if it sent one.
type httpError struct {
	host, oauth, description string
	status                   int
}

func (e *httpError) Error() string {
	switch {
	case e.oauth == "":
		return fmt.Sprintf("%s answered with status %d", e.host, e.status)
	case e.description == "":
		return fmt.Sprintf("%s refused: %s", e.host, e.oauth)
	}
	return fmt.Sprintf("%s refused: %s: %s", e.host, e.oauth, e.description)
}

func (a *app) getJSON(ctx context.Context, u string, into any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return errors.New("invalid URL")
	}
	return a.do(r, nil, into)
}

func (a *app) postForm(ctx context.Context, u string, form url.Values, into any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("invalid URL")
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return a.do(r, form, into)
}

func (a *app) do(r *http.Request, sent url.Values, into any) error {
	r.Header.Set("Accept", "application/json")
	r.Header.Set("User-Agent", "topology-cli/"+a.version)
	host := r.URL.Host
	res, err := a.http.Do(r)
	if err != nil {
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			err = ue.Err // without the URL, whose query is not ours to print
		}
		return fmt.Errorf("cannot reach %s: %w", host, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	switch {
	case err != nil:
		return fmt.Errorf("cannot read the answer of %s: %w", host, err)
	case len(body) > maxBody:
		return fmt.Errorf("the answer of %s is too large", host)
	case res.StatusCode != http.StatusOK:
		e := &httpError{host: host, status: res.StatusCode}
		var m map[string]any
		if json.Unmarshal(body, &m) == nil {
			code, _ := m["error"].(string) // the error envelope of the gateway has an object here
			desc, _ := m["error_description"].(string)
			e.oauth, e.description = clean(withhold(code, sent), 60), clean(withhold(desc, sent), 300)
		}
		return e
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%s did not answer with the expected JSON", host) // the message of the parser could quote the body
	}
	return nil
}

// withhold removes from the text of a provider what was sent to it, and every long word.
func withhold(s string, sent url.Values) string {
	for _, k := range []string{"code", "code_verifier", "refresh_token", "device_code"} {
		if v := sent.Get(k); v != "" {
			s = strings.ReplaceAll(s, v, "[withheld]")
		}
	}
	words := strings.FieldsFunc(s, func(r rune) bool { return !printable(r) || r == ' ' })
	for i, w := range words {
		if len(w) > maxQuoted {
			words[i] = "[withheld]"
		}
	}
	return strings.Join(words, " ")
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkURL accepts https, and http on the own machine or when the user allows it.
func checkURL(what, s string, insecure bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	switch {
	case err != nil || u.Host == "" || u.Hostname() == "" || u.Opaque != "":
		return nil, fmt.Errorf("%s is not a URL", what)
	case u.User != nil:
		return nil, fmt.Errorf("%s must not contain credentials", what)
	case u.Fragment != "":
		return nil, fmt.Errorf("%s must not have a fragment", what)
	case u.Scheme != "https" && u.Scheme != "http":
		return nil, fmt.Errorf("%s must be an https URL", what)
	case u.Scheme == "http" && !insecure && !loopback(u.Hostname()):
		return nil, fmt.Errorf("%s uses http on %s: tokens would travel in the clear (--insecure-http allows it)", what, clean(u.Host, 100))
	}
	return u, nil
}

// gatewayURL returns the form that names a gateway in the session file.
func gatewayURL(s string, insecure bool) (string, error) {
	if s = strings.TrimSpace(s); !strings.Contains(s, "://") && s != "" {
		s = "https://" + s
	}
	u, err := checkURL("the gateway", s, insecure)
	if err != nil {
		return "", err
	}
	if u.RawQuery != "" || u.ForceQuery {
		return "", errors.New("the gateway URL must not have a query")
	}
	u.Host = strings.ToLower(u.Host)
	if p := u.Port(); p == "" || (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	u.Path, u.RawPath = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1"), "" // agents want the base URL with /v1, people paste it here
	return u.String(), nil
}
