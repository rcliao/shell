package rpc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pm "github.com/rcliao/shell-pm"
)

// nextDaemon ends every process as a shutdown does and returns the server the
// next daemon would have.
func nextDaemon(t *testing.T, s *Server) *Server {
	t.Helper()
	s.stopping.Store(true)
	s.pmMgr.StopAll()
	mgr := pm.NewManager(pm.Config{Enabled: true, MaxProcs: 10, LogLines: 50})
	t.Cleanup(mgr.StopAll)
	return &Server{pmMgr: mgr, sockPath: s.sockPath, resumeTurn: (&resumeRec{}).fn}
}

func running(s *Server, name string) bool {
	info, ok := s.pmMgr.Get(name)
	return ok && info.Status == "running"
}

func TestPMKeepRunningSurvivesRestarts(t *testing.T) {
	s, _, dir := newPMServer(t)
	out := filepath.Join(dir, "runs")
	got := pmCall(t, s, PMRequest{Action: "start", Name: "sync", ChatID: 42, ThreadID: 7, Dir: dir,
		Command: `echo "$PWD|$SHELL_CHAT_ID|$SHELL_MESSAGE_THREAD_ID" >> runs; exec sleep 30`, KeepRunning: true})
	if !strings.Contains(got, "started again after a daemon restart") {
		t.Fatalf("start text: %s", got)
	}
	pmCall(t, s, PMRequest{Action: "start", Name: "plain", Command: "sleep 30"})
	waitFile(t, out)
	// Twice: the restored process must keep its own row.
	for i := 2; i <= 3; i++ {
		s = nextDaemon(t, s)
		if n := s.RestartKeptPM(); n != 1 {
			t.Fatalf("restart started %d processes, want 1", n)
		}
		if !running(s, "sync") || running(s, "plain") {
			t.Fatalf("list: %s", pmCall(t, s, PMRequest{Action: "list"}))
		}
		deadline := time.Now().Add(5 * time.Second)
		for strings.Count(waitFile(t, out), "|42|7\n") != i {
			if time.Now().After(deadline) {
				t.Fatalf("run %d: %q", i, waitFile(t, out))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	lines := strings.Split(strings.TrimSpace(waitFile(t, out)), "\n")
	if lines[0] != lines[2] {
		t.Fatalf("directory or chat changed: %q", lines)
	}
	if n := s.RestartKeptPM(); n != 0 {
		t.Fatal("started a second copy of a running process")
	}
	if got := pmCall(t, s, PMRequest{Action: "list"}); !strings.Contains(got, "after a daemon restart: sync") {
		t.Fatalf("list: %s", got)
	}
}

func TestPMStopAndRemoveEndKeepRunning(t *testing.T) {
	for _, action := range []string{"stop", "remove"} {
		s, _, _ := newPMServer(t)
		// It ends by itself; the row stays until the agent says otherwise.
		pmCall(t, s, PMRequest{Action: "start", Name: "sync", Command: "true", KeepRunning: true})
		for running(s, "sync") {
			time.Sleep(10 * time.Millisecond)
		}
		if got := pmCall(t, s, PMRequest{Action: "list"}); !strings.Contains(got, "sync (not running now)") {
			t.Fatalf("list: %s", got)
		}
		if got := pmCall(t, s, PMRequest{Action: action, Name: "sync"}); !strings.Contains(got, "will not be started again") {
			t.Fatalf("%s: %s", action, got)
		}
		if n := nextDaemon(t, s).RestartKeptPM(); n != 0 {
			t.Fatalf("started again after %s", action)
		}
	}
}

func TestPMRefusedRemoveKeepsTheRow(t *testing.T) {
	s, _, _ := newPMServer(t)
	pmCall(t, s, PMRequest{Action: "start", Name: "sync", Command: "sleep 30", KeepRunning: true})
	if got := pmCall(t, s, PMRequest{Action: "remove", Name: "sync"}); !strings.Contains(got, "still running") {
		t.Fatalf("remove: %s", got)
	}
	// So does a refused start.
	pmCall(t, s, PMRequest{Action: "start", Name: "sync", Command: "sleep 31"})
	if k := s.pmKeepLoad()["sync"]; k.Command != "sleep 30" {
		t.Fatalf("row: %+v", k)
	}
}

func TestPMStartReplacesKeptRow(t *testing.T) {
	s, _, _ := newPMServer(t)
	pmCall(t, s, PMRequest{Action: "start", Name: "sync", Command: "true", KeepRunning: true})
	for running(s, "sync") {
		time.Sleep(10 * time.Millisecond)
	}
	pmCall(t, s, PMRequest{Action: "start", Name: "sync", Command: "sleep 30", KeepRunning: true})
	if k := s.pmKeepLoad()["sync"]; k.Command != "sleep 30" {
		t.Fatalf("row: %+v", k)
	}
	next := nextDaemon(t, s)
	pmCall(t, next, PMRequest{Action: "start", Name: "sync", Command: "sleep 30"})
	if len(next.pmKeepLoad()) != 0 {
		t.Fatal("a start without keep_running left the row")
	}
}

func TestPMKeepRunningOneTryAndKeepsRow(t *testing.T) {
	s, _, dir := newPMServer(t)
	work := filepath.Join(dir, "work")
	os.Mkdir(work, 0o755)
	pmCall(t, s, PMRequest{Action: "start", Name: "sync", Dir: work, Command: "sleep 30", KeepRunning: true})
	next := nextDaemon(t, s)
	os.Remove(work)
	if n := next.RestartKeptPM(); n != 0 || running(next, "sync") {
		t.Fatal("started in a directory that does not exist")
	}
	os.Mkdir(work, 0o755)
	if n := nextDaemon(t, next).RestartKeptPM(); n != 1 {
		t.Fatal("a failed try lost the row")
	}
}

func TestPMKeepRunningNotWithNotify(t *testing.T) {
	s, _, _ := newPMServer(t)
	got := pmCall(t, s, PMRequest{Action: "start", Name: "x", ChatID: 42, Command: "true", KeepRunning: true, NotifyOnExit: true})
	if !strings.Contains(got, "not both") {
		t.Fatalf("got %s", got)
	}
}

// A daemon that was killed leaves its processes running. The next one must
// end that run before it starts another, and must not touch a process that
// only has the same pid.
func TestPMKeepRunningEndsLeftover(t *testing.T) {
	leftover := func(t *testing.T) (*exec.Cmd, chan struct{}) {
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		gone := make(chan struct{})
		go func() { cmd.Wait(); close(gone) }()
		t.Cleanup(func() { cmd.Process.Kill() })
		return cmd, gone
	}

	s, _, _ := newPMServer(t)
	cmd, gone := leftover(t)
	s.pmKeepSet(PMRequest{Name: "sync", Command: "sleep 30"}, cmd.Process.Pid)
	if n := s.RestartKeptPM(); n != 1 {
		t.Fatalf("started %d", n)
	}
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
		t.Fatal("two copies are running")
	}

	s, _, _ = newPMServer(t)
	cmd, gone = leftover(t)
	s.pmKeepSet(PMRequest{Name: "sync", Command: "sleep 30"}, cmd.Process.Pid)
	rows := s.pmKeepLoad()
	k := rows["sync"]
	k.ProcStart = k.ProcStart.Add(-time.Hour)
	rows["sync"] = k
	saveRows(s.pmKeepPath(), rows)
	if n := s.RestartKeptPM(); n != 1 {
		t.Fatalf("started %d", n)
	}
	select {
	case <-gone:
		t.Fatal("ended a process that is not ours")
	case <-time.After(300 * time.Millisecond):
	}
}
