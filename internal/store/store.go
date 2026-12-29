package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

type Session struct {
	ID                int64
	ChatID            int64
	MessageThreadID   int64 // Telegram forum topic ID (0 = main chat / no topic)
	ProviderSessionID string
	Status            string
	CreatedAt         time.Time
	UpdatedAt         time.Time

	// Lifecycle fields (see docs/SESSION-LIFECYCLE.md). `Generation` increments
	// on rotation; all other fields key off it. `PrefixHash` captures the frozen
	// Channel A contents (identity + skills + pinned memory snapshot) at
	// generation start — drift from the current live value triggers rotation.
	// `CompactState` is '' (idle) or 'compacting' (proactive compaction in
	// flight). `RotatePending` is a boolean flag set by soft triggers;
	// `RotateReason` records WHICH trigger set it (cost | latency |
	// pinned_overflow | manual | prompt_changed) so logs attribute the cause
	// instead of a generic "rotate_pending" — see docs/MODEL-SESSION-CONFIG.md
	// (S4). `RotateFlaggedAt` records WHEN the flag was set (zero on legacy rows
	// that predate the column) so fingerprint-triggered rotations can be deferred
	// to the idle prewarm tick with a max-staleness cap (V2-H45).
	Generation          int64
	PrefixHash          string
	GenerationStartedAt time.Time
	RotatePending       bool
	RotateReason        string
	RotateFlaggedAt     time.Time
	CompactState        string
}

// SessionSummary is the carry-forward artifact written at rotation. The
// `Summary` is the compacted conversation; `MemoryPack` is JSON with the
// top-N semantically-relevant memories selected from ghost at close time.
type SessionSummary struct {
	ID         int64
	ChatID     int64
	ThreadID   int64
	Generation int64
	ClosedAt   time.Time
	Summary    string
	MemoryPack string
}

type Message struct {
	ID        int64
	SessionID int64
	Role      string
	Content   string
	CreatedAt time.Time
}

// MessageMap links Telegram message IDs to session exchanges so that
// reactions on a specific bot response can be traced back to the
// originating user message and session.
type MessageMap struct {
	ID            int64
	ChatID        int64
	UserMessageID int
	BotMessageID  int
	SessionID     int64
	UserMessage   string // original user message text
	BotResponse   string // bot response text
	CreatedAt     time.Time
}

// Schedule represents a scheduled notification or prompt.
//
// NOTE: the V3-T1 reliability columns (DedupKey, PausedReason, ExpectedNextAt,
// LastSuccessAt) are only populated by the queries that explicitly select them
// — ListAllSchedules and GetScheduleByID. The legacy hot-path queries
// (GetDueSchedules, ListSchedules, GetSchedule) leave them zero on purpose so
// the firing path keeps its original column list.
type Schedule struct {
	ID        int64
	ChatID    int64
	Label     string
	Message   string
	Schedule  string // cron expression or ISO8601 for one-shot
	Timezone  string
	Type      string // "cron" or "once"
	Mode      string // "notify", "prompt", or "event" (event-mode message is a JSON envelope; see scheduler/event.go)
	NextRunAt time.Time
	LastRunAt *time.Time
	Enabled   bool
	CreatedAt time.Time

	// DedupKey is the stable idempotency key derived from
	// (chat_id, type, schedule-expr, message-hash). Empty for rows created
	// before idempotent registration existed, and for the internal
	// heartbeat/bridge paths that do not register through /schedule.
	DedupKey string
	// PausedReason is machine-readable and non-empty only when the scheduler
	// auto-paused the row after an unrecoverable config error
	// (invalid_cron | invalid_interval | no_next_run | missing_chat). A stop with its
	// project or goal records project_* or goal_* here.
	PausedReason string
	// ExpectedNextAt is the EXACT next occurrence, before firing jitter.
	// next_run_at carries the jittered moment; this column carries the truth
	// the dead-man's-switch measures against.
	ExpectedNextAt *time.Time
	// LastSuccessAt is the last fire that actually reached the agent/chat
	// (job_runs.outcome = 'fired_ok'). Distinct from last_run_at, which
	// advances even when the fire failed.
	LastSuccessAt *time.Time
	// OverlapPolicy is "skip" | "buffer_one" | "allow"; empty means the
	// scheduler's per-type default.
	OverlapPolicy string
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_time_format=sqlite")
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	// WAL + busy_timeout ride in the DSN so EVERY pooled connection gets
	// them: busy_timeout is per-connection, and a db.Exec pragma only covers
	// the one conn that ran it — later pool conns failed instantly with
	// SQLITE_BUSY under write contention (observed 7/14 during turn-end
	// write bursts).
	//
	// _time_format=sqlite makes the driver write time.Time as
	// "2006-01-02 15:04:05.999999999-07:00" instead of Go's t.String(), whose
	// " +0000 UTC" tail SQLite's date functions cannot parse. Without it,
	// every timestamp this process writes is opaque to datetime()/julianday()
	// — the root cause of the scheduler comparing timestamps as strings, and
	// a live trap for any future retention sweep, which would match no rows
	// and silently prune nothing. Reads accept both formats, so mixed DBs are
	// safe; migrateTimeFormat normalizes the rows that get date-queried.

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := s.migratePendingTurns(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate pending_turns: %w", err)
	}
	if err := s.migrateTimeFormat(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate time format: %w", err)
	}

	return s, nil
}

