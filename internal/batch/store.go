package batch

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"modernc.org/sqlite"

	"github.com/TheUnixRoot/topology-gateway-operator/internal/oai"
)

const (
	schemaVersion = 1
	busyTimeout   = 5 * time.Second
	writeTimeout  = 30 * time.Second
	purgeBatch    = 200
)

// Bodies live in tables of their own: a status change must not rewrite megabytes, and a listing must not walk them.
const schema = `
CREATE TABLE tasks (
  seq         INTEGER PRIMARY KEY AUTOINCREMENT,
  id          TEXT    NOT NULL UNIQUE,
  tenant      TEXT    NOT NULL,
  endpoint    TEXT    NOT NULL,
  status      TEXT    NOT NULL CHECK (status IN ('pending','running','completed','failed')),
  local_only  INTEGER NOT NULL DEFAULT 0,
  priority    INTEGER NOT NULL DEFAULT 0,
  attempts    INTEGER NOT NULL DEFAULT 0,
  http_status INTEGER NOT NULL DEFAULT 0,
  backend     TEXT    NOT NULL DEFAULT '',
  error       TEXT    NOT NULL DEFAULT '',
  not_before  INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  started_at  INTEGER,
  finished_at INTEGER
);
CREATE INDEX tasks_status  ON tasks (status, created_at);
CREATE INDEX tasks_queue   ON tasks (priority, seq) WHERE status = 'pending';
CREATE INDEX tasks_tenant  ON tasks (tenant, seq);
CREATE INDEX tasks_expired ON tasks (finished_at) WHERE finished_at IS NOT NULL;
CREATE TABLE payloads (seq INTEGER PRIMARY KEY REFERENCES tasks(seq) ON DELETE CASCADE, body BLOB NOT NULL);
CREATE TABLE results  (seq INTEGER PRIMARY KEY REFERENCES tasks(seq) ON DELETE CASCADE, body BLOB NOT NULL);
CREATE TABLE meta     (key TEXT PRIMARY KEY, value INTEGER NOT NULL) WITHOUT ROWID;
`

const taskColumns = `seq, id, tenant, team, endpoint, status, local_only, priority, attempts, http_status, backend, error, created_at, started_at, finished_at`

// Store is the task queue. It is safe for concurrent use. One process owns the file: a second Open fails.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens or creates the database. Tasks that were running when the previous process died go back to pending, or fail
// after MaxAttempts.
func Open(path string, now func() time.Time) (*Store, error) { return open(path, now, busyTimeout) }

