package rpc

import (
	"net/http"
	"testing"

	"github.com/rcliao/shell/internal/project"
	"github.com/rcliao/shell/internal/store"
)

const recChat, recThread = int64(-100200300), int64(900000000000000001)

// twoAgents: two agents with their own databases, the same area and forum,
// and one shared folder. Agent a opens a project post in the area.
func twoAgents(t *testing.T) (a, b *Server, slug string) {
	t.Helper()
	root := t.TempDir()
	a, fp := newAreaServer(t)
	a.sharedRoot, a.agentName = root, "one"
	b, _ = newProjectTestServer(t)
	b.places, b.sharedRoot, b.agentName = fp, root, "two"
	if code, out := postProject(t, b, map[string]any{"action": "create", "title": "Travel", "slug": "travel",
		"chat_id": recChat, "kind": "area", "place_ref": forumRef}); code != http.StatusOK {
		t.Fatalf("second agent's area: %v", out)
	}
	code, out := postProject(t, a, map[string]any{"action": "create", "title": "Trip", "emoji": "✈️",
		"area": "travel", "stage": "planning", "place": "auto"})
	if code != http.StatusOK || out["message_thread_id"] != float64(recThread) {
		t.Fatalf("create: %d %v", code, out)
	}
	return a, b, out["slug"].(string)
}

func rowOn(t *testing.T, s *Server) *store.Project {
	t.Helper()
	return s.ownRowOn(recChat, recThread)
}

func TestSecondAgentGetsARowWithNoJoin(t *testing.T) {
	a, b, _ := twoAgents(t)
	rec, ok := project.ReadRecord(a.sharedRoot, recThread)
	if !ok || rec.Title != "Trip" || rec.Emoji != "✈️" || rec.Stage != "planning" || rec.Status != "active" || rec.Forum != forumRef || rec.Seeded {
		t.Fatalf("record after create: %+v %v", rec, ok)
	}
	if rowOn(t, b) != nil {
		t.Fatal("the second agent should not have a row yet")
	}
	if slug := b.SyncThread(recChat, recThread); slug == "" {
		t.Fatal("no row was made")
	}
	p := rowOn(t, b)
	if p == nil || p.Title != "Trip" || p.Emoji != "✈️" || p.Stage != "planning" || p.Area != "travel" || p.Status != "active" {
		t.Fatalf("adopted row: %+v", p)
	}
	if p.ScheduleDedupKey != "" {
		t.Fatal("an adopted row must not start a second research schedule")
	}
	// Again: no second row.
	b.SyncThread(recChat, recThread)
	all, _ := b.store.ListProjects(recChat)
	if len(all) != 2 {
		t.Fatalf("rows = %d, want the area and one project", len(all))
	}
	// A thread in another chat, or with no record, makes nothing.
	if b.SyncThread(recChat, recThread+1) != "" || b.SyncThread(42, recThread) != "" {
		t.Fatal("synced a thread that has no record here")
	}
}

func TestStageAndStatusSetByOneAgentReachTheOther(t *testing.T) {
	a, b, slug := twoAgents(t)
	b.SyncThread(recChat, recThread)

	postProject(t, a, map[string]any{"action": "stage", "slug": slug, "stage": "booked"})
	b.SyncThread(recChat, recThread)
	if p := rowOn(t, b); p.Stage != "booked" {
		t.Fatalf("stage did not reach the other agent: %+v", p)
	}
	postProject(t, a, map[string]any{"action": "status", "slug": slug, "status": "paused"})
	b.SyncThread(recChat, recThread)
	if p := rowOn(t, b); p.Status != "paused" {
		t.Fatalf("status did not reach the other agent: %+v", p)
	}

	// A stage change publishes the stage only. The second agent pauses its
	// own row out of band, then sets a stage: the project is not paused
	// for everyone.
	postProject(t, a, map[string]any{"action": "status", "slug": slug, "status": "active"})
	if err := b.store.UpdateProjectStatus(rowOn(t, b).Slug, "paused"); err != nil {
		t.Fatal(err)
	}
	postProject(t, b, map[string]any{"action": "stage", "slug": rowOn(t, b).Slug, "stage": "done"})
	rec, _ := project.ReadRecord(a.sharedRoot, recThread)
	if rec.Stage != "done" || rec.Status != "active" {
		t.Fatalf("record = %+v, want stage done and status still active", rec)
	}
}

