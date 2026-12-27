package batch

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2030, 1, 2, 1, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func (c *clock) Set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

func openStore(t *testing.T, path string, now func() time.Time) *Store {
	t.Helper()
	s, err := Open(path, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newStore(t *testing.T, c *clock) *Store {
	t.Helper()
	return openStore(t, filepath.Join(t.TempDir(), "tasks.db"), c.Now)
}

func chat(tenant, text string, prio int) Task {
	return Task{Tenant: tenant, Endpoint: EndpointChat, Priority: prio, Payload: oai.Encode(map[string]any{"text": text})}
}

func put(t *testing.T, s *Store, task Task) Task {
	t.Helper()
	out, err := s.Enqueue(t.Context(), task)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func get(t *testing.T, s *Store, tenant, id string) Task {
	t.Helper()
	out, err := s.Get(t.Context(), tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func claim(t *testing.T, s *Store) *claimed {
	t.Helper()
	c, err := s.claim(t.Context(), skip{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func wantCode(t *testing.T, err error, status int, code string) {
	t.Helper()
	var e *oai.Error
	if !errors.As(err, &e) || e.Status != status || e.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	c := newClock()
	s := newStore(t, c)
	task := chat("a", "hello <b>", 0)
	task.LocalOnly = true
	created := put(t, s, task)
	if !regexp.MustCompile(`^task_[0-9a-f]{24}$`).MatchString(created.ID) {
		t.Fatalf("id %q", created.ID)
	}
	if created.Status != StatusPending || created.Payload != nil || !created.CreatedAt.Equal(c.Now()) {
		t.Fatalf("%+v", created)
	}
	c.Add(time.Second)
	run := claim(t, s)
	if run.ID != created.ID || !bytes.Equal(run.Payload, task.Payload) || !run.LocalOnly || run.Attempts != 1 || run.Status != StatusRunning {
		t.Fatalf("%+v", run)
	}
	c.Add(time.Second)
	if ok, err := s.finish(t.Context(), run.seq, StatusCompleted, Outcome{Status: 200, Body: json.RawMessage(`{"x":1}`), Backend: "b"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	got := get(t, s, "a", created.ID)
	if got.Status != StatusCompleted || string(got.Result) != `{"x":1}` || got.Backend != "b" || got.HTTPStatus != 200 || got.Payload != nil ||
		got.StartedAt == nil || got.FinishedAt == nil || got.FinishedAt.Sub(*got.StartedAt) != time.Second {
		t.Fatalf("%+v", got)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM payloads`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("payload kept after the end: %d %v", n, err)
	}
	// A late second finish must not change anything.
	if ok, err := s.finish(t.Context(), run.seq, StatusFailed, Outcome{}); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestEnqueueValidation(t *testing.T) {
	s := newStore(t, newClock())
	for name, c := range map[string]struct {
		edit   func(*Task)
		status int
		code   string
	}{
		"endpoint":     {func(x *Task) { x.Endpoint = "embeddings" }, 400, "invalid_endpoint"},
		"no payload":   {func(x *Task) { x.Payload = nil }, 400, "invalid_payload"},
		"array":        {func(x *Task) { x.Payload = json.RawMessage(`[1]`) }, 400, "invalid_payload"},
		"broken":       {func(x *Task) { x.Payload = json.RawMessage(`{"a"`) }, 400, "invalid_payload"},
		"tenant":       {func(x *Task) { x.Tenant = "" }, 400, "tenant_required"},
		"tenant space": {func(x *Task) { x.Tenant = "a " }, 400, "invalid_tenant"},
		"tenant line":  {func(x *Task) { x.Tenant = "a\nb" }, 400, "invalid_tenant"},
		"tenant long":  {func(x *Task) { x.Tenant = strings.Repeat("a", 257) }, 400, "invalid_tenant"},
		"size":         {func(x *Task) { x.Payload = make([]byte, MaxBody+1) }, 413, "payload_too_large"},
	} {
		t.Run(name, func(t *testing.T) {
			task := chat("a", "x", 0)
			c.edit(&task)
			_, err := s.Enqueue(t.Context(), task)
			wantCode(t, err, c.status, c.code)
		})
	}
}

func TestClaimOrder(t *testing.T) {
	s := newStore(t, newClock())
	for _, x := range []struct {
		text string
		prio int
	}{{"p5-old", 5}, {"p0-old", 0}, {"p5-new", 5}, {"p0-new", 0}, {"p-1", -1}} {
		put(t, s, chat("a", x.text, x.prio))
	}
	for _, want := range []string{"p-1", "p0-old", "p0-new", "p5-old", "p5-new"} {
		if c := claim(t, s); !strings.Contains(string(c.Payload), want) {
			t.Fatalf("got %s, want %s", c.Payload, want)
		}
	}
	if c := claim(t, s); c != nil {
		t.Fatalf("%+v", c)
	}
}

func TestTenantIsolationAndPaging(t *testing.T) {
	s := newStore(t, newClock())
	var ids []string
	for i := range 5 {
		ids = append([]string{put(t, s, chat("a", fmt.Sprint(i), 0)).ID}, ids...)
		put(t, s, chat("b", "other", 0))
	}
	_, err := s.Get(t.Context(), "b", ids[0])
	wantCode(t, err, 404, "task_not_found")
	wantCode(t, s.Delete(t.Context(), "b", ids[0]), 404, "task_not_found")
	_, _, err = s.List(t.Context(), "b", 10, ids[0])
	wantCode(t, err, 400, "invalid_cursor")

	var got []string
	after := ""
	for page := 0; ; page++ {
		l, more, err := s.List(t.Context(), "a", 2, after)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range l {
			if x.Tenant != "a" || x.Payload != nil {
				t.Fatalf("%+v", x)
			}
			got = append(got, x.ID)
		}
		if more != (page < 2) {
			t.Fatalf("page %d more=%v", page, more)
		}
		if !more {
			break
		}
		after = l[len(l)-1].ID
	}
	if strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("got %v want %v", got, ids)
	}
}

// Closing the file without finishing is what a crash leaves behind.
func TestCrashRecovery(t *testing.T) {
	c := newClock()
	path := filepath.Join(t.TempDir(), "tasks.db")
	s := openStore(t, path, c.Now)
	id := put(t, s, chat("a", "x", 0)).ID
	for i := 1; i <= MaxAttempts; i++ {
		run := claim(t, s)
		if run == nil || run.ID != id || run.Attempts != i || len(run.Payload) == 0 {
			t.Fatalf("attempt %d: %+v", i, run)
		}
		_ = s.Close()
		s = openStore(t, path, c.Now)
	}
	got := get(t, s, "a", id)
	if got.Status != StatusFailed || got.Error != "interrupted" || got.FinishedAt == nil {
		t.Fatalf("%+v", got)
	}
	if claim(t, s) != nil {
		t.Fatal("an exhausted task was started again")
	}
}

func TestPurgeRemovesText(t *testing.T) {
	c := newClock()
	path := filepath.Join(t.TempDir(), "tasks.db")
	s := openStore(t, path, c.Now)
	marker := "expired-marker-text"
	old := put(t, s, chat("a", strings.Repeat(marker, 20000), 0))
	run := claim(t, s)
	if _, err := s.finish(t.Context(), run.seq, StatusCompleted, Outcome{Status: 200, Body: oai.Encode(strings.Repeat(marker, 20000))}); err != nil {
		t.Fatal(err)
	}
	waiting := put(t, s, chat("a", "pending is never purged", 0))
	c.Add(time.Hour)
	if n, err := s.purge(t.Context(), c.Now().Add(-time.Hour)); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	before, _ := os.Stat(path)
	if n, err := s.purge(t.Context(), c.Now().Add(-time.Hour+time.Millisecond)); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	_, err := s.Get(t.Context(), "a", old.ID)
	wantCode(t, err, 404, "task_not_found")
	get(t, s, "a", waiting.ID)
	for _, p := range []string{path, path + "-wal"} {
		if raw, err := os.ReadFile(p); err == nil && bytes.Contains(raw, []byte(marker)) {
			t.Errorf("%s still holds the text", filepath.Base(p))
		}
	}
	after, _ := os.Stat(path)
	if after.Size() > 200<<10 {
		t.Errorf("space not given back: %d -> %d", before.Size(), after.Size())
	}
}

func TestDatabaseSettings(t *testing.T) {
	// The path has every character that means something in a URI.
	dir := filepath.Join(t.TempDir(), "a?b#c%20 d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tasks.db")
	if err := os.WriteFile(path, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(path, 0o666)
	s := openStore(t, path, nil)
	put(t, s, chat("a", "x", 0))
	files, _ := os.ReadDir(dir)
	if len(files) < 2 { // database and log
		t.Fatalf("files %v", files)
	}
	for _, f := range files {
		if i, _ := f.Info(); i.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", f.Name(), i.Mode())
		}
	}
	for pragma, want := range map[string]string{"journal_mode": "wal", "locking_mode": "exclusive", "synchronous": "1", "busy_timeout": "5000",
		"foreign_keys": "1", "auto_vacuum": "2", "secure_delete": "1", "user_version": "1"} {
		var got string
		if err := s.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %q", pragma, got, err, want)
		}
	}
	for _, q := range []struct{ sql, index string }{
		{`SELECT seq FROM tasks INDEXED BY tasks_queue WHERE status = 'pending' AND not_before <= 1 ORDER BY priority, seq LIMIT 1`, "tasks_queue"},
		{`SELECT status, count(*), min(created_at) FROM tasks GROUP BY status`, "tasks_status"},
		{`SELECT id FROM tasks WHERE tenant = 'a' AND seq < 9 ORDER BY seq DESC LIMIT 5`, "tasks_tenant"},
		{`SELECT seq FROM tasks WHERE finished_at < 5 LIMIT 5`, "tasks_expired"},
	} {
		var a, b, c int
		var plan string
		if err := s.db.QueryRow("EXPLAIN QUERY PLAN "+q.sql).Scan(&a, &b, &c, &plan); err != nil || !strings.Contains(plan, q.index) {
			t.Errorf("%s: plan %q (%v)", q.sql, plan, err)
		}
	}
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage.db")
	_ = os.WriteFile(garbage, bytes.Repeat([]byte("not a database "), 500), 0o600)
	newer := filepath.Join(dir, "newer.db")
	db, _ := sql.Open("sqlite", newer)
	if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	used := filepath.Join(dir, "used.db")
	put(t, openStore(t, used, nil), chat("a", "x", 0))

	for _, c := range []struct{ path, want string }{
		{"", "empty database path"},
		{filepath.Join(dir, "missing", "tasks.db"), "does not exist, is the volume mounted?"},
		{filepath.Join(garbage, "tasks.db"), "not a directory"},
		{dir, "cannot open the database"},
		{garbage, "not a database"},
		{newer, "newer than this release"},
		{used, "in use by another process"},
	} {
		s, err := open(c.path, nil, 20*time.Millisecond)
		if err == nil {
			_ = s.Close()
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Open(%q) = %v, want %q", c.path, err, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); err == nil {
		t.Error("the missing directory was created")
	}
}

func TestStoreErrorsAreSafe(t *testing.T) {
	s := newStore(t, newClock())
	_ = s.Close()
	_, err := s.Enqueue(t.Context(), chat("a", "x", 0))
	wantCode(t, err, 503, "batch_store_error")
	_, err = s.Stats(t.Context())
	wantCode(t, err, 503, "batch_store_error")

	s = newStore(t, newClock())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.Enqueue(ctx, chat("a", "x", 0))
	wantCode(t, err, 503, "batch_store_error")
	put(t, s, chat("a", "x", 0)) // the store survives a cancelled call
}

func TestConcurrentWriters(t *testing.T) {
	s := newStore(t, newClock())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 10 {
				if _, err := s.Enqueue(t.Context(), chat(fmt.Sprint("t", i), "x", 0)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	seen := make(chan int64, 100)
	for range 4 {
		wg.Go(func() {
			for range 10 {
				if c, err := s.claim(t.Context(), skip{}); err != nil {
					t.Error(err)
				} else if c != nil {
					seen <- c.seq
				}
			}
		})
	}
	wg.Wait()
	close(seen)
	unique := map[int64]bool{}
	for n := range seen {
		if unique[n] {
			t.Fatalf("task %d was claimed twice", n)
		}
		unique[n] = true
	}
	st, err := s.Stats(t.Context())
	if err != nil || st.Pending+st.Running != 80 || st.Running != int64(len(unique)) {
		t.Fatalf("%+v %v", st, err)
	}
}

// A file of 0.1.0 has no teams. It goes on working after the upgrade, and again after a rollback.
func TestTeamOfATask(t *testing.T) {
	path, c := filepath.Join(t.TempDir(), "tasks.db"), newClock()
	s := openStore(t, path, c.Now)
	old := put(t, s, chat("a", "x", 0))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE tasks DROP COLUMN team`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s = openStore(t, path, c.Now)
	if got := get(t, s, "a", old.ID); got.Team != "" || got.Tenant != "a" {
		t.Errorf("%+v", got)
	}
	task := chat("a", "y", -1)
	task.Team = "platform-eng"
	if got := put(t, s, task); got.Team != "platform-eng" || get(t, s, "a", got.ID).Team != "platform-eng" {
		t.Errorf("%+v", got)
	}
	if got := claim(t, s); got.Team != "platform-eng" || got.Endpoint != EndpointChat {
		t.Errorf("claimed %+v", got.Task)
	}
}
