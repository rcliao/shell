package bridge

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
	"github.com/rcliao/shell/internal/transcript"
)

func TestHeartbeatAgenda(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := &Bridge{store: st}
	ctx := context.Background()

	if a := b.HeartbeatAgenda(ctx); !a.Empty() || a.Render() != "" {
		t.Fatalf("quiet agent: agenda = %+v", a)
	}

	// New conversation since the last beat.
	st.SaveSession(42, 0, "c")
	sess, _ := st.GetSession(42, 0)
	st.LogMessage(sess.ID, "user", "can you remind me about the dentist tomorrow?")
	st.LogMessage(sess.ID, "user", "[Heartbeat] synthetic") // never counts
	a := b.HeartbeatAgenda(ctx)
	if len(a.Items) != 1 || a.Items[0].Kind != "conversation" || !strings.Contains(a.Items[0].Text, "chat 42: 1 new message") {
		t.Fatalf("conversation item = %+v", a.Items)
	}
	if !strings.Contains(a.Render(), "reply [noop]") {
		t.Error("the agenda must tell the agent it may do nothing")
	}
	// Not committed (the turn failed): the next beat sees it again.
	if again := b.HeartbeatAgenda(ctx); len(again.Items) != 1 {
		t.Fatalf("an uncommitted agenda must be offered again, got %+v", again.Items)
	}
	b.CommitAgenda(a)
	if a := b.HeartbeatAgenda(ctx); !a.Empty() {
		t.Fatalf("after commit, nothing new since the last beat, got %+v", a.Items)
	}
	// A restart (fresh bridge, same store) keeps the watermark.
	if a := (&Bridge{store: st}).HeartbeatAgenda(ctx); !a.Empty() {
		t.Fatalf("the watermark must survive a restart, got %+v", a.Items)
	}

	// An auto-paused schedule, a tool failing repeatedly, a new event.
	id, _, _ := st.UpsertScheduleByKey(&store.Schedule{ChatID: 0, Label: "self-check", Message: "m", Schedule: "0 9 * * *",
		Type: "cron", Mode: "prompt", NextRunAt: time.Now().Add(time.Hour), Enabled: true, DedupKey: "t1"})
	st.PauseSchedule(id, "missing_chat_id")
	var calls []process.ToolCall
	for i := 0; i < 3; i++ {
		calls = append(calls, process.ToolCall{Name: "Bash", Input: map[string]any{"command": "x"}, Failed: true})
	}
	st.LogToolUses(42, sess.ID, "interactive", toolUseRows(calls))
	evID, _, _ := st.AddEvent(store.Event{Source: "gmail", Kind: "email.received", DedupID: "m1", Summary: "Flight confirmation"})

	a = b.HeartbeatAgenda(ctx)
	kinds := map[string]string{}
	for _, it := range a.Items {
		kinds[it.Kind] = it.Text
	}
	if !strings.Contains(kinds["schedule"], "missing_chat_id") || !strings.Contains(kinds["schedule"], "self-check") {
		t.Errorf("schedule item = %q", kinds["schedule"])
	}
	if !strings.Contains(kinds["tool"], "Bash failed 3 times") {
		t.Errorf("tool item = %q", kinds["tool"])
	}
	if !strings.Contains(kinds["event"], "Flight confirmation") || !strings.Contains(kinds["event"], "shell_event") {
		t.Errorf("event item = %q", kinds["event"])
	}
	b.CommitAgenda(a)
	evs, _ := st.ListEvents(nil, 0)
	if len(evs) != 1 || evs[0].ID != evID || evs[0].Status != store.EventSeen {
		t.Errorf("a committed event is marked seen: %+v", evs)
	}
	shownAgain := false
	for _, it := range b.HeartbeatAgenda(ctx).Items {
		if it.Kind == "event" && strings.Contains(it.Text, "shown before, still open") {
			shownAgain = true
		}
	}
	if !shownAgain {
		t.Error("an event not yet marked done/ignored stays on the agenda")
	}
	// The agent closes the event during the beat; the commit after the turn
	// must not reopen it (live bug: done was overwritten with seen).
	shown := b.HeartbeatAgenda(ctx)
	st.MarkEvent(evID, store.EventDone, "handled")
	b.CommitAgenda(shown)
	if evs, _ := st.ListEvents(nil, 0); evs[0].Status != store.EventDone {
		t.Fatalf("commit overwrote the agent's decision: %s", evs[0].Status)
	}
	for _, it := range b.HeartbeatAgenda(ctx).Items {
		if it.Kind == "event" {
			t.Error("a done event leaves the agenda")
		}
	}
}

