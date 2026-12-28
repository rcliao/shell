// Package transcript provides a shared message log for multi-agent group chats.
// All agents read/write to the same SQLite database so each agent can see the
// full conversation, including messages from peer agents.
package transcript

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store is the shared transcript database. Multiple agent daemons open the same
// DB file and coordinate via SQLite's built-in locking.
type Store struct {
	db *sql.DB
}

// Entry is a single message in the group transcript.
type Entry struct {
	ID            int64
	ChatID        int64
	TelegramMsgID int
	Timestamp     time.Time
	SenderType    string // "human" or "agent"
	SenderName    string // display name (e.g. an owner nickname or "pikamini")
	AgentUsername string // bot username for agent messages, empty for humans
	Text          string
	ReplyToMsgID  int   // 0 if not a reply
	ThreadID      int64 // Telegram forum topic; 0 = general thread (and all rows before threads were recorded)
}

// Task is a delegated unit of work between agents (A2A-inspired).
// Task is a unit of work — either self-decomposition or cross-agent delegation.
type Task struct {
	ID             string
	ChatID         int64
	GoalID         string // links related tasks to a parent goal
	FromAgent      string // bot username of the requesting agent
	ToAgent        string // bot username of the target agent (can = FromAgent for self-tasks)
	Description    string
	Context        string // one-line context summary (invisible metadata)
	Status         string // pending, working, completed, failed, canceled
	Result         string
	TelegramMsgID  int    // for editable status messages
	TTLMinutes     int    // shown as overdue after this many minutes (default 60)
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    *time.Time
}

// Task status constants.
const (
	TaskPending   = "pending"
	TaskWorking   = "working"
	TaskCompleted = "completed"
	TaskFailed    = "failed"
	TaskCanceled  = "canceled"
)

// Open opens (or creates) the shared transcript database.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open transcript db: %w", err)
	}
	// Explicit pragmas: the old `?_journal_mode=WAL&_busy_timeout=5000` DSN
	// params are mattn/go-sqlite3 syntax that modernc.org/sqlite silently
	// ignores — the shared transcript DB (written by BOTH daemons) ran in
	// rollback-journal mode with no busy wait, producing SQLITE_BUSY failures
	// under concurrent family-chat bursts (observed 7/13).
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("transcript db WAL mode: %w", err)
	}
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		return nil, fmt.Errorf("transcript db busy_timeout: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS messages (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			chat_id         INTEGER NOT NULL,
			telegram_msg_id INTEGER NOT NULL DEFAULT 0,
			timestamp       DATETIME NOT NULL DEFAULT (datetime('now')),
			sender_type     TEXT NOT NULL DEFAULT 'human',
			sender_name     TEXT NOT NULL DEFAULT '',
			agent_username  TEXT NOT NULL DEFAULT '',
			text            TEXT NOT NULL DEFAULT '',
			reply_to_msg_id INTEGER NOT NULL DEFAULT 0
		);
		CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_id, timestamp);
		CREATE INDEX IF NOT EXISTS idx_messages_chat_msgid ON messages(chat_id, telegram_msg_id);

		CREATE TABLE IF NOT EXISTS tasks (
			id          TEXT PRIMARY KEY,
			chat_id     INTEGER NOT NULL,
			from_agent  TEXT NOT NULL,
			to_agent    TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			status      TEXT NOT NULL DEFAULT 'pending',
			result      TEXT NOT NULL DEFAULT '',
			created_at  DATETIME NOT NULL DEFAULT (datetime('now')),
			updated_at  DATETIME NOT NULL DEFAULT (datetime('now'))
		);
		CREATE INDEX IF NOT EXISTS idx_tasks_chat_status ON tasks(chat_id, status);
		CREATE INDEX IF NOT EXISTS idx_tasks_to_agent ON tasks(to_agent, status);
	`)
	if err != nil {
		return err
	}
	// thread_id arrived after the table shipped: best-effort ALTER (a
	// duplicate-column error on an already-migrated DB is expected).
	// Rows written before the column existed have no known thread; mark them
	// -1 so they never read as the General thread (0) — that would feed every
	// thread's old peer text into General, the leak the column exists to stop.
	// Only the process whose ALTER succeeds runs the UPDATE.
	if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN thread_id INTEGER NOT NULL DEFAULT 0`); err == nil {
		if _, err := db.Exec(`UPDATE messages SET thread_id = -1`); err != nil {
			return fmt.Errorf("mark pre-thread rows: %w", err)
		}
	}
	// Both daemons record every human group message; the second insert of
	// the same Telegram message must be a no-op, not a duplicate line.
	_, err = db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_messages_chat_thread_ts ON messages(chat_id, thread_id, timestamp);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_human_once
			ON messages(chat_id, telegram_msg_id) WHERE sender_type = 'human' AND telegram_msg_id > 0;
	`)
	return err
}

// Record writes a message to the shared transcript.
func (s *Store) Record(e Entry) error {
	_, err := s.db.Exec(`
		INSERT OR IGNORE INTO messages (chat_id, telegram_msg_id, timestamp, sender_type, sender_name, agent_username, text, reply_to_msg_id, thread_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ChatID, e.TelegramMsgID, e.Timestamp, e.SenderType, e.SenderName, e.AgentUsername, e.Text, e.ReplyToMsgID, e.ThreadID,
	)
	return err
}

