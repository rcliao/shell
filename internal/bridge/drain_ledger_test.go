package bridge

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLedger records what drain asked it, so a test can prove the question was
// asked at all rather than only that the answer was handled.
type fakeLedger struct {
	undelivered int
	err         error
	askedWith   time.Duration
	asked       int
	renewed     atomic.Int32
}

func (f *fakeLedger) Begin(int64, int64, int, string, string) (bool, error) { return false, nil }
func (f *fakeLedger) Complete(int64, int) error                             { return nil }
func (f *fakeLedger) Abandon(int64, int) error                              { return nil }
func (f *fakeLedger) Renew(int64, int) error                                { f.renewed.Add(1); return nil }
func (f *fakeLedger) Undelivered(maxAge time.Duration) (int, error) {
	f.asked++
	f.askedWith = maxAge
	return f.undelivered, f.err
}

// The regression this guards: drain's delivery barrier read pending_turns while
// the queue cutover had moved writes to the task ledger, so it counted 0 forever
// and passed instantly. The barrier must ask whichever ledger is recording.
func TestDrainAsksTheActiveLedgerNotTheRawStore(t *testing.T) {
	led := &fakeLedger{undelivered: 3}
	b := &Bridge{}
	b.SetTurnLedger(led)

	n, err := b.UndeliveredTurns(deliveryGraceWindow)
	if err != nil {
		t.Fatalf("undelivered: %v", err)
	}
	if led.asked == 0 {
		t.Fatal("drain never asked the active ledger — it is reading past it, which is the original bug")
	}
	if n != 3 {
		t.Fatalf("undelivered = %d, want 3 from the active ledger", n)
	}
	if led.askedWith != deliveryGraceWindow {
		t.Fatalf("asked with maxAge %v, want the grace window %v", led.askedWith, deliveryGraceWindow)
	}
}

// With work outstanding the barrier must actually block, and give up only at the
// deadline. A barrier that returns true immediately is the bug wearing a fix.
func TestWaitDeliveriesBlocksWhileTurnsAreUndelivered(t *testing.T) {
	b := &Bridge{}
	b.SetTurnLedger(&fakeLedger{undelivered: 1})

	start := time.Now()
	drained := b.waitDeliveries(start.Add(300 * time.Millisecond))
	waited := time.Since(start)

	if drained {
		t.Fatal("drain reported success while a reply was still undelivered")
	}
	if waited < 250*time.Millisecond {
		t.Fatalf("returned after %v — it did not wait for the deadline", waited)
	}
}

// The barrier must clear as soon as nothing is outstanding, or every deploy
// pays the full timeout.
func TestWaitDeliveriesReturnsWhenNothingIsOutstanding(t *testing.T) {
	b := &Bridge{}
	b.SetTurnLedger(&fakeLedger{undelivered: 0})

	start := time.Now()
	if !b.waitDeliveries(start.Add(5 * time.Second)) {
		t.Fatal("barrier blocked with nothing undelivered")
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("took %v to notice an empty ledger", waited)
	}
}

// A ledger read failure must not wedge deploys. Losing the barrier is bad;
// making the daemon un-restartable is worse, and replay still covers the turn.
func TestWaitDeliveriesProceedsWhenTheLedgerErrors(t *testing.T) {
	b := &Bridge{}
	b.SetTurnLedger(&fakeLedger{undelivered: 9, err: errors.New("db is gone")})

	if !b.waitDeliveries(time.Now().Add(5 * time.Second)) {
		t.Fatal("a ledger read error blocked the restart instead of proceeding")
	}
}

// A running turn keeps its record fresh, and stops once it is over.
func TestKeepPendingTurnRenewsUntilReleased(t *testing.T) {
	b, _ := drainTestBridge(t)
	led := &fakeLedger{}
	b.SetTurnLedger(led)
	old := keepPendingEvery
	keepPendingEvery = 5 * time.Millisecond
	defer func() { keepPendingEvery = old }()

	release := b.KeepPendingTurn(42, 7)
	for i := 0; led.renewed.Load() < 2; i++ {
		if i > 400 {
			t.Fatal("a running turn was not renewed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
	release()
	time.Sleep(20 * time.Millisecond)
	n := led.renewed.Load()
	time.Sleep(50 * time.Millisecond)
	if got := led.renewed.Load(); got != n {
		t.Fatalf("renewed %d more times after release", got-n)
	}
}

func TestWaitReleased(t *testing.T) {
	b, _ := drainTestBridge(t)
	b.SetTurnLedger(&fakeLedger{undelivered: 3}) // left open for the next daemon
	if !b.WaitReleased(time.Second) {
		t.Fatal("open records must not hold a shutdown")
	}
	release := b.HoldRestart()
	if b.WaitReleased(150 * time.Millisecond) {
		t.Fatal("did not wait for a turn that is still posting")
	}
	release()
	if !b.WaitReleased(time.Second) {
		t.Fatal("still waiting after the turn was released")
	}
}
