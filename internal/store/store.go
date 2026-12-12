// Package store keeps services, aliases, evidence and scored edges in SQLite
// and answers the dependency queries.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// SchemaVersion is bumped on any change to the tables below.
const SchemaVersion = 1

const schema = `
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS scans (
  id INTEGER PRIMARY KEY,
  started_at TEXT NOT NULL,
  roots TEXT NOT NULL,      -- JSON: [{path,name,commit,dirty}]
  readers TEXT NOT NULL,    -- JSON: reader names that ran
  warnings TEXT NOT NULL    -- JSON array
);
CREATE TABLE IF NOT EXISTS nodes (
  id TEXT PRIMARY KEY,           -- canonical name
  kind TEXT NOT NULL,            -- service, database, cache, broker, topic, external
  path TEXT,                     -- source directory when known
  repo TEXT,
  commit_sha TEXT,
  origin TEXT NOT NULL           -- scope, a reader, or "unresolved"
);
CREATE TABLE IF NOT EXISTS aliases (
  alias TEXT NOT NULL,           -- normalised
  node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  origin TEXT NOT NULL,
  strength TEXT NOT NULL,        -- exact, strong, fuzzy
  PRIMARY KEY (alias, node_id)
);
CREATE INDEX IF NOT EXISTS idx_aliases_node ON aliases(node_id);
CREATE TABLE IF NOT EXISTS evidence (
  id INTEGER PRIMARY KEY,
  from_id TEXT NOT NULL REFERENCES nodes(id),
  to_id TEXT NOT NULL REFERENCES nodes(id),
  from_raw TEXT NOT NULL,
  to_raw TEXT NOT NULL,
  edge_kind TEXT NOT NULL,       -- http, grpc, publish, consume, database, code, ...
  kind TEXT NOT NULL,            -- observed, declared, inferred, mentioned
  reader TEXT NOT NULL,
  source TEXT NOT NULL,          -- file (repo-relative) or ticket/telemetry source
  line INTEGER NOT NULL DEFAULT 0,
  commit_sha TEXT,
  window_from TEXT,
  window_to TEXT,
  confidence REAL NOT NULL CHECK (confidence >= 0 AND confidence <= 1),
  resolution TEXT NOT NULL,      -- how from/to were matched: exact, strong, fuzzy, ambiguous, created
  detail TEXT
);
CREATE INDEX IF NOT EXISTS idx_evidence_pair ON evidence(from_id, to_id);
CREATE TABLE IF NOT EXISTS edges (
  from_id TEXT NOT NULL REFERENCES nodes(id),
  to_id TEXT NOT NULL REFERENCES nodes(id),
  edge_kinds TEXT NOT NULL,      -- comma list, e.g. "grpc,code"
  evidence_kinds TEXT NOT NULL,  -- comma list, strongest first
  confidence REAL NOT NULL,
  evidence_count INTEGER NOT NULL,
  flags TEXT NOT NULL DEFAULT '',-- comma list, see README
  PRIMARY KEY (from_id, to_id)
);
CREATE INDEX IF NOT EXISTS idx_edges_to ON edges(to_id);
`

// Store wraps the database.
type Store struct {
	DB   *sql.DB
	Path string
}

// Create makes a fresh database at path, replacing an older crossdep database.
// It refuses to overwrite any file that is not a crossdep database.
func Create(path string) (*Store, error) {
	if _, err := os.Stat(path); err == nil {
		old, err := Open(path)
		if err != nil {
			return nil, fmt.Errorf("%s exists and is not a crossdep database; choose another --db", path)
		}
		old.Close()
		for _, suf := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(path + suf); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`INSERT INTO meta(key,value) VALUES('schema_version',?),('tool','crossdep'),('created_at',?)`,
		fmt.Sprint(SchemaVersion), time.Now().UTC().Format(time.RFC3339)); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{DB: db, Path: path}, nil
}

// Open opens an existing database read-only.
func Open(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no database at %s; run `crossdep scan` first", path)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return nil, err
	}
	var tool, ver string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='tool'`).Scan(&tool); err != nil || tool != "crossdep" {
		db.Close()
		return nil, fmt.Errorf("%s is not a crossdep database", path)
	}
	_ = db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver)
	if ver != fmt.Sprint(SchemaVersion) {
		db.Close()
		return nil, fmt.Errorf("%s has schema %s, this build reads %d; rescan", path, ver, SchemaVersion)
	}
	return &Store{DB: db, Path: path}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }
