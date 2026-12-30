package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/scheduler"
	"github.com/rcliao/shell/internal/store"
)

func testWaiter(max time.Duration) *turnWaiter {
	w := newTurnWaiter()
	w.max, w.poll = max, time.Millisecond
	return w
}

var testKey = process.SessionKey{ChatID: -100, ThreadID: 7}

// The turn must not start while the session is busy: each start logs the
// message and searches memory again.
func TestTurnWaiterStartsOnceWhenFree(t *testing.T) {
	var looks, turns int
	resp, err := testWaiter(5*time.Second).run(testKey, "peer", func() bool { looks++; return looks < 10 },
		func(waited time.Duration) (bridge.AgentResponse, error) {
			turns++
			if waited <= 0 {
				t.Errorf("waited = %v", waited)
			}
			return bridge.AgentResponse{Text: "hi"}, nil
		})
	if err != nil || resp.Text != "hi" || turns != 1 || looks != 11 {
		t.Fatalf("resp=%q err=%v turns=%d looks=%d", resp.Text, err, turns, looks)
	}
}

// Between two turns the session is free for a moment, and a person's message
// that is already queued takes it next. The waiting turn must not jump it.
func TestTurnWaiterLetsAQueuedMessageGoFirst(t *testing.T) {
	states := []bool{true, false, true, false, false}
	looks, startedAt := 0, 0
	_, err := testWaiter(5*time.Second).run(testKey, "peer", func() bool {
		looks++
		return looks <= len(states) && states[looks-1]
	}, func(time.Duration) (bridge.AgentResponse, error) {
		startedAt = looks
		return bridge.AgentResponse{}, nil
	})
	if err != nil || startedAt != len(states) {
		t.Fatalf("err=%v started at look %d, want %d", err, startedAt, len(states))
	}
}

// Another turn can take the session between the look and the send.
func TestTurnWaiterWaitsAgainAfterLosingTheSession(t *testing.T) {
	turns := 0
	_, err := testWaiter(5*time.Second).run(testKey, "peer", func() bool { return false },
		func(time.Duration) (bridge.AgentResponse, error) {
			if turns++; turns == 1 {
				return bridge.AgentResponse{}, fmt.Errorf("turn: %w", process.ErrSessionBusy)
			}
			return bridge.AgentResponse{}, nil
		})
	if err != nil || turns != 2 {
		t.Fatalf("err=%v turns=%d, want success on the second", err, turns)
	}
}

func TestTurnWaiterGivesUpAndReturnsOtherErrors(t *testing.T) {
	never := func(time.Duration) (bridge.AgentResponse, error) {
		t.Error("turn started in a busy session")
		return bridge.AgentResponse{}, nil
	}
	if _, err := testWaiter(20*time.Millisecond).run(testKey, "peer", func() bool { return true }, never); !errors.Is(err, process.ErrSessionBusy) {
		t.Errorf("err = %v, want busy", err)
	}
	boom, turns := errors.New("claude exited"), 0
	_, err := testWaiter(5*time.Second).run(testKey, "peer", func() bool { return false }, func(time.Duration) (bridge.AgentResponse, error) {
		turns++
		return bridge.AgentResponse{}, boom
	})
	if !errors.Is(err, boom) || turns != 1 {
		t.Errorf("err=%v turns=%d, want the error after one turn", err, turns)
	}
}

// A restart must not wait 50 minutes for a turn that has not started.
func TestTurnWaiterStops(t *testing.T) {
	w := newTurnWaiter() // real times: only stop can end this
	looked := make(chan struct{})
	var once sync.Once
	done := make(chan error, 1)
	go func() {
		_, err := w.run(testKey, "peer", func() bool { once.Do(func() { close(looked) }); return true }, nil)
		done <- err
	}()
	<-looked
	if w.isStopped() {
		t.Error("stopped before stop")
	}
	w.stop()
	w.stop()
	if !w.isStopped() {
		t.Error("not stopped after stop")
	}
	select {
	case err := <-done:
		if !errors.Is(err, errTurnWaitStopped) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting after stop")
	}
	(*turnWaiter)(nil).stop()
}

func TestTurnWaiterRunsOneTurnPerSessionAtATime(t *testing.T) {
	w := testWaiter(10 * time.Second)
	var running, turns atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.run(testKey, "peer", func() bool { return false }, func(time.Duration) (bridge.AgentResponse, error) {
				if running.Add(1) != 1 {
					t.Error("two turns in one session")
				}
				time.Sleep(3 * time.Millisecond)
				running.Add(-1)
				turns.Add(1)
				return bridge.AgentResponse{}, nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if turns.Load() != 5 {
		t.Errorf("turns = %d, want 5", turns.Load())
	}
}

func TestWaitedNote(t *testing.T) {
	if got := waitedNote(30 * time.Second); got != "" {
		t.Errorf("short wait: %q", got)
	}
	if got := waitedNote(41 * time.Minute); !strings.Contains(got, "41 minutes ago") {
		t.Errorf("long wait: %q", got)
	}
}

func TestMissedPeerMessageGoesOnTheAgenda(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	notePeerMessageLost(st, bridge.A2APayload{ChatID: -100, ThreadID: 7, From: "Peer", Text: strings.Repeat("字", 400)}, errTurnWaitStopped)
	evs, err := st.ListEvents([]string{store.EventNew}, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("events=%v err=%v, want one", evs, err)
	}
	e := evs[0]
	if e.Kind != "peer_message_missed" || e.ChatID != -100 || !strings.Contains(e.Summary, "Peer in thread 7") || strings.Count(e.Summary, "字") != 300 {
		t.Errorf("event = %+v", e)
	}
}

// The wait does not use up the job's time limit, and the prompt says it is late
// only after a real wait.
func TestRunPromptTurn(t *testing.T) {
	busyErr := func(context.Context, string) (bridge.AgentResponse, error) {
		return bridge.AgentResponse{}, fmt.Errorf("turn: %w", process.ErrSessionBusy)
	}
	looks := 0
	resp, err := runPromptTurn(context.Background(), testWaiter(5*time.Second), -100, time.Minute,
		func() bool { looks++; return looks < 10 },
		func(_ context.Context, note string) (bridge.AgentResponse, error) {
			return bridge.AgentResponse{Text: "ran" + note}, nil
		})
	if err != nil || resp.Text != "ran" {
		t.Fatalf("resp=%q err=%v", resp.Text, err)
	}
	_, err = runPromptTurn(context.Background(), testWaiter(20*time.Millisecond), -100, time.Minute, func() bool { return true }, busyErr)
	if err == nil || scheduler.IsRetryable(err) {
		t.Fatalf("err = %v: after the whole wait the job must not wait three times over", err)
	}
	w := testWaiter(time.Minute)
	w.stop()
	if _, err = runPromptTurn(context.Background(), w, -100, time.Minute, func() bool { return true }, busyErr); !errors.Is(err, scheduler.ErrStopping) {
		t.Fatalf("err = %v, want ErrStopping", err)
	}
}
