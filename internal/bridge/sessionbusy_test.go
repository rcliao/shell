package bridge

import (
	"testing"

	"github.com/rcliao/shell/internal/process"
)

func TestSessionBusy(t *testing.T) {
	m := process.NewManager(process.ManagerConfig{})
	b := &Bridge{proc: m}
	busy := process.NewSession(-100, 7)
	busy.Status = process.StatusBusy
	m.Register(busy)
	if !b.SessionBusy(-100, 7) {
		t.Error("a session in a turn must be busy")
	}
	if b.SessionBusy(-100, 0) || b.SessionBusy(-200, 7) {
		t.Error("another thread or chat must not be busy")
	}
}
