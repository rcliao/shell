package apps

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rcliao/shell/internal/store"
)

// Config is what a Manager needs.
type Config struct {
	Hostname string // public host of the apps, e.g. apps.example.com
	Host     *Host
	Store    *store.Store
	// People maps a login subject (an email, or a service token's name) to
	// the person label apps see.
	People  map[string]string
	Deliver DeliverFunc // runs the agent turn that reports events
	// Quiet and MaxWait tune event batching; zero means 2 and 10 minutes.
	Quiet, MaxWait time.Duration
	// Poll is how often the host is asked for new events; zero means 20 s.
	Poll time.Duration
}

// Manager owns an agent's apps: publishing them to the host, and turning
// what people do on their pages into agent turns.
type Manager struct {
	cfg    Config
	events *eventBatcher
	opMu   sync.Mutex // one deploy/start/stop/remove at a time

	pollMu     sync.Mutex
	pollCancel context.CancelFunc
	pollDone   chan struct{}
	pollErr    string // last poll failure, so a long outage logs once
}

// Errors a caller may want to tell apart.
var (
	ErrNameTaken = errors.New("app name is registered from another folder")
	ErrNoApp     = errors.New("no such app")
)

// New builds a Manager.
func New(cfg Config) *Manager {
	if cfg.Poll <= 0 {
		cfg.Poll = 20 * time.Second
	}
	return &Manager{cfg: cfg, events: newEventBatcher(cfg.Store, cfg.Deliver, cfg.Quiet, cfg.MaxWait)}
}

// URL is the address of an app.
func (m *Manager) URL(name string) string {
	return "https://" + m.cfg.Hostname + "/" + m.cfg.Host.Agent + "/" + name + "/"
}

