package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Agent-hosted apps (docs/DESIGN-AGENT-APPS.md). The apps themselves, their
// files and their shared data live on the apps host; the daemon keeps:
//
//	apps        which folder and chat each published app belongs to
//	app_events  page events fetched from the host, waiting to be reported

// App wanted states.
const (
	AppRunning = "running"
	AppStopped = "stopped"
)

// App is one registered app.
type App struct {
	Name      string
	Dir       string   // the app's folder (absolute)
	Static    string   // folder inside Dir whose files are published
	Viewers   []string // persons who may open it; empty = everyone in the person map
	ChatID    int64
	ThreadID  int64  // the real (platform) thread
	Wanted    string // AppRunning or AppStopped
	CreatedAt time.Time
	UpdatedAt time.Time
}

// AppEvent is something that happened in an app that the agent should hear of.
type AppEvent struct {
	ID        int64
	UID       string // the host's id for the event; one row per UID
	App       string
	By        string
	Kind      string
	Text      string
	ChatID    int64
	ThreadID  int64
	CreatedAt time.Time
}

const appsSchema = `
CREATE TABLE IF NOT EXISTS apps (
	name        TEXT PRIMARY KEY,
	dir         TEXT NOT NULL,
	static      TEXT NOT NULL DEFAULT '',
	viewers     TEXT NOT NULL DEFAULT '[]',
	chat_id     INTEGER NOT NULL,
	thread_id   INTEGER NOT NULL DEFAULT 0,
	wanted      TEXT NOT NULL DEFAULT 'running',
	created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS app_events (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	uid          TEXT NOT NULL UNIQUE,
	app          TEXT NOT NULL,
	by_user      TEXT NOT NULL DEFAULT '',
	kind         TEXT NOT NULL,
	text         TEXT NOT NULL DEFAULT '',
	chat_id      INTEGER NOT NULL,
	thread_id    INTEGER NOT NULL DEFAULT 0,
	created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	delivered_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_app_events_pending ON app_events(delivered_at, app, id);
`

// SaveApp inserts or replaces an app's registration. created_at is kept on
// replace.
func (s *Store) SaveApp(a App) error {
	if a.Name == "" || a.Dir == "" || a.ChatID == 0 {
		return fmt.Errorf("app needs name, dir and chat_id")
	}
	if a.Wanted != AppRunning && a.Wanted != AppStopped {
		return fmt.Errorf("unknown app wanted state %q", a.Wanted)
	}
	viewers, err := json.Marshal(append([]string{}, a.Viewers...))
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err = s.db.Exec(`INSERT INTO apps (name, dir, static, viewers, chat_id, thread_id, wanted, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET dir = excluded.dir, static = excluded.static, viewers = excluded.viewers,
			chat_id = excluded.chat_id, thread_id = excluded.thread_id, wanted = excluded.wanted, updated_at = excluded.updated_at`,
		a.Name, a.Dir, a.Static, string(viewers), a.ChatID, a.ThreadID, a.Wanted, now, now)
	return err
}

// SetAppWanted records whether an app should be running. found is false when
// no app has that name.
func (s *Store) SetAppWanted(name, wanted string) (found bool, err error) {
	if wanted != AppRunning && wanted != AppStopped {
		return false, fmt.Errorf("unknown app wanted state %q", wanted)
	}
	res, err := s.db.Exec(`UPDATE apps SET wanted = ?, updated_at = ? WHERE name = ?`, wanted, time.Now().UTC(), name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// GetApp returns one app, or nil when there is none with that name.
func (s *Store) GetApp(name string) (*App, error) {
	apps, err := s.queryApps(`WHERE name = ?`, name)
	if err != nil || len(apps) == 0 {
		return nil, err
	}
	return &apps[0], nil
}

// ListApps returns every registered app by name.
func (s *Store) ListApps() ([]App, error) {
	return s.queryApps(`ORDER BY name`)
}

func (s *Store) queryApps(where string, args ...any) ([]App, error) {
	rows, err := s.db.Query(`SELECT name, dir, static, viewers, chat_id, thread_id, wanted,
		created_at, updated_at FROM apps `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		var a App
		var viewers string
		var created, updated any
		if err := rows.Scan(&a.Name, &a.Dir, &a.Static, &viewers, &a.ChatID, &a.ThreadID,
			&a.Wanted, &created, &updated); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(viewers), &a.Viewers)
		a.CreatedAt, a.UpdatedAt = asTime(created), asTime(updated)
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteApp removes an app's registration and its undelivered events. Events already reported stay as history. found is false
// when no app has that name.
func (s *Store) DeleteApp(name string) (found bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM apps WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`DELETE FROM app_events WHERE app = ? AND delivered_at IS NULL`, name); err != nil {
		return false, err
	}
	return n == 1, tx.Commit()
}

// AddAppEvent records an event that has not been reported yet. An event
// whose UID is already recorded is left alone; added says whether this call
// wrote the row.
func (s *Store) AddAppEvent(e AppEvent) (added bool, err error) {
	if e.UID == "" || e.App == "" || e.Kind == "" || e.ChatID == 0 {
		return false, fmt.Errorf("app event needs uid, app, kind and chat_id")
	}
	res, err := s.db.Exec(`INSERT OR IGNORE INTO app_events (uid, app, by_user, kind, text, chat_id, thread_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, e.UID, e.App, e.By, e.Kind, e.Text, e.ChatID, e.ThreadID, time.Now().UTC())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// PendingAppEvents returns the events not yet reported, oldest first. app ""
// means every app.
func (s *Store) PendingAppEvents(app string) ([]AppEvent, error) {
	q := `SELECT id, app, by_user, kind, text, chat_id, thread_id, created_at FROM app_events WHERE delivered_at IS NULL`
	var args []any
	if app != "" {
		q += ` AND app = ?`
		args = append(args, app)
	}
	rows, err := s.db.Query(q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppEvent
	for rows.Next() {
		var e AppEvent
		var created any
		if err := rows.Scan(&e.ID, &e.App, &e.By, &e.Kind, &e.Text, &e.ChatID, &e.ThreadID, &created); err != nil {
			return nil, err
		}
		e.CreatedAt = asTime(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountPendingAppEvents returns how many of an app's events wait to be reported.
func (s *Store) CountPendingAppEvents(app string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM app_events WHERE app = ? AND delivered_at IS NULL`, app).Scan(&n)
	return n, err
}

// MarkAppEventsDelivered records that the given events were reported.
func (s *Store) MarkAppEventsDelivered(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := []any{time.Now().UTC()}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := s.db.Exec(`UPDATE app_events SET delivered_at = ? WHERE delivered_at IS NULL AND id IN (`+marks+`)`, args...)
	return err
}
