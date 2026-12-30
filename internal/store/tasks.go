package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Durable task queue — see docs/TASKS.md for the design and its rationale.
//
// This file is the storage layer only. Nothing enqueues or leases through it
// yet; wiring happens in later steps so the semantics can be tested before any
// live path depends on them.
//
// The queue is generic work, not chat messages: a task carries a Kind (which
// selects a handler), an opaque JSON Payload the queue never interprets, and a
// PartitionKey that is the ONLY concurrency concept — tasks sharing a key run
// one at a time and in order, tasks with different keys run concurrently, and
// an empty key means no constraint at all.

// Task states.
const (
	TaskQueued = "queued"
	TaskLeased = "leased"
	TaskDone   = "done"
	TaskFailed = "failed" // terminal: attempts exhausted or permanently unprocessable
	// TaskExpired is terminal and distinct from failed on purpose: nothing went
	// wrong, the work simply stopped being worth doing. Conflating the two would
	// hide a real failure rate behind ordinary staleness.
	TaskExpired = "expired"
)

// Task sources — who enqueued the work.
const (
	TaskSourceTelegram  = "telegram"
	TaskSourceScheduler = "scheduler"
	TaskSourceA2A       = "a2a"
	TaskSourceAgent     = "agent"
)

// Task is one unit of durable work.
type Task struct {
	ID   int64
	Kind string
	// Source records who enqueued it, for accounting. It never selects the
	// handler — Kind does. Two sources can enqueue the same kind.
	Source string
	// IdempotencyKey makes enqueue exactly-once. Required and unique: a second
	// enqueue with the same key returns the existing task untouched.
	IdempotencyKey string
	// PartitionKey serializes tasks against each other. Empty = unconstrained.
	PartitionKey string
	Payload      string // JSON, handler-defined
	State        string
	Attempts     int
	MaxAttempts  int
	// NotBefore delays visibility. This is what the retired delegation system
	// could not express: it hardcoded a 60-minute TTL swept every minute, so a
	// "check this tomorrow at 09:00" task always expired before it was due.
	NotBefore *time.Time
	// ExpiresAt bounds staleness. Replay is only a gift while the work still
	// matters: a chat turn reclaimed after a crash is worth running because the
	// human is still waiting, but a heartbeat reclaimed hours after it was due
	// would report on a world that has moved on. Past this the task is dropped
	// with a recorded outcome instead of run late. Nil = never expires.
	ExpiresAt   *time.Time
	LeaseOwner  string
	LeasedUntil *time.Time
	EnqueuedAt  time.Time
	StartedAt   *time.Time
	DoneAt      *time.Time
	Result      string // handler-defined; what the assigner reads back
	LastError   string
}

const defaultMaxAttempts = 3

// DeriveIdempotencyKey builds a stable key from parts. Callers with a natural
// key (a Telegram message id, a schedule occurrence) should pass it; callers
// without one — an agent assigning itself work — get a content hash so a
// retried turn does not enqueue the same work twice.
func DeriveIdempotencyKey(parts ...string) string {
	norm := make([]string, 0, len(parts))
	for _, p := range parts {
		norm = append(norm, strings.Join(strings.Fields(p), " "))
	}
	sum := sha256.Sum256([]byte(strings.Join(norm, "\x00")))
	return hex.EncodeToString(sum[:])[:32]
}

// EnqueueTask registers work idempotently. When a task with the same
// idempotency key already exists it is returned as-is with created=false —
// including when it has already run, so a redelivery never re-executes.
func (s *Store) EnqueueTask(t Task) (id int64, created bool, err error) {
	if t.Kind == "" {
		return 0, false, fmt.Errorf("task kind is required")
	}
	if t.IdempotencyKey == "" {
		return 0, false, fmt.Errorf("task idempotency key is required")
	}
	if t.MaxAttempts <= 0 {
		t.MaxAttempts = defaultMaxAttempts
	}
	if t.Source == "" {
		t.Source = TaskSourceAgent
	}
	if t.Payload == "" {
		t.Payload = "{}"
	}

	// WRITE FIRST. An earlier version opened a transaction, SELECTed for the
	// key, then INSERTed — and a soak test against a copy of a live DB failed
	// 107 of 320 concurrent enqueues with SQLITE_BUSY, losing 3 of 40 distinct
	// tasks outright. SQLite answers a read-to-write UPGRADE with an immediate
	// busy error rather than honoring busy_timeout, and that is true however
	// short the transaction is: it is a property of the upgrade, not of the
	// span. FinishJobRun learned the same lesson on 7/30.
	//
	// ON CONFLICT DO NOTHING makes the insert itself the dedup, so the first
	// statement takes the write lock and a competing writer makes us WAIT.
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
		id, created, err := s.enqueueOnce(t)
		if err == nil {
			return id, created, nil
		}
		lastErr = err
		if !isBusy(err) {
			return 0, false, err
		}
	}
	return 0, false, lastErr
}

