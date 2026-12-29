package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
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
		err := runTaskTurn("t1", func(string) (*transcript.Task, error) {
			return &transcript.Task{Status: c.status}, c.err
		}, func() (bridge.AgentResponse, error) {
			runs++
			return bridge.AgentResponse{}, nil
		})
		if err != nil || runs != c.runs {
			t.Errorf("status %q lookup err %v: runs=%d err=%v, want runs=%d", c.status, c.err, runs, err, c.runs)
		}
	}
}

func TestRunTaskTurnChecksAgainAfterBusySession(t *testing.T) {
	saved := busySleep
	defer func() { busySleep = saved }()
	status := transcript.TaskPending
	busySleep = func(time.Duration) { status = transcript.TaskCompleted }

	runs := 0
	err := runTaskTurn("t1", func(string) (*transcript.Task, error) {
		return &transcript.Task{Status: status}, nil
	}, func() (bridge.AgentResponse, error) {
		runs++
		return bridge.AgentResponse{}, process.ErrSessionBusy
	})
	if err != nil || runs != 1 {
		t.Fatalf("runs=%d err=%v, want one attempt and no error", runs, err)
	}
}
