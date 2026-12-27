package hermesfixture

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// OpenState creates a synthetic WAL-mode home and leaves the writer open.
// The schema mirrors the pinned Hermes state sessions/message columns.
func OpenState(t *testing.T, home string) *sql.DB {
	t.Helper()
	writer, err := sql.Open("sqlite3", filepath.Join(home, "state.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions (
 id TEXT PRIMARY KEY, source TEXT NOT NULL DEFAULT 'cli', model TEXT DEFAULT 'fixture-model',
 parent_session_id TEXT, started_at REAL NOT NULL DEFAULT 1778767200, ended_at REAL DEFAULT 1778767800,
 message_count INTEGER DEFAULT 0, input_tokens INTEGER DEFAULT 0, output_tokens INTEGER DEFAULT 0,
 cache_read_tokens INTEGER DEFAULT 0, cache_write_tokens INTEGER DEFAULT 0, reasoning_tokens INTEGER DEFAULT 0,
 estimated_cost_usd REAL, actual_cost_usd REAL, cost_status TEXT, cost_source TEXT, title TEXT, api_call_count INTEGER DEFAULT 0
);
CREATE TABLE messages (
 id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT,
 tool_call_id TEXT, tool_calls TEXT, timestamp REAL NOT NULL DEFAULT 1778767210,
 finish_reason TEXT, reasoning TEXT, reasoning_content TEXT, reasoning_details TEXT,
 codex_reasoning_items TEXT, codex_message_items TEXT
);`)
	require.NoError(t, err)
	CreateLedger(t, writer)
	return writer
}

// CompactionMessageCols are the optional messages columns used for Hermes
// compaction visibility and ordering.
const CompactionMessageCols = `
	active INTEGER DEFAULT 1,
	compacted INTEGER DEFAULT 0,
	display_order INTEGER,
	display_metadata TEXT`

// IdentityMessageCols adds Hermes display identity and merge-absorption columns
// on top of CompactionMessageCols.
const IdentityMessageCols = CompactionMessageCols + `,
	display_kind TEXT,
	_compressed_summary INTEGER NOT NULL DEFAULT 0,
	message_uid TEXT,
	absorbed_message_uids TEXT`

// CreateStateDB creates a synthetic Hermes state.db at stateDB with the base
// sessions and messages tables plus optional extraMessageCols, executes
// seedSQL, and closes the connection.
func CreateStateDB(t *testing.T, stateDB, extraMessageCols, seedSQL string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	extra := ""
	if extraMessageCols != "" {
		extra = ",\n" + extraMessageCols
	}
	schema := `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			model TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			message_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			tool_name TEXT,
			timestamp REAL NOT NULL,
			token_count INTEGER,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT` + extra + `
		);
	`
	_, err = conn.ExecContext(t.Context(), schema+seedSQL)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}