// Recent returns the most recent messages for a chat, ordered oldest-first,
// limited by count. Use this for building transcript context.
func (s *Store) Recent(chatID int64, limit int) ([]Entry, error) {
	rows, err := s.db.Query(`
		SELECT `+entryColumns+`
		FROM messages
		WHERE chat_id = ?
		ORDER BY timestamp DESC, id DESC
		LIMIT ?`, chatID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanNewestFirst(rows)
}

const entryColumns = `id, chat_id, telegram_msg_id, timestamp, sender_type, sender_name, agent_username, text, reply_to_msg_id, thread_id`

// scanNewestFirst reads rows selected newest-first and returns them
// oldest-first, the order a transcript is read in.
func scanNewestFirst(rows *sql.Rows) ([]Entry, error) {
	var entries []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.ChatID, &e.TelegramMsgID, &e.Timestamp, &e.SenderType, &e.SenderName, &e.AgentUsername, &e.Text, &e.ReplyToMsgID, &e.ThreadID); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries, nil
}

// RecentThread returns the recent messages of ONE thread of a chat, trimmed
// to an approximate token budget from the newest end. A thread's context is
// what was said in it — another thread's conversation (and any coordination
// in it) does not belong in this one's answers.
func (s *Store) RecentThread(chatID, threadID int64, self string, currentMsgID int, tokenBudget int) ([]Entry, error) {
	// Self and the message being answered are excluded here, before the
	// budget, not in FormatTranscript: the session already holds both, and a
	// few long own replies would otherwise spend the budget and push the
	// humans and the peer out of the block.
	rows, err := s.db.Query(`
		SELECT `+entryColumns+`
		FROM messages
		WHERE chat_id = ? AND thread_id = ?
		  AND NOT (sender_type = 'agent' AND lower(agent_username) = lower(?))
		  AND NOT (sender_type = 'human' AND ? > 0 AND telegram_msg_id = ?)
		ORDER BY timestamp DESC, id DESC
		LIMIT 200`, chatID, threadID, self, currentMsgID, currentMsgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries, err := scanNewestFirst(rows)
	if err != nil {
		return nil, err
	}
	return trimToBudget(entries, tokenBudget), nil
}

// OwnElsewhere returns an agent's own most recent replies in OTHER threads
// of the chat since a cutoff. The session for this thread does not contain
// them, so without this an agent "forgets" what it found an hour ago in
// another topic.
func (s *Store) OwnElsewhere(chatID, threadID int64, agentUsername string, limit int, since time.Time) ([]Entry, error) {
	rows, err := s.db.Query(`
		SELECT `+entryColumns+`
		FROM messages
		WHERE chat_id = ? AND thread_id != ? AND thread_id >= 0 AND sender_type = 'agent'
		  AND lower(agent_username) = lower(?) AND timestamp >= ?
		ORDER BY timestamp DESC, id DESC
		LIMIT ?`, chatID, threadID, agentUsername, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNewestFirst(rows)
}

// trimToBudget keeps the newest entries that fit ~tokenBudget (4 chars per
// token), preserving order. tokenBudget <= 0 keeps everything.
func trimToBudget(entries []Entry, tokenBudget int) []Entry {
	if tokenBudget <= 0 {
		return entries
	}
	total := 0
	start := len(entries)
	for i := len(entries) - 1; i >= 0; i-- {
		cost := estimateTokens(entries[i].SenderName+entries[i].Text) + 4
		if total+cost > tokenBudget {
			break
		}
		total += cost
		start = i
	}
	return entries[start:]
}

// RecentByTokenBudget returns recent messages up to an approximate token budget.
// Uses a rough 4 chars ≈ 1 token heuristic.
func (s *Store) RecentByTokenBudget(chatID int64, tokenBudget int) ([]Entry, error) {
	// Fetch a generous number then trim to budget.
	entries, err := s.Recent(chatID, 200)
	if err != nil {
		return nil, err
	}
	if tokenBudget <= 0 {
		return entries, nil
	}

	// Walk backwards from most recent, accumulating tokens.
	charBudget := tokenBudget * 4
	total := 0
	start := len(entries)
	for i := len(entries) - 1; i >= 0; i-- {
		cost := len(entries[i].SenderName) + len(entries[i].Text) + 10 // overhead for formatting
		if total+cost > charBudget {
			break
		}
		total += cost
		start = i
	}
	return entries[start:], nil
}

// --- Task delegation (A2A-inspired) ---

// Deprecated: Task methods on Store are superseded by TaskStore.
// Kept as stubs to avoid breaking the transcript DB migration.
// All new task operations should use TaskStore.

// --- Formatting ---

// FormatTranscript renders the transcript block for a turn: every message
// in this thread from anyone but the agent itself (its own replies here are
// already in its session), then — separately labelled — its own recent
// replies from other threads. Each line carries its local time when known,
// so an old line reads as old.
func FormatTranscript(thread, ownElsewhere []Entry, selfUsername string) string {
	selfLower := strings.ToLower(selfUsername)
	var sb strings.Builder
	included := 0
	for _, e := range thread {
		if e.SenderType == "agent" && strings.ToLower(e.AgentUsername) == selfLower {
			continue
		}
		if included == 0 {
			sb.WriteString("\n[Group conversation in this thread — recent messages from others]\n")
		}
		fmt.Fprintf(&sb, "[%s]: %s\n", lineLabel(e), e.Text)
		included++
	}
	if included > 0 {
		sb.WriteString("[End transcript]\n")
	}
	if len(ownElsewhere) > 0 {
		sb.WriteString("\n[Your own recent replies in OTHER threads of this group — for reference; this thread's question comes first]\n")
		for _, e := range ownElsewhere {
			text := e.Text
			if r := []rune(text); len(r) > ownElsewhereMaxRunes {
				text = string(r[:ownElsewhereMaxRunes]) + "…"
			}
			fmt.Fprintf(&sb, "[%s, thread %d]: %s\n", timeLabel(e), e.ThreadID, text)
		}
		sb.WriteString("[End]\n")
		included += len(ownElsewhere)
	}
	if included == 0 {
		return ""
	}
	return sb.String()
}

// ownElsewhereMaxRunes bounds each quoted own reply from another thread.
const ownElsewhereMaxRunes = 600

func lineLabel(e Entry) string {
	name := e.SenderName
	if name == "" {
		name = e.AgentUsername
	}
	if t := timeLabel(e); t != "" {
		return t + " " + name
	}
	return name
}

// timeLabel is "15:04" for today, "Mon 15:04" within a week, "Jan 2" older;
// "" when unknown.
func timeLabel(e Entry) string {
	if e.Timestamp.IsZero() {
		return ""
	}
	t := e.Timestamp.Local()
	now := time.Now()
	switch {
	case t.YearDay() == now.YearDay() && t.Year() == now.Year():
		return t.Format("15:04")
	case now.Sub(t) < 7*24*time.Hour:
		return t.Format("Mon 15:04")
	default:
		return t.Format("Jan 2")
	}
}

func (s *Store) Close() error {
	return s.db.Close()
}

// estimateTokens: ASCII ≈ 4 chars per token, any other rune ≈ 1 token — the
// same rule as skill.EstimateTokens. Bytes/4 undercounted Chinese ~3×.
func estimateTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 0x80 {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}
