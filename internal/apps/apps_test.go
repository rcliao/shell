package apps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/apps/appstest"
	"github.com/rcliao/shell/internal/store"
)

type turns struct {
	mu      sync.Mutex
	prompts []string
	places  [][2]int64
	fail    bool
}

func (a *turns) deliver(chat, thread int64, prompt string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return errors.New("chat unreachable")
	}
	a.prompts = append(a.prompts, prompt)
	a.places = append(a.places, [2]int64{chat, thread})
	return nil
}

func (a *turns) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.prompts...)
}

func (a *turns) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := a.all(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("wanted %d event turns, got %d: %q", n, len(a.all()), a.all())
	return nil
}

var people = map[string]string{"one@example.com": "one", "two@example.com": "two"}

type env struct {
	host  *appstest.Host
	store *store.Store
	mgr   *Manager
	turns *turns
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func newManager(t *testing.T, h *appstest.Host, st *store.Store, tr *turns) *Manager {
	m := New(Config{
		Hostname: "apps.example.com", Store: st,
		Host:   &Host{Base: h.URL, Agent: appstest.Agent, Token: appstest.Token},
		People: people, Deliver: tr.deliver,
		Quiet: 40 * time.Millisecond, MaxWait: 300 * time.Millisecond,
	})
	t.Cleanup(m.Shutdown)
	return m
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := appstest.Start(t)
	e := &env{host: h, store: newStore(t), turns: &turns{}}
	e.mgr = newManager(t, h, e.store, e.turns)
	return e
}

// writeApp writes an app folder: app.json and files under site/.
func writeApp(t *testing.T, manifest string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "app.json"), manifest)
	for name, body := range files {
		write(t, filepath.Join(dir, "site", name), body)
	}
	return dir
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

var ctx = context.Background()

const helloManifest = `{"name": "hello", "static": "site"}`

func TestAppDeployPublishes(t *testing.T) {
	e := newEnv(t)
	dir := writeApp(t, helloManifest, map[string]string{
		"index.html": "<h1>hello home</h1>", "app.js": "console.log(1)", "img/a b.txt": "spaced", ".secret": "hidden",
	})
	write(t, filepath.Join(dir, "notes.txt"), "beside the static folder")

	res, err := e.mgr.Deploy(ctx, dir, 42, 7)
	if err != nil {
		t.Fatal(err)
	}
	if res.URL != "https://apps.example.com/one/hello/" || res.Uploaded != 3 || res.Skipped != 1 || res.Redeploy {
		t.Errorf("first deploy = %+v", res)
	}
	if code, body := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 200 || !strings.Contains(body, "hello home") {
		t.Errorf("page = %d %q", code, body)
	}
	if code, body := e.host.Do(t, "two@example.com", "GET", "/one/hello/img/a%20b.txt", ""); code != 200 || body != "spaced" {
		t.Errorf("file with a space = %d %q", code, body)
	}
	if code, body := e.host.Do(t, "two@example.com", "GET", "/one/hello/_shell/whoami", ""); code != 200 || !strings.Contains(body, `"user":"two"`) {
		t.Errorf("whoami = %d %q", code, body)
	}
	for path, as := range map[string]string{"/one/hello/": "", "/one/hello/.secret": "one@example.com", "/one/hello/notes.txt": "one@example.com", "/one/hello/app.json": "one@example.com"} {
		if code, body := e.host.Do(t, as, "GET", path, ""); code == 200 || strings.Contains(body, "hidden") || strings.Contains(body, "beside") {
			t.Errorf("GET %s as %q = %d %q, want it refused", path, as, code, body)
		}
	}
	if code, _ := e.host.Do(t, "stranger@example.com", "GET", "/one/hello/", ""); code != 403 {
		t.Errorf("someone not on the list got %d, want 403", code)
	}

	// A redeploy sends only what changed and takes away what is gone.
	write(t, filepath.Join(dir, "site", "index.html"), "<h1>second version</h1>")
	os.Remove(filepath.Join(dir, "site", "app.js"))
	res, err = e.mgr.Deploy(ctx, dir, 42, 7)
	if err != nil {
		t.Fatal(err)
	}
	if res.Uploaded != 1 || res.Unchanged != 1 || res.Removed != 1 || !res.Redeploy || res.Moved {
		t.Errorf("redeploy = %+v, want 1 uploaded, 1 unchanged, 1 removed", res)
	}
	if _, body := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); !strings.Contains(body, "second version") {
		t.Errorf("page after redeploy = %q", body)
	}
	if code, _ := e.host.Do(t, "one@example.com", "GET", "/one/hello/app.js", ""); code != 404 {
		t.Errorf("deleted file still served: %d", code)
	}
	if res, _ = e.mgr.Deploy(ctx, dir, 43, 0); !res.Moved {
		t.Error("a deploy from another chat must say the reports moved")
	}
}

