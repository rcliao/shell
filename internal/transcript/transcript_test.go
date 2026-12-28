package transcript

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tempStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tempTaskStore(t *testing.T) *TaskStore {
	t.Helper()
	dir := t.TempDir()
	s, err := OpenTaskStore(filepath.Join(dir, "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.CloseTaskStore() })
	return s
}

// --- Transcript Store tests ---

func TestRecordAndRecent(t *testing.T) {
	s := tempStore(t)

	for i, name := range []string{"alice", "bob", "charlie"} {
		s.Record(Entry{
			ChatID:     100,
			Timestamp:  time.Now().Add(time.Duration(i) * time.Second),
			SenderType: "human",
			SenderName: name,
			Text:       "hello from " + name,
		})
	}

	entries, err := s.Recent(100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	if entries[0].SenderName != "alice" {
		t.Errorf("expected alice first, got %s", entries[0].SenderName)
	}
	if entries[2].SenderName != "charlie" {
		t.Errorf("expected charlie last, got %s", entries[2].SenderName)
	}
}

func TestRecentByTokenBudget(t *testing.T) {
	s := tempStore(t)

	for i := range 10 {
		s.Record(Entry{
			ChatID:     200,
			Timestamp:  time.Now().Add(time.Duration(i) * time.Second),
			SenderType: "human",
			SenderName: "user",
			Text:       "this is message number " + string(rune('A'+i)) + " with some padding text",
		})
	}

	entries, err := s.RecentByTokenBudget(200, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 3 || len(entries) > 8 {
		t.Errorf("expected 3-8 entries for budget=100, got %d", len(entries))
	}
}

func TestFormatTranscriptSkipsSelf(t *testing.T) {
	entries := []Entry{
		{SenderType: "human", SenderName: "alice", Text: "hi"},
		{SenderType: "agent", AgentUsername: "pikamini_bot", SenderName: "pikamini", Text: "hello back"},
		{SenderType: "agent", AgentUsername: "umbreon_bot", SenderName: "umbreon", Text: "hey all"},
	}

	result := FormatTranscript(entries, nil, "pikamini_bot")
	if !strings.Contains(result, "[alice]: hi") {
		t.Error("expected alice's message")
	}
	if strings.Contains(result, "pikamini") {
		t.Error("should not include self messages")
	}
	if !strings.Contains(result, "[umbreon]: hey all") {
		t.Error("expected umbreon's message")
	}
}

// Both daemons record every human group message; the store must keep one.
// An agent reply has no Telegram id (0) and is never deduplicated.
func TestHumanMessageRecordedOnce(t *testing.T) {
	s := tempStore(t)
	at := time.Now()
	for range 2 { // pikamini and umbreonmini both see the same message
		if err := s.Record(Entry{ChatID: -100200300, ThreadID: 7, TelegramMsgID: 555, Timestamp: at,
			SenderType: "human", SenderName: "mom", Text: "which week?"}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		s.Record(Entry{ChatID: -100200300, ThreadID: 7, Timestamp: at, SenderType: "agent",
			AgentUsername: "a_bot", SenderName: "a_bot", Text: "same text twice is two replies"})
	}
	got, _ := s.RecentThread(-100200300, 7, "", 0, 0)
	humans, agents := 0, 0
	for _, e := range got {
		if e.SenderType == "human" {
			humans++
		} else {
			agents++
		}
	}
	if humans != 1 || agents != 2 {
		t.Fatalf("humans=%d agents=%d, want 1 and 2", humans, agents)
	}
	if got[0].ThreadID != 7 || got[0].TelegramMsgID != 555 {
		t.Errorf("thread/msg id not round-tripped: %+v", got[0])
	}
}

// A turn in thread 7 must not see thread 9's conversation — that is how a
// note about a reminder in one topic ended an answer in another.
func TestRecentThreadIsScoped(t *testing.T) {
	s := tempStore(t)
	now := time.Now()
	add := func(thread int64, name, text string, d time.Duration) {
		s.Record(Entry{ChatID: 1, ThreadID: thread, Timestamp: now.Add(d), SenderType: "human", SenderName: name, Text: text})
	}
	add(7, "mom", "IPA是什麼", 0)
	add(9, "peer_bot", "Could you cancel #173?", time.Second)
	add(0, "dad", "general chat", 2*time.Second)

	got, err := s.RecentThread(1, 7, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "IPA是什麼" {
		t.Fatalf("thread 7 = %+v, want only its own message", got)
	}
}

func TestOwnElsewhereAndFormat(t *testing.T) {
	s := tempStore(t)
	now := time.Now()
	rec := func(thread int64, user, text string, ago time.Duration) {
		s.Record(Entry{ChatID: 1, ThreadID: thread, Timestamp: now.Add(-ago), SenderType: "agent",
			AgentUsername: user, SenderName: user, Text: text})
	}
	rec(2479, "me_bot", "Oscar's: Tue–Thu 11:30–21:00", time.Hour)
	rec(2479, "peer_bot", "peer text from another thread", 50*time.Minute)
	rec(0, "me_bot", "reply in this very thread", 10*time.Minute)
	rec(11879, "me_bot", "too old to matter", 30*time.Hour)

	own, err := s.OwnElsewhere(1, 0, "ME_BOT", 3, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(own) != 1 || own[0].ThreadID != 2479 {
		t.Fatalf("own elsewhere = %+v, want only the Oscar reply from thread 2479", own)
	}

	s.Record(Entry{ChatID: 1, ThreadID: 0, Timestamp: now, SenderType: "human", SenderName: "mom", Text: "merge what you gave me"})
	thread, _ := s.RecentThread(1, 0, "me_bot", 0, 0)
	block := FormatTranscript(thread, own, "me_bot")
	for _, want := range []string{"merge what you gave me", "OTHER threads", "thread 2479", "Oscar's"} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	for _, not := range []string{"reply in this very thread", "peer text from another thread", "too old"} {
		if strings.Contains(block, not) {
			t.Errorf("block must not contain %q:\n%s", not, block)
		}
	}
	if !strings.Contains(block, now.Local().Format("15:04")+" mom") {
		t.Errorf("thread lines should carry their local time:\n%s", block)
	}
	if FormatTranscript(nil, nil, "me_bot") != "" {
		t.Error("nothing to show must render nothing")
	}
}

// The agent's own replies and the message being answered are left out
// BEFORE the budget: long own replies must not push people out.
func TestRecentThreadBudgetSpentOnOthers(t *testing.T) {
	s := tempStore(t)
	now := time.Now()
	s.Record(Entry{ChatID: 1, ThreadID: 7, TelegramMsgID: 10, Timestamp: now.Add(-3 * time.Minute),
		SenderType: "human", SenderName: "mom", Text: "earlier question"})
	for i := range 5 {
		s.Record(Entry{ChatID: 1, ThreadID: 7, Timestamp: now.Add(time.Duration(i-120) * time.Second),
			SenderType: "agent", AgentUsername: "me_bot", SenderName: "me_bot", Text: strings.Repeat("長", 400)})
	}
	s.Record(Entry{ChatID: 1, ThreadID: 7, TelegramMsgID: 11, Timestamp: now,
		SenderType: "human", SenderName: "mom", Text: "the message being answered"})

	got, err := s.RecentThread(1, 7, "ME_BOT", 11, 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Text != "earlier question" {
		t.Fatalf("got %+v, want only the earlier human message", got)
	}
}

// Rows from before thread_id existed have no known thread: they must not
// read as General (0), or General would get every topic's old peer text.
func TestPreThreadRowsAreQuarantined(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT, chat_id INTEGER NOT NULL,
		telegram_msg_id INTEGER NOT NULL DEFAULT 0, timestamp DATETIME NOT NULL DEFAULT (datetime('now')),
		sender_type TEXT NOT NULL DEFAULT 'human', sender_name TEXT NOT NULL DEFAULT '',
		agent_username TEXT NOT NULL DEFAULT '', text TEXT NOT NULL DEFAULT '',
		reply_to_msg_id INTEGER NOT NULL DEFAULT 0);
		INSERT INTO messages (chat_id, timestamp, sender_type, sender_name, agent_username, text)
		VALUES (1, datetime('now'), 'agent', 'peer_bot', 'peer_bot', 'old text from some topic'),
		       (1, datetime('now'), 'agent', 'me_bot', 'me_bot', 'my old reply somewhere');`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, _ := s.RecentThread(1, 0, "me_bot", 0, 0); len(got) != 0 {
		t.Fatalf("General got pre-thread rows: %+v", got)
	}
	if got, _ := s.OwnElsewhere(1, 0, "me_bot", 3, time.Now().Add(-48*time.Hour)); len(got) != 0 {
		t.Fatalf("own-elsewhere got a pre-thread row: %+v", got)
	}
	// Reopening (the other daemon, a restart) must not re-mark new rows.
	s.Record(Entry{ChatID: 1, ThreadID: 0, Timestamp: time.Now(), SenderType: "human", SenderName: "mom", Text: "new"})
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if got, _ := s2.RecentThread(1, 0, "me_bot", 0, 0); len(got) != 1 {
		t.Fatalf("after reopen General = %+v, want the one new row", got)
	}
}

// --- TaskStore tests ---

func TestTaskLifecycle(t *testing.T) {
	ts := tempTaskStore(t)

	// Create task.
	id, err := ts.CreateTask(Task{
		ChatID:      100,
		FromAgent:   "pikamini_bot",
		ToAgent:     "umbreon_bot",
		Description: "review this code",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("expected non-empty task ID")
	}

	// Check pending.
	pending, err := ts.PendingTasksFor("umbreon_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending task, got %d", len(pending))
	}
	if pending[0].Description != "review this code" {
		t.Errorf("wrong description: %s", pending[0].Description)
	}

	// Update to working.
	if err := ts.UpdateTaskStatus(id, TaskWorking); err != nil {
		t.Fatal(err)
	}

	// Still shows as pending/working.
	pending, err = ts.PendingTasksFor("umbreon_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Status != TaskWorking {
		t.Errorf("expected 1 working task, got %d", len(pending))
	}

	// Complete.
	if err := ts.CompleteTask(id, "looks good, 2 minor issues"); err != nil {
		t.Fatal(err)
	}

	// No longer pending.
	pending, err = ts.PendingTasksFor("umbreon_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Errorf("expected 0 pending tasks, got %d", len(pending))
	}

	// But shows in recent.
	recent, err := ts.RecentTasks(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].Status != TaskCompleted {
		t.Fatalf("expected 1 completed task in recent, got %d", len(recent))
	}
}

func TestSelfTask(t *testing.T) {
	ts := tempTaskStore(t)

	id, err := ts.CreateTask(Task{
		ChatID:      100,
		FromAgent:   "pikamini_bot",
		ToAgent:     "pikamini_bot",
		Description: "step 1: research X",
		GoalID:      "goal_abc",
	})
	if err != nil {
		t.Fatal(err)
	}

	pending, err := ts.PendingTasksFor("pikamini_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].GoalID != "goal_abc" {
		t.Errorf("expected 1 self-task with goal_id, got %d", len(pending))
	}

	// Self-task shows as self-task in formatting.
	formatted := FormatPendingTasksForAgent(pending)
	if !strings.Contains(formatted, "self-task") {
		t.Error("expected 'self-task' label")
	}

	ts.CompleteTask(id, "done")
}

func TestTaskEvents(t *testing.T) {
	ts := tempTaskStore(t)

	// Create a task — should publish event.
	_, err := ts.CreateTask(Task{
		ChatID:      100,
		FromAgent:   "pikamini_bot",
		ToAgent:     "umbreon_bot",
		Description: "verify this",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Umbreon consumes events.
	events, err := ts.ConsumeEvents("umbreon_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].EventType != "task.created" {
		t.Errorf("expected 1 task.created event, got %d", len(events))
	}

	// Consuming again returns nothing (already consumed).
	events2, err := ts.ConsumeEvents("umbreon_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(events2) != 0 {
		t.Errorf("expected 0 events on second consume, got %d", len(events2))
	}
}

// A task past its TTL is marked, never failed: rows written before the time
// format changed count the same as new ones.
func TestTaskOverdue(t *testing.T) {
	ts := tempTaskStore(t)
	now := time.Now()
	for _, r := range []struct {
		id      string
		updated any
		want    bool
	}{
		{"new-late", taskTime(now.Add(-2 * time.Hour)), true},
		{"new-fresh", taskTime(now.Add(-10 * time.Minute)), false},
		{"go-late", now.Add(-2 * time.Hour).In(time.FixedZone("PST", -8*3600)), true},
		{"go-fresh", now.Add(-10 * time.Minute).In(time.FixedZone("JST", 9*3600)), false},
		{"sql-late", now.Add(-2 * time.Hour).UTC().Format("2006-01-02 15:04:05"), true},
	} {
		if _, err := ts.CreateTask(Task{ID: r.id, FromAgent: "alpha_bot", ToAgent: "beta_bot", Description: "d"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ts.db.Exec(`UPDATE tasks SET created_at = ?, updated_at = ? WHERE id = ?`, r.updated, r.updated, r.id); err != nil {
			t.Fatal(err)
		}
		got, err := ts.GetTask(r.id)
		if err != nil || got.Overdue(now) != r.want {
			t.Errorf("%s: %+v, %v; want overdue %v", r.id, got, err, r.want)
		}
	}
	pending, err := ts.PendingTasksFor("beta_bot")
	if err != nil || len(pending) != 5 {
		t.Fatalf("%d pending, %v; want all 5", len(pending), err)
	}
	if out := FormatPendingTasksForAgent(pending); strings.Count(out, "[overdue]") != 3 {
		t.Errorf("want 3 tasks marked overdue in %q", out)
	}

	late := Task{ToAgent: "beta_bot", Status: TaskWorking, TTLMinutes: 60, UpdatedAt: now.Add(-2 * time.Hour)}
	for name, change := range map[string]func(*Task){
		"open":      func(t *Task) { t.ToAgent = "" },
		"completed": func(t *Task) { t.Status = TaskCompleted },
		"long ttl":  func(t *Task) { t.TTLMinutes = 180 },
	} {
		task := late
		change(&task)
		if task.Overdue(now) {
			t.Errorf("%s task counts as overdue", name)
		}
	}
}

// Every time the store writes has to be one SQLite's own date functions read.
func TestTaskTimesReadableBySQLite(t *testing.T) {
	ts := tempTaskStore(t)
	id, err := ts.PostTask(Task{FromAgent: "alpha_bot", Description: "d"})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() error{
		func() error { return nil },
		func() error { return ts.ClaimTask(id, "beta_bot") },
		func() error { return ts.ReleaseTask(id, "beta_bot", "r") },
		func() error { return ts.ClaimTask(id, "beta_bot") },
		func() error { return ts.CompleteTask(id, "done") },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
		var off float64
		if err := ts.db.QueryRow(`SELECT max(abs(julianday('now') - julianday(created_at)), abs(julianday('now') - julianday(updated_at)),
			abs(julianday('now') - julianday(coalesce(completed_at, 'now')))) * 86400 FROM tasks`).Scan(&off); err != nil || off > 60 {
			t.Fatalf("stored times are unreadable or %v s off: %v", off, err)
		}
	}
	if _, err := ts.ConsumeEvents("alpha_bot"); err != nil {
		t.Fatal(err)
	}
	var bad int
	if err := ts.db.QueryRow(`SELECT count(*) FROM events WHERE consumed_at IS NOT NULL AND datetime(consumed_at) IS NULL`).Scan(&bad); err != nil || bad != 0 {
		t.Errorf("%d unreadable consumed_at, %v", bad, err)
	}
}

func TestConcurrentTaskStoreAccess(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shared-tasks.db")

	ts1, err := OpenTaskStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ts1.CloseTaskStore()

	ts2, err := OpenTaskStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ts2.CloseTaskStore()

	// Agent 1 creates a task.
	id, err := ts1.CreateTask(Task{
		ChatID:      300,
		FromAgent:   "pikamini_bot",
		ToAgent:     "umbreon_bot",
		Description: "check this",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Agent 2 sees the task.
	pending, err := ts2.PendingTasksFor("umbreon_bot")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != id {
		t.Errorf("agent 2 should see task from agent 1")
	}

	// Agent 2 completes it.
	if err := ts2.CompleteTask(id, "verified"); err != nil {
		t.Fatal(err)
	}

	// Agent 1 sees the event.
	events, err := ts1.ConsumeEvents("pikamini_bot")
	if err != nil {
		t.Fatal(err)
	}
	// Should have both task.created (from_agent=pikamini) and task.completed events.
	found := false
	for _, e := range events {
		if e.EventType == "task.completed" {
			found = true
		}
	}
	if !found {
		t.Error("agent 1 should see task.completed event")
	}
}

func TestFormatPendingTasksForAgent(t *testing.T) {
	tasks := []Task{
		{ID: "abc123", FromAgent: "pikamini_bot", ToAgent: "umbreon_bot", Status: TaskPending, Description: "review this"},
	}
	result := FormatPendingTasksForAgent(tasks)
	if !strings.Contains(result, "abc123") {
		t.Error("expected task ID in output")
	}
	if !strings.Contains(result, "review this") {
		t.Error("expected description in output")
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