// A dated open question close at hand reaches the agenda once, is repeated
// only after agendaDueRepeat, and only the doc's owner gets a shared one.
func TestAgendaDeadlines(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ws := t.TempDir()
	soon := time.Now().Add(3 * 24 * time.Hour).Format("2006-01-02")
	far := time.Now().Add(40 * 24 * time.Hour).Format("2006-01-02")
	doc := "# Trip\n\n## 待決定\n\n1. Can the trip run into April? (by " + soon + ")\n2. Budget (by " + far + ")\n3. ~~Hotel (by " + soon + ")~~\n"
	os.MkdirAll(filepath.Join(ws, "projects", "trip"), 0o755)
	os.WriteFile(filepath.Join(ws, "projects", "trip", "doc.md"), []byte(doc), 0o644)
	st.CreateProject(store.Project{Slug: "trip", Title: "Trip", ChatID: -100200300, MessageThreadID: 900000000000000011, DocPath: "projects/trip/doc.md"})
	b := &Bridge{store: st, workspaceDir: ws, agentName: "me"}

	a := b.HeartbeatAgenda(context.Background())
	var got []string
	for _, it := range a.Items {
		if it.Kind == "deadline" {
			got = append(got, it.Text)
		}
	}
	if len(got) != 1 || !strings.Contains(got[0], "run into April") || !strings.Contains(got[0], "<#900000000000000011>") {
		t.Fatalf("deadline items = %v", got)
	}
	b.CommitAgenda(a)
	for _, it := range b.HeartbeatAgenda(context.Background()).Items {
		if it.Kind == "deadline" {
			t.Fatal("repeated within agendaDueRepeat")
		}
	}
	// Another agent owns the shared doc: no deadline items here.
	os.WriteFile(filepath.Join(ws, "projects", "trip", "owner"), []byte("other\nresearch\n"), 0o644)
	st2, _ := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	defer st2.Close()
	st2.CreateProject(store.Project{Slug: "trip", Title: "Trip", ChatID: -100200300, DocPath: "projects/trip/doc.md"})
	b2 := &Bridge{store: st2, workspaceDir: ws, agentName: "me"}
	for _, it := range b2.HeartbeatAgenda(context.Background()).Items {
		if it.Kind == "deadline" {
			t.Fatal("non-owner got a shared doc's deadline")
		}
	}
}

// Due today reads "today", not "overdue"; yesterday is 1 day overdue.
func TestAgendaDeadlineDays(t *testing.T) {
	st, _ := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	defer st.Close()
	ws := t.TempDir()
	today := time.Now().Format("2006-01-02")
	yesterday := time.Now().Add(-24 * time.Hour).Format("2006-01-02")
	doc := "## 待決定\n\n1. A (by " + today + ")\n2. B (by " + yesterday + ")\n"
	os.MkdirAll(filepath.Join(ws, "projects", "p"), 0o755)
	os.WriteFile(filepath.Join(ws, "projects", "p", "doc.md"), []byte(doc), 0o644)
	st.CreateProject(store.Project{Slug: "p", Title: "P", ChatID: 42, DocPath: "projects/p/doc.md"})
	b := &Bridge{store: st, workspaceDir: ws}
	var texts []string
	for _, it := range b.HeartbeatAgenda(context.Background()).Items {
		if it.Kind == "deadline" {
			texts = append(texts, it.Text)
		}
	}
	all := strings.Join(texts, " | ")
	if !strings.Contains(all, "(today)") || !strings.Contains(all, "(1 days overdue)") {
		t.Fatalf("items = %v", texts)
	}
}

