package rpc

import (
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/transcript"
)

// newTaskServer returns a server for alpha_bot, with beta_bot as its peer.
func newTaskServer(t *testing.T) (*Server, *transcript.TaskStore) {
	t.Helper()
	return newTaskServerAt(t, filepath.Join(t.TempDir(), "tasks.db"))
}

func newTaskServerAt(t *testing.T, dbPath string) (*Server, *transcript.TaskStore) {
	t.Helper()
	ts, err := transcript.OpenTaskStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ts.CloseTaskStore() })
	return New(Config{
		SocketPath:  filepath.Join(t.TempDir(), "b.sock"),
		TaskStore:   ts,
		BotUsername: "alpha_bot",
		Agents: []config.PeerAgent{
			{Name: "alpha", BotUsername: "alpha_bot"},
			{Name: "beta", Aliases: []string{"bee"}, BotUsername: "beta_bot"},
		},
	}), ts
}

func postTask(t *testing.T, s *Server, body map[string]any) (int, map[string]any) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handleTask(w, httptest.NewRequest(http.MethodPost, "/task", strings.NewReader(string(b))))
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("response %q: %v", w.Body.String(), err)
	}
	return w.Code, out
}

func TestTaskCreateResolvesRecipient(t *testing.T) {
	for to, want := range map[string]string{
		"": "alpha_bot", "self": "alpha_bot",
		"beta": "beta_bot", "Bee": "beta_bot", "@BETA_BOT": "beta_bot",
	} {
		s, ts := newTaskServer(t)
		code, out := postTask(t, s, map[string]any{"action": "create", "to": to, "description": "d"})
		if code != http.StatusOK {
			t.Errorf("to %q: status %d %v", to, code, out)
			continue
		}
		got, err := ts.GetTask(out["task_id"].(string))
		if err != nil || got == nil || got.ToAgent != want {
			t.Errorf("to %q: stored %+v, %v; want to_agent %q", to, got, err, want)
		}
		// The event is what wakes the recipient, so it needs the same name.
		if ev, err := ts.ConsumeEvents(want); err != nil || len(ev) != 1 {
			t.Errorf("to %q: %d events for %s, %v; want 1", to, len(ev), want, err)
		}
	}
}

func TestTaskCreateRejectsUnknownRecipient(t *testing.T) {
	s, ts := newTaskServer(t)
	code, out := postTask(t, s, map[string]any{"action": "create", "to": "betta", "description": "d"})
	msg, _ := out["error"].(string)
	if code != http.StatusBadRequest || !strings.Contains(msg, "beta_bot") {
		t.Errorf("status %d error %q, want 400 naming the valid agents", code, msg)
	}
	if got, err := ts.RecentTasks(5); err != nil || len(got) != 0 {
		t.Errorf("stored %d tasks, %v; want none", len(got), err)
	}
}

