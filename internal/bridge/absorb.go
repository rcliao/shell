package bridge

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/rcliao/shell/internal/process"
)

// InjectFollowUp absorbs a same-sender follow-up into the chat's in-flight
// turn (V2-H46): the text is written to the live subprocess stdin as an
// additional user message, so the model folds the answer into the reply it
// is already composing — instead of the follow-up waiting out the full turn.
//
// Deliberately NO prework (ghost/transcript/Channel B fan-out): the active
// turn already carries this turn's context, and prework latency is exactly
// what absorption is buying back. Returns the active turn's age for
// instrumentation; the error names the refusal reason when the process layer
// judged injection unsafe (see process.ErrInject*).
func (b *Bridge) InjectFollowUp(chatID, threadID int64, text, senderName string) (time.Duration, error) {
	agent := b.resolveAgent(chatID)
	// Ask the runtime what it supports rather than probing its type. The
	// assertion below still exists because Injector carries the method itself,
	// but the DECISION is now a declaration — a runtime that cannot inject
	// says so instead of being discovered by a failed cast.
	if !agent.Capabilities().Injection {
		return 0, fmt.Errorf("agent does not support mid-turn injection")
	}
	inj, ok := agent.(process.Injector)
	if !ok {
		return 0, fmt.Errorf("agent declares injection support but does not implement it")
	}

	msg := text
	if senderName != "" {
		// Same [From: ...] framing as a normal turn, plus an explicit cue that
		// this arrived mid-turn — the model answers both in one reply (no
		// numbered scaffolding needed for the single-message case; bursts of
		// 2+ waiters stay on the H44 coalesce path).
		msg = fmt.Sprintf("[From: %s | follow-up sent while you were working — fold the answer into the reply you are composing]\n%s", senderName, text)
	}

	age, err := inj.InjectUserText(process.SessionKey{ChatID: chatID, ThreadID: threadID}, msg)
	if err != nil {
		return age, err
	}

	// Keep the session transcript honest: the injected message is part of the
	// conversation the subprocess saw.
	if sess, serr := b.store.GetSession(chatID, threadID); serr == nil && sess != nil {
		if lerr := b.store.LogMessage(sess.ID, "user", msg); lerr != nil {
			slog.Warn("absorb: failed to log injected message", "error", lerr, "chat_id", chatID)
		}
	}
	return age, nil
}

// activeTurnKeys remembers which session each conversation's running turn is
// in. A conversation is (chat, real thread); its turn may run in another
// session: a lane has its own. Steering or stopping "the turn in this
// channel" has to reach that session, and only the turn path knows which it
// chose. Used for stopping; steering keeps to the conversation's own session,
// as the Telegram handler always has.
type activeTurnKeys struct {
	mu   sync.Mutex
	keys map[process.SessionKey]process.SessionKey // conversation → session
}

// note records the session a conversation's turn runs in and returns the
// function that forgets it when the turn ends.
func (a *activeTurnKeys) note(chatID, threadID int64, session process.SessionKey) func() {
	conv := process.SessionKey{ChatID: chatID, ThreadID: threadID}
	a.mu.Lock()
	if a.keys == nil {
		a.keys = map[process.SessionKey]process.SessionKey{}
	}
	if _, taken := a.keys[conv]; taken {
		// Another turn is already running in this conversation (a scheduled
		// or peer turn beside a person's). The first one keeps the entry: it
		// is the one a Stop button was shown for.
		a.mu.Unlock()
		return func() {}
	}
	a.keys[conv] = session
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		if a.keys[conv] == session {
			delete(a.keys, conv)
		}
		a.mu.Unlock()
	}
}

// key returns the session of the conversation's running turn, or the
// conversation's own session when no turn is recorded.
func (a *activeTurnKeys) key(chatID, threadID int64) process.SessionKey {
	conv := process.SessionKey{ChatID: chatID, ThreadID: threadID}
	a.mu.Lock()
	defer a.mu.Unlock()
	if k, ok := a.keys[conv]; ok {
		return k
	}
	return conv
}

// InterruptTurn stops the turn running in a conversation and keeps its
// session. The turn then returns to whoever started it with the text it had
// produced so far; that caller decides what to show. The error says why
// nothing was stopped (no turn in flight, or a runtime that cannot).
func (b *Bridge) InterruptTurn(chatID, threadID int64) error {
	agent := b.resolveAgent(chatID)
	if !agent.Capabilities().Interrupt {
		return fmt.Errorf("agent does not support stopping a turn")
	}
	in, ok := agent.(process.Interrupter)
	if !ok {
		return fmt.Errorf("agent declares interrupt support but does not implement it")
	}
	return in.Interrupt(b.activeTurns.key(chatID, threadID))
}
