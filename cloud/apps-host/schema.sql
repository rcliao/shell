-- Tables of the apps host (docs/DESIGN-AGENT-APPS.md). Applied with
-- `wrangler d1 execute <db> --remote --file schema.sql`; safe to re-run.
CREATE TABLE IF NOT EXISTS people (
  agent   TEXT NOT NULL,
  subject TEXT NOT NULL,          -- lower-case login email, or a service token's name
  person  TEXT NOT NULL,          -- the label apps see
  PRIMARY KEY (agent, subject)
);
CREATE TABLE IF NOT EXISTS apps (
  agent      TEXT NOT NULL,
  name       TEXT NOT NULL,
  viewers    TEXT NOT NULL DEFAULT '[]',   -- JSON list of persons; empty = everyone known
  wanted     TEXT NOT NULL DEFAULT 'running',
  updated_at TEXT NOT NULL,
  PRIMARY KEY (agent, name)
);
CREATE TABLE IF NOT EXISTS app_files (
  agent TEXT NOT NULL,
  app   TEXT NOT NULL,
  path  TEXT NOT NULL,
  sha   TEXT NOT NULL,
  size  INTEGER NOT NULL,
  ctype TEXT NOT NULL,
  PRIMARY KEY (agent, app, path)
);
-- The bytes of files, stored once per agent however many apps hold them.
CREATE TABLE IF NOT EXISTS blobs (
  agent   TEXT NOT NULL,
  sha     TEXT NOT NULL,
  key     TEXT NOT NULL,          -- the KV key that holds them
  used_at INTEGER NOT NULL,       -- ms, last upload of these bytes
  PRIMARY KEY (agent, sha)
);
CREATE INDEX IF NOT EXISTS idx_app_files_sha ON app_files(agent, sha);
CREATE TABLE IF NOT EXISTS app_data (
  agent      TEXT NOT NULL,
  app        TEXT NOT NULL,
  key        TEXT NOT NULL,
  value      TEXT NOT NULL,                -- JSON text
  by_user    TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (agent, app, key)
);
CREATE TABLE IF NOT EXISTS app_events (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  uid        TEXT NOT NULL,       -- never repeats, even if this database is rebuilt
  agent      TEXT NOT NULL,
  app        TEXT NOT NULL,
  by_user    TEXT NOT NULL,
  kind       TEXT NOT NULL,
  text       TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_app_events_agent ON app_events(agent, id);
