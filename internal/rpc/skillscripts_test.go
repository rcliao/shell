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
		cmd.Env = append(os.Environ(), "SHELL_BRIDGE_SOCK="+sock, "SHELL_CHAT_ID=7")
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

func TestScriptsReportErrors(t *testing.T) {
	run, _ := scriptBridge(t, `{"error":"bad path C:\\new"}`)
	for script, args := range map[string][]string{
		"shell-schedule": {"once", "--message", "m"},
		"shell-remember": {"--content", "c"},
	} {
		out, err := run(script, args...)
		if err == nil || strings.TrimSpace(out) != `bad path C:\new` {
			t.Errorf("%s: err %v, output %q", script, err, out)
		}
	}
}
