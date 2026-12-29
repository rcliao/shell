package transcript

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBoardClaimHasOneWinner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	agents := []string{"alpha_bot", "beta_bot"}
	var stores []*TaskStore
	for range agents {
		s, err := OpenTaskStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.CloseTaskStore()
		stores = append(stores, s)
	}
	for round := 0; round < 20; round++ {
		id, err := stores[0].PostTask(Task{FromAgent: "alpha_bot", Description: "one job"})
		if err != nil {
			t.Fatal(err)
		}
		errs := make([]error, len(agents))
		var wg sync.WaitGroup
		for i := range agents {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = stores[i].ClaimTask(id, agents[i])
			}()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("round %d: errors %v, want exactly one winner", round, errs)
		}
		win, lose := 0, 1
		if errs[0] != nil {
			win, lose = 1, 0
		}
		var taken *TakenError
		if !errors.As(errs[lose], &taken) || taken.Holder != agents[win] {
			t.Fatalf("round %d: loser got %v, want taken by %s", round, errs[lose], agents[win])
		}
		got, err := stores[0].GetTask(id)
		if err != nil || got.ToAgent != agents[win] || got.Status != TaskWorking {
			t.Fatalf("round %d: stored %+v, %v; want working, held by %s", round, got, err, agents[win])
		}
	}
}

func TestBoardReleaseAndResult(t *testing.T) {
	ts := tempTaskStore(t)
	id, err := ts.PostTask(Task{FromAgent: "alpha_bot", ToAgent: "ignored", Description: "look into it", Context: "start here"})
	if err != nil {
		t.Fatal(err)
	}
	// Posting wakes nobody and waits on nobody.
	for _, a := range []string{"alpha_bot", "beta_bot"} {
		if ev, _ := ts.ConsumeEvents(a); len(ev) != 0 {
			t.Errorf("%s got %d events for an open task, want none", a, len(ev))
		}
		if p, _ := ts.PendingTasksFor(a); len(p) != 0 {
			t.Errorf("%s has %d pending tasks, want none", a, len(p))
		}
	}
	open, held, err := ts.Board()
	if err != nil || len(open) != 1 || len(held) != 0 {
		t.Fatalf("board: %d open, %d held, %v; want 1 and 0", len(open), len(held), err)
	}

	if err := ts.CompleteTask(id, "done"); err == nil {
		t.Error("completed a task nobody claimed")
	}
	if err := ts.ReleaseTask(id, "beta_bot", "why"); err == nil {
		t.Error("released a task nobody holds")
	}
	if err := ts.ClaimTask(id, "beta_bot"); err != nil {
		t.Fatal(err)
	}
	if err := ts.ClaimTask(id, "Beta_bot"); err != nil {
		t.Errorf("claiming again as the holder: %v, want no error", err)
	}
	if p, _ := ts.PendingTasksFor("beta_bot"); len(p) != 1 {
		t.Errorf("holder has %d pending tasks, want 1", len(p))
	}
	if open, held, _ := ts.Board(); len(open) != 0 || len(held) != 1 {
		t.Errorf("board after claim: %d open, %d held; want 0 and 1", len(open), len(held))
	}

	var taken *TakenError
	if err := ts.ReleaseTask(id, "alpha_bot", "mine now"); !errors.As(err, &taken) || taken.Holder != "beta_bot" {
		t.Errorf("release by another agent: %v, want taken by beta_bot", err)
	}
	if err := ts.ReleaseTask(id, "beta_bot", " "); err == nil {
		t.Error("released without a reason")
	}
	if err := ts.ReleaseTask(id, "beta_bot", "needs a login I lack"); err != nil {
		t.Fatal(err)
	}
	got, _ := ts.GetTask(id)
	if got.ToAgent != "" || got.Status != TaskPending || got.FromAgent != "alpha_bot" {
		t.Errorf("after release: %+v, want open and still from alpha_bot", got)
	}
	if !strings.HasPrefix(got.Context, "start here") || !strings.Contains(got.Context, "beta_bot: needs a login I lack") {
		t.Errorf("context %q lost the original or the reason", got.Context)
	}

	if err := ts.ClaimTask(id, "gamma_bot"); err != nil {
		t.Fatal(err)
	}
	if err := ts.CompleteTask(id, "answer"); err != nil {
		t.Fatal(err)
	}
	ev, _ := ts.ConsumeEvents("alpha_bot")
	if len(ev) != 1 || ev[0].EventType != "task.completed" || !strings.Contains(ev[0].Payload, "answer") {
		t.Errorf("poster got %+v, want the result", ev)
	}
	if err := ts.ClaimTask(id, "beta_bot"); err == nil {
		t.Error("claimed a finished task")
	}
	if err := ts.ClaimTask("nope", "beta_bot"); err == nil {
		t.Error("claimed a task that does not exist")
	}
}