func open(path string, now func() time.Time, busy time.Duration) (_ *Store, err error) {
	if now == nil {
		now = time.Now
	}
	if path == "" {
		return nil, errors.New("batch store: empty database path")
	}
	if path, err = filepath.Abs(path); err != nil {
		return nil, fmt.Errorf("batch store: %w", err)
	}
	dir := filepath.Dir(path)
	if st, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("batch store: directory %s does not exist, is the volume mounted?", dir)
	} else if err != nil {
		return nil, fmt.Errorf("batch store: %w", err)
	} else if !st.IsDir() {
		return nil, fmt.Errorf("batch store: %s is not a directory", dir)
	}
	// SQLite gives its side files the mode of the database, so create it before SQLite does.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("batch store: cannot open the database: %w", err)
	}
	_ = f.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !(p != path && errors.Is(err, fs.ErrNotExist)) {
			return nil, fmt.Errorf("batch store: cannot restrict the database file: %w", err)
		}
	}

	q := url.Values{
		"_busy_timeout": {strconv.FormatInt(busy.Milliseconds(), 10)},
		"_auto_vacuum":  {"INCREMENTAL"},
		"_foreign_keys": {"1"},
		"_journal_mode": {"WAL"},
		"_synchronous":  {"NORMAL"},
		"_txlock":       {"immediate"},
		// The exclusive lock keeps a second replica from running the same tasks. The driver applies _pragma before _journal_mode.
		"_pragma": {"locking_mode(EXCLUSIVE)", "secure_delete(ON)", "temp_store(MEMORY)", "journal_size_limit(67108864)"},
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("batch store: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, now: now}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		var se *sqlite.Error
		if errors.As(err, &se) && se.Code()&0xff == 5 {
			return nil, errors.New("batch store: the database is in use by another process")
		}
		return nil, fmt.Errorf("batch store: cannot prepare the database: %w", err)
	}
	if err := s.recover(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("batch store: cannot recover interrupted tasks: %w", err)
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var v int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	switch {
	case v == schemaVersion:
		if err := addTeam(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	case v > schemaVersion:
		return fmt.Errorf("schema version %d is newer than this release (%d)", v, schemaVersion)
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	if err := addTeam(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = `+strconv.Itoa(schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// addTeam adds the column of 0.2.0. It keeps the version of the schema, because 0.1.0 can go on using such a file.
func addTeam(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('tasks') WHERE name = 'team'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN team TEXT NOT NULL DEFAULT ''`)
	return err
}

// Close releases the file. Tasks still running are recovered by the next Open.
func (s *Store) Close() error { return s.db.Close() }

// storeError hides the driver error: only its numeric class is useful, and safe, outside.
func storeError(err error) error {
	if err == nil {
		return nil
	}
	var e *oai.Error
	if errors.As(err, &e) {
		return e
	}
	msg := "the batch store failed"
	var se *sqlite.Error
	switch {
	case errors.As(err, &se):
		msg += " (sqlite code " + strconv.Itoa(se.Code()) + ")"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		msg = "the batch store operation was interrupted"
	}
	return &oai.Error{Status: http.StatusServiceUnavailable, Type: "server_error", Code: "batch_store_error", Message: msg}
}

func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storeError(err)
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return storeError(err)
	}
	return storeError(tx.Commit())
}

func (s *Store) nowMilli() int64 { return s.now().UnixMilli() }

func scanTask(scan func(...any) error) (seq int64, t Task, err error) {
	var created int64
	var started, finished sql.NullInt64
	err = scan(&seq, &t.ID, &t.Tenant, &t.Team, &t.Endpoint, &t.Status, &t.LocalOnly, &t.Priority, &t.Attempts, &t.HTTPStatus, &t.Backend, &t.Error,
		&created, &started, &finished)
	t.CreatedAt = time.UnixMilli(created).UTC()
	at := func(n sql.NullInt64) *time.Time {
		if !n.Valid {
			return nil
		}
		v := time.UnixMilli(n.Int64).UTC()
		return &v
	}
	t.StartedAt, t.FinishedAt = at(started), at(finished)
	return seq, t, err
}

// Enqueue stores a new pending task. ID, status, counters and times are set here. The returned task has no payload.
func (s *Store) Enqueue(ctx context.Context, t Task) (Task, error) {
	if err := checkTask(t); err != nil {
		return Task{}, err
	}
	var raw [12]byte
	_, _ = rand.Read(raw[:]) // never fails
	out := Task{ID: "task_" + hex.EncodeToString(raw[:]), Tenant: t.Tenant, Team: t.Team, Endpoint: t.Endpoint, Status: StatusPending,
		LocalOnly: t.LocalOnly, Priority: t.Priority, CreatedAt: time.UnixMilli(s.nowMilli()).UTC()}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `INSERT INTO tasks (id, tenant, team, endpoint, status, local_only, priority, created_at) VALUES (?,?,?,?,'pending',?,?,?)`,
			out.ID, out.Tenant, out.Team, out.Endpoint, out.LocalOnly, out.Priority, out.CreatedAt.UnixMilli())
		if err != nil {
			return err
		}
		seq, err := r.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO payloads (seq, body) VALUES (?,?)`, seq, []byte(t.Payload))
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return out, nil
}

// Get returns a task of the tenant with its result, without its payload.
func (s *Store) Get(ctx context.Context, tenant, id string) (Task, error) {
	var out Task
	err := s.tx(ctx, func(tx *sql.Tx) error {
		seq, t, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ? AND tenant = ?`, id, tenant).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound()
		} else if err != nil {
			return err
		}
		var body []byte
		if err := tx.QueryRowContext(ctx, `SELECT body FROM results WHERE seq = ?`, seq).Scan(&body); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		t.Result = body
		out = t
		return nil
	})
	return out, err
}

