package project

import (
	"testing"
	"time"
)

func TestClaimEndAskIsOncePerQuietSpell(t *testing.T) {
	root := t.TempDir()
	const thread = int64(900000000000000001)
	now := time.Now()
	lastHuman := now.Add(-30 * 24 * time.Hour)

	// No record: nothing to claim against, so the agent asks as before.
	if !ClaimEndAsk(root, thread, "one", lastHuman, now) {
		t.Fatal("a post with no record is asked about")
	}
	if _, ok := ReadRecord(root, thread); ok {
		t.Fatal("claiming must not create a record")
	}
	if _, _, err := UpdateRecord(root, thread, "one", func(r *Record, _ bool) bool {
		r.Title, r.Status = "Trip", "active"
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if !ClaimEndAsk(root, thread, "one", lastHuman, now) {
		t.Fatal("the first agent to ask claims it")
	}
	if ClaimEndAsk(root, thread, "two", lastHuman, now) {
		t.Fatal("a second agent must not ask too")
	}
	// The review that listed it failed before the agent saw it and is
	// retried: the same agent is told again, the other still is not.
	if !ClaimEndAsk(root, thread, "one", lastHuman, now.Add(10*time.Minute)) {
		t.Fatal("a retry of the same agent's review lost the ask")
	}
	if ClaimEndAsk(root, thread, "two", lastHuman, now.Add(10*time.Minute)) {
		t.Fatal("a second agent must not ask too")
	}
	if ClaimEndAsk(root, thread, "one", lastHuman, now.Add(7*24*time.Hour)) {
		t.Fatal("not asked again a week later with nobody active since")
	}
	// Someone was active after the ask, and the project went quiet again.
	later := now.Add(60 * 24 * time.Hour)
	if !ClaimEndAsk(root, thread, "two", now.Add(24*time.Hour), later) {
		t.Fatal("a new quiet spell is asked about once more")
	}
	rec, _ := ReadRecord(root, thread)
	if rec.EndAskedBy != "two" || rec.Title != "Trip" {
		t.Fatalf("record: %+v", rec)
	}
}

func TestUpdateRecordWritesOnlyChanges(t *testing.T) {
	root := t.TempDir()
	const thread = int64(900000000000000002)
	if _, changed, _ := UpdateRecord(root, thread, "one", func(*Record, bool) bool { return false }); changed {
		t.Fatal("nothing to write")
	}
	if _, ok := ReadRecord(root, thread); ok {
		t.Fatal("a no-op must not create a record")
	}
	rec, changed, err := UpdateRecord(root, thread, "one", func(r *Record, exists bool) bool {
		if exists {
			t.Fatal("exists on first write")
		}
		r.Title = "Trip"
		return true
	})
	if err != nil || !changed || rec.ThreadID != thread || rec.UpdatedBy != "one" || rec.UpdatedAt.IsZero() {
		t.Fatalf("%+v %v %v", rec, changed, err)
	}
	if _, _, err := UpdateRecord("", thread, "one", func(*Record, bool) bool { return true }); err == nil {
		t.Fatal("no shared root")
	}
}
