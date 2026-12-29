package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// countingClaude writes a line to a file per start, then behaves as script says.
func countingClaude(t *testing.T, script string) (bin string, starts func() int) {
	t.Helper()
	dir := t.TempDir()
	bin, log := filepath.Join(dir, "fake-claude"), filepath.Join(dir, "starts")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho x >> "+log+"\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, func() int {
		data, _ := os.ReadFile(log)
		return strings.Count(string(data), "x")
	}
}

func waitStarts(t *testing.T, starts func() int) {
	t.Helper()
	for i := 0; starts() == 0; i++ {
		if i > 500 {
			t.Fatal("the process never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// KillAll cuts a persistent turn. It must not be run again in a new process:
// that one would outlive the daemon and work next to the replayed turn.
func TestKillAllCutsPersistentTurnWithoutSecondSpawn(t *testing.T) {
	bin, starts := countingClaude(t, "cat >/dev/null\n") // never answers, exits on EOF
	m := NewManager(ManagerConfig{Binary: bin})
	got := make(chan error, 1)
	go func() {
		_, err := m.Send(context.Background(), AgentRequest{ChatID: 1, Text: "long job", SessionID: "s"}, nil)
		got <- err
	}()
	waitStarts(t, starts)
	time.Sleep(200 * time.Millisecond)
	m.KillAll()
	select {
	case err := <-got:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("err = %v, want ErrShuttingDown", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the turn did not end")
	}
	if n := starts(); n != 1 {
		t.Fatalf("%d processes started, want 1", n)
	}
	if _, err := m.Send(context.Background(), AgentRequest{ChatID: 2, Text: "hi"}, nil); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("send after KillAll: err = %v, want ErrShuttingDown", err)
	}
	if n := starts(); n != 1 {
		t.Fatalf("a send after KillAll started a process")
	}
}

// A one-shot turn is not in the persistent map, so it has to stop by itself.
func TestKillAllCutsOneShotTurn(t *testing.T) {
	bin, starts := countingClaude(t, "exec sleep 60\n")
	m := NewManager(ManagerConfig{Binary: bin})
	got := make(chan error, 1)
	go func() {
		_, err := m.Send(context.Background(), AgentRequest{ChatID: 1, Text: "x", Ephemeral: true}, nil)
		got <- err
	}()
	waitStarts(t, starts)
	m.KillAll()
	select {
	case err := <-got:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("err = %v, want ErrShuttingDown", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the one-shot process was left running")
	}
}
