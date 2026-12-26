package bridge

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/rcliao/shell/internal/process"
)

// The two CLI failures a retry cannot fix. The CLI reports them as a normal
// reply, so the turn has text and no Go error; AgentResponse.Failure carries
// one of these so the scheduler can record the run as failed. The wording must
// stay clear of scheduler.retryableFragments ("401", "rate limit", …): a retry
// during an outage only fails again.
var (
	ErrLoginExpired = errors.New("the AI login has expired")
	ErrUsageLimit   = errors.New("the AI usage cap is reached")
)

// failureForNotice maps the notice from cliErrorNotice to its failure. An API
// error is not one: it is temporary and says nothing about the next turn.
func failureForNotice(notice string) error {
	switch notice {
	case loginErrorNotice:
		return ErrLoginExpired
	case usageLimitNotice:
		return ErrUsageLimit
	}
	return nil
}

// loginOutageKey marks, in the kv table, that the owner was told about the
// current login outage. Stored, so a restart during an outage stays quiet.
const loginOutageKey = "login_outage_notified"

// noteCLIFailure records a failed turn and sends the owner one message per
// login outage, without a model turn: there is no working model to write it.
func (b *Bridge) noteCLIFailure(failure error) {
	if !errors.Is(failure, ErrLoginExpired) || b.ownerChatID == 0 || b.transport == nil || b.store == nil {
		return
	}
	b.outageMu.Lock()
	v, _, err := b.store.GetKV(loginOutageKey)
	if err != nil || v != "" {
		b.outageMu.Unlock()
		if err != nil {
			slog.Warn("login outage: state read failed, owner not told", "error", err)
		}
		return
	}
	err = b.store.SetKV(loginOutageKey, "1")
	b.outageMu.Unlock()
	if err != nil {
		// Without the mark every failed turn would send another message.
		slog.Warn("login outage: state write failed, owner not told", "error", err)
		return
	}
	name := b.agentName
	if name == "" {
		name = "This agent"
	}
	slog.Warn("login outage: telling the owner")
	b.transport.Notify(b.ownerChatID, 0, fmt.Sprintf(
		"⚠️ %s cannot reply: its Claude login has expired. Run `claude auth login` on the machine it runs on. Scheduled jobs fail until then. This is the only message about this outage.", name))
}

// firstOutageNotice reports whether this chat has not yet been sent a failure
// notice in the current outage, and marks it as sent.
func (b *Bridge) firstOutageNotice(chatID int64) bool {
	b.outageMu.Lock()
	defer b.outageMu.Unlock()
	if b.outageNoticed[chatID] {
		return false
	}
	if b.outageNoticed == nil {
		b.outageNoticed = make(map[int64]bool)
	}
	b.outageNoticed[chatID] = true
	return true
}

// noteTurnSuccess ends any outage once a turn really worked, so the next one
// is announced again. A stopped or empty turn proves nothing.
func (b *Bridge) noteTurnSuccess(result process.SendResult) {
	if result.StopReason == process.StopCancelled || (result.Text == "" && len(result.ToolCalls) == 0) {
		return
	}
	b.outageMu.Lock()
	defer b.outageMu.Unlock()
	b.outageNoticed = nil
	if b.store == nil {
		return
	}
	if v, _, err := b.store.GetKV(loginOutageKey); err == nil && v != "" {
		if err := b.store.SetKV(loginOutageKey, ""); err != nil {
			slog.Warn("login outage: could not re-arm the owner notice", "error", err)
			return
		}
		slog.Info("login outage: over")
	}
}
