package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/transcript"
)

func TestRunTaskTurnSkipsClosedTasks(t *testing.T) {
	cases := []struct {
		status string
		err    error
		runs   int
	}{
		{status: transcript.TaskPending, runs: 1},
		{status: transcript.TaskWorking, runs: 1},
		{status: transcript.TaskCompleted},
		{status: transcript.TaskFailed},
		{status: transcript.TaskCanceled},
		{err: errors.New("db locked"), runs: 1},
	}
	for _, c := range cases {
		runs := 0
		err := runTaskTurn(testWaiter(time.Second), "t1", func() bool { return false }, func(string) (*transcript.Task, error) {
			return &transcript.Task{Status: c.status}, c.err
		}, func(time.Duration) (bridge.AgentResponse, error) {
			runs++
			return bridge.AgentResponse{}, nil
		})
		if err != nil || runs != c.runs {
			t.Errorf("status %q lookup err %v: runs=%d err=%v, want runs=%d", c.status, c.err, runs, err, c.runs)
		}
	}
}

// The task is closed while its turn waits for the session.
func TestRunTaskTurnChecksAgainAfterBusySession(t *testing.T) {
	status, looks := transcript.TaskPending, 0
	err := runTaskTurn(testWaiter(5*time.Second), "t1", func() bool {
		if looks++; looks < 3 {
			return true
		}
		status = transcript.TaskCompleted
		return false
	}, func(string) (*transcript.Task, error) {
		return &transcript.Task{Status: status}, nil
	}, func(time.Duration) (bridge.AgentResponse, error) {
		t.Error("turn ran for a closed task")
		return bridge.AgentResponse{}, nil
	})
	if err != nil || looks != 3 {
		t.Fatalf("looks=%d err=%v, want no turn and no error", looks, err)
	}
}
