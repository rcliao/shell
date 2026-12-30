package rpc

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// pmKept is one keep_running process, kept on disk so that the next daemon
// starts it again: a restart ends every managed process.
type pmKept struct {
	Name     string `json:"name"`
	Command  string `json:"command"`
	Dir      string `json:"dir,omitempty"`
	ChatID   int64  `json:"chat_id"`
	ThreadID int64  `json:"thread_id"`
	// PID and ProcStart identify the last run. A daemon that was killed
	// leaves the process alive; the pid alone could by now be someone else's.
	PID       int       `json:"pid"`
	ProcStart time.Time `json:"proc_start"`
}

// orphanGrace is how long a left-over process gets to end after SIGTERM.
const orphanGrace = 5 * time.Second

// pmKeepPath is next to the bridge socket, in the agent's home.
func (s *Server) pmKeepPath() string {
	return filepath.Join(filepath.Dir(s.sockPath), "pm-keep.json")
}

func (s *Server) pmKeepLoad() map[string]pmKept { return loadRows[pmKept](s.pmKeepPath()) }

// pmKeepSet stores the row of a started process. Callers hold pmOpMu.
func (s *Server) pmKeepSet(req PMRequest, pid int) {
	started, _ := procStart(pid)
	m := s.pmKeepLoad()
	m[req.Name] = pmKept{Name: req.Name, Command: req.Command, Dir: req.Dir,
		ChatID: req.ChatID, ThreadID: req.ThreadID, PID: pid, ProcStart: started}
	saveRows(s.pmKeepPath(), m)
}

// pmKeepRemove drops the row of name and says whether there was one. Callers
// hold pmOpMu.
func (s *Server) pmKeepRemove(name string) bool {
	m := s.pmKeepLoad()
	if _, ok := m[name]; !ok {
		return false
	}
	delete(m, name)
	saveRows(s.pmKeepPath(), m)
	return true
}

// RestartKeptPM starts the keep_running processes of the previous daemon.
// Call once at start. Each gets one try: one that cannot start is logged and
// keeps its row for the next daemon start. It returns how many it started.
func (s *Server) RestartKeptPM() int {
	if s.pmMgr == nil {
		return 0
	}
	s.pmOpMu.Lock()
	rows := s.pmKeepLoad()
	s.pmOpMu.Unlock()
	names := make([]string, 0, len(rows))
	for name := range rows {
		names = append(names, name)
	}
	sort.Strings(names)
	started := 0
	for _, name := range names {
		if s.restartKept(name) {
			started++
		}
	}
	return started
}

func (s *Server) restartKept(name string) bool {
	s.pmOpMu.Lock()
	defer s.pmOpMu.Unlock()
	// Read again: the agent may have stopped or replaced it meanwhile.
	k, ok := s.pmKeepLoad()[name]
	if !ok || s.stopping.Load() {
		return false
	}
	if cur, ok := s.pmMgr.Get(name); ok && cur.Status == "running" {
		return false
	}
	out, ok := s.pmStartLocked(PMRequest{Name: k.Name, Command: k.Command, Dir: k.Dir,
		ChatID: k.ChatID, ThreadID: k.ThreadID, KeepRunning: true})
	if !ok {
		slog.Warn("pm: keep_running process not started again, next try at the next daemon start", "name", name, "error", out)
		return false
	}
	slog.Info("pm: keep_running process started again", "name", name)
	return true
}

// pmEndLeftover ends the previous run of a keep_running process if the daemon
// that started it was killed and left it running, so that two never run at
// once. Callers hold pmOpMu and know the manager is not running name.
func (s *Server) pmEndLeftover(name string) error {
	k, ok := s.pmKeepLoad()[name]
	if !ok || !k.alive() {
		return nil
	}
	slog.Info("pm: ending a process left by the previous daemon", "name", name, "pid", k.PID)
	syscall.Kill(k.PID, syscall.SIGTERM)
	deadline := time.Now().Add(orphanGrace)
	for k.alive() {
		if time.Now().After(deadline) {
			syscall.Kill(k.PID, syscall.SIGKILL)
			time.Sleep(200 * time.Millisecond)
			if k.alive() {
				return fmt.Errorf("the previous run is still alive (pid %d)", k.PID)
			}
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// alive reports whether the recorded run is still running: same pid, same
// start time.
func (k pmKept) alive() bool {
	if k.PID <= 1 || k.ProcStart.IsZero() {
		return false
	}
	started, ok := procStart(k.PID)
	// ps on Linux derives the time from the uptime and may be a second off.
	return ok && started.Sub(k.ProcStart).Abs() <= 2*time.Second
}

// procStart returns when pid started, or false if there is no such process
// (a zombie counts as gone).
func procStart(pid int) (time.Time, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, false
	}
	f := strings.Fields(string(out))
	if len(f) != 6 || strings.HasPrefix(f[0], "Z") {
		return time.Time{}, false
	}
	t, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(f[1:], " "))
	return t, err == nil
}

// pmKeepNote is the line pm list ends with: what the next daemon start will
// start again, running now or not.
func (s *Server) pmKeepNote() string {
	rows := s.pmKeepLoad()
	if len(rows) == 0 {
		return ""
	}
	names := make([]string, 0, len(rows))
	for name := range rows {
		if cur, ok := s.pmMgr.Get(name); !ok || cur.Status != "running" {
			name += " (not running now)"
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return "\nkeep_running, started again after a daemon restart: " + strings.Join(names, ", ")
}
