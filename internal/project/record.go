package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// The shared project record (docs/DESIGN-PROJECT-AREAS.md, part 5).
//
// Each agent keeps its own project rows in its own database, so before this
// a stage or status one agent set never reached the other, and an agent only
// had a row for a post if it remembered to run `project join`. The record is
// the one copy of the fields every agent must agree on, keyed by the post.
// Each agent's row is refreshed from it; fields that are an agent's own
// (lane, research schedule, export) stay in the row.
//
// Records live in <shared root>/project-records/<thread>.json, not inside
// the post's doc folder: LinkShared reads the existence of that folder as
// "a doc is already here", and a record must be writable before any agent
// has linked a doc.

// Record is what every agent agrees on about one post.
type Record struct {
	ThreadID int64  `json:"thread_id"`
	ChatID   int64  `json:"chat_id"`
	Forum    string `json:"forum"` // the area's place ref ("discord:<forum id>"); area slugs are per agent
	Title    string `json:"title"`
	Emoji    string `json:"emoji,omitempty"`
	Stage    string `json:"stage,omitempty"`
	Status   string `json:"status"` // active | paused | archived

	// Seeded marks a record made at rollout for a post that predates
	// records: title and stage read from the post, status from the row of
	// whichever agent started first. That status is one agent's view and is
	// not pushed onto other agents' rows until someone sets one on purpose,
	// and an empty seeded field never blanks what a row already has.
	Seeded bool `json:"seeded,omitempty"`
	// ClosedInDiscord: the project is archived because a person closed its
	// post. Only then does the post reopening make it active again. A
	// project an agent archived stays archived when someone writes in its
	// post, which reopens the thread without anyone deciding anything.
	ClosedInDiscord bool `json:"closed_in_discord,omitempty"`

	// EndAskedAt is when an agent was last told to ask, in the post,
	// whether the project is finished (ClaimEndAsk).
	EndAskedAt time.Time `json:"end_asked_at,omitempty"`
	EndAskedBy string    `json:"end_asked_by,omitempty"`

	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

func recordsDir(root string) string { return filepath.Join(root, "project-records") }

func recordPath(root string, threadID int64) string {
	return filepath.Join(recordsDir(root), strconv.FormatInt(threadID, 10)+".json")
}

// ReadRecord returns the record for a post. ok is false when there is none.
func ReadRecord(root string, threadID int64) (rec Record, ok bool) {
	if root == "" || threadID == 0 {
		return rec, false
	}
	data, err := os.ReadFile(recordPath(root, threadID))
	if err != nil {
		return rec, false
	}
	if json.Unmarshal(data, &rec) != nil || rec.ThreadID != threadID {
		return Record{}, false
	}
	return rec, true
}

// UpdateRecord changes a post's record under a lock shared by every agent.
//
// change gets the current record (the zero Record, with exists false, when
// there is none) and reports whether it changed anything. Nothing is written
// when it did not, so agents that hear the same event do not rewrite each
// other's identical result.
func UpdateRecord(root string, threadID int64, by string, change func(rec *Record, exists bool) bool) (Record, bool, error) {
	if root == "" || threadID == 0 {
		return Record{}, false, os.ErrInvalid
	}
	dir := recordsDir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Record{}, false, err
	}
	unlock, err := lockPath(filepath.Join(dir, ".lock"))
	if err != nil {
		return Record{}, false, err
	}
	defer unlock()

	rec, exists := ReadRecord(root, threadID)
	if !change(&rec, exists) {
		return rec, false, nil
	}
	rec.ThreadID = threadID
	rec.UpdatedAt = time.Now().UTC()
	rec.UpdatedBy = by
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return rec, false, err
	}
	path := recordPath(root, threadID)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return rec, false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

// endAskRetry is how long the agent that claimed an ask may be told again.
const endAskRetry = 24 * time.Hour

// ClaimEndAsk decides whether agent should ask, in a quiet project's post,
// if the project is finished. The question is asked once, by one agent: the
// first to claim it, and not again until a person has been active in the
// project since (lastHuman). A post with no record cannot be claimed, so it
// is asked about as it was before records.
func ClaimEndAsk(root string, threadID int64, agent string, lastHuman, now time.Time) bool {
	claimed := true
	_, _, err := UpdateRecord(root, threadID, agent, func(r *Record, exists bool) bool {
		if !exists {
			return false
		}
		if r.EndAskedAt.After(lastHuman) {
			// Already claimed for this quiet spell. The agent that holds
			// the claim keeps it for a day: the review that listed the
			// project can fail before the agent sees it (a busy session)
			// and is then retried, and the retry must list it again.
			claimed = r.EndAskedBy == agent && now.Sub(r.EndAskedAt) < endAskRetry
			return false
		}
		r.EndAskedAt, r.EndAskedBy = now.UTC(), agent
		return true
	})
	if err != nil {
		return true
	}
	return claimed
}