// resultSize lets the server reserve memory before it loads a result.
func (s *Store) resultSize(ctx context.Context, tenant, id string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(length(r.body), 0) FROM tasks t LEFT JOIN results r ON r.seq = t.seq WHERE t.id = ? AND t.tenant = ?`, id, tenant).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errNotFound()
	}
	return n, storeError(err)
}

// List returns the tasks of a tenant, newest first, without payloads and results. after is the id of the last task of the
// previous page.
func (s *Store) List(ctx context.Context, tenant string, limit int, after string) (tasks []Task, more bool, err error) {
	if limit <= 0 {
		limit = defaultLimit
	}
	limit = min(limit, maxLimit)
	tasks = []Task{}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		before := int64(1<<63 - 1)
		if after != "" {
			err := tx.QueryRowContext(ctx, `SELECT seq FROM tasks WHERE id = ? AND tenant = ?`, after, tenant).Scan(&before)
			if errors.Is(err, sql.ErrNoRows) {
				return badRequest("invalid_cursor", "the task named by after does not exist")
			} else if err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE tenant = ? AND seq < ? ORDER BY seq DESC LIMIT ?`, tenant, before, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			_, t, err := scanTask(rows.Scan)
			if err != nil {
				return err
			}
			tasks = append(tasks, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, err
	}
	if len(tasks) > limit {
		return tasks[:limit], true, nil
	}
	return tasks, false, nil
}

// Delete removes a task of the tenant in any state.
func (s *Store) Delete(ctx context.Context, tenant, id string) error {
	r, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ? AND tenant = ?`, id, tenant)
	if err != nil {
		return storeError(err)
	}
	if n, err := r.RowsAffected(); err != nil {
		return storeError(err)
	} else if n == 0 {
		return errNotFound()
	}
	return nil
}

// Stats counts the tasks. Draining and WindowOpen belong to the server.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT status, count(*), min(created_at) FROM tasks GROUP BY status`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var status string
			var n, oldest int64
			if err := rows.Scan(&status, &n, &oldest); err != nil {
				return err
			}
			switch status {
			case StatusPending:
				st.Pending = n
				st.OldestPendingSeconds = max(0, float64(s.nowMilli()-oldest)/1000)
			case StatusRunning:
				st.Running = n
			case StatusCompleted:
				st.Completed = n
			case StatusFailed:
				st.Failed = n
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var last int64
		err = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'last_drain'`).Scan(&last)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		t := time.UnixMilli(last).UTC()
		st.LastDrain = &t
		return err
	})
	return st, err
}

func (s *Store) ping(ctx context.Context) error {
	var n int
	return storeError(s.db.QueryRowContext(ctx, `SELECT count(*) FROM meta`).Scan(&n))
}

// recover puts running tasks back to pending. Only valid while nothing runs: on open, and before a drain starts.
func (s *Store) recover(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM payloads WHERE seq IN (SELECT seq FROM tasks WHERE status = 'running' AND attempts >= ?)`, MaxAttempts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'failed', error = 'interrupted', finished_at = ? WHERE status = 'running' AND attempts >= ?`,
			s.nowMilli(), MaxAttempts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'pending' WHERE status = 'running'`); err != nil {
			return err
		}
		return nil
	})
}

// prepareDrain recovers orphans, lifts the retry delays (somebody asked to run now) and counts the pending tasks.
func (s *Store) prepareDrain(ctx context.Context) (int64, error) {
	if err := s.recover(ctx); err != nil {
		return 0, err
	}
	if err := s.lift(ctx); err != nil {
		return 0, err
	}
	return s.pending(ctx)
}

// lift makes every pending task due now, and empties the wait lists.
func (s *Store) lift(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tasks SET not_before = 0 WHERE status = 'pending' AND not_before <> 0`)
	return storeError(err)
}

// due says whether a task could start now. Those on a wait list count: only a drain knows whether they still have to wait.
func (s *Store) due(ctx context.Context) (ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks INDEXED BY tasks_queue WHERE status = 'pending' AND not_before <= ?)`, s.nowMilli()).Scan(&ok)
	return ok, storeError(err)
}

// setDrainMark records the drain that is active, so that the next process can go on with it. drainNone clears the mark.
func (s *Store) setDrainMark(ctx context.Context, mode int) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('draining', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, mode)
	return storeError(err)
}

func (s *Store) drainMark(ctx context.Context) (mode int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'draining'`).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return drainNone, nil
	}
	return mode, storeError(err)
}

func (s *Store) pending(ctx context.Context) (n int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM tasks WHERE status = 'pending'`).Scan(&n)
	return n, storeError(err)
}

