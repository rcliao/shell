package bridge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/process"
)

func busyBridge(t *testing.T, max time.Duration) (*Bridge, *process.Manager, process.SessionKey) {
	t.Helper()
	t.Cleanup(SetSessionWaitForTest(max, time.Millisecond))
	m := process.NewManager(process.ManagerConfig{})
	s := process.NewSession(-100, 7)
	s.Status = process.StatusBusy
	m.Register(s)
	return &Bridge{proc: m, systemCancel: map[process.SessionKey]context.CancelCauseFunc{}}, m, s.Key()
}

func free(m *process.Manager, key process.SessionKey) {
	s := process.NewSession(key.ChatID, key.ThreadID)
	s.Status = process.StatusActive
	m.Register(s)
}

func TestSessionWaitIsOptIn(t *testing.T) {
	b, _, key := busyBridge(t, time.Minute)
	w := b.sessionWaitFrom(context.Background(), key)
	if err := w.untilFree(context.Background()); err != nil {
		t.Fatal(err)
	}
	sends := 0
	_, err := w.send(context.Background(), func() (process.SendResult, error) {
		sends++
		return process.SendResult{}, process.ErrSessionBusy
	})
	if !errors.Is(err, process.ErrSessionBusy) || sends != 1 {
		t.Fatalf("err=%v sends=%d: a turn without the option must fail at once", err, sends)
	}
}

func TestSessionWaitUntilFree(t *testing.T) {
	b, m, key := busyBridge(t, time.Minute)
	notices := 0
	ctx := WithSessionWait(context.Background(), func() { notices++; free(m, key) })
	if err := b.sessionWaitFrom(ctx, key).untilFree(ctx); err != nil || notices != 1 {
		t.Fatalf("err=%v notices=%d", err, notices)
	}
}

func TestSessionWaitGivesUpAndStops(t *testing.T) {
	b, _, key := busyBridge(t, 20*time.Millisecond)
	ctx := WithSessionWait(context.Background(), nil)
	if err := b.sessionWaitFrom(ctx, key).untilFree(ctx); !errors.Is(err, process.ErrSessionBusy) {
		t.Fatalf("err = %v, want a busy session after the whole wait", err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if err := b.sessionWaitFrom(gone, key).untilFree(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancel", err)
	}
}

// Another turn can take the session during the prework: only the send repeats.
func TestSessionWaitSendsAgainAfterLosingTheSession(t *testing.T) {
	b, m, key := busyBridge(t, time.Minute)
	free(m, key)
	ctx := WithSessionWait(context.Background(), nil)
	sends := 0
	r, err := b.sessionWaitFrom(ctx, key).send(ctx, func() (process.SendResult, error) {
		if sends++; sends < 3 {
			return process.SendResult{}, process.ErrSessionBusy
		}
		return process.SendResult{Text: "hi"}, nil
	})
	if err != nil || r.Text != "hi" || sends != 3 {
		t.Fatalf("r=%q err=%v sends=%d", r.Text, err, sends)
	}
}

// A person does not wait for a heartbeat or a scheduled prompt: it is cancelled.
func TestSessionWaitPreemptsASystemTurn(t *testing.T) {
	b, m, key := busyBridge(t, time.Minute)
	b.systemCancel[key] = func(cause error) {
		if !errors.Is(cause, ErrPreempted) {
			t.Errorf("cause = %v", cause)
		}
		free(m, key)
	}
	ctx := WithSessionWait(context.Background(), func() { t.Error("no wait expected") })
	if err := b.sessionWaitFrom(ctx, key).untilFree(ctx); err != nil {
		t.Fatal(err)
	}
}

// The process manager waits for a compaction itself.
func TestSessionWaitLeavesCompactionToTheManager(t *testing.T) {
	b, m, key := busyBridge(t, time.Minute)
	m.SetCompacting(key, true)
	ctx := WithSessionWait(context.Background(), func() { t.Error("no wait expected") })
	if err := b.sessionWaitFrom(ctx, key).untilFree(ctx); err != nil {
		t.Fatal(err)
	}
}
