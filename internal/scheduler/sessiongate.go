package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// ErrSessionInUse is what the prompt callback returns (wrapped) when another
// turn took the session first, so this one did not begin.
var ErrSessionInUse = errors.New("session busy with another turn")

// sessionGate makes a queued prompt wait for its session. It waits in the queue
// and not in the worker: a leased fire holds up every other fire of its chat,
// so a plain reminder would be as late as the job it stands behind.
type sessionGate struct {
	sessionFree    func(ctx context.Context, chatID int64) bool // nil: no waiting
	sessionPoll    time.Duration                                // pause between two looks
	sessionWaitMax time.Duration
	waitSince      sync.Map // task id -> time.Time of the first look that found it busy
}

// SetSessionGate makes scheduled prompts wait, up to max, until free says that
// the chat's session can take a turn. Needs the durable queue (SetQueue).
func (s *Scheduler) SetSessionGate(free func(ctx context.Context, chatID int64) bool, poll, max time.Duration) {
	s.sessionFree, s.sessionPoll, s.sessionWaitMax = free, poll, max
}

// runWhenFree runs a fire, or returns ErrSessionInUse to have it put back in
// the queue. Heartbeats do not wait: the next beat sees the same state.
func (s *Scheduler) runWhenFree(ctx context.Context, taskID int64, sc ScheduleEntry) error {
	if s.sessionFree == nil || sc.Mode != "prompt" || sc.Type == "heartbeat" {
		return s.runFire(ctx, sc)
	}
	since, waiting := s.waitSince.Load(taskID)
	err := ErrSessionInUse
	if s.sessionFree(ctx, sc.ChatID) {
		run := sc
		if waiting {
			run.Message += WaitedNote(time.Since(since.(time.Time)))
		}
		err = s.runFire(ctx, run)
	}
	if !errors.Is(err, ErrSessionInUse) {
		s.waitSince.Delete(taskID)
		return err
	}
	if !waiting {
		slog.Info("scheduler: prompt waits for a busy session", "id", sc.ID, "chat_id", sc.ChatID, "label", sc.Label)
		s.waitSince.Store(taskID, time.Now())
		return err
	}
	// Counted from the first look, also when a turn began in between and was
	// preempted: a busy chat must not run the same job again and again.
	if time.Since(since.(time.Time)) < s.sessionWaitMax {
		return err
	}
	s.waitSince.Delete(taskID)
	slog.Error("scheduler: prompt never got its session", "id", sc.ID, "chat_id", sc.ChatID, "label", sc.Label)
	s.recordComplete(sc, OutcomeTurnFailed, fmt.Sprintf("the session stayed in use for %s", s.sessionWaitMax))
	return nil
}

// waitedNoteAfter is the wait after which the prompt says how old it is.
const waitedNoteAfter = 2 * time.Minute

// WaitedNote tells the agent that a message is old, so it does not act on
// something that was settled while it waited. Empty for a short wait.
func WaitedNote(waited time.Duration) string {
	if waited < waitedNoteAfter {
		return ""
	}
	return fmt.Sprintf("\n\n[This arrived %d minutes ago and waited for your session to be free. Check what has changed since then before you act on it.]", int(waited.Minutes()))
}
