package rpc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/apps"
	"github.com/rcliao/shell/internal/apps/appstest"
	"github.com/rcliao/shell/internal/store"
)

func newAppServer(t *testing.T, base string) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	mgr := apps.New(apps.Config{
		Hostname: "apps.example.com", Store: st,
		Host:    &apps.Host{Base: base, Agent: appstest.Agent, Token: appstest.Token, Client: &http.Client{Timeout: 5 * time.Second}},
		People:  map[string]string{"one@example.com": "one"},
		Deliver: func(int64, int64, string) error { return nil },
	})
	t.Cleanup(mgr.Shutdown)
	return New(Config{SocketPath: filepath.Join(t.TempDir(), "b.sock"), AppsMgr: mgr, Store: st})
}

func callApp(t *testing.T, s *Server, req AppRequest) (int, string) {
	t.Helper()
	raw, _ := json.Marshal(req)
	rec := httptest.NewRecorder()
	s.handleApp(rec, httptest.NewRequest("POST", "/app", bytes.NewReader(raw)))
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	text, _ := out["result"].(string)
	if text == "" {
		text, _ = out["error"].(string)
	}
	return rec.Code, text
}

func appFolder(t *testing.T, manifest string) string {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "site"), 0o755)
	os.WriteFile(filepath.Join(dir, "app.json"), []byte(manifest), 0o644)
	os.WriteFile(filepath.Join(dir, "site", "index.html"), []byte("<h1>hello home</h1>"), 0o644)
	return dir
}

func TestAppToolLifecycle(t *testing.T) {
	h := appstest.Start(t)
	s := newAppServer(t, h.URL)

	if code, text := callApp(t, s, AppRequest{Action: "list"}); code != 200 || !strings.Contains(text, "No apps") {
		t.Errorf("empty list = %d %q", code, text)
	}
	dir := appFolder(t, `{"name": "hello", "static": "site"}`)
	dir, _ = filepath.EvalSymlinks(dir) // the list shows the folder's real path
	code, text := callApp(t, s, AppRequest{Action: "deploy", Dir: dir, ChatID: 42})
	if code != 200 || !strings.Contains(text, "https://apps.example.com/one/hello/") || !strings.Contains(text, "1 files uploaded") {
		t.Fatalf("deploy = %d %q", code, text)
	}
	if code, body := h.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 200 || !strings.Contains(body, "hello home") {
		t.Errorf("page = %d %q", code, body)
	}
	if code, text := callApp(t, s, AppRequest{Action: "list"}); code != 200 || !strings.Contains(text, "hello — https://apps.example.com/one/hello/ — served — "+dir) {
		t.Errorf("list = %d %q", code, text)
	}

	if code, text := callApp(t, s, AppRequest{Action: "data_put", Name: "hello", Key: "plan", Value: `{"days":3}`}); code != 200 || !strings.Contains(text, `"by":"agent"`) {
		t.Errorf("data_put = %d %q", code, text)
	}
	if code, text := callApp(t, s, AppRequest{Action: "data_get", Name: "hello", Key: "plan"}); code != 200 || !strings.Contains(text, `"days":3`) {
		t.Errorf("data_get = %d %q", code, text)
	}
	if code, text := callApp(t, s, AppRequest{Action: "data_list", Name: "hello"}); code != 200 || !strings.Contains(text, `"key":"plan"`) {
		t.Errorf("data_list = %d %q", code, text)
	}
	if code, _ := callApp(t, s, AppRequest{Action: "data_get", Name: "hello", Key: "missing"}); code != 404 {
		t.Errorf("data_get of a missing key = %d, want 404", code)
	}
	if code, text := callApp(t, s, AppRequest{Action: "data_put", Name: "hello", Key: "plan", Value: "not json"}); code != 400 || !strings.Contains(text, "JSON") {
		t.Errorf("data_put with a bad value = %d %q", code, text)
	}

	if code, text := callApp(t, s, AppRequest{Action: "stop", Name: "hello"}); code != 200 || !strings.Contains(text, "stopped") {
		t.Errorf("stop = %d %q", code, text)
	}
	if code, _ := h.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 503 {
		t.Errorf("stopped app answered %d", code)
	}
	if code, _ := callApp(t, s, AppRequest{Action: "start", Name: "hello"}); code != 200 {
		t.Errorf("start = %d", code)
	}
	if code, text := callApp(t, s, AppRequest{Action: "remove", Name: "hello"}); code != 200 || !strings.Contains(text, "removed") {
		t.Errorf("remove = %d %q", code, text)
	}
	if code, _ := h.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 404 {
		t.Errorf("removed app answered %d", code)
	}
}

