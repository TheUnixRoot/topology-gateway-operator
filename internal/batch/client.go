package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	callTimeout  = time.Minute
	maxErrorBody = 64 << 10
)

// Client of the batch-store service. Every error it returns is an *oai.Error that is safe to relay.
type Client struct {
	base, key string
	hc        *http.Client
}

// NewClient returns a client. hc may be nil. Redirects are never followed: they could carry the key elsewhere.
func NewClient(baseURL, key string, hc *http.Client) *Client {
	var c http.Client
	if hc != nil {
		c = *hc
	} else if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t = t.Clone()
		t.Proxy = nil // the store is a service of the same cluster
		c.Transport = t
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{base: strings.TrimRight(baseURL, "/"), key: key, hc: &c}
}

// Enqueue stores a task for t.Tenant. Endpoint, Payload, LocalOnly and Priority are used, the store sets the rest.
func (c *Client) Enqueue(ctx context.Context, t Task) (Task, error) {
	if err := checkTask(t); err != nil {
		return Task{}, err
	}
	body := oai.Encode(map[string]any{"team": t.Team, "endpoint": t.Endpoint, "payload": t.Payload, "localOnly": t.LocalOnly, "priority": t.Priority})
	if len(body) > MaxBody {
		return Task{}, errTooLarge()
	}
	var out Task
	err := c.do(ctx, http.MethodPost, "/internal/tasks", t.Tenant, body, &out)
	return out, err
}

// Get returns a task with its result.
func (c *Client) Get(ctx context.Context, tenant, id string) (Task, error) {
	var out Task
	path, err := taskPath(tenant, id)
	if err == nil {
		err = c.do(ctx, http.MethodGet, path, tenant, nil, &out)
	}
	return out, err
}

// List returns tasks newest first, without results. after is the id of the last task of the previous page.
func (c *Client) List(ctx context.Context, tenant string, limit int, after string) (tasks []Task, more bool, err error) {
	if err := checkTenant(tenant); err != nil {
		return nil, false, err
	}
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if after != "" {
		q.Set("after", after)
	}
	var out taskList
	if err := c.do(ctx, http.MethodGet, "/internal/tasks?"+q.Encode(), tenant, nil, &out); err != nil {
		return nil, false, err
	}
	return out.Data, out.HasMore, nil
}

// Delete removes a task, and cancels it when it is running.
func (c *Client) Delete(ctx context.Context, tenant, id string) error {
	path, err := taskPath(tenant, id)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, path, tenant, nil, nil)
}

// Stats of the store.
func (c *Client) Stats(ctx context.Context) (Stats, error) {
	var out Stats
	err := c.do(ctx, http.MethodGet, "/internal/stats", "", nil, &out)
	return out, err
}

// Drain asks the store to run pending tasks. With wait it returns when the drain ends, and only ctx limits the time.
func (c *Client) Drain(ctx context.Context, force, wait bool) (DrainResult, error) {
	q := url.Values{"force": {strconv.FormatBool(force)}, "wait": {strconv.FormatBool(wait)}}
	cc := c
	if wait {
		hc := *c.hc
		hc.Timeout = 0
		cc = &Client{base: c.base, key: c.key, hc: &hc}
	}
	var out DrainResult
	err := cc.send(ctx, http.MethodPost, "/internal/drain?"+q.Encode(), "", nil, &out, !wait)
	return out, err
}

// taskPath refuses ids that would change the route.
func taskPath(tenant, id string) (string, error) {
	if err := checkTenant(tenant); err != nil {
		return "", err
	}
	if id == "" || len(id) > 64 || strings.ContainsFunc(id, func(r rune) bool {
		return r != '_' && r != '-' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) {
		return "", errNotFound()
	}
	return "/internal/tasks/" + id, nil
}

func (c *Client) do(ctx context.Context, method, path, tenant string, body []byte, out any) error {
	return c.send(ctx, method, path, tenant, body, out, true)
}

func (c *Client) send(ctx context.Context, method, path, tenant string, body []byte, out any, limited bool) error {
	if limited {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout)
		defer cancel()
	}
	// Errors of net/http quote the URL, so none of them is passed on.
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return errUnavailable("the URL of the batch store is not valid")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "topology-gateway")
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	if tenant != "" {
		req.Header.Set(TenantHeader, tenant)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return errUnavailable("the batch store cannot be reached")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return remoteError(resp.StatusCode, raw, strings.HasPrefix(path, "/internal/tasks/"))
	}
	if out == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResult+MaxBody))
	if err != nil {
		return errUnavailable("the answer of the batch store was interrupted")
	}
	if json.Unmarshal(raw, out) != nil {
		return errUnavailable("the batch store sent an invalid answer")
	}
	return nil
}

// remoteError keeps the envelope of the store. Anything else (a proxy, a wrong address) is mapped by status.
func remoteError(status int, raw []byte, task bool) *oai.Error {
	var env struct {
		Error struct{ Message, Type, Code string } `json:"error"`
	}
	switch {
	case status == http.StatusUnauthorized:
		return errUnauthorized()
	case status >= 400 && json.Unmarshal(raw, &env) == nil && env.Error.Code != "":
		return &oai.Error{Status: status, Type: env.Error.Type, Code: env.Error.Code, Message: env.Error.Message}
	case status == http.StatusNotFound && task:
		return errNotFound()
	case status == http.StatusConflict:
		return &oai.Error{Status: status, Type: "invalid_request_error", Code: "conflict", Message: "the task is in a state that does not allow this"}
	case status == http.StatusRequestEntityTooLarge:
		return errTooLarge()
	}
	return errUnavailable("the batch store answered with status " + strconv.Itoa(status))
}
