package bridge

import (
	"log/slog"
	"sync"
	"time"

	"github.com/rcliao/shell/internal/process"
)

// ActiveTurns reports how many HandleMessageStreaming calls are in flight.
func (b *Bridge) ActiveTurns() int {
	return int(b.turnCount.Load())
}

// SessionBusy reports whether the session of a chat thread is running a turn.
// It is cheap, so a caller that can wait asks before it starts a turn. The
// answer can be out of date by the time the turn reaches the session.
func (b *Bridge) SessionBusy(chatID, threadID int64) bool {
	key := process.SessionKey{ChatID: chatID, ThreadID: threadID}
	for _, s := range b.proc.ListSessions() {
		if s.Key() == key {
			return s.Status == process.StatusBusy
		}
	}
	return false
}

// HoldRestart keeps a graceful restart waiting until release is called. Whoever
// runs a turn and then sends its reply holds this across BOTH: the bridge only
// sees the turn, so without a hold the restart can land between the two and the
// reply is lost. release may be called more than once.
func (b *Bridge) HoldRestart() (release func()) {
	b.deliveries.Add(1)
	var once sync.Once
	return func() { once.Do(func() { b.deliveries.Add(-1) }) }
}

// WaitIdle blocks until all in-flight work finishes or the timeout elapses.
// Returns true if fully drained. Used by the SIGHUP restart path so a deploy
// never kills a turn mid-generation (the lost-reply incidents).
//
// "Idle" has to mean the HUMAN HAS THEIR ANSWER, not that the bridge returned.
// turnWG is released inside HandleMessageStreaming, but the Telegram handler
// delivers the reply and calls CompletePendingTurn AFTER that — so a barrier on
// turnWG alone can report idle while a computed answer is still undelivered.
// That is exactly what happened on 2026-08-01 08:42:00.241, where drain declared
// idle in the same millisecond the session exited, the daemon exec'd, and an
// already-computed turn was replayed 39 seconds later in front of the family.
//
// So the barrier is two-phase: wait for turns to finish computing, then wait for
// their replies to be delivered. The second phase asks two sources. The holds
// (HoldRestart) cover everything this process is still sending, however long
// the turn took. The ledger covers messages that no code here is holding, such
// as one handed back to the queue for replay.
func (b *Bridge) WaitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)

	done := make(chan struct{})
	go func() {
		b.turnWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("drain timeout — proceeding with turns still in flight",
			"active_turns", b.ActiveTurns(), "timeout", timeout)
		return false
	}

	return b.waitDeliveries(deadline)
}

// deliveryPollInterval paces the second drain phase. Delivery is a network
// round trip, so sub-second polling would just spin.
const deliveryPollInterval = 100 * time.Millisecond

// deliveryGraceWindow bounds which undone ledger rows block a restart. A row
// older than this is a genuine failure from an earlier session — 6 undone rows
// from two weeks ago exist on the live agents today — and waiting on those would
// turn every deploy into a timeout.
//
// The age is counted from when the message ARRIVED, so the ledger alone cannot
// protect a turn that runs longer than this: on 2026-12-26 a reply that took
// eight minutes to write had already aged out, drain passed in 7 ms, and the
// reply was dropped. That is what the holds are for.
const deliveryGraceWindow = 5 * time.Minute

// waitDeliveries blocks until nothing is being delivered and no recently
// received turn is still undelivered.
func (b *Bridge) waitDeliveries(deadline time.Time) bool {
	// No nil-store short circuit here: whether this barrier can be answered is
	// a question for the LEDGER, not for the store behind it. Gating on the
	// store meant a bridge with a working ledger but no raw store skipped the
	// wait entirely — the same shape of mistake as reading past the ledger.
	// UndeliveredTurns reports 0 when nothing can answer, which lands here as
	// "nothing outstanding" and proceeds.
	ledgerOK := true
	for {
		held := int(b.deliveries.Load())
		pending := 0
		if ledgerOK {
			var err error
			if pending, err = b.UndeliveredTurns(deliveryGraceWindow); err != nil {
				// Never let a ledger read failure block a restart; the
				// pending-turn replay path still covers anything genuinely in
				// flight. The holds need no ledger and still count.
				slog.Warn("drain: undelivered check failed, waiting on holds only", "error", err)
				ledgerOK, pending = false, 0
			}
		}
		if held == 0 && pending == 0 {
			return true
		}
		if time.Now().After(deadline) {
			slog.Warn("drain timeout — proceeding with undelivered replies",
				"undelivered", pending, "sending", held)
			return false
		}
		time.Sleep(deliveryPollInterval)
	}
}

// WaitReleased waits until no turn is running and nothing is being sent, or the
// timeout. Unlike WaitIdle it ignores the ledger: after a shutdown has cut the
// turns, their records are meant to stay open for the next daemon.
func (b *Bridge) WaitReleased(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for b.turnCount.Load() != 0 || b.deliveries.Load() != 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(deliveryPollInterval)
	}
	return true
}
