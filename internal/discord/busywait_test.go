package discord

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
)

// holdSession makes someone else's turn hold the DM's session.
func holdSession(h *harness) (release func()) {
	m := h.agent.Agent.(*process.Manager)
	set := func(st process.SessionStatus) {
		s := process.NewSession(42, 0)
		s.Status = st
		m.Register(s)
	}
	set(process.StatusBusy)
	return func() { set(process.StatusActive) }
}

func userRows(t *testing.T, h *harness) int {
	t.Helper()
	sess, err := h.store.GetSession(42, 0)
	if err != nil || sess == nil {
		return 0 // the turn makes the row
	}
	rows, err := h.store.GetMessages(sess.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Role == "user" {
			n++
		}
	}
	return n
}

// Two messages behind a job: nothing is logged or sent while it runs, and each
// gets one turn after it.
func TestMessagesWaitForABusySession(t *testing.T) {
	t.Cleanup(bridge.SetSessionWaitForTest(10*time.Second, 5*time.Millisecond))
	h := newHarness(t, "done")
	release := holdSession(h)
	done := make(chan struct{}, 2)
	for _, id := range []string{"600000000000000601", "600000000000000602"} {
		go func() {
			h.bot.handler.HandleMessage(context.Background(), msg(id, dmChan, linkedUser, "question "+id))
			done <- struct{}{}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	if n, rows := h.agent.turnCount(), userRows(t, h); n != 0 || rows != 0 {
		t.Fatalf("turns=%d logged=%d while the session was busy", n, rows)
	}
	release()
	for range 2 {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a waiting message was never answered")
		}
	}
	if n, rows := h.agent.turnCount(), userRows(t, h); n != 2 || rows != 2 {
		t.Fatalf("turns=%d logged=%d, want each message once", n, rows)
	}
}

// Giving up says so, and closes the record: the person is asked to send it
// again, so a replay must not answer it too.
func TestGivingUpOnABusySessionIsHonestAndNotReplayed(t *testing.T) {
	t.Cleanup(bridge.SetSessionWaitForTest(30*time.Millisecond, 5*time.Millisecond))
	h := newHarness(t, "never")
	holdSession(h)
	h.bot.handler.HandleMessage(context.Background(), msg("600000000000000603", dmChan, linkedUser, "hello"))
	if got := h.edited(h.api.sends[0].id); got != bridge.GaveUpNotice {
		t.Fatalf("shown = %q", got)
	}
	left, err := h.store.ListUnfinishedTurns(time.Hour)
	if err != nil || len(left) != 0 || h.agent.turnCount() != 0 {
		t.Fatalf("err=%v unfinished=%d turns=%d", err, len(left), h.agent.turnCount())
	}
}

// A shutdown during the wait keeps the message on record for the next daemon.
func TestShutdownDuringTheWaitKeepsTheMessage(t *testing.T) {
	t.Cleanup(bridge.SetSessionWaitForTest(10*time.Second, 5*time.Millisecond))
	h := newHarness(t, "never")
	release := holdSession(h)
	h.agent.closing = true
	time.AfterFunc(50*time.Millisecond, release)
	h.bot.handler.HandleMessage(context.Background(), msg("600000000000000604", dmChan, linkedUser, "hello"))
	if got := h.edited(h.api.sends[0].id); got != bridge.CutOffNotice(true) {
		t.Fatalf("shown = %q", got)
	}
	left, err := h.store.ListUnfinishedTurns(time.Hour)
	if err != nil || len(left) != 1 {
		t.Fatalf("err=%v unfinished=%d, want the message kept", err, len(left))
	}
}

// A photo waits too, and its file is still there when the turn starts.
func TestAPhotoWaitsForABusySession(t *testing.T) {
	t.Cleanup(bridge.SetSessionWaitForTest(10*time.Second, 5*time.Millisecond))
	h := newHarness(t, "nice photo")
	release := holdSession(h)
	time.AfterFunc(50*time.Millisecond, release)
	m := msg("600000000000000605", dmChan, linkedUser, "look")
	w, err := h.bot.handler.locate(dmChan)
	if err != nil {
		t.Fatal(err)
	}
	img := []bridge.ImageInfo{{Path: filepath.Join(t.TempDir(), "p.jpg")}}
	h.bot.handler.runTurn(context.Background(), w, m, 605, "Owner", "look", img, nil, false)
	if h.agent.turnCount() != 1 || len(h.agent.turns[0].Images) != 1 {
		t.Fatalf("turns=%d, want one with the photo", h.agent.turnCount())
	}
}
