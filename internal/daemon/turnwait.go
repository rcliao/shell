package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/scheduler"
	"github.com/rcliao/shell/internal/store"
)

// turnWaitMax is how long a peer message or a task waits for a busy session.
// A turn may run for 45 minutes (process.maxTurnBusy).
const turnWaitMax = 50 * time.Minute

// turnWaitPoll is how often a waiting turn looks at the session.
const turnWaitPoll = 5 * time.Second

// waitedNoteAfter is the wait after which the prompt says how old the message is.
const waitedNoteAfter = 2 * time.Minute

// errTurnWaitStopped reports that the daemon is stopping, so the turn that was
// waiting will not run in this process.
var errTurnWaitStopped = scheduler.ErrStopping

// turnWaiter runs turns that nobody will send again (a peer's message, a task
// event) once their session is free. It asks whether the session is busy
// before the turn starts: the bridge finds out only after it has logged the
// message and searched memory, so trying again and again repeats all of that.
type turnWaiter struct {
	max, poll time.Duration
	stopOnce  sync.Once
	stopped   chan struct{}
	// gates holds one lock per session, so that of several waiting turns only
	// one starts when the session comes free.
	gates sync.Map // process.SessionKey -> *sync.Mutex
}

func newTurnWaiter() *turnWaiter {
	return &turnWaiter{max: turnWaitMax, poll: turnWaitPoll, stopped: make(chan struct{})}
}

// stop ends every wait. A turn that already runs is not touched.
func (w *turnWaiter) stop() {
	if w != nil {
		w.stopOnce.Do(func() { close(w.stopped) })
	}
}

func (w *turnWaiter) isStopped() bool {
	select {
	case <-w.stopped:
		return true
	default:
		return false
	}
}

// run calls turn when the session is free, with the time it waited. Free means
// on two looks in a row: between two turns the session is free for a moment
// while a reply is delivered and the next person's message, already queued in
// the chat, is about to take it. That message goes first. run returns
// process.ErrSessionBusy when the session stayed busy for the whole wait, and
// errTurnWaitStopped when the daemon stops first.
func (w *turnWaiter) run(key process.SessionKey, sender string, busy func() bool, turn func(waited time.Duration) (bridge.AgentResponse, error)) (bridge.AgentResponse, error) {
	g, _ := w.gates.LoadOrStore(key, &sync.Mutex{})
	gate := g.(*sync.Mutex)
	start := time.Now()
	for logged, sawFree := false, false; ; {
		if w.isStopped() {
			return bridge.AgentResponse{}, errTurnWaitStopped
		}
		free := false
		if gate.TryLock() {
			free = !busy()
			if free && sawFree {
				resp, err := turn(time.Since(start))
				gate.Unlock()
				// Another turn can still take the session during the prework.
				if !errors.Is(err, process.ErrSessionBusy) {
					return resp, err
				}
				free = false
			} else {
				gate.Unlock()
			}
		}
		sawFree = free
		if !free && time.Since(start) >= w.max {
			return bridge.AgentResponse{}, fmt.Errorf("waited %s: %w", w.max, process.ErrSessionBusy)
		}
		if !free && !logged {
			logged = true
			slog.Info("turn waits for a busy session", "chat_id", key.ChatID, "thread_id", key.ThreadID, "sender", sender)
		}
		select {
		case <-w.stopped:
		case <-time.After(w.poll):
		}
	}
}

// runPromptTurn runs a scheduled prompt once its session is free. The wait does
// not count against the job's time limit: a turn that waited gets a fresh one.
func runPromptTurn(ctx context.Context, w *turnWaiter, chatID int64, limit time.Duration, busy func() bool,
	run func(ctx context.Context, note string) (bridge.AgentResponse, error)) (bridge.AgentResponse, error) {
	resp, err := w.run(process.SessionKey{ChatID: chatID}, "scheduler", busy, func(waited time.Duration) (bridge.AgentResponse, error) {
		if waited > time.Minute {
			fresh, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
			defer cancel()
			ctx = fresh
		}
		return run(ctx, waitedNote(waited))
	})
	if errors.Is(err, process.ErrSessionBusy) {
		// Its own words: the scheduler retries "session busy", and this one
		// already waited longer than any turn may run.
		return resp, fmt.Errorf("the session stayed in use for %s", w.max)
	}
	return resp, err
}

// waitedNote tells the agent that a message is old, so it does not act on
// something that was settled while it waited. Empty for a short wait.
func waitedNote(waited time.Duration) string {
	if waited < waitedNoteAfter {
		return ""
	}
	return fmt.Sprintf("\n\n[This arrived %d minutes ago and waited for your session to be free. Check what has changed since then before you act on it.]", int(waited.Minutes()))
}

// notePeerMessageLost puts a peer's message that never got its turn on the
// next heartbeat agenda. The event that carried it is already consumed, so
// nothing else would bring it back.
func notePeerMessageLost(st *store.Store, p bridge.A2APayload, cause error) {
	text := []rune(p.Text)
	if len(text) > 300 {
		text = append(text[:300], '…')
	}
	where := ""
	if p.ThreadID != 0 {
		where = fmt.Sprintf(" in thread %d", p.ThreadID)
	}
	now := time.Now()
	if _, _, err := st.AddEvent(store.Event{
		Source:     "bridge",
		Kind:       "peer_message_missed",
		DedupID:    fmt.Sprintf("%d-%d-%d", p.ChatID, p.ThreadID, now.UnixNano()),
		ChatID:     p.ChatID,
		OccurredAt: now,
		Summary:    fmt.Sprintf("a message from %s%s got no turn (%v). It said: «%s». Answer it if it still matters", p.From, where, cause, string(text)),
	}); err != nil {
		slog.Error("a2a: missed message not recorded", "chat_id", p.ChatID, "error", err)
	}
}