func (s *Store) migrate() error {
	// Phase 1: create tables. `CREATE TABLE IF NOT EXISTS` is a no-op on
	// legacy DBs that still have the old column-less schema, which is fine —
	// Phase 2 will rebuild the sessions table to add message_thread_id.
	// Indexes that reference message_thread_id must wait until Phase 3 so they
	// don't fail on legacy DBs during the initial apply.
	tableSchema := `
	CREATE TABLE IF NOT EXISTS sessions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		message_thread_id INTEGER NOT NULL DEFAULT 0,
		claude_session_id TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'active',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(chat_id, message_thread_id)
	);

	CREATE TABLE IF NOT EXISTS messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id INTEGER NOT NULL,
		role TEXT NOT NULL,
		content TEXT NOT NULL,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (session_id) REFERENCES sessions(id)
	);

	CREATE TABLE IF NOT EXISTS message_map (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		user_message_id INTEGER NOT NULL,
		bot_message_id INTEGER NOT NULL,
		session_id INTEGER NOT NULL,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (session_id) REFERENCES sessions(id)
	);

	CREATE INDEX IF NOT EXISTS idx_sessions_chat_id ON sessions(chat_id);
	CREATE INDEX IF NOT EXISTS idx_messages_session_id ON messages(session_id);
	CREATE INDEX IF NOT EXISTS idx_message_map_chat_bot ON message_map(chat_id, bot_message_id);

	CREATE TABLE IF NOT EXISTS schedules (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id     INTEGER NOT NULL,
		label       TEXT NOT NULL DEFAULT '',
		message     TEXT NOT NULL,
		schedule    TEXT NOT NULL,
		timezone    TEXT NOT NULL DEFAULT 'UTC',
		type        TEXT NOT NULL DEFAULT 'cron',
		mode        TEXT NOT NULL DEFAULT 'notify',
		next_run_at DATETIME NOT NULL,
		last_run_at DATETIME,
		enabled     INTEGER NOT NULL DEFAULT 1,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_schedules_next_run ON schedules(enabled, next_run_at);
	CREATE INDEX IF NOT EXISTS idx_schedules_chat ON schedules(chat_id);
	`
	if _, err := s.db.Exec(tableSchema); err != nil {
		return err
	}

	// Add columns for message content (idempotent for existing databases).
	for _, col := range []string{
		"ALTER TABLE message_map ADD COLUMN user_message TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE message_map ADD COLUMN bot_response TEXT NOT NULL DEFAULT ''",
	} {
		s.db.Exec(col) // ignore "duplicate column" errors
	}

	// Phase 2: upgrade legacy sessions tables that pre-date message_thread_id.
	// Old schema had UNIQUE(chat_id); the new schema needs UNIQUE(chat_id, message_thread_id).
	// SQLite can't alter constraints in-place — rebuild the table.
	if err := s.upgradeSessionsThreadID(); err != nil {
		return fmt.Errorf("upgrade sessions for message_thread_id: %w", err)
	}

	// Phase 3: composite index now that the column is guaranteed to exist.
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_sessions_chat_thread ON sessions(chat_id, message_thread_id)`); err != nil {
		return fmt.Errorf("create idx_sessions_chat_thread: %w", err)
	}

	// Token usage tracking per exchange.
	usageSchema := `
	CREATE TABLE IF NOT EXISTS usage (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		session_id INTEGER NOT NULL,
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		cost_usd REAL NOT NULL DEFAULT 0,
		num_turns INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_usage_chat_id ON usage(chat_id);
	CREATE INDEX IF NOT EXISTS idx_usage_created_at ON usage(created_at);
	`
	if _, err := s.db.Exec(usageSchema); err != nil {
		return err
	}

	// Add source column to usage table (idempotent for existing databases).
	s.db.Exec("ALTER TABLE usage ADD COLUMN source TEXT NOT NULL DEFAULT 'interactive'")
	// cost_usd_total keeps the CLI's raw cumulative session cost; cost_usd
	// holds the per-exchange delta so SUM(cost_usd) is meaningful.
	s.db.Exec("ALTER TABLE usage ADD COLUMN cost_usd_total REAL NOT NULL DEFAULT 0")
	// model records which model actually served each turn — so per-turn model
	// routing (conversation vs heartbeat vs deep vs fable-keyword) is visible
	// instead of inferred. Added after a cross-model identity-pollution bug.
	s.db.Exec("ALTER TABLE usage ADD COLUMN model TEXT NOT NULL DEFAULT ''")
	// Backfill: pre-migration rows stored the cumulative total in cost_usd.
	// Copy it over so the first post-migration delta doesn't book a whole
	// session's running total. Idempotent — post-migration rows always have
	// cost_usd_total set at insert.
	s.db.Exec("UPDATE usage SET cost_usd_total = cost_usd WHERE cost_usd_total = 0 AND cost_usd > 0")
	// Per-turn phase timings (V2-H18 latency attribution): queue wait before
	// dispatch, time-to-first-token, and total Send wall clock, in ms.
	s.db.Exec("ALTER TABLE usage ADD COLUMN queue_ms INTEGER NOT NULL DEFAULT 0")
	s.db.Exec("ALTER TABLE usage ADD COLUMN first_event_ms INTEGER NOT NULL DEFAULT 0")
	// True end-to-end timings on message_map (V2-H33): what the OWNER
	// experienced, Telegram send → first visible words → final delivery.
	s.db.Exec("ALTER TABLE message_map ADD COLUMN e2e_recv_lag_ms INTEGER NOT NULL DEFAULT 0")
	s.db.Exec("ALTER TABLE message_map ADD COLUMN e2e_lock_wait_ms INTEGER NOT NULL DEFAULT 0")
	s.db.Exec("ALTER TABLE message_map ADD COLUMN e2e_first_visible_ms INTEGER NOT NULL DEFAULT 0")
	s.db.Exec("ALTER TABLE message_map ADD COLUMN e2e_total_ms INTEGER NOT NULL DEFAULT 0")
	s.db.Exec("ALTER TABLE usage ADD COLUMN ttft_ms INTEGER NOT NULL DEFAULT 0")
	s.db.Exec("ALTER TABLE usage ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0")
	// Overlap policy: what to do when a schedule comes due while its previous
	// run is still in flight. Empty means the type default (skip for
	// heartbeats, buffer_one otherwise) — see scheduler/policy.go.
	s.db.Exec("ALTER TABLE schedules ADD COLUMN overlap_policy TEXT NOT NULL DEFAULT ''")

	// Per-exchange tool-call log. One row per tool_use block observed in the
	// Claude stream — powers usage analysis (which tools/skills actually get
	// used, failure rates, media-generation metering).
	toolUseSchema := `
	CREATE TABLE IF NOT EXISTS tool_uses (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		session_id INTEGER NOT NULL,
		source TEXT NOT NULL DEFAULT 'interactive',
		tool_name TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT '',
		failed INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_tool_uses_created ON tool_uses(created_at);
	CREATE INDEX IF NOT EXISTS idx_tool_uses_name ON tool_uses(tool_name, created_at);
	`
	if _, err := s.db.Exec(toolUseSchema); err != nil {
		return err
	}
	// Tool execution wall clock (tool-infra observability): tool_use →
	// tool_result gap. 0 = no result observed (interrupted turn or pre-fix row).
	s.db.Exec("ALTER TABLE tool_uses ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0")

	// RPC call ledger: every skill-script hit on bridge.sock, timed. This is
	// the other half of the tool-infra surface — MCP-native tools land in
	// tool_uses; skill scripts land here.
	rpcCallSchema := `
	CREATE TABLE IF NOT EXISTS rpc_calls (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		endpoint TEXT NOT NULL,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		status INTEGER NOT NULL DEFAULT 200,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_rpc_calls_created ON rpc_calls(endpoint, created_at);
	`
	if _, err := s.db.Exec(rpcCallSchema); err != nil {
		return err
	}

	// Shadow tier-router ledger (V2-H11 phase 2): per-turn predicted model
	// tier next to realized complexity. Log-only — grades the routing
	// heuristics before any live routing exists.
	tierSchema := `
	CREATE TABLE IF NOT EXISTS tier_decisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		session_id INTEGER NOT NULL,
		source TEXT NOT NULL DEFAULT 'interactive',
		predicted_tier TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		msg_chars INTEGER NOT NULL DEFAULT 0,
		tool_calls INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		cache_read_tokens INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_tier_decisions_created ON tier_decisions(created_at);
	CREATE INDEX IF NOT EXISTS idx_tier_decisions_tier ON tier_decisions(predicted_tier, created_at);
	`
	if _, err := s.db.Exec(tierSchema); err != nil {
		return err
	}

	// Phase 4: lifecycle columns on sessions (see docs/SESSION-LIFECYCLE.md).
	// Idempotent — duplicate-column errors are ignored on legacy DBs.
	for _, col := range []string{
		"ALTER TABLE sessions ADD COLUMN generation INTEGER NOT NULL DEFAULT 1",
		"ALTER TABLE sessions ADD COLUMN prefix_hash TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE sessions ADD COLUMN generation_started_at DATETIME",
		"ALTER TABLE sessions ADD COLUMN rotate_pending INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE sessions ADD COLUMN compact_state TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE sessions ADD COLUMN rotate_reason TEXT NOT NULL DEFAULT ''",
		// V2-H45: when the rotate flag was set — lets fingerprint rotations
		// defer to idle with a max-staleness cap. Nullable: legacy pending rows
		// have no timestamp and fall back to synchronous rotation. No index —
		// only ever read via the per-session lookups (see the CREATE INDEX
		// ordering caveat: new-column indexes must come after table rebuilds).
		"ALTER TABLE sessions ADD COLUMN rotate_flagged_at DATETIME",
		// Persist the heartbeat count so deep-reflection cadence (every Nth
		// heartbeat) survives daemon restarts — an in-memory counter reset on
		// every re-exec, starving deep reflection. See docs/MODEL-SESSION-CONFIG.md.
		"ALTER TABLE schedules ADD COLUMN heartbeat_count INTEGER NOT NULL DEFAULT 0",
	} {
		s.db.Exec(col)
	}
	// Backfill generation_started_at for rows that predate the column.
	s.db.Exec(`UPDATE sessions SET generation_started_at = created_at WHERE generation_started_at IS NULL`)

	// Session summaries: one row per closed generation, used as the
	// carry-forward pack when the next generation starts.
	summarySchema := `
	CREATE TABLE IF NOT EXISTS session_summaries (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		message_thread_id INTEGER NOT NULL DEFAULT 0,
		generation INTEGER NOT NULL,
		closed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		summary TEXT NOT NULL,
		memory_pack TEXT NOT NULL DEFAULT '',
		UNIQUE(chat_id, message_thread_id, generation)
	);
	CREATE INDEX IF NOT EXISTS idx_session_summaries_key
		ON session_summaries(chat_id, message_thread_id, generation DESC);
	`
	if _, err := s.db.Exec(summarySchema); err != nil {
		return err
	}

	// Background task queue for heartbeat to pick up.
	taskSchema := `
	CREATE TABLE IF NOT EXISTS kv (
		key        TEXT PRIMARY KEY,
		value      TEXT NOT NULL,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	`
	if _, err := s.db.Exec(taskSchema); err != nil {
		return err
	}

	// Cycle 67: topic thread state for L3 thread-state architecture.
	// One row per (chat_id, topic) with running summary + open commitments.
	// Distinct from the topic REGISTRY (which lives in ghost ns loop:topics) —
	// this is per-conversation operational state, not memory.
	topicSchema := `
	CREATE TABLE IF NOT EXISTS topic_threads (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		topic TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		open_commitments TEXT NOT NULL DEFAULT '[]',
		last_turn_at DATETIME,
		last_turn_msg_id INTEGER NOT NULL DEFAULT 0,
		turn_count INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		UNIQUE(chat_id, topic)
	);
	CREATE INDEX IF NOT EXISTS idx_topic_threads_chat ON topic_threads(chat_id, topic);
	CREATE INDEX IF NOT EXISTS idx_topic_threads_last_turn ON topic_threads(last_turn_at DESC);

	CREATE TABLE IF NOT EXISTS topic_turn_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		thread_id INTEGER NOT NULL,
		msg_id INTEGER NOT NULL,
		role TEXT NOT NULL,
		snippet TEXT NOT NULL DEFAULT '',
		classified_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (thread_id) REFERENCES topic_threads(id)
	);
	CREATE INDEX IF NOT EXISTS idx_topic_turn_log_thread ON topic_turn_log(thread_id, classified_at DESC);
	`
	if _, err := s.db.Exec(topicSchema); err != nil {
		return err
	}

	// Cycle 69: per-turn classifier + write-path observability.
	// One row per classify call so future cycles can analyze:
	//   - fast-path vs Haiku vs cache hit rate
	//   - Haiku latency p50/p95
	//   - new-topic creation rate (registry sprawl)
	//   - commitment extraction density
	feedbackSchema := `
	CREATE TABLE IF NOT EXISTS topic_decisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		msg_id INTEGER NOT NULL DEFAULT 0,
		topic TEXT NOT NULL,
		source TEXT NOT NULL,                   -- keyword | haiku | cache | fallback | error | disabled
		confidence REAL NOT NULL DEFAULT 0,
		latency_ms INTEGER NOT NULL DEFAULT 0,
		is_new INTEGER NOT NULL DEFAULT 0,
		commitments_extracted INTEGER NOT NULL DEFAULT 0,
		summary_changed INTEGER NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_topic_decisions_chat_ts ON topic_decisions(chat_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_topic_decisions_topic ON topic_decisions(topic, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_topic_decisions_source ON topic_decisions(source, created_at DESC);

	-- router_decisions (P3.7): one row per shadow-router question per turn,
	-- recorded beside the facts the verdict needs (the bound project, whether
	-- it was a peer-agent turn). Nothing reads these on the turn path.
	CREATE TABLE IF NOT EXISTS router_decisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id INTEGER NOT NULL,
		thread_id INTEGER NOT NULL DEFAULT 0,
		msg_id INTEGER NOT NULL DEFAULT 0,
		question TEXT NOT NULL,
		candidates TEXT NOT NULL DEFAULT '',
		choice TEXT NOT NULL DEFAULT '',
		probabilities TEXT NOT NULL DEFAULT '',
		confidence REAL NOT NULL DEFAULT 0,
		noul REAL NOT NULL DEFAULT 0,
		bound_project TEXT NOT NULL DEFAULT '',
		peer_turn INTEGER NOT NULL DEFAULT 0,
		latency_ms INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_router_decisions_q_ts ON router_decisions(question, created_at DESC);
	`
	if _, err := s.db.Exec(feedbackSchema); err != nil {
		return err
	}

	// Cycle 145: conversation stickiness experiment.
	// Per-chat sticky pointer to the "current conversation thread". The
	// foreground reads this in <1ms to render Channel B; the existing
	// classifier still runs to populate it (this cycle records data only —
	// behavior unchanged so we can compare).
	//   - cold_start=1 means we've never had a successful classifier hit
	//   - turns_since_check is the budget counter for the future async
	//     drift detector; not consumed yet
	stickySchema := `
	CREATE TABLE IF NOT EXISTS conversations (
		chat_id              INTEGER PRIMARY KEY,
		current_thread_id    INTEGER,
		current_topic        TEXT NOT NULL DEFAULT '',
		last_drift_check_at  DATETIME,
		turns_since_check    INTEGER NOT NULL DEFAULT 0,
		cold_start           INTEGER NOT NULL DEFAULT 1,
		updated_at           DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (current_thread_id) REFERENCES topic_threads(id)
	);
	`
	if _, err := s.db.Exec(stickySchema); err != nil {
		return err
	}

	// Write-verification ledger: one row per turn where the agent either was
	// asked to persist something (memo trigger) or claimed in prose to have
	// persisted something. Records whether a real, successful write tool call
	// actually occurred. This is the runtime counterpart to the offline
	// bench/write_hygiene metric — it lets us measure the confabulation
	// ("verbal save") rate over time and prove the enforcement loop helps.
	//
	// classification ∈ {verified, verbal_save, silent_failure, unclaimed_trigger}
	// enforced: 0 = log-only mode, 1 = a correction turn was issued for this
	// row, 2 = a correction turn was issued but no-oped (no successful
	// persistence write AND no user-visible text — the false claim stood;
	// incident 7/25). Same INTEGER column, no migration needed.
	writeVerifySchema := `
	CREATE TABLE IF NOT EXISTS write_verifications (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id        INTEGER NOT NULL,
		session_id     INTEGER NOT NULL,
		classification TEXT NOT NULL,
		triggered      INTEGER NOT NULL DEFAULT 0,
		claimed        INTEGER NOT NULL DEFAULT 0,
		write_ok       INTEGER NOT NULL DEFAULT 0,
		write_failed   INTEGER NOT NULL DEFAULT 0,
		tool_names     TEXT NOT NULL DEFAULT '',
		enforced       INTEGER NOT NULL DEFAULT 0,
		source         TEXT NOT NULL DEFAULT 'interactive',
		created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_write_verif_chat_ts ON write_verifications(chat_id, created_at);
	CREATE INDEX IF NOT EXISTS idx_write_verif_class ON write_verifications(classification);
	`
	if _, err := s.db.Exec(writeVerifySchema); err != nil {
		return err
	}

	// project_id links a verification row to the project whose doc was
	// written (P2, docs/PLAN-PROJECT-WORKSPACE.md). Nullable: NULL for every
	// non-project write. Idempotent for existing databases.
	s.db.Exec("ALTER TABLE write_verifications ADD COLUMN project_id INTEGER")

	// recall_verifications is the read-side twin of write_verifications.
	// A recall-trigger turn (user asks about a previously-stored fact) is
	// "grounded" when the answer is backed by a real read — either the agent
	// actively queried a store (ghost/Notion/food-log) or the bridge injected
	// relevant ghost memories behind the scenes. grounding records which.
	recallVerifySchema := `
	CREATE TABLE IF NOT EXISTS recall_verifications (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id        INTEGER NOT NULL,
		session_id     INTEGER NOT NULL,
		classification TEXT NOT NULL,
		triggered      INTEGER NOT NULL DEFAULT 0,
		read_ok        INTEGER NOT NULL DEFAULT 0,
		ghost_injected INTEGER NOT NULL DEFAULT 0,
		grounding      TEXT NOT NULL DEFAULT 'none',
		tool_names     TEXT NOT NULL DEFAULT '',
		source         TEXT NOT NULL DEFAULT 'interactive',
		created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_recall_verif_chat_ts ON recall_verifications(chat_id, created_at);
	CREATE INDEX IF NOT EXISTS idx_recall_verif_class ON recall_verifications(classification);
	`
	if _, err := s.db.Exec(recallVerifySchema); err != nil {
		return err
	}

	// outbound_sends is the proactive-send dedup ledger (V2-H3) — see
	// internal/store/outbound.go for semantics.
	outboundSchema := `
	CREATE TABLE IF NOT EXISTS outbound_sends (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id    INTEGER NOT NULL,
		thread_id  INTEGER NOT NULL DEFAULT 0,
		source     TEXT NOT NULL DEFAULT '',
		text_hash  TEXT NOT NULL,
		suppressed INTEGER NOT NULL DEFAULT 0,
		sent_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_outbound_sends_lookup ON outbound_sends(chat_id, text_hash, sent_at);
	`
	if _, err := s.db.Exec(outboundSchema); err != nil {
		return err
	}

	// media is the inbound-photo archive ledger (V2-H19) — see
	// internal/store/media.go for semantics.
	mediaSchema := `
	CREATE TABLE IF NOT EXISTS media (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		chat_id     INTEGER NOT NULL,
		thread_id   INTEGER NOT NULL DEFAULT 0,
		msg_id      INTEGER NOT NULL DEFAULT 0,
		path        TEXT NOT NULL,
		caption     TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		sha256      TEXT NOT NULL DEFAULT '',
		size_bytes  INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_media_chat ON media(chat_id, thread_id, id);
	`
	if _, err := s.db.Exec(mediaSchema); err != nil {
		return err
	}
	// Content addressing, for databases created before it existed. These MUST
	// run after the CREATE above: an ALTER against a table that does not exist
	// yet fails silently here, leaving a fresh database without the columns
	// while an old one gets them — the same ordering trap that bit the task
	// index migration.
	s.db.Exec("ALTER TABLE media ADD COLUMN sha256 TEXT NOT NULL DEFAULT ''")
	s.db.Exec("ALTER TABLE media ADD COLUMN size_bytes INTEGER NOT NULL DEFAULT 0")

	// job_runs is the fire ledger (V3-T1): one row per fire ATTEMPT, including
	// attempts that die before or during spawn. Without it, a schedule that
	// fired and failed to spawn a subprocess is indistinguishable in the logs
	// from one that never fired at all — the failure mode the dead-man's-switch
	// exists to catch. See internal/store/jobruns.go for semantics.
	jobRunsSchema := `
	CREATE TABLE IF NOT EXISTS job_runs (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		schedule_id     INTEGER NOT NULL,
		trigger_context TEXT NOT NULL DEFAULT 'schedule',
		scheduled_at    DATETIME,
		fired_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		session_id      INTEGER,
		outcome         TEXT NOT NULL,
		error_message   TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_job_runs_schedule ON job_runs(schedule_id, fired_at);
	CREATE INDEX IF NOT EXISTS idx_job_runs_fired ON job_runs(fired_at);
	CREATE INDEX IF NOT EXISTS idx_job_runs_running ON job_runs(outcome) WHERE outcome = 'running';
	`
	// Retire the dead /task backlog table so the queue can take the name.
	// Provably unused: 0 rows and NO sqlite_sequence entry on both live agents,
	// and AUTOINCREMENT records a high-water mark there — so no row was ever
	// inserted, on either agent, ever. Guarded anyway: the drop only fires for
	// a table carrying the old shape AND holding no rows, so a DB that somehow
	// used it keeps its data and surfaces as a failed migration instead of
	// silent loss. Without this, CREATE TABLE IF NOT EXISTS below would no-op
	// against the old table and every queue query would fail on a live DB.
	s.retireLegacyTaskTable()

	// tasks is the durable work queue — see internal/store/tasks.go and
	// docs/TASKS.md. Storage layer only at this stage; nothing enqueues yet.
	tasksSchema := `
	CREATE TABLE IF NOT EXISTS tasks (
		id              INTEGER PRIMARY KEY AUTOINCREMENT,
		kind            TEXT NOT NULL,
		source          TEXT NOT NULL DEFAULT 'agent',
		idempotency_key TEXT NOT NULL,
		partition_key   TEXT NOT NULL DEFAULT '',
		payload         TEXT NOT NULL DEFAULT '{}',
		state           TEXT NOT NULL DEFAULT 'queued',
		attempts        INTEGER NOT NULL DEFAULT 0,
		max_attempts    INTEGER NOT NULL DEFAULT 3,
		not_before      DATETIME,
		expires_at      DATETIME,
		lease_owner     TEXT NOT NULL DEFAULT '',
		leased_until    DATETIME,
		enqueued_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		started_at      DATETIME,
		done_at         DATETIME,
		result          TEXT NOT NULL DEFAULT '',
		last_error      TEXT NOT NULL DEFAULT ''
	);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_tasks_idem ON tasks(idempotency_key);
	CREATE INDEX IF NOT EXISTS idx_tasks_ready ON tasks(state, partition_key, not_before, id);
	`
	if _, err := s.db.Exec(tasksSchema); err != nil {
		return err
	}

	// reflections is the deep-heartbeat journal — see internal/store/reflections.go.
	// Write-only by design at this stage: captured automatically so the corpus is
	// complete, read by nothing, so observing it changes no behavior.
	reflectionsSchema := `
	CREATE TABLE IF NOT EXISTS reflections (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		job_run_id  INTEGER NOT NULL DEFAULT 0,
		chat_id     INTEGER NOT NULL DEFAULT 0,
		beat_count  INTEGER NOT NULL DEFAULT 0,
		model       TEXT NOT NULL DEFAULT '',
		text        TEXT NOT NULL DEFAULT '',
		tool_calls  INTEGER NOT NULL DEFAULT 0,
		noop        INTEGER NOT NULL DEFAULT 0,
		duration_ms INTEGER NOT NULL DEFAULT 0,
		created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_reflections_created ON reflections(created_at);
	CREATE INDEX IF NOT EXISTS idx_reflections_job_run ON reflections(job_run_id);
	`
	if _, err := s.db.Exec(reflectionsSchema); err != nil {
		return err
	}

	// suggestions + feedback_events — see internal/store/suggestions.go.
	if _, err := s.db.Exec(suggestionsSchema); err != nil {
		return err
	}
	// project + thread_id arrived with steward proposals posted in project
	// threads; duplicate-column errors on migrated DBs are ignored.
	s.db.Exec(`ALTER TABLE suggestions ADD COLUMN project TEXT NOT NULL DEFAULT ''`)
	s.db.Exec(`ALTER TABLE suggestions ADD COLUMN thread_id INTEGER NOT NULL DEFAULT 0`)

	// route_decisions + route_labels — see internal/store/route.go (R0).
	if _, err := s.db.Exec(routeSchema); err != nil {
		return err
	}
	// subject arrived after route_labels shipped (router feedback loops).
	s.db.Exec(`ALTER TABLE route_labels ADD COLUMN subject TEXT NOT NULL DEFAULT ''`)

	// events — external events for the heartbeat agenda (internal/store/events.go).
	if _, err := s.db.Exec(eventsSchema); err != nil {
		return err
	}

	if _, err := s.db.Exec(jobRunsSchema); err != nil {
		return err
	}

	// V3-T1 reliability columns on schedules. Additive ALTERs — duplicate-column
	// errors are ignored on already-migrated DBs, exactly like the lifecycle
	// columns above.
	for _, col := range []string{
		// Idempotency key for POST /schedule; '' on every legacy row.
		"ALTER TABLE schedules ADD COLUMN dedup_key TEXT NOT NULL DEFAULT ''",
		// Machine-readable auto-pause cause; '' means "not auto-paused".
		"ALTER TABLE schedules ADD COLUMN paused_reason TEXT NOT NULL DEFAULT ''",
		// The EXACT next occurrence (next_run_at carries the jittered moment).
		"ALTER TABLE schedules ADD COLUMN expected_next_at DATETIME",
		// Last fire that actually reached the chat/agent.
		"ALTER TABLE schedules ADD COLUMN last_success_at DATETIME",
		// job_runs timing split: fired_at used to be stamped when the turn
		// FINISHED, so queue delay and execution time were indistinguishable —
		// the one measurement needed to see head-of-line blocking. Rows written
		// before this migration have finished_at NULL and a fired_at that still
		// means "completed"; read pre-migration timings as upper bounds.
		"ALTER TABLE job_runs ADD COLUMN finished_at DATETIME",
		"ALTER TABLE job_runs ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0",
		// Attempt number within one occurrence, so a retried job reads as N
		// attempts rather than N unrelated runs.
		"ALTER TABLE job_runs ADD COLUMN attempt INTEGER NOT NULL DEFAULT 1",
		// Staleness bound. A reclaimed chat turn is still worth running because
		// the human is still waiting; a heartbeat reclaimed hours after it was
		// due would report on a world that has moved on. Past this the task is
		// dropped with a recorded outcome rather than run late. NULL = never.
		"ALTER TABLE tasks ADD COLUMN expires_at DATETIME",
		// Goal schedules (docs/DESIGN-AGENT-LOOPS.md step 2): any schedule
		// may carry a goal and a done check; '' on every other row.
		"ALTER TABLE schedules ADD COLUMN goal TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE schedules ADD COLUMN done_criteria TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE schedules ADD COLUMN goal_notes TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE schedules ADD COLUMN goal_project TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE schedules ADD COLUMN max_runs INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE schedules ADD COLUMN goal_runs INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE schedules ADD COLUMN goal_status TEXT NOT NULL DEFAULT ''",
		// The iteration record: a goal's progress reports and judged claims.
		"ALTER TABLE job_runs ADD COLUMN verdict TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE job_runs ADD COLUMN reason TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE job_runs ADD COLUMN evidence TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE job_runs ADD COLUMN judge_cost_usd REAL NOT NULL DEFAULT 0",
	} {
		s.db.Exec(col)
	}
	// Backfill last_success_at from last_run_at once, so the dead-man's-switch
	// does not scream about every pre-existing schedule on the first tick after
	// deploy. Idempotent: only touches rows that have never been stamped.
	s.db.Exec(`UPDATE schedules SET last_success_at = last_run_at WHERE last_success_at IS NULL AND last_run_at IS NOT NULL`)
	// Index AFTER the ALTERs — a new-column index created in the table-schema
	// phase fails on legacy DBs (see the sessions rebuild caveat above).
	// PARTIAL unique over ENABLED keyed rows only: legacy rows all carry
	// dedup_key = '' and are excluded, so this can never fail on a live DB.
	// Scoping to enabled = 1 matches the lookup in UpsertScheduleByKey — a
	// fired-and-disabled one-shot must not block re-creating the same reminder
	// tomorrow. Best-effort: a pre-existing duplicate would error here, and
	// that must never block daemon startup.
	s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_schedules_dedup ON schedules(dedup_key) WHERE dedup_key != '' AND enabled = 1`)

	// projects is the first-class project registry (P1, docs/PLAN-PROJECT-
	// WORKSPACE.md): a named unit of multi-week research work binding a living
	// document, the conversation, scheduled research, and memory. export_ref is
	// the doc-ID-amnesia fix — the external doc id lives HERE, injected every
	// turn, never re-derived. Brand-new table, so CREATE TABLE + indexes in one
	// phase is safe (the after-rebuild index ordering trap only applies to
	// columns added to existing tables — see the media ALTERs above).
	projectsSchema := `
	CREATE TABLE IF NOT EXISTS projects (
		id                     INTEGER PRIMARY KEY AUTOINCREMENT,
		slug                   TEXT NOT NULL UNIQUE,
		title                  TEXT NOT NULL,
		emoji                  TEXT NOT NULL DEFAULT '',
		status                 TEXT NOT NULL DEFAULT 'active',
		chat_id                INTEGER NOT NULL,
		message_thread_id      INTEGER NOT NULL DEFAULT 0,
		doc_path               TEXT NOT NULL DEFAULT '',
		doc_rev                TEXT NOT NULL DEFAULT '',
		export_kind            TEXT NOT NULL DEFAULT '',
		export_ref             TEXT NOT NULL DEFAULT '',
		block_map              TEXT NOT NULL DEFAULT '{}',
		handled_discussions    TEXT NOT NULL DEFAULT '[]',
		notion_watermark       TEXT NOT NULL DEFAULT '',
		instructions           TEXT NOT NULL DEFAULT '',
		notify_policy          TEXT NOT NULL DEFAULT 'quiet',
		lang                   TEXT NOT NULL DEFAULT '',
		ghost_tag              TEXT NOT NULL DEFAULT '',
		schedule_dedup_key     TEXT NOT NULL DEFAULT '',
		topic_thread_ref       INTEGER,
		review_after           DATETIME,
		last_research_at       DATETIME,
		last_human_activity_at DATETIME,
		created_at             DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at             DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (topic_thread_ref) REFERENCES topic_threads(id)
	);
	CREATE INDEX IF NOT EXISTS idx_projects_chat_status ON projects(chat_id, status);
	`
	if _, err := s.db.Exec(projectsSchema); err != nil {
		return err
	}
	// notion_watermark (P3 Wave D) landed after the table shipped: best-effort
	// ALTER for DBs created from the earlier schema (duplicate-column error on
	// fresh DBs is expected and ignored). No index, so ordering is safe.
	s.db.Exec("ALTER TABLE projects ADD COLUMN notion_watermark TEXT NOT NULL DEFAULT ''")
	// notion_polled_at (P3.5 poll backoff): same best-effort ALTER. Not in the
	// CREATE above, so this line is what adds it on fresh DBs too.
	s.db.Exec("ALTER TABLE projects ADD COLUMN notion_polled_at DATETIME")
	// Areas (docs/DESIGN-PROJECT-AREAS.md): same best-effort ALTERs.
	s.db.Exec("ALTER TABLE projects ADD COLUMN kind TEXT NOT NULL DEFAULT 'project'")
	s.db.Exec("ALTER TABLE projects ADD COLUMN area TEXT NOT NULL DEFAULT ''")
	s.db.Exec("ALTER TABLE projects ADD COLUMN stage TEXT NOT NULL DEFAULT ''")
	s.db.Exec("ALTER TABLE projects ADD COLUMN place_ref TEXT NOT NULL DEFAULT ''")

	// chat_pins is the pinned 📋 Projects home message per chat (P2) — see
	// internal/store/chatpins.go. PK-only table: no separate index needed, and
	// brand-new, so a single CREATE is safe (no rebuild-then-index ordering).
	chatPinsSchema := `
	CREATE TABLE IF NOT EXISTS chat_pins (
		chat_id         INTEGER PRIMARY KEY,
		projects_msg_id INTEGER NOT NULL,
		updated_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
	);
	`
	if _, err := s.db.Exec(chatPinsSchema); err != nil {
		return err
	}

	// browser_handoffs — live views of an agent's browser (internal/store/browser_handoffs.go).
	if _, err := s.db.Exec(browserHandoffsSchema); err != nil {
		return err
	}
	// note arrived after browser_handoffs shipped (Done carries a note).
	s.db.Exec(`ALTER TABLE browser_handoffs ADD COLUMN note TEXT NOT NULL DEFAULT ''`)

	// apps, app_data, app_events — agent-hosted apps (internal/store/apps.go).
	if _, err := s.db.Exec(appsSchema); err != nil {
		return err
	}

	return nil
}

// upgradeSessionsThreadID adds the message_thread_id column and rebuilds the
// sessions table with a composite UNIQUE(chat_id, message_thread_id) constraint
// when upgrading from pre-thread-support databases.
func (s *Store) upgradeSessionsThreadID() error {
	// Does message_thread_id already exist?
	rows, err := s.db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	hasThreadID := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "message_thread_id" {
			hasThreadID = true
		}
	}
	rows.Close()
	if hasThreadID {
		return nil // nothing to do — fresh installs and already-migrated DBs
	}

	// Rebuild table inside a transaction.
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	steps := []string{
		`CREATE TABLE sessions_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id INTEGER NOT NULL,
			message_thread_id INTEGER NOT NULL DEFAULT 0,
			claude_session_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(chat_id, message_thread_id)
		)`,
		`INSERT INTO sessions_new (id, chat_id, message_thread_id, claude_session_id, status, created_at, updated_at)
			SELECT id, chat_id, 0, claude_session_id, status, created_at, updated_at FROM sessions`,
		`DROP TABLE sessions`,
		`ALTER TABLE sessions_new RENAME TO sessions`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_chat_id ON sessions(chat_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_chat_thread ON sessions(chat_id, message_thread_id)`,
	}
	for _, stmt := range steps {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt[:min(60, len(stmt))], err)
		}
	}
	return tx.Commit()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (s *Store) SaveSession(chatID, threadID int64, claudeSessionID string) error {
	// Preserve lifecycle fields on upsert — only the conversation UUID,
	// status, and updated_at advance when a turn writes back. Generation /
	// prefix_hash / compact_state are owned by the rotation + compaction
	// paths and must not be clobbered by regular SaveSession calls.
	_, err := s.db.Exec(`
		INSERT INTO sessions (chat_id, message_thread_id, claude_session_id, status,
			created_at, updated_at, generation, generation_started_at)
		VALUES (?, ?, ?, 'active', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 1, CURRENT_TIMESTAMP)
		ON CONFLICT(chat_id, message_thread_id) DO UPDATE SET
			claude_session_id = excluded.claude_session_id,
			status = 'active',
			updated_at = CURRENT_TIMESTAMP
	`, chatID, threadID, claudeSessionID)
	return err
}

// SetPrefixHash records the hash of Channel A contents (identity + skills +
// pinned memory snapshot) at generation start. Channel B diff detection
// compares live pinned-memory hash against this value.
func (s *Store) SetPrefixHash(chatID, threadID int64, hash string) error {
	_, err := s.db.Exec(`
		UPDATE sessions SET prefix_hash = ?, updated_at = CURRENT_TIMESTAMP
		WHERE chat_id = ? AND message_thread_id = ?
	`, hash, chatID, threadID)
	return err
}

// BumpGeneration increments the generation counter, resets generation_started_at,
// clears the Claude session UUID (so the next turn starts fresh), stamps a new
// prefix_hash, and clears rotate_pending + compact_state. Returns the new
// generation number.
func (s *Store) BumpGeneration(chatID, threadID int64, newPrefixHash string) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var gen int64
	err = tx.QueryRow(`
		SELECT generation FROM sessions WHERE chat_id = ? AND message_thread_id = ?
	`, chatID, threadID).Scan(&gen)
	if err != nil {
		return 0, err
	}
	gen++

	_, err = tx.Exec(`
		UPDATE sessions SET
			generation = ?,
			generation_started_at = CURRENT_TIMESTAMP,
			claude_session_id = '',
			prefix_hash = ?,
			rotate_pending = 0,
			rotate_reason = '',
			rotate_flagged_at = NULL,
			compact_state = '',
			updated_at = CURRENT_TIMESTAMP
		WHERE chat_id = ? AND message_thread_id = ?
	`, gen, newPrefixHash, chatID, threadID)
	if err != nil {
		return 0, err
	}
	return gen, tx.Commit()
}

// SetRotatePending flags a session for rotation on its next turn and records the
// cause. Soft triggers call this with a reason (cost | latency | pinned_overflow
// | manual); the bridge checks the flag before each Send and calls
// BumpGeneration if set. An empty reason clears the flag. Recording the cause
// (vs a bare boolean) lets rotation logs attribute WHY — see
// docs/MODEL-SESSION-CONFIG.md (S4). Setting also stamps rotate_flagged_at so
// deferred (fingerprint) rotations can enforce a max-staleness cap (V2-H45);
// clearing nulls it.
func (s *Store) SetRotatePending(chatID, threadID int64, reason string) error {
	if reason == "" {
		_, err := s.db.Exec(`
			UPDATE sessions SET rotate_pending = 0, rotate_reason = '',
				rotate_flagged_at = NULL, updated_at = CURRENT_TIMESTAMP
			WHERE chat_id = ? AND message_thread_id = ?
		`, chatID, threadID)
		return err
	}
	_, err := s.db.Exec(`
		UPDATE sessions SET rotate_pending = 1, rotate_reason = ?,
			rotate_flagged_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		WHERE chat_id = ? AND message_thread_id = ?
	`, reason, chatID, threadID)
	return err
}

// SetCompactState records the proactive-compaction state machine transition:
// ” (idle) or 'compacting' (background /compact in flight).
func (s *Store) SetCompactState(chatID, threadID int64, state string) error {
	_, err := s.db.Exec(`
		UPDATE sessions SET compact_state = ?, updated_at = CURRENT_TIMESTAMP
		WHERE chat_id = ? AND message_thread_id = ?
	`, state, chatID, threadID)
	return err
}

// SaveSessionSummary writes the carry-forward artifact for a closed generation.
// Called by rotateSession() just before BumpGeneration. memoryPack is a JSON
// blob (schema owned by bridge); empty string is valid.
func (s *Store) SaveSessionSummary(chatID, threadID, generation int64, summary, memoryPack string) error {
	_, err := s.db.Exec(`
		INSERT INTO session_summaries (chat_id, message_thread_id, generation, summary, memory_pack)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_thread_id, generation) DO UPDATE SET
			summary = excluded.summary,
			memory_pack = excluded.memory_pack,
			closed_at = CURRENT_TIMESTAMP
	`, chatID, threadID, generation, summary, memoryPack)
	return err
}

// GetLatestSessionSummary returns the most recently closed generation's
// summary for a chat+thread, or nil if no prior generation exists.
// Used on fresh-session turns after rotation to build the carry-forward pack.
func (s *Store) GetLatestSessionSummary(chatID, threadID int64) (*SessionSummary, error) {
	row := s.db.QueryRow(`
		SELECT id, chat_id, message_thread_id, generation, closed_at, summary, memory_pack
		FROM session_summaries
		WHERE chat_id = ? AND message_thread_id = ?
		ORDER BY generation DESC LIMIT 1
	`, chatID, threadID)

	var sm SessionSummary
	err := row.Scan(&sm.ID, &sm.ChatID, &sm.ThreadID, &sm.Generation, &sm.ClosedAt, &sm.Summary, &sm.MemoryPack)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sm, nil
}

// SessionThreadID returns the message_thread_id for a session row by its
// primary key, or 0 if the row doesn't exist. Used by reactions to resolve
// which topic a previously-mapped exchange belongs to.
func (s *Store) SessionThreadID(sessionID int64) int64 {
	var threadID int64
	err := s.db.QueryRow(`SELECT message_thread_id FROM sessions WHERE id = ?`, sessionID).Scan(&threadID)
	if err != nil {
		return 0
	}
	return threadID
}

func (s *Store) GetSession(chatID, threadID int64) (*Session, error) {
	row := s.db.QueryRow(`
		SELECT id, chat_id, message_thread_id, claude_session_id, status, created_at, updated_at,
		       generation, prefix_hash, generation_started_at, rotate_pending, compact_state, rotate_reason,
		       rotate_flagged_at
		FROM sessions WHERE chat_id = ? AND message_thread_id = ?
	`, chatID, threadID)
	return scanSession(row)
}

// scanSession extracts a Session from a row including lifecycle fields.
// Accepts anything with a Scan method matching the 14-column SELECT used by
// GetSession and ListActiveSessions.
func scanSession(row interface{ Scan(...any) error }) (*Session, error) {
	var sess Session
	var rotatePending int
	var genStarted sql.NullTime
	var rotateFlagged sql.NullTime
	err := row.Scan(
		&sess.ID, &sess.ChatID, &sess.MessageThreadID, &sess.ProviderSessionID,
		&sess.Status, &sess.CreatedAt, &sess.UpdatedAt,
		&sess.Generation, &sess.PrefixHash, &genStarted, &rotatePending, &sess.CompactState,
		&sess.RotateReason, &rotateFlagged,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if genStarted.Valid {
		sess.GenerationStartedAt = genStarted.Time
	} else {
		sess.GenerationStartedAt = sess.CreatedAt
	}
	sess.RotatePending = rotatePending != 0
	if rotateFlagged.Valid {
		sess.RotateFlaggedAt = rotateFlagged.Time
	} // else zero: legacy row flagged before the column existed → caller rotates synchronously
	return &sess, nil
}

func (s *Store) LogMessage(sessionID int64, role, content string) error {
	_, err := s.db.Exec(`
		INSERT INTO messages (session_id, role, content) VALUES (?, ?, ?)
	`, sessionID, role, content)
	return err
}

func (s *Store) GetMessages(sessionID int64, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT id, session_id, role, content, created_at
		FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT ?
	`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &m.CreatedAt); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}

	// Reverse to get chronological order
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// SaveMessageMap persists a mapping between a user's Telegram message and
// the bot's response message within a session, including the message content.
func (s *Store) SaveMessageMap(chatID int64, userMessageID, botMessageID int, sessionID int64, userMessage, botResponse string) error {
	_, err := s.db.Exec(`
		INSERT INTO message_map (chat_id, user_message_id, bot_message_id, session_id, user_message, bot_response)
		VALUES (?, ?, ?, ?, ?, ?)
	`, chatID, userMessageID, botMessageID, sessionID, userMessage, botResponse)
	return err
}

// LastRealTurnAt returns when a session last finished an interactive or
// scheduler turn (zero time if never). It reads usage, not messages: warm-up
// and other system prompts are also stored as user messages there.
func (s *Store) LastRealTurnAt(sessionID int64) (time.Time, error) {
	var ts sql.NullString
	err := s.db.QueryRow(`SELECT MAX(created_at) FROM usage WHERE session_id = ? AND source IN ('interactive','scheduler')`, sessionID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, err
	}
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, perr := time.Parse(layout, ts.String); perr == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("parse usage time %q", ts.String)
}

// SaveTurnE2E stamps the owner-experienced timings onto the just-saved
// message_map row: receive lag (Telegram → handler), per-chat lock wait,
// first visible content, and final delivery — all relative to handler entry.
func (s *Store) SaveTurnE2E(chatID int64, userMessageID int, recvLagMs, lockWaitMs, firstVisibleMs, totalMs int64) error {
	_, err := s.db.Exec(`
		UPDATE message_map SET e2e_recv_lag_ms=?, e2e_lock_wait_ms=?, e2e_first_visible_ms=?, e2e_total_ms=?
		WHERE id = (SELECT MAX(id) FROM message_map WHERE chat_id=? AND user_message_id=?)
	`, recvLagMs, lockWaitMs, firstVisibleMs, totalMs, chatID, userMessageID)
	return err
}

// GetMessageMapByBotMsg looks up a message map entry by the bot's response
// message ID within a chat. Returns nil if no mapping is found.
func (s *Store) GetMessageMapByBotMsg(chatID int64, botMessageID int) (*MessageMap, error) {
	row := s.db.QueryRow(`
		SELECT id, chat_id, user_message_id, bot_message_id, session_id, user_message, bot_response, created_at
		FROM message_map WHERE chat_id = ? AND bot_message_id = ?
	`, chatID, botMessageID)

	var m MessageMap
	err := row.Scan(&m.ID, &m.ChatID, &m.UserMessageID, &m.BotMessageID, &m.SessionID, &m.UserMessage, &m.BotResponse, &m.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// UpdateMessageMapResponse updates the bot_response text for an existing
// message_map entry. Used when regenerating a response in-place.
func (s *Store) UpdateMessageMapResponse(id int64, botResponse string) error {
	_, err := s.db.Exec("UPDATE message_map SET bot_response = ? WHERE id = ?", botResponse, id)
	return err
}

// RecentExchanges returns the last N (user, bot) exchanges for a session
// ordered from oldest to newest. Used to build rotation summaries — we pull
// the tail of the conversation as a cheap mechanical summary before handing
// it to ghost for semantic enrichment.
func (s *Store) RecentExchanges(sessionID int64, limit int) ([]MessageMap, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.Query(`
		SELECT id, chat_id, user_message_id, bot_message_id, session_id,
		       user_message, bot_response, created_at
		FROM message_map
		WHERE session_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MessageMap
	for rows.Next() {
		var m MessageMap
		if err := rows.Scan(&m.ID, &m.ChatID, &m.UserMessageID, &m.BotMessageID, &m.SessionID,
			&m.UserMessage, &m.BotResponse, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	// Reverse to chronological order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// DeleteMessageMap deletes a single message_map entry by its row ID.
func (s *Store) DeleteMessageMap(id int64) error {
	_, err := s.db.Exec("DELETE FROM message_map WHERE id = ?", id)
	return err
}

// DeleteExchangeMessages removes the most recent user+assistant message pair
// matching the given content from a session's message log.
func (s *Store) DeleteExchangeMessages(sessionID int64, userMessage, botResponse string) error {
	if userMessage != "" {
		row := s.db.QueryRow(
			"SELECT id FROM messages WHERE session_id = ? AND role = 'user' AND content = ? ORDER BY id DESC LIMIT 1",
			sessionID, userMessage,
		)
		var id int64
		if err := row.Scan(&id); err == nil {
			s.db.Exec("DELETE FROM messages WHERE id = ?", id)
		}
	}
	if botResponse != "" {
		row := s.db.QueryRow(
			"SELECT id FROM messages WHERE session_id = ? AND role = 'assistant' AND content = ? ORDER BY id DESC LIMIT 1",
			sessionID, botResponse,
		)
		var id int64
		if err := row.Scan(&id); err == nil {
			s.db.Exec("DELETE FROM messages WHERE id = ?", id)
		}
	}
	return nil
}

// DeleteSession deletes the session(s) for a chat. If threadID >= 0, only
// the session for that specific topic is deleted. Pass -1 to delete ALL
// topic sessions for the chat (used by /new and DeleteSession CLI).
func (s *Store) DeleteSession(chatID, threadID int64) error {
	return s.deleteSessions(chatID, threadID, threadID < 0)
}

// DeleteSessionThread deletes exactly one thread's session. Unlike
// DeleteSession, a negative id is NOT "all topics": lane sessions (R1) live
// on negative session threads, and resetting one must never wipe the chat.
func (s *Store) DeleteSessionThread(chatID, threadID int64) error {
	return s.deleteSessions(chatID, threadID, false)
}

func (s *Store) deleteSessions(chatID, threadID int64, allTopics bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var sessionFilter string
	var sessionArgs []any
	if allTopics {
		sessionFilter = `SELECT id FROM sessions WHERE chat_id = ?`
		sessionArgs = []any{chatID}
	} else {
		sessionFilter = `SELECT id FROM sessions WHERE chat_id = ? AND message_thread_id = ?`
		sessionArgs = []any{chatID, threadID}
	}

	// Delete message_map entries first
	_, err = tx.Exec(`DELETE FROM message_map WHERE session_id IN (`+sessionFilter+`)`, sessionArgs...)
	if err != nil {
		return err
	}

	// Delete messages
	_, err = tx.Exec(`DELETE FROM messages WHERE session_id IN (`+sessionFilter+`)`, sessionArgs...)
	if err != nil {
		return err
	}

	if allTopics {
		_, err = tx.Exec(`DELETE FROM sessions WHERE chat_id = ?`, chatID)
	} else {
		_, err = tx.Exec(`DELETE FROM sessions WHERE chat_id = ? AND message_thread_id = ?`, chatID, threadID)
	}
	if err != nil {
		return err
	}

	// Cascade session summaries — carry-forward artifacts are meaningless
	// once the session is gone.
	if allTopics {
		_, err = tx.Exec(`DELETE FROM session_summaries WHERE chat_id = ?`, chatID)
	} else {
		_, err = tx.Exec(`DELETE FROM session_summaries WHERE chat_id = ? AND message_thread_id = ?`, chatID, threadID)
	}
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (s *Store) UpdateSessionStatus(chatID, threadID int64, status string) error {
	_, err := s.db.Exec(`
		UPDATE sessions SET status = ?, updated_at = CURRENT_TIMESTAMP
		WHERE chat_id = ? AND message_thread_id = ?
	`, status, chatID, threadID)
	return err
}

// ListPrewarmableSessions returns sessions eligible for eager rotation +
// cache prewarm: active AND stale. The hourly stale-cleanup marks any session
// idle >1h as 'stale' — which is exactly the population prewarm exists to
// serve; listing only 'active' left flagged sessions invisible for ~21h
// (7/13 topic-thread incident).
func (s *Store) ListPrewarmableSessions() ([]Session, error) {
	rows, err := s.db.Query(`
		SELECT id, chat_id, message_thread_id, claude_session_id, status, created_at, updated_at,
		       generation, prefix_hash, generation_started_at, rotate_pending, compact_state, rotate_reason,
		       rotate_flagged_at
		FROM sessions WHERE status IN ('active','stale') ORDER BY updated_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			sessions = append(sessions, *sess)
		}
	}
	return sessions, nil
}

func (s *Store) ListActiveSessions() ([]Session, error) {
	rows, err := s.db.Query(`
		SELECT id, chat_id, message_thread_id, claude_session_id, status, created_at, updated_at,
		       generation, prefix_hash, generation_started_at, rotate_pending, compact_state, rotate_reason,
		       rotate_flagged_at
		FROM sessions WHERE status = 'active' ORDER BY updated_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			sessions = append(sessions, *sess)
		}
	}
	return sessions, nil
}

// StaleSessionRef identifies a stale session by its (chat_id, message_thread_id) key.
type StaleSessionRef struct {
	ChatID   int64
	ThreadID int64
}

func (s *Store) StaleSessionRefs(idleDuration time.Duration) ([]StaleSessionRef, error) {
	cutoff := time.Now().Add(-idleDuration)
	rows, err := s.db.Query(`
		SELECT chat_id, message_thread_id FROM sessions
		WHERE status = 'active' AND updated_at < ?
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var refs []StaleSessionRef
	for rows.Next() {
		var r StaleSessionRef
		if err := rows.Scan(&r.ChatID, &r.ThreadID); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	return refs, nil
}

// SaveSchedule inserts a new schedule and returns its ID.
func (s *Store) SaveSchedule(sched *Schedule) (int64, error) {
	enabled := 0
	if sched.Enabled {
		enabled = 1
	}
	result, err := s.db.Exec(`
		INSERT INTO schedules (chat_id, label, message, schedule, timezone, type, mode, next_run_at, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, sched.ChatID, sched.Label, sched.Message, sched.Schedule, sched.Timezone, sched.Type, sched.Mode, sched.NextRunAt, enabled)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// ListSchedules returns all schedules for a given chat.
func (s *Store) ListSchedules(chatID int64) ([]Schedule, error) {
	rows, err := s.db.Query(`
		SELECT id, chat_id, label, message, schedule, timezone, type, mode, next_run_at, last_run_at, enabled, created_at
		FROM schedules WHERE chat_id = ? ORDER BY id
	`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var schedules []Schedule
	for rows.Next() {
		var sc Schedule
		var enabled int
		var lastRun sql.NullTime
		if err := rows.Scan(&sc.ID, &sc.ChatID, &sc.Label, &sc.Message, &sc.Schedule, &sc.Timezone, &sc.Type, &sc.Mode, &sc.NextRunAt, &lastRun, &enabled, &sc.CreatedAt); err != nil {
			return nil, err
		}
		sc.Enabled = enabled != 0
		if lastRun.Valid {
			sc.LastRunAt = &lastRun.Time
		}
		schedules = append(schedules, sc)
	}
	return schedules, nil
}

// GetDueSchedules returns enabled schedules whose next_run_at is at or before now.
//
// The due comparison happens in Go on the parsed time, NOT in SQL: SQLite
// compares DATETIME values as strings, so a row stored in ISO-T format
// ("2026-07-22T16:00:00") never matches `<= '2026-07-22 16:08:00 +0000 UTC'`
// ('T' > ' ' lexically) and the schedule silently never fires. The driver's
// Scan parses every layout we've seen in the wild, so comparing parsed
// time.Time values is robust to how the row was written.
func (s *Store) GetDueSchedules(now time.Time) ([]Schedule, error) {
	rows, err := s.db.Query(`
		SELECT id, chat_id, label, message, schedule, timezone, type, mode, next_run_at, last_run_at,
		       enabled, created_at, COALESCE(overlap_policy, '')
		FROM schedules WHERE enabled = 1
		ORDER BY next_run_at
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var schedules []Schedule
	for rows.Next() {
		var sc Schedule
		var enabled int
		var lastRun sql.NullTime
		if err := rows.Scan(&sc.ID, &sc.ChatID, &sc.Label, &sc.Message, &sc.Schedule, &sc.Timezone, &sc.Type, &sc.Mode, &sc.NextRunAt, &lastRun, &enabled, &sc.CreatedAt, &sc.OverlapPolicy); err != nil {
			return nil, err
		}
		sc.Enabled = enabled != 0
		if lastRun.Valid {
			sc.LastRunAt = &lastRun.Time
		}
		if sc.NextRunAt.After(now) {
			continue // not due yet
		}
		schedules = append(schedules, sc)
	}
	return schedules, nil
}

// UpdateScheduleNextRun updates the next and last run times for a schedule.
func (s *Store) UpdateScheduleNextRun(id int64, nextRun time.Time, lastRun time.Time) error {
	if lastRun.IsZero() { // nothing ran: keep last_run_at
		_, err := s.db.Exec(`UPDATE schedules SET next_run_at = ? WHERE id = ?`, nextRun, id)
		return err
	}
	_, err := s.db.Exec(`UPDATE schedules SET next_run_at = ?, last_run_at = ? WHERE id = ?`, nextRun, lastRun, id)
	return err
}

// DisableSchedule sets enabled=0 for a schedule (used for completed one-shots).
func (s *Store) DisableSchedule(id int64) error {
	_, err := s.db.Exec(`UPDATE schedules SET enabled = 0 WHERE id = ?`, id)
	return err
}

// GetKV returns a stored value and whether it was present.
func (s *Store) GetKV(key string) (string, bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SetKV upserts a key/value pair.
func (s *Store) SetKV(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO kv (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		key, value,
	)
	return err
}

// FlagActiveSessionsForRotation flags every active session (one that has a live
// provider UUID and isn't already pending) to rotate on its next turn, with the
// given reason. Used to force sessions onto a changed system prompt (skills /
// identity / prompt text) instead of serving the stale cached prompt until an
// unrelated rotation. Returns the number of sessions flagged.
func (s *Store) FlagActiveSessionsForRotation(reason string) (int, error) {
	res, err := s.db.Exec(
		`UPDATE sessions SET rotate_pending = 1, rotate_reason = ?,
			rotate_flagged_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		 WHERE claude_session_id != '' AND rotate_pending = 0`,
		reason,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// BumpHeartbeatCount atomically increments and returns a schedule's persisted
// heartbeat count. Persisting the count (vs an in-memory counter) keeps the
// deep-reflection cadence — every Nth heartbeat — intact across daemon restarts,
// which previously reset the counter and starved deep reflection.
func (s *Store) BumpHeartbeatCount(id int64) (int, error) {
	var count int
	err := s.db.QueryRow(
		`UPDATE schedules SET heartbeat_count = heartbeat_count + 1 WHERE id = ? RETURNING heartbeat_count`,
		id,
	).Scan(&count)
	return count, err
}

// GetHeartbeat returns the heartbeat schedule for a chat, or nil if none exists.
func (s *Store) GetHeartbeat(chatID int64) (*Schedule, error) {
	row := s.db.QueryRow(`
		SELECT id, chat_id, label, message, schedule, timezone, type, mode, next_run_at, last_run_at, enabled, created_at
		FROM schedules WHERE chat_id = ? AND type = 'heartbeat' LIMIT 1
	`, chatID)

	var sc Schedule
	var enabled int
	var lastRun sql.NullTime
	err := row.Scan(&sc.ID, &sc.ChatID, &sc.Label, &sc.Message, &sc.Schedule, &sc.Timezone, &sc.Type, &sc.Mode, &sc.NextRunAt, &lastRun, &enabled, &sc.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sc.Enabled = enabled != 0
	if lastRun.Valid {
		sc.LastRunAt = &lastRun.Time
	}
	return &sc, nil
}

// DeleteHeartbeat removes the heartbeat schedule for a chat.
func (s *Store) DeleteHeartbeat(chatID int64) error {
	_, err := s.db.Exec(`DELETE FROM schedules WHERE chat_id = ? AND type = 'heartbeat'`, chatID)
	return err
}

// GetSchedule returns a single schedule by ID scoped to a chat, or nil if not found.
func (s *Store) GetSchedule(chatID, id int64) (*Schedule, error) {
	row := s.db.QueryRow(`
		SELECT id, chat_id, label, message, schedule, timezone, type, mode, next_run_at, last_run_at, enabled, created_at
		FROM schedules WHERE id = ? AND chat_id = ?
	`, id, chatID)

	var sc Schedule
	var enabled int
	var lastRun sql.NullTime
	err := row.Scan(&sc.ID, &sc.ChatID, &sc.Label, &sc.Message, &sc.Schedule, &sc.Timezone, &sc.Type, &sc.Mode, &sc.NextRunAt, &lastRun, &enabled, &sc.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sc.Enabled = enabled != 0
	if lastRun.Valid {
		sc.LastRunAt = &lastRun.Time
	}
	return &sc, nil
}

// EnableSchedule sets enabled=1 for a schedule.
func (s *Store) EnableSchedule(id int64) error {
	_, err := s.db.Exec(`UPDATE schedules SET enabled = 1 WHERE id = ?`, id)
	return err
}

// DeleteSchedule removes a schedule scoped to a specific chat.
func (s *Store) DeleteSchedule(chatID, id int64) error {
	result, err := s.db.Exec(`DELETE FROM schedules WHERE id = ? AND chat_id = ?`, id, chatID)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return fmt.Errorf("schedule #%d not found", id)
	}
	return nil
}

// UsageSummary contains aggregated token usage data.
type UsageSummary struct {
	TotalInputTokens         int64
	TotalOutputTokens        int64
	TotalCacheCreationTokens int64
	TotalCacheReadTokens     int64
	TotalCostUSD             float64
	TotalTurns               int64
	ExchangeCount            int64
}

// LogUsage records token usage for a single exchange.
// source identifies the origin: "interactive", "heartbeat", or "scheduler".
//
// costUSD arrives from the Claude CLI as the session's CUMULATIVE total, not
// this exchange's cost — summing it naively overstated spend ~4x. We store
// the raw value in cost_usd_total and derive the per-exchange delta into
// cost_usd, so SUM(cost_usd) reports true spend. A delta below zero means the
// CLI session restarted (fresh running total); the reported value then IS the
// exchange cost.
func (s *Store) LogUsage(chatID, sessionID int64, inputTokens, outputTokens, cacheCreation, cacheRead int, costUSD float64, numTurns int, source, model string, queueMs, ttftMs, durationMs, firstEventMs int64) error {
	if source == "" {
		source = "interactive"
	}
	var prevTotal float64
	err := s.db.QueryRow(`
		SELECT cost_usd_total FROM usage WHERE session_id = ? ORDER BY id DESC LIMIT 1
	`, sessionID).Scan(&prevTotal)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	delta := costUSD - prevTotal
	if delta < 0 {
		delta = costUSD
	}
	_, err = s.db.Exec(`
		INSERT INTO usage (chat_id, session_id, input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, cost_usd, num_turns, source, cost_usd_total, model, queue_ms, ttft_ms, duration_ms, first_event_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, chatID, sessionID, inputTokens, outputTokens, cacheCreation, cacheRead, delta, numTurns, source, costUSD, model, queueMs, ttftMs, durationMs, firstEventMs)
	return err
}

// ToolUse is one observed tool call within an exchange.
type ToolUse struct {
	Name       string
	Detail     string // short non-sensitive hint (command head, file path, action)
	Failed     bool
	DurationMs int64 // tool_use → tool_result wall clock; 0 = no result observed
}

// LogToolUses records the tool calls of one exchange in a single transaction.
// Best-effort: callers log-and-continue on error.
func (s *Store) LogToolUses(chatID, sessionID int64, source string, calls []ToolUse) error {
	if len(calls) == 0 {
		return nil
	}
	if source == "" {
		source = "interactive"
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`
		INSERT INTO tool_uses (chat_id, session_id, source, tool_name, detail, failed, duration_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, c := range calls {
		failed := 0
		if c.Failed {
			failed = 1
		}
		if _, err := stmt.Exec(chatID, sessionID, source, c.Name, c.Detail, failed, c.DurationMs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ToolUsageRow is one tool's aggregate in the tool-use ledger. Duration
// percentiles cover only rows with an observed tool_result (duration_ms > 0);
// Timed says how many rows that is.
type ToolUsageRow struct {
	Name     string
	Calls    int64
	Failed   int64
	LastUsed string
	Timed    int64
	P50Ms    int64
	P95Ms    int64
	MaxMs    int64
}

// GetToolUsageSummary aggregates the tool-use ledger per tool, most-used
// first. chatID 0 means all chats; a zero since means all-time.
func (s *Store) GetToolUsageSummary(chatID int64, since time.Time) ([]ToolUsageRow, error) {
	q := `SELECT tool_name, COUNT(*), COALESCE(SUM(failed),0), MAX(created_at)
	      FROM tool_uses WHERE 1=1`
	var args []any
	if chatID != 0 {
		q += " AND chat_id = ?"
		args = append(args, chatID)
	}
	if !since.IsZero() {
		q += " AND created_at >= ?"
		args = append(args, since.UTC().Format("2006-01-02 15:04:05"))
	}
	q += " GROUP BY tool_name ORDER BY COUNT(*) DESC"
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolUsageRow
	for rows.Next() {
		var r ToolUsageRow
		if err := rows.Scan(&r.Name, &r.Calls, &r.Failed, &r.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Second pass: pull timed durations per tool and compute percentiles in
	// Go (SQLite has no percentile aggregate). Ledger volume is small.
	durQ := `SELECT tool_name, duration_ms FROM tool_uses WHERE duration_ms > 0`
	durArgs := []any{}
	if chatID != 0 {
		durQ += " AND chat_id = ?"
		durArgs = append(durArgs, chatID)
	}
	if !since.IsZero() {
		durQ += " AND created_at >= ?"
		durArgs = append(durArgs, since.UTC().Format("2006-01-02 15:04:05"))
	}
	drows, err := s.db.Query(durQ, durArgs...)
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	durs := map[string][]int64{}
	for drows.Next() {
		var name string
		var ms int64
		if err := drows.Scan(&name, &ms); err != nil {
			return nil, err
		}
		durs[name] = append(durs[name], ms)
	}
	if err := drows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		d := durs[out[i].Name]
		if len(d) == 0 {
			continue
		}
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		out[i].Timed = int64(len(d))
		out[i].P50Ms = d[len(d)/2]
		out[i].P95Ms = d[(len(d)*95)/100]
		out[i].MaxMs = d[len(d)-1]
	}
	return out, nil
}

// LogRPCCall records one timed skill-script RPC hit. Best-effort.
func (s *Store) LogRPCCall(endpoint string, durationMs int64, status int) error {
	_, err := s.db.Exec(`
		INSERT INTO rpc_calls (endpoint, duration_ms, status) VALUES (?, ?, ?)
	`, endpoint, durationMs, status)
	return err
}

// RPCUsageRow is one endpoint's aggregate in the RPC call ledger.
type RPCUsageRow struct {
	Endpoint string
	Calls    int64
	Errors   int64 // status >= 400
	P50Ms    int64
	P95Ms    int64
	MaxMs    int64
	LastUsed string
}

// GetRPCUsageSummary aggregates the RPC ledger per endpoint, most-used first.
func (s *Store) GetRPCUsageSummary(since time.Time) ([]RPCUsageRow, error) {
	q := `SELECT endpoint, duration_ms, status, created_at FROM rpc_calls`
	var args []any
	if !since.IsZero() {
		q += " WHERE created_at >= ?"
		args = append(args, since.UTC().Format("2006-01-02 15:04:05"))
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type agg struct {
		durs   []int64
		errors int64
		last   string
	}
	byEP := map[string]*agg{}
	for rows.Next() {
		var ep, created string
		var ms int64
		var status int
		if err := rows.Scan(&ep, &ms, &status, &created); err != nil {
			return nil, err
		}
		a := byEP[ep]
		if a == nil {
			a = &agg{}
			byEP[ep] = a
		}
		a.durs = append(a.durs, ms)
		if status >= 400 {
			a.errors++
		}
		if created > a.last {
			a.last = created
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []RPCUsageRow
	for ep, a := range byEP {
		sort.Slice(a.durs, func(i, j int) bool { return a.durs[i] < a.durs[j] })
		out = append(out, RPCUsageRow{
			Endpoint: ep,
			Calls:    int64(len(a.durs)),
			Errors:   a.errors,
			P50Ms:    a.durs[len(a.durs)/2],
			P95Ms:    a.durs[(len(a.durs)*95)/100],
			MaxMs:    a.durs[len(a.durs)-1],
			LastUsed: a.last,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Calls > out[j].Calls })
	return out, nil
}

// TierDecision is one shadow-router observation: the predicted model tier
// alongside the turn's realized complexity.
type TierDecision struct {
	ChatID          int64
	SessionID       int64
	Source          string
	PredictedTier   string // demanding | deep | everyday | simple
	Reason          string
	MsgChars        int
	ToolCalls       int
	OutputTokens    int
	CacheReadTokens int
}

// LogTierDecision records one shadow tier-routing observation.
// Best-effort: callers log-and-continue on error.
func (s *Store) LogTierDecision(d TierDecision) error {
	if d.Source == "" {
		d.Source = "interactive"
	}
	_, err := s.db.Exec(`
		INSERT INTO tier_decisions (chat_id, session_id, source, predicted_tier, reason, msg_chars, tool_calls, output_tokens, cache_read_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, d.ChatID, d.SessionID, d.Source, d.PredictedTier, d.Reason, d.MsgChars, d.ToolCalls, d.OutputTokens, d.CacheReadTokens)
	return err
}

// WriteVerification is a single runtime write-hygiene observation.
type WriteVerification struct {
	ChatID         int64
	SessionID      int64
	Classification string // verified | verbal_save | silent_failure | unclaimed_trigger
	Triggered      bool   // user message matched a memo/persist trigger
	Claimed        bool   // agent's prose claimed a save/log happened
	WriteOK        bool   // at least one successful persistence tool call observed
	WriteFailed    bool   // a persistence tool call was observed but errored
	ToolNames      string // comma-joined persistence tool names seen (for debugging)
	Enforced       int    // 0=log-only, 1=correction turn issued, 2=correction no-oped (no write, no text)
	Source         string // interactive | heartbeat | scheduler | rpc
	ProjectID      *int64 // project whose doc was written; nil for non-project writes
}

// LogWriteVerification records one runtime write-hygiene observation.
// Best-effort: callers log-and-continue on error.
func (s *Store) LogWriteVerification(v WriteVerification) error {
	src := v.Source
	if src == "" {
		src = "interactive"
	}
	_, err := s.db.Exec(`
		INSERT INTO write_verifications
			(chat_id, session_id, classification, triggered, claimed, write_ok, write_failed, tool_names, enforced, source, project_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, v.ChatID, v.SessionID, v.Classification,
		b2i(v.Triggered), b2i(v.Claimed), b2i(v.WriteOK), b2i(v.WriteFailed),
		v.ToolNames, v.Enforced, src, v.ProjectID)
	return err
}

// WriteHygieneSummary aggregates write_verifications for measuring the
// confabulation rate. Pass zero `since` for all-time.
type WriteHygieneSummary struct {
	Total            int
	Verified         int
	VerbalSave       int // claimed a write, no successful tool call — confabulation
	SilentFailure    int // tool call errored
	UnclaimedTrigger int // asked to persist, neither claimed nor wrote
}

// ConfabulationRate is verbal_save / (verified + verbal_save + silent_failure).
// Returns 0 when there are no write-claim turns to score.
func (h WriteHygieneSummary) ConfabulationRate() float64 {
	denom := h.Verified + h.VerbalSave + h.SilentFailure
	if denom == 0 {
		return 0
	}
	return float64(h.VerbalSave) / float64(denom)
}

// GetWriteHygieneSummary returns counts per classification for a chat
// (chatID=0 for all chats), optionally since a time (zero = all-time).
func (s *Store) GetWriteHygieneSummary(chatID int64, since time.Time) (*WriteHygieneSummary, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT classification, COUNT(*) FROM write_verifications WHERE 1=1`)
	var args []any
	if chatID != 0 {
		sb.WriteString(` AND chat_id = ?`)
		args = append(args, chatID)
	}
	if !since.IsZero() {
		sb.WriteString(` AND created_at >= ?`)
		args = append(args, since)
	}
	sb.WriteString(` GROUP BY classification`)
	rows, err := s.db.Query(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var h WriteHygieneSummary
	for rows.Next() {
		var class string
		var n int
		if err := rows.Scan(&class, &n); err != nil {
			return nil, err
		}
		h.Total += n
		switch class {
		case "verified":
			h.Verified = n
		case "verbal_save":
			h.VerbalSave = n
		case "silent_failure":
			h.SilentFailure = n
		case "unclaimed_trigger":
			h.UnclaimedTrigger = n
		}
	}
	return &h, rows.Err()
}

// RecallVerification is a single runtime recall-grounding observation — the
// read-side twin of WriteVerification.
type RecallVerification struct {
	ChatID         int64
	SessionID      int64
	Classification string // grounded_recall | memory_recall
	Triggered      bool   // user message asked about a previously-stored fact
	ReadOK         bool   // a real read tool call (ghost/Notion/food-log) succeeded
	GhostInjected  bool   // the bridge injected ghost memories for this turn
	Grounding      string // active_read | ghost_inject | none
	ToolNames      string // comma-joined read tool names seen (for debugging)
	Source         string // interactive | heartbeat | scheduler
}

// LogRecallVerification records one runtime recall-grounding observation.
// Best-effort: callers log-and-continue on error.
func (s *Store) LogRecallVerification(v RecallVerification) error {
	src := v.Source
	if src == "" {
		src = "interactive"
	}
	grounding := v.Grounding
	if grounding == "" {
		grounding = "none"
	}
	_, err := s.db.Exec(`
		INSERT INTO recall_verifications
			(chat_id, session_id, classification, triggered, read_ok, ghost_injected, grounding, tool_names, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, v.ChatID, v.SessionID, v.Classification,
		b2i(v.Triggered), b2i(v.ReadOK), b2i(v.GhostInjected), grounding, v.ToolNames, src)
	return err
}

// RecallHygieneSummary aggregates recall_verifications for measuring the
// ungrounded-recall rate and how much grounding ghost carries behind the
// scenes. Pass zero `since` for all-time.
type RecallHygieneSummary struct {
	Total          int
	GroundedRecall int // answer backed by a real read (active or ghost-injected)
	MemoryRecall   int // recall trigger answered from raw context, no read — risky
	ActiveRead     int // grounded via an explicit read tool call
	GhostInject    int // grounded via behind-the-scenes ghost injection
}

// UngroundedRate is memory_recall / (grounded_recall + memory_recall).
// Returns 0 when there are no recall-trigger turns to score.
func (h RecallHygieneSummary) UngroundedRate() float64 {
	denom := h.GroundedRecall + h.MemoryRecall
	if denom == 0 {
		return 0
	}
	return float64(h.MemoryRecall) / float64(denom)
}

// GhostCoverage is ghost_inject / grounded_recall — the share of grounded
// recalls carried by ghost injection rather than an explicit read. Returns 0
// when nothing was grounded.
func (h RecallHygieneSummary) GhostCoverage() float64 {
	if h.GroundedRecall == 0 {
		return 0
	}
	return float64(h.GhostInject) / float64(h.GroundedRecall)
}

// GetRecallHygieneSummary returns recall-grounding counts for a chat
// (chatID=0 for all chats), optionally since a time (zero = all-time).
func (s *Store) GetRecallHygieneSummary(chatID int64, since time.Time) (*RecallHygieneSummary, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT classification, grounding, COUNT(*) FROM recall_verifications WHERE 1=1`)
	var args []any
	if chatID != 0 {
		sb.WriteString(` AND chat_id = ?`)
		args = append(args, chatID)
	}
	if !since.IsZero() {
		sb.WriteString(` AND created_at >= ?`)
		args = append(args, since)
	}
	sb.WriteString(` GROUP BY classification, grounding`)
	rows, err := s.db.Query(sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var h RecallHygieneSummary
	for rows.Next() {
		var class, grounding string
		var n int
		if err := rows.Scan(&class, &grounding, &n); err != nil {
			return nil, err
		}
		h.Total += n
		switch class {
		case "grounded_recall":
			h.GroundedRecall += n
		case "memory_recall":
			h.MemoryRecall += n
		}
		switch grounding {
		case "active_read":
			h.ActiveRead += n
		case "ghost_inject":
			h.GhostInject += n
		}
	}
	return &h, rows.Err()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// GetUsageSummary returns aggregated usage for a chat, optionally filtered by time.
// If since is zero, returns all-time usage.
func (s *Store) GetUsageSummary(chatID int64, since time.Time) (*UsageSummary, error) {
	var query string
	var args []any
	if since.IsZero() {
		query = `
			SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
			       COALESCE(SUM(cost_usd),0), COALESCE(SUM(num_turns),0), COUNT(*)
			FROM usage WHERE chat_id = ?`
		args = []any{chatID}
	} else {
		query = `
			SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
			       COALESCE(SUM(cost_usd),0), COALESCE(SUM(num_turns),0), COUNT(*)
			FROM usage WHERE chat_id = ? AND created_at >= ?`
		args = []any{chatID, since}
	}

	var u UsageSummary
	err := s.db.QueryRow(query, args...).Scan(
		&u.TotalInputTokens, &u.TotalOutputTokens,
		&u.TotalCacheCreationTokens, &u.TotalCacheReadTokens,
		&u.TotalCostUSD, &u.TotalTurns, &u.ExchangeCount,
	)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetUsageAllChats returns aggregated usage across all chats, optionally filtered by time.
func (s *Store) GetUsageAllChats(since time.Time) (*UsageSummary, error) {
	var query string
	var args []any
	if since.IsZero() {
		query = `
			SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
			       COALESCE(SUM(cost_usd),0), COALESCE(SUM(num_turns),0), COUNT(*)
			FROM usage`
	} else {
		query = `
			SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
			       COALESCE(SUM(cost_usd),0), COALESCE(SUM(num_turns),0), COUNT(*)
			FROM usage WHERE created_at >= ?`
		args = []any{since}
	}

	var u UsageSummary
	err := s.db.QueryRow(query, args...).Scan(
		&u.TotalInputTokens, &u.TotalOutputTokens,
		&u.TotalCacheCreationTokens, &u.TotalCacheReadTokens,
		&u.TotalCostUSD, &u.TotalTurns, &u.ExchangeCount,
	)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// CleanupOldMessages deletes messages older than the given duration.
func (s *Store) CleanupOldMessages(olderThan time.Duration) (int64, error) {
	cutoff := time.Now().Add(-olderThan)
	result, err := s.db.Exec(`DELETE FROM messages WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// CleanupCompletedTasks deletes completed tasks older than the given duration.
// It sweeps only TERMINAL tasks. Queued work is future work however old the
// row is — a task with not_before set to next month is not stale, it is
// waiting — and a leased task is running.
//
// This query was written for the retired /task backlog and still named its
// columns (status, completed_at). When that table was replaced by the durable
// queue the sweep started failing every six hours with "no such column:
// status", which meant the queue had no retention at all while appearing to.
// Caught from a WARN line in the daemon log on 2026-08-05.
func (s *Store) CleanupCompletedTasks(olderThan time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-olderThan)
	result, err := s.db.Exec(`
		DELETE FROM tasks
		WHERE state IN (?, ?, ?) AND done_at IS NOT NULL AND done_at < ?
	`, TaskDone, TaskFailed, TaskExpired, cutoff)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// CleanupDisabledSchedules deletes disabled one-shot schedules.
func (s *Store) CleanupDisabledSchedules() (int64, error) {
	result, err := s.db.Exec(`DELETE FROM schedules WHERE enabled = 0 AND type = 'once'`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// GetMessageCount returns the number of messages for a chat since the given time.
func (s *Store) GetMessageCount(chatID int64, since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(*) FROM messages m
		JOIN sessions s ON m.session_id = s.id
		WHERE s.chat_id = ? AND m.created_at >= ?
	`, chatID, since).Scan(&count)
	return count, err
}

// GetSessionRotations returns the number of distinct sessions with usage since the given time.
func (s *Store) GetSessionRotations(chatID int64, since time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(DISTINCT session_id) FROM usage
		WHERE chat_id = ? AND created_at >= ?
	`, chatID, since).Scan(&count)
	return count, err
}

// GetUsageSummaryBySource returns usage grouped by source (interactive, heartbeat, scheduler).
func (s *Store) GetUsageSummaryBySource(chatID int64, since time.Time) (map[string]*UsageSummary, error) {
	rows, err := s.db.Query(`
		SELECT COALESCE(source, 'interactive'),
		       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
		       COALESCE(SUM(cost_usd),0), COALESCE(SUM(num_turns),0), COUNT(*)
		FROM usage WHERE chat_id = ? AND created_at >= ?
		GROUP BY COALESCE(source, 'interactive')
	`, chatID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]*UsageSummary)
	for rows.Next() {
		var source string
		var u UsageSummary
		if err := rows.Scan(&source,
			&u.TotalInputTokens, &u.TotalOutputTokens,
			&u.TotalCacheCreationTokens, &u.TotalCacheReadTokens,
			&u.TotalCostUSD, &u.TotalTurns, &u.ExchangeCount,
		); err != nil {
			return nil, err
		}
		result[source] = &u
	}
	return result, nil
}

// GetActiveScheduleCount returns the number of enabled schedules for a chat.
func (s *Store) GetActiveScheduleCount(chatID int64) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE chat_id = ? AND enabled = 1`, chatID).Scan(&count)
	return count, err
}

func (s *Store) Close() error {
	return s.db.Close()
}
