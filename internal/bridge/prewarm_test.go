package bridge

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
)

const prewarmChat = -100200300

// prewarmBridge returns a bridge with one session that is flagged to rotate.
func prewarmBridge(t *testing.T) (*Bridge, *process.Fake, *store.Store, string, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	f := process.NewFake(process.ScriptedTurn{
		Events: []process.StreamEvent{process.TextDelta{Text: "ok"}},
	})
	b := New(f, st, nil, nil, false, "", nil, nil, nil, nil)
	if err := st.SaveSession(prewarmChat, 0, "old-uuid"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetRotatePending(prewarmChat, 0, "manual"); err != nil {
		t.Fatal(err)
	}
	sess, err := st.GetSession(prewarmChat, 0)
	if err != nil {
		t.Fatal(err)
	}
	return b, f, st, path, sess.ID
}

func logTurn(t *testing.T, st *store.Store, sessionID int64, source string) {
	t.Helper()
	if err := st.LogUsage(prewarmChat, sessionID, 1, 1, 0, 0, 0, 1, source, "m", 0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
}

func generation(t *testing.T, st *store.Store) int64 {
	t.Helper()
	sess, err := st.GetSession(prewarmChat, 0)
	if err != nil {
		t.Fatal(err)
	}
	return sess.Generation
}

func TestPrewarmWarmsOnlyAfterARecentRealTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		age    string // how far back to move the usage row
		warmed bool
	}{
		{name: "never used"},
		{name: "recent interactive turn", source: "interactive", warmed: true},
		{name: "recent scheduler turn", source: "scheduler", warmed: true},
		{name: "old interactive turn", source: "interactive", age: "-2 hours"},
		{name: "recent warm-up only", source: "prewarm"},
		{name: "recent heartbeat only", source: "heartbeat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, f, st, path, sessID := prewarmBridge(t)
			// A stored warm-up prompt looks like a user message.
			if err := st.LogMessage(sessID, "user", prewarmPrompt); err != nil {
				t.Fatal(err)
			}
			if tc.source != "" {
				logTurn(t, st, sessID, tc.source)
			}
			if tc.age != "" {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`UPDATE usage SET created_at = datetime('now', ?)`, tc.age); err != nil {
					t.Fatal(err)
				}
			}
			before := generation(t, st)

			b.PrewarmDueSessions(context.Background(), 0)

			if got := generation(t, st); got != before+1 {
				t.Errorf("generation = %d, want %d", got, before+1)
			}
			if _, warmed := f.LastRequest(); warmed != tc.warmed {
				t.Errorf("warm-up sent = %v, want %v", warmed, tc.warmed)
			}
		})
	}
}

func TestUnwarmedSessionStaysPutAndAnswersTheNextMessage(t *testing.T) {
	b, f, st, _, _ := prewarmBridge(t)
	b.PrewarmDueSessions(context.Background(), 0)
	rotated := generation(t, st)
	b.PrewarmDueSessions(context.Background(), 0)
	if got := generation(t, st); got != rotated {
		t.Errorf("rotated again: generation %d, want %d", got, rotated)
	}

	resp, err := b.HandleMessageStreaming(context.Background(), prewarmChat, 0,
		"did the parcel arrive?", "someone", nil, nil, nil)
	if err != nil {
		t.Fatalf("HandleMessageStreaming: %v", err)
	}
	if resp.Text != "ok" {
		t.Errorf("reply = %q", resp.Text)
	}
	req, ok := f.LastRequest()
	if !ok {
		t.Fatal("bridge never called the agent")
	}
	if req.SessionID != "" || req.SystemPrompt == "" {
		t.Errorf("want a fresh send, got session %q, prompt length %d", req.SessionID, len(req.SystemPrompt))
	}
	if !strings.Contains(req.Text, "[Previously in this chat") {
		t.Errorf("carry-forward block missing: %q", req.Text)
	}
}
