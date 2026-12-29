package bridge

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rcliao/shell/internal/transcript"
)

// Deep heartbeats must include the V2-H47 lesson-to-action block; light
// heartbeats must not.
func TestEnrichHeartbeatPrompt_LessonToActionDeepOnly(t *testing.T) {
	b := testBridgeWithMemory(t)
	ctx := context.Background()

	deep := b.enrichHeartbeatPrompt(ctx, SystemChatID, "check in", true)
	if !strings.Contains(deep, "Lesson to action") {
		t.Error("deep heartbeat prompt missing lesson-to-action block")
	}
	if !strings.Contains(deep, "[lesson-action]") {
		t.Error("deep heartbeat prompt missing [lesson-action] ledger instruction")
	}
	if !strings.Contains(deep, "never send media") {
		t.Error("deep heartbeat prompt missing media guardrail")
	}

	light := b.enrichHeartbeatPrompt(ctx, SystemChatID, "check in", false)
	if strings.Contains(light, "Lesson to action") {
		t.Error("light heartbeat prompt must not include lesson-to-action block")
	}
	if strings.Contains(light, "[lesson-action]") {
		t.Error("light heartbeat prompt must not include [lesson-action] instruction")
	}
}

// The lesson_to_action_disabled kill switch must remove the block from deep
// heartbeats without disturbing the rest of the deep-reflection prompt.
func TestEnrichHeartbeatPrompt_LessonToActionKillSwitch(t *testing.T) {
	b := testBridgeWithMemory(t)
	b.SetLessonToActionDisabled(true)
	ctx := context.Background()

	deep := b.enrichHeartbeatPrompt(ctx, SystemChatID, "check in", true)
	if strings.Contains(deep, "Lesson to action") {
		t.Error("kill switch on: deep heartbeat must not include lesson-to-action block")
	}
	if strings.Contains(deep, "[lesson-action]") {
		t.Error("kill switch on: deep heartbeat must not include [lesson-action] instruction")
	}
	// Rest of the deep-reflection enrichment stays intact.
	if !strings.Contains(deep, "Deep Reflection") {
		t.Error("kill switch must not remove the deep-reflection section")
	}
}

// The numbered "Priority"/checklist scaffolding was removed in favor of a
// context-then-goal framing: the model judges what the beat needs instead of
// executing a fixed list. Guard against it creeping back in.
func TestEnrichHeartbeatPrompt_NoPriorityScaffolding(t *testing.T) {
	b := testBridgeWithMemory(t)
	ctx := context.Background()

	// Seed one real-chat exchange so the light beat enriches too (an empty
	// light beat short-circuits and returns the message unchanged).
	if err := b.store.SaveSession(555, 0, "s-555"); err != nil {
		t.Fatalf("save session: %v", err)
	}
	b.memory.LogExchange(ctx, 555, "the user asked something", "the agent answered", "")

	for _, isDeep := range []bool{true, false} {
		p := b.enrichHeartbeatPrompt(ctx, SystemChatID, "check in", isDeep)
		if strings.Contains(p, "Priority") || strings.Contains(p, "priorities") {
			t.Errorf("isDeep=%v: prompt still contains priority scaffolding", isDeep)
		}
		if strings.Contains(p, "Behavioral Self-Evaluation") {
			t.Errorf("isDeep=%v: prompt still contains the old self-evaluation checklist header", isDeep)
		}
		// Judgment framing must be present in its place.
		if !strings.Contains(p, "not a to-do list") && !strings.Contains(p, "not a checklist") {
			t.Errorf("isDeep=%v: prompt missing the judgment (context-not-checklist) framing", isDeep)
		}
		// The load-bearing noop norm stays.
		if !strings.Contains(p, "[noop]") {
			t.Errorf("isDeep=%v: prompt missing the [noop] outcome", isDeep)
		}
	}
}

