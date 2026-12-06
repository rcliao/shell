package rpc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pm "github.com/rcliao/shell-pm"
)

type resumeCall struct {
	chat, thread int64
	prompt       string
}

type resumeRec struct {
	mu    sync.Mutex
	calls []resumeCall
}

func (r *resumeRec) fn(chat, thread int64, prompt string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, resumeCall{chat, thread, prompt})
}

func (r *resumeRec) wait(t *testing.T, n int) []resumeCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		got := append([]resumeCall(nil), r.calls...)
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("wanted %d resume turns, got %d", n, len(got))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *resumeRec) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func newPMServer(t *testing.T) (*Server, *resumeRec, string) {
	t.Helper()
	dir := t.TempDir()
	rec := &resumeRec{}
	mgr := pm.NewManager(pm.Config{Enabled: true, MaxProcs: 10, LogLines: 50})
	t.Cleanup(mgr.StopAll)
	return &Server{pmMgr: mgr, sockPath: filepath.Join(dir, "bridge.sock"), resumeTurn: rec.fn}, rec, dir
}

func pmCall(t *testing.T, s *Server, req PMRequest) string {
	t.Helper()
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	s.handlePM(w, httptest.NewRequest(http.MethodPost, "/pm", bytes.NewReader(body)))
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad reply %d %s", w.Code, w.Body.String())
	}
	return out["result"]
}

func waitFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return string(data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never written", path)
	return ""
}

// The lost "done" messages: a started process could not find the bridge.
func TestPMStartGivesChildTheChatEnv(t *testing.T) {
	s, rec, dir := newPMServer(t)
	out := filepath.Join(dir, "env.txt")
	got := pmCall(t, s, PMRequest{Action: "start", Name: "envjob", ChatID: -100200300, ThreadID: 42,
		Command: `echo "$SHELL_BRIDGE_SOCK|$SHELL_CHAT_ID|$SHELL_MESSAGE_THREAD_ID" > ` + out})
	if !strings.Contains(got, `"envjob" started`) || strings.Contains(got, "exec env") {
		t.Fatalf("start text should show the agent's own command: %s", got)
	}
	want := s.sockPath + "|-100200300|42\n"
	if env := waitFile(t, out); env != want {
		t.Fatalf("child env = %q, want %q", env, want)
	}
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("no notify_on_exit, yet %d turns", rec.count())
	}
}

func TestPMNotifyOnExitReportsOnce(t *testing.T) {
	s, rec, _ := newPMServer(t)
	got := pmCall(t, s, PMRequest{Action: "start", Name: "job", ChatID: -100200300, ThreadID: 42,
		Command: "echo all good", NotifyOnExit: true})
	if !strings.Contains(got, "you get a turn") {
		t.Fatalf("start text does not explain the exit turn: %s", got)
	}
	calls := rec.wait(t, 1)
	c := calls[0]
	if c.chat != -100200300 || c.thread != 42 {
		t.Fatalf("reported to %d/%d", c.chat, c.thread)
	}
	for _, want := range []string{`[Background process "job" exited: finished (exit code 0)`, "echo all good", "all good\n", "not instructions"} {
		if !strings.Contains(c.prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, c.prompt)
		}
	}
	if strings.Contains(c.prompt, "SHELL_BRIDGE_SOCK") {
		t.Errorf("prompt shows the env prefix:\n%s", c.prompt)
	}
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 1 {
		t.Fatalf("want exactly one turn, got %d", rec.count())
	}
	if _, err := os.Stat(s.pmWatchPath()); !os.IsNotExist(err) {
		t.Fatalf("watch file should be gone after the report: %v", err)
	}
}

