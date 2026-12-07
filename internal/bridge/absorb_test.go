package bridge

import (
	"testing"

	"github.com/rcliao/shell/internal/process"
)

// The session of a conversation's running turn: a lane turn runs in the
// lane's session, and a second turn beside it (scheduled, or from a peer)
// must neither take the entry over nor remove it when it ends.
func TestActiveTurnKeysKeepTheFirstTurn(t *testing.T) {
	var a activeTurnKeys
	conv := process.SessionKey{ChatID: 42, ThreadID: 7}
	if got := a.key(42, 7); got != conv {
		t.Fatalf("with no turn running: %+v, want the conversation's own session", got)
	}
	lane := process.SessionKey{ChatID: 42, ThreadID: -3}
	endLane := a.note(42, 7, lane)
	endOther := a.note(42, 7, conv)
	if got := a.key(42, 7); got != lane {
		t.Fatalf("a second turn took the entry over: %+v", got)
	}
	endOther()
	if got := a.key(42, 7); got != lane {
		t.Fatalf("the second turn's end removed the first turn's entry: %+v", got)
	}
	endLane()
	if got := a.key(42, 7); got != conv {
		t.Fatalf("after the turn ended: %+v", got)
	}
}