// An open 待決定 nudges only when nobody has written in the project's thread
// for agendaProjectStale, at most every agendaDueRepeat, and only from the
// doc's owner. Live bug: only the Notion poll stamped human activity, so every
// project with an open decision was flagged on every beat.
func TestAgendaIdleProjectNudge(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ws := t.TempDir()
	doc := "# Garden\n\n## 待決定\n\n1. Which bed gets the tomatoes?\n"
	os.MkdirAll(filepath.Join(ws, "projects", "garden"), 0o755)
	os.WriteFile(filepath.Join(ws, "projects", "garden", "doc.md"), []byte(doc), 0o644)
	const chat, thread = int64(-100200300), int64(77)
	st.CreateProject(store.Project{Slug: "garden", Title: "Garden", ChatID: chat, MessageThreadID: thread, DocPath: "projects/garden/doc.md"})
	b := &Bridge{store: st, workspaceDir: ws, agentName: "me"}
	projectItems := func(a Agenda) []string {
		var got []string
		for _, it := range a.Items {
			if it.Kind == "project" {
				got = append(got, it.Text)
			}
		}
		return got
	}

	// Someone wrote in the project's thread just now: no nudge.
	st.SaveSession(chat, thread, "c")
	sess, _ := st.GetSession(chat, thread)
	st.LogMessage(sess.ID, "user", "let's plant next weekend")
	if got := projectItems(b.HeartbeatAgenda(context.Background())); len(got) != 0 {
		t.Fatalf("recent message in the project thread, still nudged: %v", got)
	}

	// A message elsewhere in the chat does not count for this thread.
	st2, _ := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	defer st2.Close()
	st2.CreateProject(store.Project{Slug: "garden", Title: "Garden", ChatID: chat, MessageThreadID: thread, DocPath: "projects/garden/doc.md"})
	st2.SaveSession(chat, 0, "c")
	other, _ := st2.GetSession(chat, 0)
	st2.LogMessage(other.ID, "user", "unrelated chatter")
	b2 := &Bridge{store: st2, workspaceDir: ws, agentName: "me"}
	a := b2.HeartbeatAgenda(context.Background())
	got := projectItems(a)
	if len(got) != 1 || !strings.Contains(got[0], "Which bed") {
		t.Fatalf("idle project thread: items = %v", got)
	}
	// Shown once, then not again within agendaDueRepeat.
	b2.CommitAgenda(a)
	if got := projectItems(b2.HeartbeatAgenda(context.Background())); len(got) != 0 {
		t.Fatalf("nudged again within agendaDueRepeat: %v", got)
	}

	// A project on the main thread (0) does not borrow a topic's activity.
	st4, _ := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	defer st4.Close()
	st4.CreateProject(store.Project{Slug: "garden", Title: "Garden", ChatID: chat, DocPath: "projects/garden/doc.md"})
	st4.SaveSession(chat, thread, "c")
	topic, _ := st4.GetSession(chat, thread)
	st4.LogMessage(topic.ID, "user", "chatter in another topic")
	if got := projectItems((&Bridge{store: st4, workspaceDir: ws, agentName: "me"}).HeartbeatAgenda(context.Background())); len(got) != 1 {
		t.Fatalf("main-thread project borrowed a topic's activity: %v", got)
	}

	// Another agent owns the shared doc: no nudge here.
	os.WriteFile(filepath.Join(ws, "projects", "garden", "owner"), []byte("other\n"), 0o644)
	st3, _ := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	defer st3.Close()
	st3.CreateProject(store.Project{Slug: "garden", Title: "Garden", ChatID: chat, MessageThreadID: thread, DocPath: "projects/garden/doc.md"})
	if got := projectItems((&Bridge{store: st3, workspaceDir: ws, agentName: "me"}).HeartbeatAgenda(context.Background())); len(got) != 0 {
		t.Fatalf("non-owner nudged a shared doc: %v", got)
	}
}