// The script must hand every argument over unchanged, and show it unchanged.
func TestTaskScriptKeepsText(t *testing.T) {
	for _, bin := range []string{"python3", "curl"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	dbPath := filepath.Join(t.TempDir(), "tasks.db")
	s, ts := newTaskServerAt(t, dbPath)
	// Unix socket paths are limited to about 100 bytes; t.TempDir is longer
	// than that on macOS.
	dir, err := os.MkdirTemp("/tmp", "task")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "b.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("cannot listen on a unix socket here: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /task", s.handleTask)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	run := func(args ...string) (string, error) {
		cmd := exec.Command("../../skills/shell-task/scripts/shell-task", args...)
		cmd.Env = append(os.Environ(), "SHELL_BRIDGE_SOCK="+sock, "SHELL_CHAT_ID=0")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	for _, text := range []string{
		`it's the agents'`,
		`C:\new\table`,
		`ends with a backslash \`,
		`'''triple''' and """double"""`,
		"two\nlines, 中文 and $HOME `date`",
		`'''+__import__('os').getcwd()+'''`,
	} {
		out, err := run("create", "--to", "beta", "--description", text, "--context", text)
		if err != nil {
			t.Errorf("create %q: %v: %s", text, err, out)
			continue
		}
		id := strings.TrimSpace(strings.TrimPrefix(out, "Task created: "))
		got, err := ts.GetTask(id)
		if err != nil || got == nil {
			t.Errorf("create %q: no task %q: %v", text, id, err)
			continue
		}
		if got.Description != text || got.Context != text {
			t.Errorf("stored %q / %q, want %q", got.Description, got.Context, text)
		}
		if out, err := run("status", "--id", id); err != nil || !strings.Contains(out, "Description: "+text) {
			t.Errorf("status of %q: %v: %s", text, err, out)
		}
		if out, err := run("complete", "--id", id, "--result", text); err != nil {
			t.Errorf("complete %q: %v: %s", text, err, out)
		}
		if got, _ := ts.GetTask(id); got == nil || got.Result != text {
			t.Errorf("result stored as %+v, want %q", got, text)
		}
	}

	out, err := run("post", "--description", "it's open", "--context", "result goes to the ops chat")
	if err != nil {
		t.Fatalf("post: %v: %s", err, out)
	}
	id := strings.TrimSpace(strings.TrimPrefix(out, "Task posted to the board: "))
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"board"}, "Open: 1\n- " + id + " (from alpha_bot): it's open\nTaken: 0"},
		{[]string{"claim", "--id", id}, "is yours (from alpha_bot).\nDescription: it's open\nContext: result goes to the ops chat"},
		{[]string{"board"}, "Open: 0\nTaken: 1\n- " + id + " (held by alpha_bot for 0m, from alpha_bot): it's open"},
		{[]string{"release", "--id", id, "--reason", "can't"}, "back on the board"},
		{[]string{"status", "--id", id}, "To: anyone"},
	} {
		if out, err := run(step.args...); err != nil || !strings.Contains(out, step.want) {
			t.Errorf("%v: %v: %s; want %q", step.args, err, out, step.want)
		}
	}
	if out, err := run("complete", "--id", id, "--result", "r"); err == nil || !strings.Contains(out, "claim it first") {
		t.Errorf("complete without a claim: err %v, output %q", err, out)
	}

	// A task past its TTL is marked on the board and in the list, and stays.
	out, err = run("create", "--to", "self", "--description", "slow job", "--ttl", "30")
	if err != nil {
		t.Fatalf("create: %v: %s", err, out)
	}
	slow := strings.TrimSpace(strings.TrimPrefix(out, "Task created: "))
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE tasks SET updated_at = datetime('now', '-45 minutes') WHERE description = 'slow job'`); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{
		"board": "(waiting for alpha_bot for 45m, overdue, from alpha_bot): slow job",
		"list":  "- " + slow + " (self, overdue): slow job", // the whole id: complete and fail need it
	} {
		if out, err := run(args); err != nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v: %s; want %q", args, err, out, want)
		}
	}

	if out, err := run("create", "--to", "betta", "--description", "d"); err == nil || !strings.Contains(out, "beta_bot") {
		t.Errorf("unknown recipient: err %v, output %q; want a failure that lists beta_bot", err, out)
	}
}

