// Package octopfixture builds synthetic octop.db files.
package octopfixture

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3" // SQLite driver.
	"github.com/stretchr/testify/require"
)

// schema is the part of Octop's schema version 32 the parser reads, without
// the foreign keys to its account and agent tables.
const schema = `
CREATE TABLE threads (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  thread_id       TEXT NOT NULL UNIQUE,
  agent_id        TEXT NOT NULL,
  user_id         INTEGER NOT NULL,
  channel_type    TEXT NOT NULL,
  session_key     TEXT NOT NULL,
  title           TEXT,
  pinned          INTEGER NOT NULL DEFAULT 0,
  last_active     INTEGER NOT NULL,
  created_at      INTEGER NOT NULL,
  model_ref       TEXT
);
CREATE TABLE thread_messages (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  thread_id     TEXT NOT NULL REFERENCES threads(thread_id) ON DELETE CASCADE,
  seq           INTEGER NOT NULL,
  message_id    TEXT,
  role          TEXT NOT NULL,
  message_json  TEXT NOT NULL,
  created_at    INTEGER NOT NULL,
  UNIQUE(thread_id, seq),
  UNIQUE(thread_id, message_id)
);
CREATE TABLE thread_history_projection (
  thread_id    TEXT PRIMARY KEY REFERENCES threads(thread_id) ON DELETE CASCADE,
  status       TEXT NOT NULL,
  updated_at   INTEGER NOT NULL,
  error        TEXT
);`

// Epoch is the creation time of every fixture thread.
const Epoch = 1798563600

// DB is an open octop.db that a test can keep changing.
type DB struct {
	*sql.DB
	Path string
}

// Create writes an empty octop.db under root.
func Create(tb testing.TB, root string) DB {
	tb.Helper()
	path := filepath.Join(root, "octop.db")
	conn, err := sql.Open("sqlite3", path)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = conn.Close() })
	db := DB{DB: conn, Path: path}
	db.Run(tb, schema)
	return db
}

// Run executes one or more statements.
func (d DB) Run(tb testing.TB, query string, args ...any) {
	tb.Helper()
	_, err := d.ExecContext(tb.Context(), query, args...)
	require.NoError(tb, err)
}

// AddThread inserts a thread the way Octop does, with its history published.
func (d DB) AddThread(tb testing.TB, id, title string) {
	tb.Helper()
	d.Run(tb, `INSERT INTO threads(thread_id, agent_id, user_id, channel_type, session_key, title, last_active, created_at)
		VALUES (?, 'AGENT1', 1, 'dashboard', 'AGENT1:dashboard:1:dm', NULLIF(?, ''), ?, ?)`, id, title, Epoch, Epoch)
	d.Run(tb, `INSERT INTO thread_history_projection(thread_id, status, updated_at) VALUES (?, 'ready', ?)`, id, Epoch)
}

// AddMessage appends one row, seconds after Epoch. An empty messageID stores
// NULL. It leaves threads.last_active alone.
func (d DB) AddMessage(tb testing.TB, thread, messageID, role, json string, seconds int) {
	tb.Helper()
	d.Run(tb, `INSERT INTO thread_messages(thread_id, seq, message_id, role, message_json, created_at)
		SELECT ?, COALESCE(MAX(seq), 0) + 1, NULLIF(?, ''), ?, ?, ? FROM thread_messages WHERE thread_id = ?`,
		thread, messageID, role, json, Epoch+seconds, thread)
}