func TestAgendaOpenTasks(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ts.CloseTaskStore()
	b := &Bridge{store: st, taskStore: ts, agentBotUsername: "beta_bot"}
	id, err := ts.PostTask(transcript.Task{FromAgent: "alpha_bot", Description: "check the backups"})
	if err != nil {
		t.Fatal(err)
	}
	if r := b.HeartbeatAgenda(context.Background()).Render(); !strings.Contains(r, "1 open task(s) on the board") || !strings.Contains(r, "check the backups") {
		t.Errorf("agenda %q does not show the open task", r)
	}
	// Shown once, then once a day; a task posted since, or put back, is news.
	next := func(want bool, when string) {
		t.Helper()
		a := b.HeartbeatAgenda(context.Background())
		if a.Empty() == want {
			t.Errorf("%s: agenda %+v, want an item: %v", when, a.Items, want)
		}
		b.CommitAgenda(a)
	}
	next(true, "not committed yet")
	next(false, "shown just now")
	st.SetKV("agenda_board:"+id, time.Now().Add(-25*time.Hour).UTC().Format(time.RFC3339))
	next(true, "shown a day ago")
	id2, err := ts.PostTask(transcript.Task{FromAgent: "alpha_bot", Description: "second"})
	if err != nil {
		t.Fatal(err)
	}
	if r := b.HeartbeatAgenda(context.Background()).Render(); !strings.Contains(r, "2 open task(s)") || !strings.Contains(r, "the oldest: second") {
		t.Errorf("agenda %q does not name the new task", r)
	}
	next(true, "a new task")
	st.SetKV("agenda_board:"+id, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	if err := ts.ClaimTask(id, "alpha_bot"); err != nil {
		t.Fatal(err)
	}
	if err := ts.ReleaseTask(id, "alpha_bot", "stuck"); err != nil {
		t.Fatal(err)
	}
	next(true, "put back on the board")
	if err := ts.FailTask(id2, "not needed"); err != nil {
		t.Fatal(err)
	}
	if err := ts.ClaimTask(id, "alpha_bot"); err != nil {
		t.Fatal(err)
	}
	if a := b.HeartbeatAgenda(context.Background()); !a.Empty() {
		t.Errorf("a task another agent claimed is on the agenda: %+v", a.Items)
	}
}

func TestAgendaOverdueTask(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path := filepath.Join(t.TempDir(), "tasks.db")
	ts, err := transcript.OpenTaskStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ts.CloseTaskStore()
	b := &Bridge{store: st, taskStore: ts, agentBotUsername: "beta_bot"}
	for _, id := range []string{"late", "fresh"} {
		if _, err := ts.CreateTask(transcript.Task{ID: id, FromAgent: "alpha_bot", ToAgent: "beta_bot", Description: id}); err != nil {
			t.Fatal(err)
		}
	}
	if r := b.HeartbeatAgenda(context.Background()).Render(); !strings.Contains(r, "2 delegated task(s) pending for you") || strings.Contains(r, "overdue") {
		t.Errorf("agenda %q, want 2 pending and none overdue", r)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE tasks SET updated_at = datetime('now', '-2 hours') WHERE id = 'late'`); err != nil {
		t.Fatal(err)
	}
	if r := b.HeartbeatAgenda(context.Background()).Render(); !strings.Contains(r, "2 delegated task(s) pending for you, 1 overdue") {
		t.Errorf("agenda %q does not say one is overdue", r)
	}
}
