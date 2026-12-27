package bridge

import (
	"path/filepath"
	"testing"

	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/transcript"
)

func TestTaskDirectiveRecipient(t *testing.T) {
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ts.CloseTaskStore() })
	b := &Bridge{
		taskStore:        ts,
		agentBotUsername: "alpha_bot",
		peerAgents:       []config.PeerAgent{{Name: "beta", BotUsername: "beta_bot"}},
	}
	b.parseTaskDirectives(1, "[task to=betta]lost[/task]")
	if got, _ := ts.RecentTasks(5); len(got) != 0 {
		t.Fatalf("unknown recipient stored: %+v", got)
	}
	b.parseTaskDirectives(1, "[task to=Beta]found[/task]")
	if got, _ := ts.RecentTasks(5); len(got) != 1 || got[0].ToAgent != "beta_bot" {
		t.Fatalf("got %+v, want one task to beta_bot", got)
	}
}
