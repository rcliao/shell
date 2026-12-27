package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A turn that falls back from the persistent process must not be cut off at
// claude.timeout: the fallback gets the persistent path's budget.
func TestSpawnFallbackOutlivesDefaultTimeout(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-claude")
	script := `#!/bin/sh
sleep 1
echo '{"type":"result","subtype":"success","result":"done","num_turns":1,"usage":{"input_tokens":1,"output_tokens":1}}'
cat >/dev/null
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{Binary: bin, Timeout: 200 * time.Millisecond})
	req := AgentRequest{ChatID: 44, Text: "heavy"}
	// A live process on another model makes the persistent send refuse.
	m.persistent[req.Key()] = &persistentProc{model: "other", cmd: &exec.Cmd{}}

	res, err := m.Send(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("fallback turn: %v", err)
	}
	if res.Text != "done" {
		t.Fatalf("text = %q, want done", res.Text)
	}
}