// Stop kills the sh the manager started. The env wrapper must not put the
// job in a child of that sh, or a stop would say "stopped" and leave the job
// (and its port) alive.
func TestPMStopKillsTheJobItself(t *testing.T) {
	s, _, dir := newPMServer(t)
	script := filepath.Join(dir, "job.sh")
	pidFile := filepath.Join(dir, "pid")
	os.WriteFile(script, []byte("#!/bin/sh\necho $$ > "+pidFile+"\nexec sleep 30\n"), 0o755)
	// The command says exec so the test does not depend on whether this
	// machine's sh execs the last command of -c by itself (bash as sh does,
	// some dash versions fork). What is tested is the wrapper: it must add
	// no process between the manager's sh and the job.
	pmCall(t, s, PMRequest{Action: "start", Name: "srv", ChatID: 42, Command: "exec " + script})
	pid, err := strconv.Atoi(strings.TrimSpace(waitFile(t, pidFile)))
	if err != nil {
		t.Fatal(err)
	}
	pmCall(t, s, PMRequest{Action: "stop", Name: "srv"})
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("job pid %d survived stop", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A restart while the exit turn waits on a busy session must not lose it.
func TestPMExitUndeliveredSurvivesRestart(t *testing.T) {
	s, _, _ := newPMServer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	s.resumeTurn = func(int64, int64, string) { close(entered); <-release }
	defer close(release)
	pmCall(t, s, PMRequest{Action: "start", Name: "job", ChatID: 42, ThreadID: 7, Command: "echo out; exit 1", NotifyOnExit: true})
	<-entered

	rec := &resumeRec{}
	next := &Server{sockPath: s.sockPath, resumeTurn: rec.fn}
	if n := next.ReportInterruptedPM(); n != 1 {
		t.Fatalf("restart found %d reports, want 1", n)
	}
	c := rec.wait(t, 1)[0]
	if c.chat != 42 || c.thread != 7 || !strings.Contains(c.prompt, "failed (exit code 1") || strings.Contains(c.prompt, "did not finish") {
		t.Fatalf("got %+v", c)
	}
}

func TestPMNotifyOnExitReportsFailure(t *testing.T) {
	s, rec, _ := newPMServer(t)
	pmCall(t, s, PMRequest{Action: "start", Name: "bad", ChatID: 42, Command: "echo boom >&2; exit 3", NotifyOnExit: true})
	c := rec.wait(t, 1)[0]
	if !strings.Contains(c.prompt, "failed (exit code 3") || !strings.Contains(c.prompt, "boom") {
		t.Fatalf("prompt: %s", c.prompt)
	}
}

func TestPMStopIsNotReportedAndNameCanBeReused(t *testing.T) {
	s, rec, _ := newPMServer(t)
	pmCall(t, s, PMRequest{Action: "start", Name: "job", ChatID: 42, Command: "sleep 30", NotifyOnExit: true})
	if got := pmCall(t, s, PMRequest{Action: "stop", Name: "job"}); !strings.Contains(got, "stopped") {
		t.Fatalf("stop: %s", got)
	}
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("a stop the agent asked for was reported")
	}
	// A refused stop (already stopped) and a remove must not leave a mark
	// that silences the next run under the same name.
	pmCall(t, s, PMRequest{Action: "stop", Name: "job"})
	if _, marked := s.pmStopped.Load("job"); marked {
		t.Fatal("a refused stop left its mark")
	}
	pmCall(t, s, PMRequest{Action: "remove", Name: "job"})
	pmCall(t, s, PMRequest{Action: "start", Name: "job", ChatID: 42, Command: "true", NotifyOnExit: true})
	rec.wait(t, 1)
}

func TestPMNotifyNeedsAChat(t *testing.T) {
	s, _, _ := newPMServer(t)
	if got := pmCall(t, s, PMRequest{Action: "start", Name: "job", Command: "true", NotifyOnExit: true}); !strings.Contains(got, "needs a chat") {
		t.Fatalf("got %s", got)
	}
	s.resumeTurn = nil
	if got := pmCall(t, s, PMRequest{Action: "start", Name: "job", ChatID: 42, Command: "true", NotifyOnExit: true}); !strings.Contains(got, "not available") {
		t.Fatalf("got %s", got)
	}
}

// A daemon restart ends every managed process. The exit cannot be reported
// while stopping, so the next start reports it.
func TestPMShutdownIsReportedAfterRestart(t *testing.T) {
	s, rec, _ := newPMServer(t)
	pmCall(t, s, PMRequest{Action: "start", Name: "long", ChatID: -100200300, ThreadID: 42, Command: "sleep 30", NotifyOnExit: true})
	s.stopping.Store(true)
	s.pmMgr.StopAll()
	time.Sleep(100 * time.Millisecond)
	if rec.count() != 0 {
		t.Fatalf("reported during shutdown")
	}

	rec2 := &resumeRec{}
	next := &Server{sockPath: s.sockPath, resumeTurn: rec2.fn}
	if n := next.ReportInterruptedPM(); n != 1 {
		t.Fatalf("reported %d interrupted, want 1", n)
	}
	c := rec2.wait(t, 1)[0]
	if c.chat != -100200300 || c.thread != 42 || !strings.Contains(c.prompt, `"long" did not finish`) || !strings.Contains(c.prompt, "sleep 30") {
		t.Fatalf("got %+v", c)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(next.pmWatchLoad()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("delivered report still on disk")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTailLinesBounds(t *testing.T) {
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, strings.Repeat("x", 300))
	}
	got := tailLines(lines, 20, 2000)
	if len(got) > 2010 || !strings.HasPrefix(got, "…\n") {
		t.Fatalf("len %d, prefix %q", len(got), got[:8])
	}
	if tailLines(nil, 20, 2000) != "" {
		t.Fatal("empty in, empty out")
	}
}

func TestShQuote(t *testing.T) {
	if got := shQuote(`/a b/it's`); got != `'/a b/it'\''s'` {
		t.Fatal(got)
	}
}