// persons lists the known person labels, sorted.
func (m *Manager) persons() []string {
	set := map[string]bool{}
	for _, p := range m.cfg.People {
		set[p] = true
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// DeployResult is what a deploy did.
type DeployResult struct {
	Name      string
	URL       string
	Redeploy  bool
	Moved     bool // event reports now go to another chat or thread than before
	KeptChat  bool // deployed without a chat: event reports stay where they were
	Uploaded  int  // files sent because they were new or changed
	Unchanged int
	Removed   int  // files the host had that the folder no longer has
	Skipped   int  // dotfiles left out
	Restarted bool // the app was stopped and is served again
}

// Deploy publishes the app in dir: it registers the app on the host and
// makes the host's files equal to the static folder. When it fails after the
// app was registered, the result names the app and the error says what is
// incomplete; deploying again finishes the job.
//
// Event reports go to chatID and threadID. With chatID 0 (a background turn)
// an app that is already published keeps the chat it has.
func (m *Manager) Deploy(ctx context.Context, dir string, chatID, threadID int64) (DeployResult, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	var res DeployResult
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return res, fmt.Errorf("dir must be an absolute path, got %q", dir)
	}
	// One folder has one name here, whichever path leads to it.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	man, err := LoadManifest(dir)
	if err != nil {
		return res, err
	}
	known := m.persons()
	for _, v := range man.Viewers {
		if !contains(known, v) {
			return res, fmt.Errorf(`%s: "viewers" names %q, who is not a known person (known: %s)`, ManifestFile, v, strings.Join(known, ", "))
		}
	}
	existing, err := m.cfg.Store.GetApp(man.Name)
	if err != nil {
		return res, err
	}
	if existing != nil && existing.Dir != dir {
		return res, fmt.Errorf("%w: %q belongs to %s; pick another name, or remove that app first", ErrNameTaken, man.Name, existing.Dir)
	}
	if chatID == 0 {
		// A background turn has no chat of its own. An app that is already
		// published goes on reporting where it did; a new one has nowhere to.
		if existing == nil || existing.ChatID == 0 {
			return res, errors.New("a new app needs a chat to report its events to, and this turn has none; deploy it once from a chat")
		}
		chatID, threadID = existing.ChatID, existing.ThreadID
		res.KeptChat = true
	}
	root, err := StaticRoot(dir, man.Static)
	if err != nil {
		return res, fmt.Errorf(`%s: "static": %v`, ManifestFile, err)
	}
	files, skipped, err := ScanStatic(root)
	if err != nil {
		return res, fmt.Errorf("static folder %q: %v", man.Static, err)
	}

	// Nothing has left this machine yet. From here on the host changes.
	if err := m.cfg.Host.PutPeople(ctx, m.cfg.People); err != nil {
		return res, err
	}
	// Who may view changes in the safe order. Widening waits until the new
	// files are up: if the upload stops halfway, the old page must not be
	// open to people it was not written for. Narrowing applies first.
	first := man.Viewers
	widens := existing != nil && !viewersWithin(man.Viewers, existing.Viewers)
	if widens {
		first = existing.Viewers
	}
	if err := m.cfg.Host.PutApp(ctx, man.Name, first, store.AppRunning); err != nil {
		return res, err
	}
	app := store.App{
		Name: man.Name, Dir: dir, Static: man.Static, Viewers: man.Viewers,
		ChatID: chatID, ThreadID: threadID, Wanted: store.AppRunning,
	}
	if widens {
		app.Viewers = existing.Viewers // what the host has until the upload is done
	}
	if err := m.cfg.Store.SaveApp(app); err != nil {
		return res, err
	}
	res.Name, res.URL, res.Skipped = app.Name, m.URL(app.Name), skipped
	if existing != nil {
		res.Redeploy = true
		res.Moved = existing.ChatID != chatID || existing.ThreadID != threadID
		res.Restarted = existing.Wanted != store.AppRunning
	}

	held, err := m.cfg.Host.Files(ctx, app.Name)
	if err != nil {
		return res, err
	}
	have := map[string]string{}
	for _, f := range held {
		have[f.Path] = f.Sha
	}
	// index.html last: a page is not published before the files it loads.
	sort.SliceStable(files, func(i, j int) bool { return files[i].Path != "index.html" && files[j].Path == "index.html" })
	local := map[string]bool{}
	for _, f := range files {
		local[f.Path] = true
		if have[f.Path] == f.Sha {
			res.Unchanged++
			continue
		}
		if err := m.cfg.Host.PutFile(ctx, app.Name, f); err != nil {
			return res, fmt.Errorf("uploading %s: %w", f.Path, err)
		}
		res.Uploaded++
	}
	for _, f := range held {
		if local[f.Path] {
			continue
		}
		if err := m.cfg.Host.DeleteFile(ctx, app.Name, f.Path); err != nil {
			return res, fmt.Errorf("removing %s: %w", f.Path, err)
		}
		res.Removed++
	}
	if widens {
		if err := m.cfg.Host.PutApp(ctx, app.Name, man.Viewers, store.AppRunning); err != nil {
			return res, fmt.Errorf("the files are up, but opening the app to its new viewers failed: %w", err)
		}
		app.Viewers = man.Viewers
		if err := m.cfg.Store.SaveApp(app); err != nil {
			return res, err
		}
	}
	return res, nil
}

// viewersWithin reports whether everyone who may view under next could
// already view under prev. An empty list means everyone known.
func viewersWithin(next, prev []string) bool {
	if len(prev) == 0 {
		return true
	}
	if len(next) == 0 {
		return false
	}
	for _, v := range next {
		if !contains(prev, v) {
			return false
		}
	}
	return true
}

// Status describes one app for a listing.
type Status struct {
	App           store.App
	URL           string
	PendingEvents int
}

// List returns every app.
func (m *Manager) List() ([]Status, error) {
	apps, err := m.cfg.Store.ListApps()
	if err != nil {
		return nil, err
	}
	out := make([]Status, 0, len(apps))
	for _, a := range apps {
		st := Status{App: a, URL: m.URL(a.Name)}
		st.PendingEvents, _ = m.cfg.Store.CountPendingAppEvents(a.Name)
		out = append(out, st)
	}
	return out, nil
}

// get returns a registered app or ErrNoApp.
func (m *Manager) get(name string) (store.App, error) {
	a, err := m.cfg.Store.GetApp(name)
	if err != nil {
		return store.App{}, err
	}
	if a == nil {
		return store.App{}, fmt.Errorf("%w: %q", ErrNoApp, name)
	}
	return *a, nil
}

// setWanted takes an app offline or brings it back. The host is told first:
// the list must not say "stopped" while the link still serves.
func (m *Manager) setWanted(ctx context.Context, name, wanted string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	a, err := m.get(name)
	if err != nil {
		return err
	}
	if err := m.cfg.Host.PutApp(ctx, name, a.Viewers, wanted); err != nil {
		return err
	}
	_, err = m.cfg.Store.SetAppWanted(name, wanted)
	return err
}

// Stop takes an app offline. Its files, data and registration stay.
func (m *Manager) Stop(ctx context.Context, name string) error {
	return m.setWanted(ctx, name, store.AppStopped)
}

// Start brings a stopped app back.
func (m *Manager) Start(ctx context.Context, name string) error {
	return m.setWanted(ctx, name, store.AppRunning)
}

// Remove deletes an app from the host (files, stored data, waiting events)
// and its registration here. Files in its folder are never touched.
func (m *Manager) Remove(ctx context.Context, name string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if _, err := m.get(name); err != nil {
		return err
	}
	if err := m.cfg.Host.DeleteApp(ctx, name); err != nil {
		return err
	}
	_, err := m.cfg.Store.DeleteApp(name)
	return err
}

// Data reads or writes an app's shared data from the agent's side. op is
// list (key is a prefix), get, put (value is JSON text) or delete. The
// answer is the host's JSON, or a short sentence.
func (m *Manager) Data(ctx context.Context, name, op, key, value string) (string, error) {
	if _, err := m.get(name); err != nil {
		return "", err
	}
	switch op {
	case "list":
		raw, err := m.cfg.Host.DataList(ctx, name, key)
		return string(raw), err
	case "get":
		raw, err := m.cfg.Host.DataGet(ctx, name, key)
		return string(raw), err
	case "put":
		raw, err := m.cfg.Host.DataPut(ctx, name, key, []byte(value))
		return string(raw), err
	case "delete":
		if err := m.cfg.Host.DataDelete(ctx, name, key); err != nil {
			return "", err
		}
		return fmt.Sprintf("Deleted %q.", key), nil
	}
	return "", fmt.Errorf("unknown data operation %q", op)
}

// PollOnce fetches the events the host holds, records them, and tells the
// host to drop what is recorded. An event is acknowledged only after its row
// is written here, so a crash between the two repeats the fetch and the
// event's UID keeps it to one row.
func (m *Manager) PollOnce(ctx context.Context) error {
	for page := 0; page < 20; page++ {
		evs, err := m.cfg.Host.Events(ctx)
		if err != nil {
			return err
		}
		if len(evs) == 0 {
			return nil
		}
		var upto int64
		for _, e := range evs {
			a, err := m.cfg.Store.GetApp(e.App)
			if err != nil {
				return err
			}
			if a == nil {
				// Not an app of this daemon (removed here, or its record was
				// lost). Dropped, or it would block every later event.
				slog.Warn("apps: event for an app this daemon does not know; dropped", "app", e.App, "kind", e.Kind)
				upto = e.ID
				continue
			}
			added, err := m.cfg.Store.AddAppEvent(store.AppEvent{
				UID: e.UID, App: e.App, By: e.By, Kind: e.Kind, Text: e.Text, ChatID: a.ChatID, ThreadID: a.ThreadID,
			})
			if err != nil {
				return err
			}
			upto = e.ID
			if added {
				m.events.noted(e.App)
			}
		}
		if err := m.cfg.Host.Ack(ctx, upto); err != nil {
			return err
		}
	}
	return nil
}

// Recover is called once at daemon start: it sends the host the current list
// of people, reports events an earlier run left unreported, and starts
// asking the host for new ones.
func (m *Manager) Recover() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.pollMu.Lock()
	m.pollCancel, m.pollDone = cancel, done
	m.pollMu.Unlock()

	m.events.recover()
	go func() {
		defer close(done)
		if err := m.cfg.Host.PutPeople(ctx, m.cfg.People); err != nil {
			slog.Warn("apps: could not send the list of people to the host; it keeps the last one", "error", err)
		}
		t := time.NewTicker(m.cfg.Poll)
		defer t.Stop()
		for {
			m.pollLogged(m.PollOnce(ctx))
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// pollLogged logs a poll failure once per distinct failure, and its end.
func (m *Manager) pollLogged(err error) {
	msg := ""
	if err != nil && !errors.Is(err, context.Canceled) {
		msg = err.Error()
	}
	m.pollMu.Lock()
	changed := msg != m.pollErr
	m.pollErr = msg
	m.pollMu.Unlock()
	switch {
	case changed && msg != "":
		slog.Warn("apps: cannot fetch page events from the host; will keep trying", "error", msg)
	case changed:
		slog.Info("apps: fetching page events from the host works again")
	}
}

// Shutdown stops the polling and the event timers. Unreported events stay as
// rows for the next start; unfetched ones stay on the host.
func (m *Manager) Shutdown() {
	m.pollMu.Lock()
	cancel, done := m.pollCancel, m.pollDone
	m.pollMu.Unlock()
	if cancel != nil {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	m.events.close()
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