func (s *Store) drained(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('last_drain', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, s.nowMilli())
	return storeError(err)
}

// claimed is a running task, its row number and the wait list it comes from, if any.
type claimed struct {
	Task
	seq, list int64
}

// kind groups the tasks that mostly need the same backends. claim builds the same text.
func (t *Task) kind() string {
	if t.LocalOnly {
		return t.Endpoint + "1"
	}
	return t.Endpoint + "0"
}

// waitList returns the not_before of the tasks that wait for the same backends instead of a time. It is negative, so a drain
// that does not know the list finds them due and tries one.
func waitList(waitsFor string) time.Time {
	h := fnv.New64a()
	_, _ = h.Write([]byte(waitsFor))
	return time.UnixMilli(-1 - int64(h.Sum64()>>16))
}

// skip holds what claim has to leave in the queue.
type skip struct {
	kinds []string
	lists []int64
}

// claim starts the next task: lowest priority value first, then age. nil when no task is due.
func (s *Store) claim(ctx context.Context, not skip) (*claimed, error) {
	var c *claimed
	kinds, err := json.Marshal(append([]string{}, not.kinds...)) // [] and not null, which would exclude everything
	if err != nil {
		return nil, err
	}
	lists, err := json.Marshal(append([]int64{}, not.lists...))
	if err != nil {
		return nil, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var list int64
		row := tx.QueryRowContext(ctx, `UPDATE tasks SET status = 'running', attempts = attempts + 1, started_at = ?1 WHERE seq =
			(SELECT seq FROM tasks INDEXED BY tasks_queue WHERE status = 'pending' AND not_before <= ?1
				AND not_before NOT IN (SELECT value FROM json_each(?2)) AND endpoint || local_only NOT IN (SELECT value FROM json_each(?3))
				ORDER BY priority, seq LIMIT 1) RETURNING `+taskColumns+`, not_before`, s.nowMilli(), string(lists), string(kinds))
		seq, t, err := scanTask(func(dst ...any) error { return row.Scan(append(dst, &list)...) })
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		var body []byte
		if err := tx.QueryRowContext(ctx, `SELECT body FROM payloads WHERE seq = ?`, seq).Scan(&body); err != nil {
			return err
		}
		t.Payload = json.RawMessage(body)
		c = &claimed{Task: t, seq: seq, list: list}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// finish stores the end of a running task and erases its payload. false: the task was deleted meanwhile.
func (s *Store) finish(ctx context.Context, seq int64, status string, o Outcome) (found bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, http_status = ?, backend = ?, error = ?, finished_at = ? WHERE seq = ? AND status = 'running'`,
			status, o.Status, o.Backend, o.Error, s.nowMilli(), seq)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return err
		}
		found = true
		if len(o.Body) > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO results (seq, body) VALUES (?,?)`, seq, []byte(o.Body)); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM payloads WHERE seq = ?`, seq)
		return err
	})
	return found, err
}

// requeue puts a running task back to pending, not before a time. refund gives back the attempt.
func (s *Store) requeue(ctx context.Context, seq int64, o Outcome, notBefore time.Time, refund bool) (found bool, err error) {
	r, err := s.db.ExecContext(ctx, `UPDATE tasks SET status = 'pending', http_status = ?, backend = ?, error = ?, not_before = ?, attempts = attempts - ? WHERE seq = ? AND status = 'running'`,
		o.Status, o.Backend, o.Error, notBefore.UnixMilli(), refund, seq)
	if err != nil {
		return false, storeError(err)
	}
	n, err := r.RowsAffected()
	return n > 0, storeError(err)
}

// purge deletes the tasks that finished before a time and gives the space back.
func (s *Store) purge(ctx context.Context, before time.Time) (total int64, err error) {
	for {
		r, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE seq IN (SELECT seq FROM tasks WHERE finished_at < ? LIMIT ?)`, before.UnixMilli(), purgeBatch)
		if err != nil {
			return total, storeError(err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return total, storeError(err)
		}
		total += n
		if n < purgeBatch {
			break
		}
	}
	if total == 0 {
		return 0, nil
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA incremental_vacuum`); err != nil {
		return total, storeError(err)
	}
	// Expired text must not survive in the log either.
	_, err = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return total, storeError(err)
}
