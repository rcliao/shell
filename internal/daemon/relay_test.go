package daemon

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/store"
)

type rejectingOutbound struct {
	headlessOutbound
	err error
}

func (o *rejectingOutbound) SendTextButtons(int64, int64, string, []bridge.LinkButton) error {
	return o.err
}

func TestRelayRejectedSendIsNotLoggedOrDeduped(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveSession(100, 7, "sess"); err != nil {
		t.Fatal(err)
	}
	sess, err := st.GetSession(100, 7)
	if err != nil {
		t.Fatal(err)
	}
	logged := func() int {
		msgs, err := st.GetMessages(sess.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(msgs)
	}
	const text = "a relay long enough to be tracked by dedup"
	hash := store.OutboundTextHash(text)
	// The transports record a send in the ledger before making it.
	if err := st.RecordOutboundSend(100, 7, "sendtext", hash, false); err != nil {
		t.Fatal(err)
	}

	out := &rejectingOutbound{err: errors.New("404 Unknown Channel")}
	if err := relayToChat(out, st, 100, 7, text); err == nil {
		t.Fatal("a rejected send must return its error")
	}
	if n := logged(); n != 0 {
		t.Fatalf("logged %d messages for a send that failed", n)
	}
	if seen, err := st.SeenOutboundSince(100, 7, hash, time.Now().Add(-time.Hour)); err != nil || seen {
		t.Fatalf("seen=%v err=%v: a retry would be suppressed and reported as sent", seen, err)
	}

	out.err = nil
	if err := relayToChat(out, st, 100, 7, text); err != nil {
		t.Fatal(err)
	}
	if n := logged(); n != 1 {
		t.Fatalf("logged %d messages after a good send, want 1", n)
	}
}