func TestAppDeployRefusals(t *testing.T) {
	e := newEnv(t)
	files := map[string]string{"index.html": "x"}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	write(t, outside, "from elsewhere on the machine")

	cases := map[string]struct {
		dir  func() string
		want string
	}{
		"backend": {func() string {
			return writeApp(t, `{"name": "a", "static": "site", "backend": {"command": "python3 server.py"}}`, files)
		}, `"backend" is not supported`},
		"no static":      {func() string { return writeApp(t, `{"name": "a"}`, files) }, `needs "static"`},
		"static is root": {func() string { return writeApp(t, `{"name": "a", "static": "."}`, files) }, "not the folder itself"},
		"bad name":       {func() string { return writeApp(t, `{"name": "A B", "static": "site"}`, files) }, `"name" must be`},
		"unknown field":  {func() string { return writeApp(t, `{"name": "a", "static": "site", "port": 1}`, files) }, "unknown field"},
		"unknown viewer": {func() string { return writeApp(t, `{"name": "a", "static": "site", "viewers": ["three"]}`, files) }, "not a known person"},
		"no index":       {func() string { return writeApp(t, `{"name": "a", "static": "site"}`, map[string]string{"x.html": "x"}) }, "no index.html"},
		"symlink": {func() string {
			dir := writeApp(t, `{"name": "a", "static": "site"}`, files)
			if err := os.Symlink(outside, filepath.Join(dir, "site", "link.txt")); err != nil {
				t.Fatal(err)
			}
			return dir
		}, "symlink"},
		"odd file name": {func() string {
			return writeApp(t, `{"name": "a", "static": "site"}`, map[string]string{"index.html": "x", "a#b.txt": "x"})
		}, "cannot be published"},
		"relative dir": {func() string { return "relative/folder" }, "absolute path"},
	}
	for name, c := range cases {
		res, err := e.mgr.Deploy(ctx, c.dir(), 42, 0)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, c.want)
		}
		if res.Name != "" {
			t.Errorf("%s: a refused deploy must not register the app", name)
		}
	}
	if _, err := e.mgr.Deploy(ctx, writeApp(t, helloManifest, files), 0, 0); err == nil {
		t.Error("a deploy without a chat must be refused")
	}
	// Nothing of a refused deploy reached the host.
	if held, err := e.mgr.cfg.Host.Apps(ctx); err != nil || len(held) != 0 {
		t.Errorf("host holds %v (err %v) after refused deploys, want nothing", held, err)
	}

	// A name belongs to the folder that deployed it.
	if _, err := e.mgr.Deploy(ctx, writeApp(t, helloManifest, files), 42, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mgr.Deploy(ctx, writeApp(t, helloManifest, map[string]string{"index.html": "impostor"}), 42, 0); !errors.Is(err, ErrNameTaken) {
		t.Errorf("same name from another folder: %v, want ErrNameTaken", err)
	}
	if _, body := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); body != "x" {
		t.Errorf("the first app's page was replaced: %q", body)
	}
}

