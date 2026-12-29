package process

import (
	"context"
	"strings"
	"testing"
)

// The process writes its reason to stderr long after it was spawned. The text
// must still be there when the process has ended.
func TestPersistentKeepsStderrWrittenAfterSpawn(t *testing.T) {
	bin, starts := countingClaude(t, "cat >/dev/null\necho 'boom: bad flag' >&2\nexit 3\n")
	m := NewManager(ManagerConfig{Binary: bin})
	proc, err := m.spawnPersistent(context.Background(), AgentRequest{ChatID: 1, Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitStarts(t, starts)
	proc.kill()
	if got := proc.stderr.String(); !strings.Contains(got, "boom: bad flag") {
		t.Errorf("stderr = %q, want the text the process wrote", got)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	b := &tailBuffer{}
	for i := 0; i < 3; i++ {
		if n, err := b.Write([]byte(strings.Repeat("x", stderrTail))); n != stderrTail || err != nil {
			t.Fatalf("write = %d, %v", n, err)
		}
	}
	b.Write([]byte("the end"))
	if got := b.String(); len(got) != stderrTail || !strings.HasSuffix(got, "xthe end") {
		t.Errorf("kept %d bytes ending %q", len(got), got[len(got)-10:])
	}
}