func (s *Store) enqueueOnce(t Task) (int64, bool, error) {
	res, err := s.db.Exec(`
		INSERT INTO tasks (kind, source, idempotency_key, partition_key, payload,
		                   state, attempts, max_attempts, not_before, expires_at, enqueued_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)
		ON CONFLICT(idempotency_key) DO NOTHING
	`, t.Kind, t.Source, t.IdempotencyKey, t.PartitionKey, t.Payload,
		TaskQueued, t.MaxAttempts, t.NotBefore, t.ExpiresAt, time.Now().UTC())
	if err != nil {
		return 0, false, err
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		id, err := res.LastInsertId()
		return id, true, err
	}

	// The key already existed. This read is safe: it is not inside a write
	// transaction, so there is no upgrade to fail.
	var existing int64
	if err := s.db.QueryRow(
		`SELECT id FROM tasks WHERE idempotency_key = ?`, t.IdempotencyKey).Scan(&existing); err != nil {
		return 0, false, err
	}
	return existing, false, nil
}

// LeaseTask claims the next ready task and marks it in flight, returning nil
// when nothing is available.
//
// Readiness has three conditions, and the partition rule is the subtle one: a
// task is skipped when ANOTHER task sharing its partition key is currently
// leased. That is what serializes a chat's turns without an in-memory mutex,
// and it is why partition_key rather than chat_id is the queue's only
// concurrency concept.
func (s *Store) LeaseTask(owner string, leaseFor time.Duration) (*Task, error) {
	if owner == "" {
		return nil, fmt.Errorf("lease owner is required")
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
		t, err := s.leaseOnce(owner, leaseFor)
		if err == nil {
			return t, nil
		}
		lastErr = err
		if !isBusy(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

// leaseOnce claims a task in ONE write statement.
//
// The selection is a subquery inside the UPDATE rather than a separate SELECT,
// for the same reason EnqueueTask inserts with ON CONFLICT: a transaction that
// reads and then upgrades to a write gets an immediate SQLITE_BUSY instead of
// waiting. The first soak run against a live-DB copy produced 47 lease errors
// from exactly that shape. Starting with the UPDATE takes the write lock up
// front, so a competing writer makes us wait.
func (s *Store) leaseOnce(owner string, leaseFor time.Duration) (*Task, error) {
	now := time.Now().UTC()
	var id int64
	err := s.db.QueryRow(`
		UPDATE tasks SET state = ?, lease_owner = ?, leased_until = ?,
		                 attempts = attempts + 1, started_at = coalesce(started_at, ?)
		WHERE id = (
			SELECT t.id FROM tasks t
			WHERE t.state = ?
			  -- Attempts are enforced HERE, not only in FailTask. A crashed
			  -- task is reclaimed straight back to queued, so a lease that
			  -- ignored the budget would re-run it forever: reclaim, lease,
			  -- crash, reclaim. Observed on 2026-08-06 — a chat turn with
			  -- max_attempts=1 was replayed as attempt 2.
			  AND t.attempts < t.max_attempts
			  AND (t.not_before IS NULL OR t.not_before <= ?)
			  -- Never hand out expired work. The sweep marks these terminal, but
			  -- a lease can race it, and starting a stale beat is the exact
			  -- failure expiry exists to prevent.
			  AND (t.expires_at IS NULL OR t.expires_at > ?)
			  AND (t.partition_key = '' OR NOT EXISTS (
			        SELECT 1 FROM tasks b
			        WHERE b.partition_key = t.partition_key
			          AND b.state = ?
			      ))
			ORDER BY t.id LIMIT 1
		)
		RETURNING id
	`, TaskLeased, owner, now.Add(leaseFor), now, TaskQueued, now, now, TaskLeased).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, nil // nothing ready
	}
	if err != nil {
		return nil, err
	}
	return s.GetTask(id)
}

// CompleteTask marks a leased task done with its handler result.
func (s *Store) CompleteTask(id int64, result string) error {
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		UPDATE tasks SET state = ?, result = ?, done_at = ?, lease_owner = '', leased_until = NULL
		WHERE id = ?
	`, TaskDone, result, now, id)
	return err
}

// FailTask records a failed attempt. The task returns to queued while attempts
// remain, and becomes terminally failed once they are exhausted — so a
// permanently broken task stops consuming workers instead of looping forever.
//
// One write statement, for the same reason as leaseOnce: this used to read the
// attempts and then write in one transaction, and SQLite answers that upgrade
// with an immediate SQLITE_BUSY when another connection writes. The failure was
// then not recorded and the task stayed leased.
func (s *Store) FailTask(id int64, errMsg string) (terminal bool, err error) {
	err = s.db.QueryRow(`
		UPDATE tasks SET
			state = CASE WHEN attempts >= max_attempts THEN ? ELSE ? END,
			done_at = CASE WHEN attempts >= max_attempts THEN ? ELSE done_at END,
			last_error = ?, lease_owner = '', leased_until = NULL
		WHERE id = ?
		RETURNING attempts >= max_attempts
	`, TaskFailed, TaskQueued, time.Now().UTC(), errMsg, id).Scan(&terminal)
	return terminal, err
}

// FailTaskPermanent marks a task failed outright, ignoring remaining attempts.
//
// For failures that cannot come out differently on a retry: an unregistered
// kind, an undecodable payload. Routing those through FailTask would return
// them to the queue to burn every remaining attempt against the same certain
// outcome, which turns a loud wiring bug into a quiet retry loop.
func (s *Store) FailTaskPermanent(id int64, errMsg string) error {
	_, err := s.db.Exec(`
		UPDATE tasks SET state = ?, last_error = ?, done_at = ?,
		                 lease_owner = '', leased_until = NULL
		WHERE id = ?
	`, TaskFailed, errMsg, time.Now().UTC(), id)
	return err
}

// PutBackTask returns a leased task whose work did not begin. It is ready again
// at notBefore and has not spent an attempt. keepUntil moves an earlier expiry
// out, so the task is not dropped for having waited its turn.
func (s *Store) PutBackTask(id int64, notBefore, keepUntil time.Time) error {
	_, err := s.db.Exec(`
		UPDATE tasks SET state = ?, attempts = max(attempts - 1, 0), not_before = ?,
		                 expires_at = CASE WHEN expires_at < ? THEN ? ELSE expires_at END,
		                 lease_owner = '', leased_until = NULL
		WHERE id = ? AND state = ?
	`, TaskQueued, notBefore.UTC(), keepUntil.UTC(), keepUntil.UTC(), id, TaskLeased)
	return err
}

// ReclaimTasks returns leased tasks to the queue when their owner is gone or
// their lease expired.
//
// Called at startup with the new boot id: any lease held by a different owner
// belonged to a process that no longer exists, so it cannot still be running.
// This replaces the age heuristic used for pending turns, which is
// simultaneously too short for a slow turn and too long for a crash loop.
func (s *Store) ReclaimTasks(currentOwner string) (int, error) {
	now := time.Now().UTC()

	// Retire first: a task whose attempts are spent has no replay left, and
	// returning it to the queue would either re-run work that already used its
	// budget or leave a row nobody can ever lease. Work that kills its worker
	// every time must stop, visibly, rather than loop.
	if _, err := s.db.Exec(`
		UPDATE tasks
		SET state = ?, lease_owner = '', leased_until = NULL, done_at = ?,
		    last_error = 'abandoned by a dead owner with no attempts remaining'
		WHERE state = ? AND (lease_owner != ? OR leased_until < ?)
		  AND attempts >= max_attempts
	`, TaskFailed, now, TaskLeased, currentOwner, now); err != nil {
		return 0, err
	}

	res, err := s.db.Exec(`
		UPDATE tasks
		SET state = ?, lease_owner = '', leased_until = NULL,
		    last_error = 'lease reclaimed: owner gone or lease expired'
		WHERE state = ? AND (lease_owner != ? OR leased_until < ?)
		  AND attempts < max_attempts
	`, TaskQueued, TaskLeased, currentOwner, now)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// GetTask returns one task by id, or nil when absent.
func (s *Store) GetTask(id int64) (*Task, error) {
	rows, err := s.db.Query(taskSelect+` WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := scanTasks(rows)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}

// GetTaskByIdempotencyKey returns the task carrying the given key, or nil.
// The Wave D poller uses it to ask whether a render for the current doc rev
// already ran — the "did we cause this page edit ourselves" heuristic.
func (s *Store) GetTaskByIdempotencyKey(key string) (*Task, error) {
	rows, err := s.db.Query(taskSelect+` WHERE idempotency_key = ?`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := scanTasks(rows)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return &out[0], nil
}

// ListTasks returns tasks in a state, newest first. Empty state = all.
func (s *Store) ListTasks(state string, limit int) ([]Task, error) {
	if limit <= 0 {
		limit = 50
	}
	q := taskSelect
	args := []any{}
	if state != "" {
		q += ` WHERE state = ?`
		args = append(args, state)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanTasks(rows)
}

const taskSelect = `
	SELECT id, kind, source, idempotency_key, partition_key, payload, state,
	       attempts, max_attempts, not_before, expires_at, lease_owner, leased_until,
	       enqueued_at, started_at, done_at, result, last_error
	FROM tasks`

func scanTasks(rows *sql.Rows) ([]Task, error) {
	var out []Task
	for rows.Next() {
		var t Task
		var notBefore, expiresAt, leasedUntil, startedAt, doneAt sql.NullTime
		if err := rows.Scan(&t.ID, &t.Kind, &t.Source, &t.IdempotencyKey, &t.PartitionKey,
			&t.Payload, &t.State, &t.Attempts, &t.MaxAttempts, &notBefore, &expiresAt, &t.LeaseOwner,
			&leasedUntil, &t.EnqueuedAt, &startedAt, &doneAt, &t.Result, &t.LastError); err != nil {
			return nil, err
		}
		for _, p := range []struct {
			src sql.NullTime
			dst **time.Time
		}{
			{notBefore, &t.NotBefore}, {expiresAt, &t.ExpiresAt}, {leasedUntil, &t.LeasedUntil},
			{startedAt, &t.StartedAt}, {doneAt, &t.DoneAt},
		} {
			if p.src.Valid {
				v := p.src.Time
				*p.dst = &v
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ExpireTasks drops queued work that is past its expiry, returning how many.
//
// Only QUEUED tasks are swept. A leased task is actively running and killing it
// mid-turn would be worse than letting it finish late — expiry answers "is this
// still worth STARTING", not "should this be interrupted".
func (s *Store) ExpireTasks() (int, error) {
	res, err := s.db.Exec(`
		UPDATE tasks SET state = ?, done_at = ?, lease_owner = '', leased_until = NULL,
		                 last_error = 'expired: past expires_at before it could run'
		WHERE state = ? AND expires_at IS NOT NULL AND expires_at < ?
	`, TaskExpired, time.Now().UTC(), TaskQueued, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// CountActiveByPayloadInt counts non-terminal tasks of a kind whose payload
// carries a given integer at a JSON path — the overlap question, asked of the
// queue rather than of an in-memory map.
//
// The dispatcher used to answer this from `running`/`buffered` maps that died
// with the process. Asking the table means overlap survives a restart: a beat
// still queued from before a deploy correctly blocks a duplicate.
func (s *Store) CountActiveByPayloadInt(kind, path string, value int64) (int, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT count(*) FROM tasks
		WHERE kind = ? AND state IN (?, ?) AND json_extract(payload, ?) = ?
	`, kind, TaskQueued, TaskLeased, path, value).Scan(&n)
	return n, err
}

// CountTasksByState returns a state histogram, for status surfaces.
func (s *Store) CountTasksByState() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT state, count(*) FROM tasks GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, rows.Err()
}

// retireLegacyTaskTable drops the pre-queue `/task` backlog table when it is
// present, matches the old shape, and is empty. Best-effort and silent on a
// fresh DB where the table never existed.
func (s *Store) retireLegacyTaskTable() {
	var ddl string
	if err := s.db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='table' AND name='tasks'`).Scan(&ddl); err != nil {
		return // no tasks table yet — fresh DB
	}
	// The new schema has these; the legacy one does not.
	if strings.Contains(ddl, "idempotency_key") {
		return // already the queue
	}
	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM tasks`).Scan(&rows); err != nil || rows > 0 {
		if rows > 0 {
			slog.Warn("legacy /task table has rows — leaving it in place; the work queue cannot claim the name",
				"rows", rows)
		}
		return
	}
	if _, err := s.db.Exec(`DROP TABLE tasks`); err != nil {
		slog.Warn("failed to retire legacy /task table", "error", err)
		return
	}
	slog.Info("retired the empty legacy /task backlog table; work queue takes the name")
}

// openRawForTest opens the DB without running migrations. Test-only helper for
// constructing legacy-shaped databases.
func openRawForTest(path string) (*sql.DB, error) {
	return sql.Open("sqlite", path)
}

// SetTaskResult records a result on a task WITHOUT changing its state.
//
// This is the agent-completion path, and the split matters: the agent supplies
// the result, the worker owns the lifecycle. An agent that could mark its own
// task done could also mark a task done it never did — and this codebase
// already learned that agents report work they did not perform, which is why
// write verification exists. So "complete" from an agent writes evidence; only
// the worker that holds the lease moves the state.
func (s *Store) SetTaskResult(id int64, result string) error {
	res, err := s.db.Exec(`UPDATE tasks SET result = ? WHERE id = ? AND state = ?`,
		result, id, TaskLeased)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("task %d is not currently running (already finished, or never leased)", id)
	}
	return nil
}

// TaskResult reads back a task's recorded result.
func (s *Store) TaskResult(id int64) (string, error) {
	var out string
	err := s.db.QueryRow(`SELECT result FROM tasks WHERE id = ?`, id).Scan(&out)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("task %d not found", id)
	}
	return out, err
}