// A task given to one agent can be passed back to the board, and an open one
// can be withdrawn without a claim.
func TestBoardPassBackAndWithdraw(t *testing.T) {
	ts := tempTaskStore(t)
	id, err := ts.CreateTask(Task{FromAgent: "alpha_bot", ToAgent: "beta_bot", Description: "yours"})
	if err != nil {
		t.Fatal(err)
	}
	if open, held, _ := ts.Board(); len(open) != 0 || len(held) != 1 || held[0].Status != TaskPending {
		t.Errorf("board: open %+v, held %+v; want the task waiting for beta_bot", open, held)
	}
	if err := ts.ClaimTask(id, "alpha_bot"); err == nil {
		t.Error("claimed a task assigned to another agent")
	}
	if err := ts.ReleaseTask(id, "beta_bot", "busy"); err != nil {
		t.Fatal(err)
	}
	if open, _, _ := ts.Board(); len(open) != 1 {
		t.Fatalf("%d open tasks after pass back, want 1", len(open))
	}
	if err := ts.FailTask(id, "no longer needed"); err != nil {
		t.Fatal(err)
	}
	if open, held, _ := ts.Board(); len(open)+len(held) != 0 {
		t.Errorf("withdrawn task still on the board")
	}
	if s := FormatTaskActivity([]Task{{ID: "x", FromAgent: "alpha_bot", Status: TaskPending}}, "beta_bot"); !strings.Contains(s, "alpha_bot → board") {
		t.Errorf("open task rendered as %q", s)
	}
	if _, err := ts.CreateTask(Task{FromAgent: "alpha_bot", Description: "no recipient"}); err == nil {
		t.Error("CreateTask without a recipient put a task on the board")
	}
}

// The task that changed last comes last, whatever text format its time is in.
func TestRecentTasksByLastChange(t *testing.T) {
	ts := tempTaskStore(t)
	now := time.Now()
	for _, r := range []struct {
		id      string
		updated any
	}{
		{"finished-now", now},
		{"sql-format", now.Add(-time.Hour).UTC().Format("2006-01-02 15:04:05")},
		{"oldest", now.Add(-2 * time.Hour).In(time.FixedZone("JST", 9*3600))},
	} {
		if _, err := ts.CreateTask(Task{ID: r.id, FromAgent: "alpha_bot", ToAgent: "beta_bot"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ts.db.Exec(`UPDATE tasks SET updated_at = ? WHERE id = ?`, r.updated, r.id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ts.RecentTasks(2)
	if err != nil || len(got) != 2 || got[0].ID != "sql-format" || got[1].ID != "finished-now" {
		t.Errorf("got %+v, %v; want sql-format, finished-now", got, err)
	}
}

func TestPendingTasksCutWholeCharacters(t *testing.T) {
	out := FormatPendingTasksForAgent([]Task{{ID: "t1", FromAgent: "a", ToAgent: "b", Description: "x" + strings.Repeat("字", 250)}})
	if !strings.Contains(out, ": x"+strings.Repeat("字", 199)+"...") {
		t.Errorf("description is not cut to 200 whole characters: %q", out)
	}
}
