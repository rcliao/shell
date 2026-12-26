package bridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/scheduler"
	_ "modernc.org/sqlite"
)

const (
	loginErrText = "Not logged in · Please run /login"
	limitErrText = "You've hit your weekly limit · resets 6pm (UTC)"
)

func says(text string) process.ScriptedTurn {
	return process.ScriptedTurn{Events: []process.StreamEvent{process.TextDelta{Text: text}}}
}

func outageTurn(t *testing.T, b *Bridge, chatID int64, msg, sender string) AgentResponse {
	t.Helper()
	resp, err := b.HandleMessageStreaming(context.Background(), chatID, 0, msg, sender, nil, nil, nil)
	if err != nil {
		t.Fatalf("turn: %v", err)
	}
	return resp
}

func TestLoginOutageTellsOwnerOnceAndRearms(t *testing.T) {
	f := process.NewFake(says(loginErrText), says(loginErrText), says(loginErrText), says("back"), says(loginErrText))
	b := turnBridge(t, f)
	tr := newFakeTransport()
	b.transport = tr
	b.SetOwnerChat(7, "agent-one")

	const chat = -100200300
	first := outageTurn(t, b, chat, "daily job", "scheduler")
	if first.Text != loginErrorNotice || !errors.Is(first.Failure, ErrLoginExpired) {
		t.Fatalf("first scheduled failure = %q, %v", first.Text, first.Failure)
	}
	second := outageTurn(t, b, chat, "another job", "scheduler")
	if second.Text != "" || second.Failure == nil {
		t.Errorf("second scheduled failure must be silent and still failed: %q, %v", second.Text, second.Failure)
	}
	if r := outageTurn(t, b, chat, "hello?", "someone"); r.Text != loginErrorNotice {
		t.Errorf("a person must always get the notice, got %q", r.Text)
	}
	if len(tr.notified) != 1 || !strings.Contains(tr.notified[0], "agent-one") {
		t.Fatalf("owner messages = %q, want one", tr.notified)
	}

	if r := outageTurn(t, b, chat, "hello again", "someone"); r.Text != "back" || r.Failure != nil {
		t.Fatalf("recovered turn = %q, %v", r.Text, r.Failure)
	}
	if r := outageTurn(t, b, chat, "daily job", "scheduler"); r.Text != loginErrorNotice {
		t.Errorf("a new outage must post its notice, got %q", r.Text)
	}
	if len(tr.notified) != 2 {
		t.Errorf("owner messages after a second outage = %d, want 2", len(tr.notified))
	}
}

// The mark is stored: a daemon restarted during an outage does not repeat it.
func TestLoginOutageMarkSurvivesRestart(t *testing.T) {
	b := turnBridge(t, process.NewFake(says(loginErrText)))
	tr := newFakeTransport()
	b.transport = tr
	b.SetOwnerChat(7, "agent-one")
	outageTurn(t, b, 42, "hi", "someone")

	b2 := New(process.NewFake(says(loginErrText)), b.store, nil, nil, false, "", nil, nil, nil, nil)
	b2.transport = tr
	b2.SetOwnerChat(7, "agent-one")
	outageTurn(t, b2, 42, "hi", "someone")
	if len(tr.notified) != 1 {
		t.Errorf("owner messages = %d, want 1", len(tr.notified))
	}
}

func TestUsageLimitFailsTheTurnWithoutOwnerMessage(t *testing.T) {
	b := turnBridge(t, process.NewFake(says(limitErrText)))
	tr := newFakeTransport()
	b.transport = tr
	b.SetOwnerChat(7, "agent-one")
	r := outageTurn(t, b, -100200300, "daily job", "scheduler")
	if r.Text != usageLimitNotice || !errors.Is(r.Failure, ErrUsageLimit) {
		t.Errorf("got %q, %v", r.Text, r.Failure)
	}
	if len(tr.notified) != 0 {
		t.Errorf("owner messages = %q, want none", tr.notified)
	}
}

func TestHeartbeatLoginFailureIsReported(t *testing.T) {
	b := turnBridge(t, process.NewFake(says(loginErrText)))
	if r := outageTurn(t, b, 0, "[Heartbeat] check", "heartbeat"); !errors.Is(r.Failure, ErrLoginExpired) {
		t.Errorf("failure = %v", r.Failure)
	}
}

func TestStoppedOrEmptyTurnDoesNotEndAnOutage(t *testing.T) {
	b := turnBridge(t, process.NewFake())
	b.firstOutageNotice(42)
	b.noteTurnSuccess(process.SendResult{})
	b.noteTurnSuccess(process.SendResult{Text: "half", StopReason: process.StopCancelled})
	if b.firstOutageNotice(42) {
		t.Error("the outage was cleared without a working turn")
	}
}

// The scheduler matches retryable errors by text, so the wording matters.
func TestCLIFailuresAreNotRetried(t *testing.T) {
	for _, err := range []error{ErrLoginExpired, ErrUsageLimit} {
		if scheduler.IsRetryable(err) {
			t.Errorf("%q would be retried", err)
		}
	}
}