// The chat-id attribution contract on recent exchanges is load-bearing (a
// heartbeat has no current chat; replies must target the tagged source chat).
// The instruction only renders when exchanges exist, so verify the static
// strings that carry it are intact in the source of the enriched prompt for a
// bridge with recorded exchanges.
func TestEnrichHeartbeatPrompt_ChatIDRelayInstruction(t *testing.T) {
	b := testBridgeWithMemory(t)
	ctx := context.Background()

	// Record an exchange in a real (non-system) chat so the history block renders.
	if err := b.store.SaveSession(777, 0, "s-777"); err != nil {
		t.Fatalf("save session: %v", err)
	}
	b.memory.LogExchange(ctx, 777, "the user asked something", "the agent answered", "")

	deep := b.enrichHeartbeatPrompt(ctx, SystemChatID, "check in", true)
	if !strings.Contains(deep, "(chat 777)") {
		t.Fatal("recent exchange missing per-chat attribution tag")
	}
	if !strings.Contains(deep, "BACK TO THAT SAME chat id") {
		t.Error("prompt missing the relay-back-to-source-chat instruction")
	}
	if !strings.Contains(deep, "Never default to the group") {
		t.Error("prompt missing the never-default-to-group instruction")
	}
}

// A group with several forum threads has one active session per thread. The
// heartbeat aggregates recent history per CHAT; before the dedupe the family
// group's exchanges were appended once per thread (3–5× observed).
func TestActiveHeartbeatChats_OnePerChat(t *testing.T) {
	b := testBridge(t)
	for _, s := range []struct{ chat, thread int64 }{
		{-100200300, 0}, {-100200300, 2479}, {-100200300, 10859}, {42, 0}, {SystemChatID, 0},
	} {
		if err := b.store.SaveSession(s.chat, s.thread, "uuid"); err != nil {
			t.Fatal(err)
		}
	}
	chats := b.activeHeartbeatChats()
	seen := map[int64]int{}
	for _, c := range chats {
		seen[c]++
	}
	if seen[-100200300] != 1 || seen[42] != 1 || seen[SystemChatID] != 0 || len(chats) != 2 {
		t.Fatalf("activeHeartbeatChats = %v, want each real chat exactly once", chats)
	}
}

// complete, fail and claim only accept a whole task id, so a shortened one in
// the prompt cannot be acted on.
func TestEnrichHeartbeatPrompt_FullTaskIDs(t *testing.T) {
	b := testBridgeWithMemory(t)
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ts.CloseTaskStore() })
	b.taskStore, b.agentBotUsername = ts, "beta_bot"
	var ids []string
	for range 2 {
		id, err := ts.CreateTask(transcript.Task{FromAgent: "alpha_bot", ToAgent: "beta_bot", Description: "d"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := ts.CompleteTask(ids[1], "done"); err != nil {
		t.Fatal(err)
	}
	p := b.enrichHeartbeatPrompt(context.Background(), SystemChatID, "check in", false)
	for _, want := range []string{"- Task " + ids[0] + " (", "✅ " + ids[1] + " ("} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt does not contain %q:\n%s", want, p)
		}
	}
}

// Results are cut by characters: cut by bytes, a Chinese one can end in half
// a character.
func TestEnrichHeartbeatPrompt_CutsWholeCharacters(t *testing.T) {
	b := testBridgeWithMemory(t)
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ts.CloseTaskStore() })
	b.taskStore, b.agentBotUsername = ts, "beta_bot"
	id, err := ts.CreateTask(transcript.Task{FromAgent: "alpha_bot", ToAgent: "beta_bot", Description: "d"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.CompleteTask(id, strings.Repeat("字", 101)); err != nil {
		t.Fatal(err)
	}
	p := b.enrichHeartbeatPrompt(context.Background(), SystemChatID, "check in", false)
	if !utf8.ValidString(p) || !strings.Contains(p, " "+strings.Repeat("字", 100)+"…\n") {
		t.Errorf("result is not cut to 100 whole characters:\n%q", p)
	}
}