func TestRenameRetagCloseAndReopenReachBothRows(t *testing.T) {
	a, b, _ := twoAgents(t)
	b.SyncThread(recChat, recThread)
	both := func(ev ThreadEvent) {
		ev.ChatID, ev.ThreadID, ev.Forum = recChat, recThread, forumRef
		a.ThreadEvent(ev) // each agent hears the same event
		b.ThreadEvent(ev)
	}
	check := func(what string, ok func(p *store.Project) bool) {
		t.Helper()
		for name, s := range map[string]*Server{"first": a, "second": b} {
			if p := rowOn(t, s); p == nil || !ok(p) {
				t.Fatalf("%s: %s agent's row is %+v", what, name, p)
			}
		}
	}
	both(ThreadEvent{Kind: ThreadUpdated, Title: "🏝 Island trip", Tags: []string{"planning"}, TitleChanged: true})
	check("rename", func(p *store.Project) bool {
		return p.Title == "Island trip" && p.Emoji == "🏝" && p.Stage == "planning"
	})

	both(ThreadEvent{Kind: ThreadUpdated, Title: "🏝 Island trip", Tags: []string{"booked"}, TagsChanged: true})
	check("re-tag", func(p *store.Project) bool { return p.Stage == "booked" })

	// An update with no earlier state to compare with claims only the
	// archive state. On an open project it changes nothing: the title and
	// tags it carries are not a decision.
	both(ThreadEvent{Kind: ThreadUpdated, Title: "x", Tags: nil, ArchiveChanged: true})
	check("no-op update", func(p *store.Project) bool {
		return p.Stage == "booked" && p.Title == "Island trip" && p.Status == "active"
	})

	// Discord closing a quiet post is not a decision about the project.
	both(ThreadEvent{Kind: ThreadUpdated, Archived: true, ArchiveChanged: true, AutoArchived: true})
	check("auto-archive", func(p *store.Project) bool { return p.Status == "active" })

	both(ThreadEvent{Kind: ThreadUpdated, Archived: true, ArchiveChanged: true})
	check("close", func(p *store.Project) bool { return p.Status == "archived" })

	both(ThreadEvent{Kind: ThreadUpdated, Archived: false, ArchiveChanged: true})
	check("reopen", func(p *store.Project) bool { return p.Status == "active" })

	both(ThreadEvent{Kind: ThreadDeleted})
	check("delete", func(p *store.Project) bool { return p.Status == "archived" })
}

// An agent archives a project, which closes its post. Any message in the
// post afterwards (the agent's own reply included) reopens the thread on
// Discord. That is not a decision to resume the project.
func TestAProjectAnAgentArchivedIsNotRevivedByAMessageInItsPost(t *testing.T) {
	a, b, slug := twoAgents(t)
	b.SyncThread(recChat, recThread)
	postProject(t, a, map[string]any{"action": "status", "slug": slug, "status": "archived"})
	closed := ThreadEvent{Kind: ThreadUpdated, ChatID: recChat, ThreadID: recThread, Forum: forumRef, Archived: true, ArchiveChanged: true}
	reopened := closed
	reopened.Archived = false
	for _, ev := range []ThreadEvent{closed, reopened} {
		a.ThreadEvent(ev)
		b.ThreadEvent(ev)
	}
	for name, s := range map[string]*Server{"first": a, "second": b} {
		if p := rowOn(t, s); p.Status != "archived" {
			t.Fatalf("%s agent's row came back as %s", name, p.Status)
		}
	}
}

func TestAPostAPersonOpensInAnAreaForumBecomesAProject(t *testing.T) {
	a, b, _ := twoAgents(t)
	const post = recThread + 50
	ev := ThreadEvent{Kind: ThreadCreated, ChatID: recChat, ThreadID: post, Forum: forumRef, Title: "🍜 Food tour", Tags: []string{"idea"}}

	// A post an agent opened is left to that agent: its own create is
	// still running and publishes the record when the row is bound.
	byAgent := ev
	byAgent.ByAgent = true
	a.ThreadEvent(byAgent)
	// A post in a forum that is no area's is not a project.
	elsewhere := ev
	elsewhere.Forum = "discord:900000000000000777"
	a.ThreadEvent(elsewhere)
	if _, ok := project.ReadRecord(a.sharedRoot, post); ok || a.ownRowOn(recChat, post) != nil {
		t.Fatal("a record or row was made for a post that is not a person's project post")
	}

	a.ThreadEvent(ev)
	b.ThreadEvent(ev)
	for name, s := range map[string]*Server{"first": a, "second": b} {
		p := s.ownRowOn(recChat, post)
		if p == nil || p.Title != "Food tour" || p.Emoji != "🍜" || p.Stage != "idea" || p.Area != "travel" {
			t.Fatalf("%s agent: %+v", name, p)
		}
	}
	// A thread event for a thread that is not a project post changes nothing.
	a.ThreadEvent(ThreadEvent{Kind: ThreadDeleted, ChatID: recChat, ThreadID: recThread + 99, Forum: forumRef})
	if _, ok := project.ReadRecord(a.sharedRoot, recThread+99); ok {
		t.Fatal("a record was made by a delete")
	}
}

