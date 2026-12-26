package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	agentmemory "github.com/rcliao/ghost"
)

// A heartbeat's learnings block holds learnings only. ghost treats tags as a
// boost by default, which let any memory matching the query in.
func TestHeartbeatAndBehavioralContextFilterByTag(t *testing.T) {
	t.Setenv("GHOST_EMBED_PROVIDER", "none")
	m, err := New(filepath.Join(t.TempDir(), "mem.db"), 2000, nil, 500, nil, 3000,
		map[string]ProfileConfig{"p": {AgentNS: "agent:test"}}, map[int64]string{0: "p", 42: "p"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.store.Put(ctx, agentmemory.PutParams{NS: "agent:test", Key: "untagged", Kind: "semantic", Importance: 0.9,
		Content: "untagged note: heartbeat patterns insights and behavioral improvements response patterns user interaction"}); err != nil {
		t.Fatal(err)
	}
	if err := m.StoreHeartbeatLearning(ctx, 0, "system learning: heartbeat patterns show quiet mornings"); err != nil {
		t.Fatal(err)
	}
	if err := m.StoreHeartbeatLearning(ctx, 42, "chat learning: heartbeat patterns show busy evenings"); err != nil {
		t.Fatal(err)
	}
	if err := m.StoreBehavioralLearning(ctx, 42, "behavioral learning: response patterns should lead with the answer"); err != nil {
		t.Fatal(err)
	}

	check := func(name, got, want string, not ...string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("%s: missing %q in %q", name, want, got)
		}
		for _, n := range not {
			if strings.Contains(got, n) {
				t.Errorf("%s: must not contain %q: %q", name, n, got)
			}
		}
	}
	check("system beat", m.HeartbeatContext(ctx, 0, 500), "system learning", "untagged", "behavioral learning")
	check("chat beat", m.HeartbeatContext(ctx, 42, 500), "chat learning", "untagged", "behavioral learning")
	check("behavioral", m.BehavioralContext(ctx, 0, 500), "behavioral learning", "untagged", "system learning")
}
