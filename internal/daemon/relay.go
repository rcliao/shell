package daemon

import (
	"log/slog"

	"github.com/rcliao/shell/internal/store"
)

// sendChecked sends a proactive message and reports whether it landed. A
// failed send is taken back out of the dedup ledger: left there, the retry
// would be suppressed as a duplicate and reported as sent.
func sendChecked(out outbound, st *store.Store, chatID, threadID int64, text string) error {
	err := out.SendTextButtons(chatID, threadID, text, nil)
	if err != nil {
		if ferr := st.ForgetOutboundSend(chatID, threadID, store.OutboundTextHash(text)); ferr != nil {
			slog.Warn("outbound dedup: could not forget a failed send", "error", ferr)
		}
	}
	return err
}

// relayToChat delivers a relayed message and, once it has landed, logs it to
// the target chat's session so the agent has context when someone replies. No
// agent turn runs: that would block the session and reject their messages.
func relayToChat(out outbound, st *store.Store, chatID, threadID int64, message string) error {
	if err := sendChecked(out, st, chatID, threadID, message); err != nil {
		return err
	}
	if sess, err := st.GetSession(chatID, threadID); err == nil && sess != nil {
		st.LogMessage(sess.ID, "assistant", "[Relay message]\n"+message)
	}
	return nil
}