// A background turn (chat 0) may update a published app. Its events keep
// going to the chat and thread it was deployed from.
func TestAppRedeployWithoutChatKeepsItsChat(t *testing.T) {
	h := appstest.Start(t)
	s := newAppServer(t, h.URL)
	dir := appFolder(t, `{"name": "hello", "static": "site"}`)

	if code, text := callApp(t, s, AppRequest{Action: "deploy", Dir: dir, ChatID: 42, ThreadID: 7}); code != 200 {
		t.Fatalf("first deploy = %d %q", code, text)
	}
	os.WriteFile(filepath.Join(dir, "site", "index.html"), []byte("<h1>second</h1>"), 0o644)
	code, text := callApp(t, s, AppRequest{Action: "deploy", Dir: dir})
	if code != 200 || !strings.Contains(text, "1 files uploaded") || !strings.Contains(text, "still go to the chat") {
		t.Fatalf("redeploy without a chat = %d %q", code, text)
	}
	if _, body := h.Do(t, "one@example.com", "GET", "/one/hello/", ""); !strings.Contains(body, "second") {
		t.Errorf("page after the redeploy = %q", body)
	}
	app, err := s.store.GetApp("hello")
	if err != nil || app == nil {
		t.Fatalf("GetApp = %v, %v", app, err)
	}
	if app.ChatID != 42 || app.ThreadID != 7 {
		t.Errorf("app reports to chat %d thread %d, want 42 and 7", app.ChatID, app.ThreadID)
	}

	// Another folder still can't take the name, chat or not.
	if code, _ := callApp(t, s, AppRequest{Action: "deploy", Dir: appFolder(t, `{"name": "hello", "static": "site"}`)}); code != 409 {
		t.Errorf("same name from another folder without a chat = %d, want 409", code)
	}
}

func TestAppToolErrors(t *testing.T) {
	h := appstest.Start(t)
	s := newAppServer(t, h.URL)

	for name, c := range map[string]struct {
		req  AppRequest
		code int
		want string
	}{
		"deploy without dir":  {AppRequest{Action: "deploy", ChatID: 42}, 400, "needs dir"},
		"deploy without chat": {AppRequest{Action: "deploy", Dir: appFolder(t, `{"name": "a", "static": "site"}`)}, 400, "needs a chat"},
		"backend in manifest": {AppRequest{Action: "deploy", ChatID: 42, Dir: appFolder(t, `{"name": "a", "static": "site", "backend": {"command": "x"}}`)}, 400, "not supported"},
		"stop without name":   {AppRequest{Action: "stop"}, 400, "needs name"},
		"stop unknown":        {AppRequest{Action: "stop", Name: "nothing"}, 404, "shell_app(action=\"list\")"},
		"data without key":    {AppRequest{Action: "data_get", Name: "x"}, 400, "needs key"},
		"unknown action":      {AppRequest{Action: "logs", Name: "x"}, 400, "unknown action"},
	} {
		if code, text := callApp(t, s, c.req); code != c.code || !strings.Contains(text, c.want) {
			t.Errorf("%s = %d %q, want %d containing %q", name, code, text, c.code, c.want)
		}
	}

	// A name belongs to the folder that deployed it.
	if code, _ := callApp(t, s, AppRequest{Action: "deploy", ChatID: 42, Dir: appFolder(t, `{"name": "hello", "static": "site"}`)}); code != 200 {
		t.Fatalf("deploy = %d", code)
	}
	if code, _ := callApp(t, s, AppRequest{Action: "deploy", ChatID: 42, Dir: appFolder(t, `{"name": "hello", "static": "site"}`)}); code != 409 {
		t.Errorf("same name from another folder = %d, want 409", code)
	}

	// The host being unreachable is the owner's problem, and says so.
	down := newAppServer(t, "http://127.0.0.1:1")
	code, text := callApp(t, down, AppRequest{Action: "deploy", ChatID: 42, Dir: appFolder(t, `{"name": "hello", "static": "site"}`)})
	if code != 502 || !strings.Contains(text, "could not be reached") {
		t.Errorf("deploy with the host down = %d %q", code, text)
	}

	if code, text := callApp(t, down, AppRequest{Action: "list"}); code != 200 {
		t.Errorf("list with the host down = %d %q; it needs no host", code, text)
	}

	off := New(Config{SocketPath: filepath.Join(t.TempDir(), "b.sock")})
	if code, text := callApp(t, off, AppRequest{Action: "list"}); code != 503 || !strings.Contains(text, "not enabled") {
		t.Errorf("apps off = %d %q", code, text)
	}
}
