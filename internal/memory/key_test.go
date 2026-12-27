package memory

import (
	"context"
	"path/filepath"
	"testing"

	agentmemory "github.com/rcliao/ghost"
)

// Memories stored back to back land in the same millisecond. Each must stay
// its own memory.
func TestBackToBackLearningsAreAllKept(t *testing.T) {
	t.Setenv("GHOST_EMBED_PROVIDER", "none")
	m, err := New(filepath.Join(t.TempDir(), "mem.db"), 2000, nil, 500, nil, 3000,
		map[string]ProfileConfig{"p": {AgentNS: "agent:test"}}, map[int64]string{42: "p"})
	if err != nil {
		t.Fatal(err)
	}
	topics := []string{"watering", "invoices", "bicycles", "telescopes", "sourdough", "volcanoes", "chess", "umbrellas", "glaciers", "accordions"}
	for _, topic := range topics {
		if err := m.StoreBehavioralLearning(context.Background(), 42, topic); err != nil {
			t.Fatal(err)
		}
	}
	got, err := m.store.List(context.Background(), agentmemory.ListParams{NS: "agent:test", Tags: []string{"behavioral"}, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(topics) {
		t.Errorf("stored %d learnings, kept %d", len(topics), len(got))
	}
}

func TestNewKeyUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		k := newKey("x")
		if seen[k] {
			t.Fatalf("key %s repeated after %d keys", k, i)
		}
		seen[k] = true
	}
}
