package rpc

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// scriptBridge serves a fixed reply on a unix socket and returns a runner for
// skill scripts, plus the JSON body of the last request.
func scriptBridge(t *testing.T, reply string) (run func(script string, args ...string) (string, error), last func() map[string]any) {
	t.Helper()
	for _, bin := range []string{"python3", "curl"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	// Unix socket paths are limited to about 100 bytes; t.TempDir is longer
	// than that on macOS.
	dir, err := os.MkdirTemp("/tmp", "skill")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "b.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("cannot listen on a unix socket here: %v", err)
	}
	bodies := make(chan map[string]any, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		select {
		case bodies <- body:
		default: // nobody looked at the previous one
		}
		w.Write([]byte(reply))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	run = func(script string, args ...string) (string, error) {
		cmd := exec.Command("../../skills/"+script+"/scripts/"+script, args...)
		cmd.Env = append(os.Environ(), "SHELL_BRIDGE_SOCK="+sock, "SHELL_CHAT_ID=7", "SHELL_MESSAGE_THREAD_ID=9")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	last = func() map[string]any {
		select {
		case b := <-bodies:
			return b
		default:
			return nil
		}
	}
	return run, last
}

var awkwardTexts = []string{
	`it's the agents'`,
	`C:\new\table`,
	`ends with a backslash \`,
	`'''triple''' and """double"""`,
	"two\nlines, 中文 and $HOME `date`",
	`'''+__import__('os').getcwd()+'''`,
}

// The scripts must hand every argument over unchanged.
func TestScheduleScriptKeepsText(t *testing.T) {
	run, last := scriptBridge(t, `{"id":3,"type":"cron","created":false,"next_run":"soon","next_runs":["first \\new"]}`)
	for _, text := range awkwardTexts {
		out, err := run("shell-schedule", "cron", "--message", text, "--expr", text, "--tz", text, "--mode", text, "--at", text)
		want := map[string]any{"chat_id": 7.0, "type": "cron", "message": text, "cron": text, "tz": text, "mode": text, "at": text}
		if got := last(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v: %s\nsent %v", text, err, out, got)
			continue
		}
		if !strings.Contains(out, "Schedule #3 already existed (cron), next run: soon") || !strings.Contains(out, `next fire: first \new`) {
			t.Errorf("%q: output %q", text, out)
		}
	}
	// Options that were not given stay out of the request.
	if out, err := run("shell-schedule", "once", "--message", "m"); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	if got, want := last(), (map[string]any{"chat_id": 7.0, "type": "once", "message": "m"}); !reflect.DeepEqual(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

func TestRememberScriptKeepsText(t *testing.T) {
	run, last := scriptBridge(t, `{"ok":true}`)
	for _, text := range awkwardTexts {
		out, err := run("shell-remember", "--content", text, "--kind", text, "--action", text)
		want := map[string]any{"chat_id": 7.0, "content": text, "kind": text, "action": text}
		if got := last(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v: %s\nsent %v", text, err, out, got)
		}
	}
}

func TestPMScriptKeepsText(t *testing.T) {
	run, last := scriptBridge(t, `{"result":"C:\\new"}`)
	for _, text := range awkwardTexts {
		out, err := run("shell-pm", "start", "--name", text, "--cmd", text, "--dir", text, "--notify-on-exit")
		want := map[string]any{"action": "start", "name": text, "command": text, "dir": text,
			"chat_id": 7.0, "message_thread_id": 9.0, "notify_on_exit": true, "keep_running": false}
		if got := last(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v: %s\nsent %v", text, err, out, got)
			continue
		}
		if out != "C:\\new\n" {
			t.Errorf("%q: output %q", text, out)
		}
	}
	if out, err := run("shell-pm", "start", "--name", "n", "--cmd", "c", "--keep-running"); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	if got := last(); got["keep_running"] != true || got["notify_on_exit"] != false {
		t.Errorf("sent %v, want keep_running only", got)
	}
	if out, err := run("shell-pm"); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	if got := last(); got["action"] != "list" || got["notify_on_exit"] != false {
		t.Errorf("sent %v, want a list request", got)
	}
}

func TestTunnelScriptKeepsText(t *testing.T) {
	run, last := scriptBridge(t, `{"result":"ok"}`)
	for _, text := range awkwardTexts {
		out, err := run("shell-tunnel", "start", "--port", text, "--protocol", text)
		want := map[string]any{"action": "start", "port": text, "protocol": text}
		if got := last(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v: %s\nsent %v", text, err, out, got)
		}
	}
}

func TestSkillScriptKeepsText(t *testing.T) {
	run, last := scriptBridge(t, `{"body":"path C:\\new"}`)
	for _, text := range awkwardTexts {
		out, err := run("shell-skill", "load", text)
		if got := last(); err != nil || !reflect.DeepEqual(got, map[string]any{"name": text}) {
			t.Errorf("%q: %v: %s\nsent %v", text, err, out, got)
			continue
		}
		if out != "path C:\\new\n" {
			t.Errorf("%q: output %q", text, out)
		}
	}
}

func TestHeartbeatLogScript(t *testing.T) {
	run, last := scriptBridge(t, `{"ok":true,"entries":[{"timestamp":"T2","role":"assistant","content":"did C:\\new\nand more"},{"timestamp":"T1","role":"user","kind":"deep","content":"x"}]}`)
	for _, c := range []struct {
		args []string
		want map[string]any
	}{
		{nil, map[string]any{"limit": 10.0, "full": false}},
		{[]string{"--limit", "3", "--full"}, map[string]any{"limit": 3.0, "full": true}},
	} {
		out, err := run("shell-heartbeat-log", c.args...)
		if got := last(); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v: %v: %s\nsent %v", c.args, err, out, got)
			continue
		}
		if !strings.Contains(out, "[T1] >>> DEEP HEARTBEAT\n  → did C:\\new\n  → and more\n") {
			t.Errorf("%v: output %q", c.args, out)
		}
	}
	// --limit is a number, never code.
	out, err := run("shell-heartbeat-log", "--limit", `1'+str(print('ran'))+'`)
	if got := last(); err == nil || got != nil || !strings.Contains(out, "--limit") {
		t.Errorf("bad limit: err %v, sent %v, output %q", err, got, out)
	}
}

// With no bridge to talk to, a script must say so and fail.
func TestScriptsReportUnreachableBridge(t *testing.T) {
	for script, args := range map[string][]string{
		"shell-schedule":      {"once", "--message", "m"},
		"shell-remember":      {"--content", "c"},
		"shell-task":          {"list"},
		"shell-pm":            {"list"},
		"shell-tunnel":        {"list"},
		"shell-heartbeat-log": {},
	} {
		cmd := exec.Command("../../skills/"+script+"/scripts/"+script, args...)
		cmd.Env = append(os.Environ(), "SHELL_BRIDGE_SOCK=/nonexistent/b.sock")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "bridge socket unreachable") {
			t.Errorf("%s: err %v, output %q", script, err, out)
		}
	}
}

func TestScriptsReportErrors(t *testing.T) {
	run, _ := scriptBridge(t, `{"error":"bad path C:\\new"}`)
	for script, args := range map[string][]string{
		"shell-schedule":      {"once", "--message", "m"},
		"shell-remember":      {"--content", "c"},
		"shell-pm":            {"list"},
		"shell-tunnel":        {"list"},
		"shell-heartbeat-log": {},
	} {
		out, err := run(script, args...)
		if err == nil || strings.TrimSpace(out) != `bad path C:\new` {
			t.Errorf("%s: err %v, output %q", script, err, out)
		}
	}
}
