// Package batch is the light task store for off-peak work: a SQLite queue, the HTTP service in front of it, the drain loop
// that runs the tasks while a price window is open, and the client used by the gateway and by the drain CronJob.
//
// The store only ever holds bodies the gateway already redacted. The payload of a task is erased as soon as the task ends.
package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// Endpoints a task can target.
const (
	EndpointChat      = "chat"
	EndpointSystemOne = "systemone"
	EndpointImages    = "images"
)

// Status of a task.
const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
)

// States of a DrainResult.
const (
	DrainStarted        = "started"
	DrainAlreadyRunning = "already_running"
	DrainOutsideWindow  = "outside_window"
	DrainNothingToDo    = "nothing_to_do"
	DrainFinished       = "finished"
)

// TenantHeader scopes every task route.
const TenantHeader = "X-Topology-Tenant"

const (
	// MaxBody limits a request to the store.
	MaxBody = 32 << 20
	// MaxResult limits a stored result. It matches the response cap of the upstream client.
	MaxResult = 64 << 20
	// MaxAttempts is how often a task may start before a retry or a crash marks it as failed.
	MaxAttempts = 3

	maxTenant    = 256
	maxErrorText = 512
	defaultLimit = 20
	maxLimit     = 100
)

// Task is one unit of off-peak work.
type Task struct {
	ID       string `json:"id"`
	Tenant   string `json:"tenant,omitempty"`
	Team     string `json:"team,omitempty"` // that pays for it
	Endpoint string `json:"endpoint"`
	Status   string `json:"status"`
	// Payload is the redacted request body. Only the executor sees it, no route returns it.
	Payload    json.RawMessage `json:"payload,omitempty"`
	LocalOnly  bool            `json:"localOnly,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	HTTPStatus int             `json:"httpStatus,omitempty"`
	Backend    string          `json:"backend,omitempty"`
	Error      string          `json:"error,omitempty"`
	Attempts   int             `json:"attempts"`
	Priority   int             `json:"priority"`
	CreatedAt  time.Time       `json:"createdAt"`
	StartedAt  *time.Time      `json:"startedAt,omitempty"`
	FinishedAt *time.Time      `json:"finishedAt,omitempty"`
}

// Outcome of one execution.
type Outcome struct {
	Status  int
	Body    json.RawMessage
	Backend string
	Retry   bool // put back to pending, up to MaxAttempts
	Error   string
	// NotBefore is set when no backend could take the task: the window is closed, the circuit is open or every slot is busy. The
	// task goes back to pending until then and keeps the attempt.
	NotBefore time.Time
	// WaitsFor names, together with NotBefore, the backends that can take the task. It then waits until Executor.Room finds room
	// there, whatever the time.
	WaitsFor string
}

// Executor runs tasks. The gateway pipeline implements it.
type Executor interface {
	Execute(ctx context.Context, t Task, force bool) (Outcome, error)
	// Slots is the number of tasks that may run now. 0 means that the window is closed.
	Slots(now time.Time, force bool) int
	// Room is the number of tasks that the backends of an Outcome.WaitsFor can take now.
	Room(waitsFor string, now time.Time, force bool) int
	Retention() time.Duration
}

// Stats of the store, over all tenants.
type Stats struct {
	Pending              int64      `json:"pending"`
	Running              int64      `json:"running"`
	Completed            int64      `json:"completed"`
	Failed               int64      `json:"failed"`
	OldestPendingSeconds float64    `json:"oldestPendingSeconds"`
	LastDrain            *time.Time `json:"lastDrain,omitempty"`
	Draining             bool       `json:"draining"`
	WindowOpen           bool       `json:"windowOpen"`
}

// DrainResult answers a drain request.
type DrainResult struct {
	State     string `json:"state"`
	Pending   int64  `json:"pending"`
	Processed int64  `json:"processed"`
	Failed    int64  `json:"failed"`
}

type taskList struct {
	Object  string `json:"object"`
	Data    []Task `json:"data"`
	HasMore bool   `json:"has_more"`
}

func badRequest(code, msg string) *oai.Error {
	return &oai.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: code, Message: msg}
}

func errNotFound() *oai.Error {
	return &oai.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "task_not_found", Message: "no such task"}
}

func errTooLarge() *oai.Error {
	return &oai.Error{Status: http.StatusRequestEntityTooLarge, Type: "invalid_request_error", Code: "payload_too_large", Message: "the task is larger than 32 MiB"}
}

func errUnauthorized() *oai.Error {
	return &oai.Error{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "batch_store_unauthorized", Message: "the batch store refused the credential"}
}

func errUnavailable(msg string) *oai.Error {
	return &oai.Error{Status: http.StatusBadGateway, Type: "server_error", Code: "batch_store_unavailable", Message: msg}
}

// checkTenant refuses names that would not survive the trip in a header unchanged: two tenants must never become one.
func checkTenant(t string) error {
	if t == "" {
		return badRequest("tenant_required", "the "+TenantHeader+" header is required")
	}
	if len(t) > maxTenant || t != strings.TrimSpace(t) || strings.ContainsFunc(t, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return badRequest("invalid_tenant", "invalid tenant")
	}
	return nil
}

func checkTask(t Task) error {
	switch t.Endpoint {
	case EndpointChat, EndpointSystemOne, EndpointImages:
	default:
		return badRequest("invalid_endpoint", "endpoint must be chat, systemone or images")
	}
	if len(t.Payload) > MaxBody {
		return errTooLarge()
	}
	if p := bytes.TrimLeft(t.Payload, " \t\r\n"); len(p) == 0 || p[0] != '{' || !json.Valid(p) {
		return badRequest("invalid_payload", "payload must be a JSON object")
	}
	return checkTenant(t.Tenant)
}

// asError turns any error into an *oai.Error without carrying over text that could hold a URL or user data.
func asError(err error) *oai.Error {
	var e *oai.Error
	if errors.As(err, &e) {
		return e
	}
	return &oai.Error{Status: http.StatusInternalServerError, Type: "server_error", Code: "internal_error", Message: "internal error"}
}
