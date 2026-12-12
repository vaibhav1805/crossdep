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
const SchemaVersion = 2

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

-- Tier 2: code nodes from code graphs, and code tied to tier 1 edges.
CREATE TABLE IF NOT EXISTS code_nodes (
  id TEXT PRIMARY KEY,           -- <repo>:<graph id>
  node_id TEXT REFERENCES nodes(id), -- owning service
  repo TEXT NOT NULL,
  label TEXT NOT NULL,
  file TEXT NOT NULL,            -- relative to the repo root
  line INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_code_nodes_file ON code_nodes(repo, file, line);
CREATE INDEX IF NOT EXISTS idx_code_nodes_owner ON code_nodes(node_id);
CREATE TABLE IF NOT EXISTS edge_code (
  id INTEGER PRIMARY KEY,
  from_id TEXT NOT NULL REFERENCES nodes(id),
  to_id TEXT NOT NULL REFERENCES nodes(id),
  role TEXT NOT NULL,            -- caller, handler or code-link
  caller TEXT,                   -- code node id (may be absent from code_nodes)
  callee TEXT,
  repo TEXT,
  file TEXT,
  line INTEGER NOT NULL DEFAULT 0,
  symbol TEXT,
  reader TEXT NOT NULL,
  detail TEXT
);
CREATE INDEX IF NOT EXISTS idx_edge_code_pair ON edge_code(from_id, to_id);

-- Structure docs, split into passages for keyword and meaning-based search.
CREATE TABLE IF NOT EXISTS docs (
  id INTEGER PRIMARY KEY,
  path TEXT NOT NULL UNIQUE,     -- absolute path of the doc file
  repo TEXT NOT NULL,
  service TEXT NOT NULL,         -- service name as the doc gives it
  node_id TEXT,                  -- the node it resolved to, when it did
  content_hash TEXT NOT NULL,
  generated_at TEXT,
  ingested_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS chunks (
  id INTEGER PRIMARY KEY,
  doc_id INTEGER NOT NULL REFERENCES docs(id) ON DELETE CASCADE,
  node_id TEXT,
  heading TEXT NOT NULL,
  text TEXT NOT NULL,
  refs TEXT NOT NULL DEFAULT '[]', -- JSON ["file:lines", ...] cited in the passage
  text_hash TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chunks_doc ON chunks(doc_id);
CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(heading, text, content='chunks', content_rowid='id', tokenize='porter unicode61');
CREATE TRIGGER IF NOT EXISTS chunks_ai AFTER INSERT ON chunks BEGIN
  INSERT INTO chunks_fts(rowid, heading, text) VALUES (new.id, new.heading, new.text);
END;
CREATE TRIGGER IF NOT EXISTS chunks_ad AFTER DELETE ON chunks BEGIN
  INSERT INTO chunks_fts(chunks_fts, rowid, heading, text) VALUES ('delete', old.id, old.heading, old.text);
END;
CREATE TABLE IF NOT EXISTS chunk_vectors (
  chunk_id INTEGER NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
  model TEXT NOT NULL,           -- embedder name
  dim INTEGER NOT NULL,
  vec BLOB NOT NULL,             -- little-endian float32
  PRIMARY KEY (chunk_id, model)
);
CREATE TABLE IF NOT EXISTS chunk_code (
  chunk_id INTEGER NOT NULL REFERENCES chunks(id) ON DELETE CASCADE,
  code_id TEXT NOT NULL,
  PRIMARY KEY (chunk_id, code_id)
);
`

// Store wraps the database.
type Store struct {
	DB   *sql.DB
	Path string
	// StartOrder keeps edges flagged start-order (compose depends_on with
	// nothing showing a call) in queries. They are left out by default.
	StartOrder bool
}

// edgeFilter is the SQL condition that hides start-order edges unless
// StartOrder is set. e is the edges table alias.
func (s *Store) edgeFilter(e string) string {
	if s.StartOrder {
		return "1=1"
	}
	return "(',' || " + e + ".flags || ',') NOT LIKE '%,start-order,%'"
}

// EdgeFilter is edgeFilter for callers outside the package.
func (s *Store) EdgeFilter(e string) string { return s.edgeFilter(e) }

// Create makes a fresh database at path, replacing an older crossdep database.
// It refuses to overwrite any file that is not a crossdep database.
func Create(path string) (*Store, error) {
	if _, err := os.Stat(path); err == nil {
		if !isCrossdepDB(path) {
			return nil, fmt.Errorf("%s exists and is not a crossdep database; choose another --db", path)
		}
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

func isCrossdepDB(path string) bool {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return false
	}
	defer db.Close()
	var tool string
	return db.QueryRow(`SELECT value FROM meta WHERE key='tool'`).Scan(&tool) == nil && tool == "crossdep"
}

// Open opens an existing database read-only.
func Open(path string) (*Store, error) { return open(path, "?mode=ro") }

// OpenRW opens an existing database for updates, such as re-ingesting docs.
func OpenRW(path string) (*Store, error) {
	return open(path, "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
}

func open(path, opts string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("no database at %s; run `crossdep scan` first", path)
	}
	db, err := sql.Open("sqlite", "file:"+path+opts)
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