// Posts from before records: the first agent to start seeds the record from
// its row. That status is one agent's view and must not undo another
// agent's archive.
func TestSeededRecordDoesNotReviveAnArchivedRow(t *testing.T) {
	root := t.TempDir()
	a, fp := newAreaServer(t)
	a.agentName = "one"
	_, out := postProject(t, a, map[string]any{"action": "create", "title": "Trip", "area": "travel", "place": "auto"})
	b, _ := newProjectTestServer(t)
	b.places, b.agentName = fp, "two"
	postProject(t, b, map[string]any{"action": "create", "title": "Travel", "slug": "travel", "chat_id": recChat, "kind": "area", "place_ref": forumRef})
	_, joined := postProject(t, b, map[string]any{"action": "join", "chat_id": recChat, "message_thread_id": recThread})
	if joined["joined"] != true {
		t.Fatalf("join: %v", joined)
	}
	postProject(t, b, map[string]any{"action": "status", "slug": joined["slug"], "status": "archived"})

	// Records arrive: both daemons restart with the shared folder.
	a.sharedRoot, b.sharedRoot = root, root
	a.SeedRecords()
	b.SeedRecords()
	rec, ok := project.ReadRecord(root, recThread)
	if !ok || !rec.Seeded || rec.Status != "active" {
		t.Fatalf("seeded record: %+v %v", rec, ok)
	}
	b.SyncThread(recChat, recThread)
	if p := rowOn(t, b); p.Status != "archived" {
		t.Fatalf("a seeded record revived an archived row: %+v", p)
	}
	// The first agent's row had no emoji or stage; the record took them
	// from the post, and nothing the second agent's row had was blanked.
	if rec.Title != "Trip" || rec.Emoji != "🎮" || rec.Stage != "planning" {
		t.Fatalf("a seeded record should read title and stage from the post: %+v", rec)
	}
	if p := rowOn(t, b); p.Emoji != "🎮" || p.Stage != "planning" {
		t.Fatalf("seeding blanked the second agent's row: %+v", p)
	}
	a.SyncThread(recChat, recThread)
	if p := rowOn(t, a); p.Emoji != "🎮" || p.Stage != "planning" {
		t.Fatalf("the first agent's row should catch up with the post: %+v", p)
	}
	// Once someone sets a status on purpose, it does apply.
	postProject(t, a, map[string]any{"action": "status", "slug": out["slug"], "status": "paused"})
	b.SyncThread(recChat, recThread)
	if p := rowOn(t, b); p.Status != "paused" {
		t.Fatalf("an explicit status did not apply: %+v", p)
	}
}

func TestNoSharedFolderMeansNoRecords(t *testing.T) {
	s, _ := newAreaServer(t)
	_, out := postProject(t, s, map[string]any{"action": "create", "title": "Trip", "area": "travel", "place": "auto"})
	if out["created"] != true {
		t.Fatalf("create: %v", out)
	}
	s.SeedRecords()
	s.ThreadEvent(ThreadEvent{Kind: ThreadDeleted, ChatID: recChat, ThreadID: recThread, Forum: forumRef})
	if s.SyncThread(recChat, recThread) != "" || rowOn(t, s).Status != "active" {
		t.Fatal("records acted without a shared folder")
	}
}

// A post with no tag and no emoji in its name seeds empty fields. Those mean
// "the post does not say": a row that has a stage or emoji keeps it.
func TestSeededEmptyFieldsDoNotBlankARow(t *testing.T) {
	_, b, _ := twoAgents(t)
	b.SyncThread(recChat, recThread)
	row := rowOn(t, b)
	if _, _, err := project.UpdateRecord(b.sharedRoot, recThread, "test", func(r *project.Record, _ bool) bool {
		r.Seeded, r.Emoji, r.Stage = true, "", ""
		return true
	}); err != nil {
		t.Fatal(err)
	}
	b.SyncThread(recChat, recThread)
	if p := rowOn(t, b); p.Emoji != row.Emoji || p.Stage != row.Stage || p.Stage == "" {
		t.Fatalf("row blanked: %+v", p)
	}
}

// With no way to read the post, nothing is seeded: a record from a stale
// row would be worse than none.
func TestSeedNeedsThePost(t *testing.T) {
	s, fp := newAreaServer(t)
	postProject(t, s, map[string]any{"action": "create", "title": "Trip", "area": "travel", "place": "auto"})
	s.sharedRoot, s.agentName = t.TempDir(), "one"
	delete(fp.titles, recThread)
	s.SeedRecords()
	if _, ok := project.ReadRecord(s.sharedRoot, recThread); ok {
		t.Fatal("seeded without reading the post")
	}
}
