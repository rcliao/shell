package scheduler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/store"
)

// gated is a scheduler on a real queue whose sessions are busy until free is set.
func gated(t *testing.T, max time.Duration, onPrompt PromptFunc) (s *Scheduler, q *StoreAdapter, st *store.Store, free *atomic.Bool, sent *[]string) {
	t.Helper()
	q, st = queueAdapter(t)
	free, sent = &atomic.Bool{}, &[]string{}
	s = New(newMockStore(nil), func(_ int64, msg string) { *sent = append(*sent, msg) }, onPrompt, "UTC")
	s.SetQueue(q, "boot-A")
	s.SetSessionGate(func(context.Context, int64) bool { return free.Load() }, time.Millisecond, max)
	return s, q, st, free, sent
}

func enqueueOnce(t *testing.T, q *StoreAdapter, id int64, mode string, ttl time.Duration) {
	t.Helper()
	e := fireEntry(id, 100)
	e.Type, e.Mode = "once", mode
	if _, err := q.EnqueueFire(e, e.NextRunAt, time.Now().UTC().Add(ttl), fireMaxAttempts); err != nil {
		t.Fatal(err)
	}
}

// step runs one task after the pause of a task that was put back.
func step(s *Scheduler) bool {
	time.Sleep(3 * time.Millisecond)
	return s.leaseAndRunOne(context.Background())
}

// Found by Pika in the review of #143: waiting inside the worker kept the fire
// leased, and a reminder behind it was as late as the job.
func TestAReminderPassesAPromptThatWaits(t *testing.T) {
	calls := 0
	s, q, _, free, sent := gated(t, time.Minute, func(context.Context, int64, string) error { calls++; return nil })
	s.sessionPoll = 300 * time.Millisecond
	enqueueOnce(t, q, 1, "prompt", time.Hour)
	enqueueOnce(t, q, 2, "notify", time.Hour)
	s.leaseAndRunOne(context.Background())
	if !s.leaseAndRunOne(context.Background()) || len(*sent) != 1 || calls != 0 {
		t.Fatalf("reminders=%d prompts=%d, want the reminder while the prompt waits", len(*sent), calls)
	}
	free.Store(true)
	time.Sleep(350 * time.Millisecond)
	if !s.leaseAndRunOne(context.Background()) || calls != 1 {
		t.Fatalf("prompts = %d after the session came free", calls)
	}
	if s.leaseAndRunOne(context.Background()) {
		t.Fatal("the prompt is still queued after it ran")
	}
}

// Waiting spends no attempt and outlives the expiry, so neither a long job nor
// restarts lose the prompt.
func TestWaitingCostsNothing(t *testing.T) {
	calls := 0
	s, q, st, free, _ := gated(t, time.Minute, func(context.Context, int64, string) error { calls++; return nil })
	enqueueOnce(t, q, 1, "prompt", 500*time.Millisecond)
	for range 5 {
		if !step(s) {
			t.Fatal("the waiting prompt was not looked at again")
		}
	}
	time.Sleep(600 * time.Millisecond) // past its first expiry
	if n, err := q.ExpireFires(); err != nil || n != 0 {
		t.Fatalf("expired %d (%v)", n, err)
	}
	tasks, err := st.ListTasks(store.TaskQueued, 10)
	if err != nil || len(tasks) != 1 || tasks[0].Attempts != 0 {
		t.Fatalf("tasks=%+v err=%v, want one with no attempt spent", tasks, err)
	}
	if runs := s.store.(*mockStore).runs; len(runs) != 0 {
		t.Fatalf("runs = %+v, want no ledger row for a look", runs)
	}
	next := New(newMockStore(nil), nil, s.onPrompt, "UTC") // a later daemon
	next.SetQueue(q, "boot-C")
	next.SetSessionGate(s.sessionFree, time.Millisecond, time.Minute)
	free.Store(true)
	if !step(next) || calls != 1 {
		t.Fatalf("calls = %d in the next daemon", calls)
	}
}

// The session can be lost between the look and the turn, after the row opened.
func TestAPromptThatLosesTheSessionWaitsAgain(t *testing.T) {
	calls := 0
	s, q, _, free, _ := gated(t, time.Minute, func(context.Context, int64, string) error {
		if calls++; calls == 1 {
			return fmt.Errorf("turn: %w", ErrSessionInUse)
		}
		return nil
	})
	free.Store(true)
	enqueueOnce(t, q, 1, "prompt", time.Hour)
	if !step(s) || calls != 1 || !step(s) || calls != 2 || step(s) {
		t.Fatalf("calls = %d, want one more try and then nothing", calls)
	}
}

func TestAPromptGivesUpAfterTheWholeWait(t *testing.T) {
	s, q, st, _, _ := gated(t, 5*time.Millisecond, func(context.Context, int64, string) error {
		t.Error("ran in a busy session")
		return nil
	})
	enqueueOnce(t, q, 1, "prompt", time.Hour)
	for range 10 {
		step(s)
	}
	if n, err := st.CountTasksByState(); err != nil || n[store.TaskDone] != 1 {
		t.Fatalf("states = %v (%v), want it closed", n, err)
	}
	runs := s.store.(*mockStore).runs
	if len(runs) != 1 || runs[0].Outcome != OutcomeTurnFailed {
		t.Fatalf("runs = %+v, want one failed run", runs)
	}
}

// Without the durable queue there is nothing to put the fire back into: the
// retry ladder is all it has.
func TestWithoutAQueueABusySessionIsRetried(t *testing.T) {
	calls := 0
	s := New(newMockStore(nil), nil, func(context.Context, int64, string) error { calls++; return ErrSessionInUse }, "UTC")
	s.SetSessionGate(func(context.Context, int64) bool { return true }, time.Millisecond, time.Minute)
	s.SetRetryPolicy(RetryPolicy{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxAttempts: 3})
	e := fireEntry(1, 100)
	e.Type = "once"
	s.runJob(context.Background(), e)
	if calls != 3 {
		t.Fatalf("calls = %d, want all 3 attempts", calls)
	}
}
