package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rcliao/shell/internal/process"
)

// personWaitMax is how long a person's message waits for a session that
// another turn holds. A turn may run for 45 minutes (process.maxTurnBusy).
var personWaitMax = 50 * time.Minute

// personWaitPoll is how often a waiting message looks at the session. It is
// much shorter than the poll of the daemon's turnWaiter, which also needs two
// free looks in a row, so a person goes before a waiting peer message, task or
// scheduled prompt.
var personWaitPoll = time.Second

// preemptAgainAfter is the pause before a waiting message cancels a system turn
// again. The first cancel can fail to free the session (the turn lives on), and
// a new heartbeat can start during a long wait.
const preemptAgainAfter = 30 * time.Second

type sessionWaitKey struct{}

// WithSessionWait makes a turn wait for a session that is busy with a turn the
// chat handler does not know about (a goal step, a peer's message, a job)
// instead of failing at once. onWait, if set, is called when a wait begins. A
// turn that still fails with process.ErrSessionBusy waited the whole time.
func WithSessionWait(ctx context.Context, onWait func()) context.Context {
	if onWait == nil {
		onWait = func() {}
	}
	return context.WithValue(ctx, sessionWaitKey{}, onWait)
}

// SetSessionWaitForTest shortens the wait; the returned func restores it.
func SetSessionWaitForTest(max, poll time.Duration) (restore func()) {
	oldMax, oldPoll := personWaitMax, personWaitPoll
	personWaitMax, personWaitPoll = max, poll
	return func() { personWaitMax, personWaitPoll = oldMax, oldPoll }
}

// sessionWait is one turn's wait. nil (no WithSessionWait) never waits.
type sessionWait struct {
	b      *Bridge
	key    process.SessionKey
	onWait func()
	start  time.Time
	began  bool

	preemptedAt time.Time
}

func (b *Bridge) sessionWaitFrom(ctx context.Context, key process.SessionKey) *sessionWait {
	onWait, ok := ctx.Value(sessionWaitKey{}).(func())
	if !ok {
		return nil
	}
	return &sessionWait{b: b, key: key, onWait: onWait, start: time.Now()}
}

// blocked reports whether another turn holds the session. A heartbeat or
// scheduled prompt is preempted, not waited for. A compaction is not counted:
// the process manager waits for that itself.
func (w *sessionWait) blocked() bool {
	if !w.b.sessionInTurn(w.key) {
		return false
	}
	if !w.preemptedAt.IsZero() && time.Since(w.preemptedAt) < preemptAgainAfter {
		return true
	}
	w.preemptedAt = time.Now()
	w.b.preemptSystemSession(w.key)
	return w.b.sessionInTurn(w.key)
}

// untilFree returns when no other turn holds the session. The bridge calls it
// before the prework, which logs the message and searches memory and must not
// run once per try.
func (w *sessionWait) untilFree(ctx context.Context) error {
	if w == nil {
		return nil
	}
	for w.blocked() {
		if err := w.pause(ctx); err != nil {
			return err
		}
	}
	w.logDone()
	return nil
}

// send calls send until the session takes the turn: another turn can still
// take the session during the prework.
func (w *sessionWait) send(ctx context.Context, send func() (process.SendResult, error)) (process.SendResult, error) {
	for {
		result, err := send()
		if w == nil || !errors.Is(err, process.ErrSessionBusy) {
			return result, err
		}
		if err := w.pause(ctx); err != nil {
			return process.SendResult{}, err
		}
		if err := w.untilFree(ctx); err != nil {
			return process.SendResult{}, err
		}
	}
}

func (w *sessionWait) pause(ctx context.Context) error {
	if time.Since(w.start) >= personWaitMax {
		return fmt.Errorf("waited %s: %w", personWaitMax, process.ErrSessionBusy)
	}
	if !w.began {
		w.began = true
		slog.Info("a person's message waits for a busy session", "chat_id", w.key.ChatID, "thread_id", w.key.ThreadID)
		w.onWait()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(personWaitPoll):
		return nil
	}
}

func (w *sessionWait) waited() bool { return w != nil && w.began }

func (w *sessionWait) logDone() {
	if w.began {
		slog.Info("the session is free for a person's message", "chat_id", w.key.ChatID, "thread_id", w.key.ThreadID,
			"waited_s", int(time.Since(w.start).Seconds()))
	}
}

func (b *Bridge) sessionInTurn(key process.SessionKey) bool {
	s, ok := b.proc.Get(key)
	return ok && s.Status == process.StatusBusy && !s.Compacting
}

// What a person sees while their message waits behind another turn, and when it
// waited for nothing. Both languages, because the handler does not know which
// one the chat uses.
const (
	WaitingNotice = "🕐 A job is still running in this conversation. Your message is next.\n這裡還有工作在跑，做完就輪到你的訊息。"
	GaveUpNotice  = "This conversation stayed busy the whole time, so I never got to your message. Please send it again.\n這裡一直在忙，沒輪到你的訊息，請再傳一次。"
)