func TestAppViewersStopRemove(t *testing.T) {
	e := newEnv(t)
	dir := writeApp(t, `{"name": "hello", "static": "site", "viewers": ["one"]}`, map[string]string{"index.html": "private page"})
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err != nil {
		t.Fatal(err)
	}
	if code, body := e.host.Do(t, "two@example.com", "GET", "/one/hello/", ""); code != 403 || strings.Contains(body, "private page") {
		t.Errorf("non-viewer got %d %q", code, body)
	}
	if code, _ := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 200 {
		t.Errorf("viewer got %d", code)
	}

	if err := e.mgr.Stop(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 503 {
		t.Errorf("stopped app answered %d, want 503", code)
	}
	if code, _ := e.host.Do(t, "two@example.com", "GET", "/one/hello/", ""); code != 403 {
		t.Errorf("stopping must not drop the viewers rule: non-viewer got %d", code)
	}
	if list, _ := e.mgr.List(); len(list) != 1 || list[0].App.Wanted != store.AppStopped {
		t.Errorf("list after stop = %+v", list)
	}
	if err := e.mgr.Start(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 200 {
		t.Errorf("started app answered %d", code)
	}

	e.host.Do(t, "one@example.com", "PUT", "/one/hello/_shell/data/k", "1")
	if err := e.mgr.Remove(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.host.Do(t, "one@example.com", "GET", "/one/hello/", ""); code != 404 {
		t.Errorf("removed app answered %d, want 404", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "site", "index.html")); err != nil {
		t.Errorf("remove touched the local folder: %v", err)
	}
	for _, err := range []error{e.mgr.Stop(ctx, "hello"), e.mgr.Start(ctx, "hello"), e.mgr.Remove(ctx, "hello")} {
		if !errors.Is(err, ErrNoApp) {
			t.Errorf("on a removed app: %v, want ErrNoApp", err)
		}
	}
	// A new app of the same name starts empty.
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.host.Do(t, "one@example.com", "GET", "/one/hello/_shell/data/k", ""); code != 404 {
		t.Errorf("data survived a remove: %d", code)
	}
}

// failPaths fails requests whose path contains a marker, while on.
type failPaths struct {
	mu     sync.Mutex
	marker string
	on     bool
	before func() // run once, before the first matching request
}

func (f *failPaths) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	hit := strings.Contains(r.URL.Path, f.marker) && r.Method == "PUT"
	on, before := f.on, f.before
	if hit {
		f.before = nil
	}
	f.mu.Unlock()
	if hit && before != nil {
		before()
	}
	if hit && on {
		return nil, errors.New("connection dropped")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A redeploy that opens a private app to more people must not show them the
// old, private page when the upload stops halfway.
func TestAppDeployWidensViewersLast(t *testing.T) {
	e := newEnv(t)
	dir := writeApp(t, `{"name": "hello", "static": "site", "viewers": ["one"]}`, map[string]string{"index.html": "private for one"})
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err != nil {
		t.Fatal(err)
	}
	fp := &failPaths{marker: "/files/", on: true}
	e.mgr.cfg.Host.Client = &http.Client{Transport: fp}
	write(t, filepath.Join(dir, "app.json"), helloManifest)
	write(t, filepath.Join(dir, "site", "index.html"), "for everyone")
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err == nil {
		t.Fatal("the upload was cut off; deploy must say so")
	}
	if code, body := e.host.Do(t, "two@example.com", "GET", "/one/hello/", ""); code != 403 || strings.Contains(body, "private") {
		t.Errorf("after a failed widening deploy, person two got %d %q; want still 403", code, body)
	}
	fp.mu.Lock()
	fp.on = false
	fp.mu.Unlock()
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err != nil {
		t.Fatal(err)
	}
	if code, body := e.host.Do(t, "two@example.com", "GET", "/one/hello/", ""); code != 200 || body != "for everyone" {
		t.Errorf("after the finished deploy, person two got %d %q", code, body)
	}

	// Narrowing applies before the files, and at once.
	write(t, filepath.Join(dir, "app.json"), `{"name": "hello", "static": "site", "viewers": ["one"]}`)
	write(t, filepath.Join(dir, "site", "index.html"), "private again")
	fp.mu.Lock()
	fp.on = true
	fp.mu.Unlock()
	e.mgr.Deploy(ctx, dir, 42, 0)
	if code, _ := e.host.Do(t, "two@example.com", "GET", "/one/hello/", ""); code != 403 {
		t.Errorf("after a failed narrowing deploy, person two got %d; want 403 already", code)
	}
}

// A file swapped for a link, or edited, between the check and the upload is
// not published.
func TestAppDeployFileChangedMidway(t *testing.T) {
	e := newEnv(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	write(t, outside, "SECRET0123")
	// Uploads go a.txt, notes.txt, index.html: the swap happens while a.txt
	// is on its way, after the scan and before notes.txt is read.
	dir := writeApp(t, helloManifest, map[string]string{"a.txt": "first", "index.html": "x", "notes.txt": "public notes"})
	notes := filepath.Join(dir, "site", "notes.txt")
	e.mgr.cfg.Host.Client = &http.Client{Transport: &failPaths{marker: "/files/", before: func() {
		os.Remove(notes)
		os.Symlink(outside, notes)
	}}}
	_, err := e.mgr.Deploy(ctx, dir, 42, 0)
	if _, body := e.host.Do(t, "one@example.com", "GET", "/one/hello/notes.txt", ""); strings.Contains(body, "SECRET") {
		t.Fatalf("a file from outside the folder was published: %q", body)
	}
	if err == nil || !strings.Contains(err.Error(), "deploy again") {
		t.Errorf("deploy err = %v, want it to say the file changed", err)
	}

	os.Remove(notes)
	write(t, notes, "public notes")
	write(t, filepath.Join(dir, "site", "a.txt"), "first, changed") // so a.txt is uploaded before notes.txt again
	e.mgr.cfg.Host.Client = &http.Client{Transport: &failPaths{marker: "/files/", before: func() { write(t, notes, "edited meanwhile") }}}
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Errorf("deploy with an edit midway: %v, want it refused", err)
	}
}

// One folder keeps its name whichever path leads to it, and a redeploy of a
// stopped app says it is served again.
func TestAppDeploySamePlace(t *testing.T) {
	e := newEnv(t)
	dir := writeApp(t, helloManifest, map[string]string{"index.html": "x"})
	if _, err := e.mgr.Deploy(ctx, dir, 42, 0); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mgr.Deploy(ctx, alias, 42, 0); err != nil {
		t.Errorf("the same folder by another path was refused: %v", err)
	}
	if err := e.mgr.Stop(ctx, "hello"); err != nil {
		t.Fatal(err)
	}
	if res, err := e.mgr.Deploy(ctx, dir, 42, 0); err != nil || !res.Restarted {
		t.Errorf("redeploy of a stopped app = %+v, %v; want Restarted", res, err)
	}
}

// More events than one turn lists: every one is listed in some turn.
func TestAppEventsAllListed(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	for i := 0; i < 70; i++ {
		if _, err := e.store.AddAppEvent(store.AppEvent{UID: fmt.Sprintf("u%d", i), App: "hello", By: "one", Kind: "tap", Text: fmt.Sprintf("event-%d.", i), ChatID: 42}); err != nil {
			t.Fatal(err)
		}
	}
	e.mgr.events.noted("hello")
	got := strings.Join(e.turns.wait(t, 3), "\n")
	for i := 0; i < 70; i++ {
		if n := strings.Count(got, fmt.Sprintf("event-%d.", i)); n != 1 {
			t.Fatalf("event %d listed %d times across the turns, want once", i, n)
		}
	}
	if !strings.Contains(got, "(40 more follow in the next report)") {
		t.Errorf("the first turn does not say more follow")
	}
}

// A turn that ran while the daemon was stopping may have been killed: its
// events are reported again after the restart.
func TestAppEventsNotMarkedWhileStopping(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	slow := &turns{}
	started := make(chan struct{})
	release := make(chan struct{})
	m := New(Config{
		Hostname: "apps.example.com", Store: e.store, Host: e.mgr.cfg.Host, People: people,
		Deliver: func(c, th int64, p string) error { close(started); <-release; return slow.deliver(c, th, p) },
		Quiet:   20 * time.Millisecond, MaxWait: 100 * time.Millisecond,
	})
	if _, err := e.store.AddAppEvent(store.AppEvent{UID: "u1", App: "hello", By: "one", Kind: "tap", Text: "during the stop", ChatID: 42}); err != nil {
		t.Fatal(err)
	}
	m.events.noted("hello")
	<-started
	m.Shutdown()
	close(release)
	time.Sleep(100 * time.Millisecond)
	if n, _ := e.store.CountPendingAppEvents("hello"); n != 1 {
		t.Fatalf("%d events pending after a turn that ran during shutdown, want 1", n)
	}
	e.mgr.events.recover()
	if got := e.turns.wait(t, 1); !strings.Contains(got[0], "during the stop") {
		t.Errorf("after the restart: %q", got)
	}
}

func deployHello(t *testing.T, e *env) {
	t.Helper()
	if _, err := e.mgr.Deploy(ctx, writeApp(t, helloManifest, map[string]string{"index.html": "x"}), 42, 7); err != nil {
		t.Fatal(err)
	}
}

func postEvent(t *testing.T, e *env, as, body string) {
	t.Helper()
	if code, out := e.host.Do(t, as, "POST", "/one/hello/_shell/event", body, "Sec-Fetch-Site", "same-origin"); code != 202 {
		t.Fatalf("event post = %d %s", code, out)
	}
}

func TestAppEventsReachAgent(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	postEvent(t, e, "one@example.com", `{"kind":"decide","text":"day 1: hotel A"}`)
	postEvent(t, e, "two@example.com", `{"kind":"wave"}`)
	// Another site cannot post in a logged-in person's name.
	if code, _ := e.host.Do(t, "one@example.com", "POST", "/one/hello/_shell/event", `{"kind":"forged"}`, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Errorf("cross-site post = %d, want 403", code)
	}

	if err := e.mgr.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got := e.turns.wait(t, 1)
	want := "[App \"hello\": 2 new events from its page\n- one decide: \"day 1: hotel A\"\n- two wave\n"
	if !strings.HasPrefix(got[0], want) || strings.Contains(got[0], "forged") {
		t.Errorf("turn = %q\nwant prefix %q", got[0], want)
	}
	if e.turns.places[0] != [2]int64{42, 7} {
		t.Errorf("turn went to %v, want the chat and thread that deployed the app", e.turns.places[0])
	}
	// The host dropped what was fetched, and a second poll reports nothing twice.
	if left, _ := e.mgr.cfg.Host.Events(ctx); len(left) != 0 {
		t.Errorf("host still holds %d events after the poll", len(left))
	}
	if err := e.mgr.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if n := len(e.turns.all()); n != 1 {
		t.Errorf("%d turns, want 1", n)
	}
}

// failAck fails the first acknowledgement, as a dropped connection would.
type failAck struct {
	mu     sync.Mutex
	failed bool
}

func (f *failAck) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/events/ack") && !f.failed {
		f.failed = true
		return nil, errors.New("connection dropped")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestAppEventsOnceWhenAckFails(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	e.mgr.cfg.Host.Client = &http.Client{Transport: &failAck{}}
	postEvent(t, e, "one@example.com", `{"kind":"tap","text":"only once"}`)

	if err := e.mgr.PollOnce(ctx); err == nil {
		t.Fatal("a failed acknowledgement must be an error")
	}
	if left, _ := e.mgr.cfg.Host.Events(ctx); len(left) != 1 {
		t.Fatalf("host holds %d events after a failed ack, want it kept", len(left))
	}
	if err := e.mgr.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got := e.turns.wait(t, 1)
	time.Sleep(150 * time.Millisecond)
	if all := e.turns.all(); len(all) != 1 || strings.Count(got[0], "only once") != 1 || !strings.Contains(got[0], "1 new event ") {
		t.Errorf("turns = %q, want the event reported exactly once", all)
	}
}

// What people do while the daemon is down waits on the host, and what the
// daemon fetched but had not reported waits in its own store.
func TestAppEventsSurviveRestart(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)

	// Fetched, but the chat cannot be reached before the daemon stops.
	e.turns.fail = true
	postEvent(t, e, "one@example.com", `{"kind":"tap","text":"before the restart"}`)
	if err := e.mgr.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	e.mgr.Shutdown()

	// Done while no daemon runs.
	postEvent(t, e, "two@example.com", `{"kind":"tap","text":"while it was down"}`)

	after := &turns{}
	m2 := newManager(t, e.host, e.store, after)
	m2.Recover()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if all := strings.Join(after.all(), "\n"); strings.Contains(all, "before the restart") && strings.Contains(all, "while it was down") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("after the restart the agent heard %q, want both events", after.all())
}

func TestAppEventsUnknownAppDoesNotBlock(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	// An app the host has but this daemon has no record of.
	if err := e.mgr.cfg.Host.PutApp(ctx, "ghost", nil, store.AppRunning); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.host.Do(t, "one@example.com", "POST", "/one/ghost/_shell/event", `{"kind":"lost"}`); code != 202 {
		t.Fatalf("event post = %d", code)
	}
	postEvent(t, e, "one@example.com", `{"kind":"tap","text":"still arrives"}`)
	if err := e.mgr.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.turns.wait(t, 1); !strings.Contains(got[0], "still arrives") || strings.Contains(got[0], "lost") {
		t.Errorf("turn = %q", got[0])
	}
	if left, _ := e.mgr.cfg.Host.Events(ctx); len(left) != 0 {
		t.Errorf("host still holds %d events", len(left))
	}
}

// A stream of taps must not postpone the report forever.
func TestAppEventsMaxWait(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	start := time.Now()
	stop := time.After(700 * time.Millisecond)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-stop:
			t.Fatal("no turn while events kept arriving")
		case <-tick.C:
		}
		if _, err := e.store.AddAppEvent(store.AppEvent{UID: "u" + string(rune('a'+i)), App: "hello", By: "one", Kind: "tap", ChatID: 42}); err != nil {
			t.Fatal(err)
		}
		e.mgr.events.noted("hello")
		if len(e.turns.all()) > 0 {
			if d := time.Since(start); d > 600*time.Millisecond {
				t.Errorf("first turn after %v, want it near the 300ms maximum wait", d)
			}
			return
		}
	}
}

func TestAppDataFromAgent(t *testing.T) {
	e := newEnv(t)
	deployHello(t, e)
	e.host.Do(t, "two@example.com", "PUT", "/one/hello/_shell/data/picks/day1", `{"hotel":"A"}`)

	out, err := e.mgr.Data(ctx, "hello", "list", "picks/", "")
	if err != nil || !strings.Contains(out, `"key":"picks/day1"`) || !strings.Contains(out, `"by":"two"`) {
		t.Errorf("list = %q, %v", out, err)
	}
	if out, err = e.mgr.Data(ctx, "hello", "put", "plan/day 1", `{"stops":3}`); err == nil {
		t.Errorf("a key with a space was accepted: %q", out)
	}
	if out, err = e.mgr.Data(ctx, "hello", "put", "plan/day1", `{"stops":3}`); err != nil || !strings.Contains(out, `"by":"agent"`) {
		t.Errorf("put = %q, %v", out, err)
	}
	if code, body := e.host.Do(t, "one@example.com", "GET", "/one/hello/_shell/data/plan/day1", ""); code != 200 || !strings.Contains(body, `"stops":3`) {
		t.Errorf("page reads the agent's value: %d %q", code, body)
	}
	if out, err = e.mgr.Data(ctx, "hello", "get", "picks/day1", ""); err != nil || !strings.Contains(out, `"hotel":"A"`) {
		t.Errorf("get = %q, %v", out, err)
	}
	if _, err = e.mgr.Data(ctx, "hello", "delete", "picks/day1", ""); err != nil {
		t.Error(err)
	}
	var he *HostError
	if _, err = e.mgr.Data(ctx, "hello", "get", "picks/day1", ""); !errors.As(err, &he) || he.Status != 404 {
		t.Errorf("get after delete: %v, want a 404 from the host", err)
	}
	if _, err = e.mgr.Data(ctx, "nothing", "list", "", ""); !errors.Is(err, ErrNoApp) {
		t.Errorf("data of an unknown app: %v", err)
	}
}

func TestHostErrors(t *testing.T) {
	h := appstest.Start(t)
	var he *HostError

	wrong := &Host{Base: h.URL, Agent: appstest.Agent, Token: "not-the-token-not-the-token-00"}
	if _, err := wrong.Apps(ctx); !errors.As(err, &he) || he.Status != 401 {
		t.Errorf("wrong token: %v, want 401", err)
	}
	other := &Host{Base: h.URL, Agent: "two", Token: appstest.Token}
	if _, err := other.Apps(ctx); !errors.As(err, &he) || he.Status != 401 {
		t.Errorf("one agent's token for another agent: %v, want 401", err)
	}

	// A login page in front of the admin address must read as a setup problem.
	loginPage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html>Sign in</html>"))
	}))
	defer loginPage.Close()
	behind := &Host{Base: loginPage.URL, Agent: appstest.Agent, Token: appstest.Token}
	if _, err := behind.Apps(ctx); err == nil || !strings.Contains(err.Error(), "admin_url") {
		t.Errorf("login page in front: %v, want an error that points at admin_url", err)
	}

	down := &Host{Base: "http://127.0.0.1:1", Agent: appstest.Agent, Token: appstest.Token}
	if _, err := down.Apps(ctx); !errors.Is(err, ErrHostUnreachable) {
		t.Errorf("host down: %v", err)
	}
}
