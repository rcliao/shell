package rpc

import (
	"net/http"
	"strings"
	"testing"
)

func TestThreadActionOpensAThread(t *testing.T) {
	s, fp := newAreaServer(t)
	code, out := postProject(t, s, map[string]any{"action": "thread", "chat_id": -100200300, "title": "Plan the party"})
	if code != http.StatusOK || out["message_thread_id"] != float64(900000000000000001) || out["mention"] != "<#900000000000000001>" {
		t.Fatalf("thread: %d %v", code, out)
	}
	if len(fp.opened) != 1 || fp.opened[0] != "0|Plan the party|🧵 Plan the party" {
		t.Fatalf("opened = %v", fp.opened)
	}
	// In an area's channel, with a first message of the agent's choosing.
	postProject(t, s, map[string]any{"action": "thread", "chat_id": -100200300, "message_thread_id": 900000000000000050,
		"title": "Budget", "content": "Numbers go here."})
	if fp.opened[1] != "900000000000000050|Budget|Numbers go here." {
		t.Fatalf("opened = %v", fp.opened)
	}
	if code, _ := postProject(t, s, map[string]any{"action": "thread", "chat_id": -100200300}); code != http.StatusBadRequest {
		t.Fatalf("no title: %d", code)
	}
	fp.fail = true
	if code, out := postProject(t, s, map[string]any{"action": "thread", "chat_id": -100200300, "title": "x"}); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "not opened") {
		t.Fatalf("platform failure: %d %v", code, out)
	}
	s.places = nil
	if code, _ := postProject(t, s, map[string]any{"action": "thread", "chat_id": -100200300, "title": "x"}); code != http.StatusServiceUnavailable {
		t.Fatalf("no bot: %d", code)
	}
}

// Promoting a thread: the post links back, the thread points forward and is
// closed. Discord cannot move a thread into a forum.
func TestCreateFromThreadPromotesIt(t *testing.T) {
	s, fp := newAreaServer(t)
	// Ids are taken from the fake, not the JSON reply: a float64 cannot
	// hold a snowflake exactly.
	postProject(t, s, map[string]any{"action": "thread", "chat_id": -100200300, "title": "Party"})
	const thread, wantPost = int64(900000000000000001), int64(900000000000000002)

	code, out := postProject(t, s, map[string]any{"action": "create", "title": "Party", "area": "travel",
		"place": "auto", "content": "What we decided so far.", "from_thread": thread})
	if code != http.StatusOK || out["place_created"] != true {
		t.Fatalf("create: %d %v", code, out)
	}
	p, err := s.store.GetProjectBySlug(out["slug"].(string))
	if err != nil || p == nil || p.MessageThreadID != wantPost || out["thread_closed"] == nil {
		t.Fatalf("project %+v, reply %v", p, out)
	}
	if len(fp.created) != 1 || !strings.Contains(fp.created[0], "What we decided so far.\n\nContinued from <#900000000000000001>.") {
		t.Fatalf("the post should link back: %v", fp.created)
	}
	if said := fp.said[thread]; len(said) != 1 || !strings.Contains(said[0], "<#900000000000000002>") {
		t.Fatalf("the thread should point to the post: %v", fp.said)
	}
	if len(fp.archived) != 1 || fp.archived[0] != thread {
		t.Fatalf("the thread should be closed, and only it: %v", fp.archived)
	}
}

// Without from_thread nothing is closed or posted anywhere else.
func TestCreateWithoutFromThreadTouchesNoThread(t *testing.T) {
	s, fp := newAreaServer(t)
	postProject(t, s, map[string]any{"action": "create", "title": "Party", "area": "travel", "place": "auto", "content": "x"})
	if len(fp.archived) != 0 || len(fp.said) != 0 || strings.Contains(fp.created[0], "Continued from") {
		t.Fatalf("archived=%v said=%v created=%v", fp.archived, fp.said, fp.created)
	}
}

// from_thread ends with something being closed, so it has to be a task
// thread of this chat. Naming a project's post must not archive that project.
func TestFromThreadCannotCloseAProjectPost(t *testing.T) {
	s, fp := newAreaServer(t)
	postProject(t, s, map[string]any{"action": "create", "title": "Trip", "area": "travel", "place": "auto"})
	const tripPost = int64(900000000000000001)

	code, out := postProject(t, s, map[string]any{"action": "create", "title": "Spin-off", "area": "travel",
		"place": "auto", "content": "x", "from_thread": tripPost})
	if code != http.StatusOK || out["place_created"] != true {
		t.Fatalf("the project itself is still made: %d %v", code, out)
	}
	if w, _ := out["thread_warning"].(string); !strings.Contains(w, "ignored") || out["thread_closed"] != nil {
		t.Fatalf("want a warning and nothing closed: %v", out)
	}
	if len(fp.archived) != 0 || len(fp.said) != 0 || strings.Contains(fp.created[1], "Continued from") {
		t.Fatalf("archived=%v said=%v created=%v", fp.archived, fp.said, fp.created)
	}
}