func TestTaskBoardActions(t *testing.T) {
	alpha, ts := newTaskServer(t)
	alpha.notify = func(int64, int64, string) error {
		t.Error("the board wrote in a chat")
		return nil
	}
	beta := New(Config{SocketPath: "unused", TaskStore: ts, BotUsername: "beta_bot", Notify: alpha.notify})

	if code, _ := postTask(t, alpha, map[string]any{"action": "post"}); code != http.StatusBadRequest {
		t.Errorf("post without a description: status %d, want 400", code)
	}
	if code, _ := postTask(t, alpha, map[string]any{"action": "post", "to": "beta", "description": "d"}); code != http.StatusBadRequest {
		t.Errorf("post with a recipient: status %d, want 400", code)
	}
	_, out := postTask(t, alpha, map[string]any{"action": "post", "description": "open job", "chat_id": 7})
	id, _ := out["task_id"].(string)
	if id == "" {
		t.Fatalf("post returned %v", out)
	}
	if code, out := postTask(t, beta, map[string]any{"action": "claim", "task_id": id}); code != http.StatusOK || out["description"] != "open job" {
		t.Fatalf("claim: %d %v, want the task", code, out)
	}
	code, out := postTask(t, alpha, map[string]any{"action": "claim", "task_id": id})
	if msg, _ := out["error"].(string); code != http.StatusConflict || !strings.Contains(msg, "taken by beta_bot") {
		t.Errorf("second claim: %d %v, want 409 taken by beta_bot", code, out)
	}
	_, out = postTask(t, alpha, map[string]any{"action": "board"})
	if held, _ := out["held"].([]any); len(held) != 1 || held[0].(map[string]any)["to"] != "beta_bot" {
		t.Errorf("board %v, want one task held by beta_bot", out)
	}
	if code, _ := postTask(t, beta, map[string]any{"action": "release", "task_id": id}); code != http.StatusBadRequest {
		t.Errorf("release without a reason: status %d, want 400", code)
	}
	if code, out := postTask(t, beta, map[string]any{"action": "release", "task_id": id, "reason": "busy"}); code != http.StatusOK {
		t.Errorf("release: %d %v", code, out)
	}
	_, out = postTask(t, beta, map[string]any{"action": "claim", "task_id": id})
	if ctx, _ := out["context"].(string); !strings.Contains(ctx, "busy") {
		t.Errorf("claim returned context %q, want the release reason", ctx)
	}
	if code, out := postTask(t, beta, map[string]any{"action": "complete", "task_id": id, "result": "r"}); code != http.StatusOK {
		t.Errorf("complete: %d %v", code, out)
	}
}

// Notices about tasks between agents go to the chat's ops thread, and to the
// main thread of a chat that has none.
func TestTaskNoticesGoToOpsThread(t *testing.T) {
	const opsChat, plainChat, opsThread = int64(-100), int64(-200), int64(1500000000000000001)
	for chat, want := range map[int64]int64{opsChat: opsThread, plainChat: 0} {
		s, _ := newTaskServer(t)
		var cfg config.Config
		if err := json.Unmarshal([]byte(`{"agent":{"ops_threads":{"-100":1500000000000000001}}}`), &cfg); err != nil {
			t.Fatal(err)
		}
		s.opsThreads = cfg.Agent.OpsThreads
		var got []int64
		s.notify = func(chatID, threadID int64, _ string) error {
			if chatID != chat {
				t.Errorf("notice sent to chat %d, want %d", chatID, chat)
			}
			got = append(got, threadID)
			return nil
		}
		for _, end := range []string{"complete", "fail"} {
			_, out := postTask(t, s, map[string]any{"action": "create", "to": "beta", "description": "d", "chat_id": chat})
			if code, out := postTask(t, s, map[string]any{"action": end, "task_id": out["task_id"], "result": "r"}); code != http.StatusOK {
				t.Fatalf("%s: %d %v", end, code, out)
			}
		}
		if len(got) != 4 {
			t.Fatalf("chat %d: %d notices, want 4", chat, len(got))
		}
		for _, th := range got {
			if th != want {
				t.Errorf("chat %d: notice in thread %d, want %d", chat, th, want)
			}
		}
	}
}

// The notices in chat are cut by characters: cut by bytes, a Chinese text can
// end in half a character.
func TestTaskNoticesCutWholeCharacters(t *testing.T) {
	s, _ := newTaskServer(t)
	var sent []string
	s.notify = func(_, _ int64, msg string) error { sent = append(sent, msg); return nil }
	long := "a" + strings.Repeat("字", 100)
	_, out := postTask(t, s, map[string]any{"action": "create", "to": "beta", "description": long, "chat_id": 5})
	id, _ := out["task_id"].(string)
	s.botUsername = "beta_bot"
	if code, out := postTask(t, s, map[string]any{"action": "complete", "task_id": id, "result": long}); code != http.StatusOK {
		t.Fatalf("complete returned %d: %v", code, out)
	}
	if len(sent) != 2 {
		t.Fatalf("sent %d notices, want 2: %q", len(sent), sent)
	}
	for _, msg := range sent {
		if !strings.HasSuffix(msg, ": a"+strings.Repeat("字", 79)+"...") {
			t.Errorf("notice is not cut to 80 whole characters: %q", msg)
		}
	}
}
