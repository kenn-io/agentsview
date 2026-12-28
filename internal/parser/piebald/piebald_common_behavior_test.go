package piebald

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestPiebaldParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dbPath := newPiebaldTestDB(t)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO chats
		 (id, title, created_at, updated_at, is_deleted, message_count, current_directory)
		 VALUES (42, 'Fix bug', '2026-05-01T10:00:00Z', '2026-05-01T10:05:00Z', 0, 1, '/repo/app')`)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO messages
		 (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (100, 42, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`)
	seedPiebaldTextPart(t, dbPath, 200, 100, 0, "Please fix this", false)

	results, err := parsePiebaldSessionResults(ctx, dbPath, "42", "testmachine", false)
	require.Error(t, err, "canceled context must abort piebald parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, results)
}

func TestPiebaldSQLiteReadModes(t *testing.T) {
	parsertest.CheckSQLiteReadModes(t, NewProviderFactory, parser.AgentPiebald, "42", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		dbPath = newPiebaldTestDB(t)
		var err error
		database, err = sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		insert = func() {
			execPiebaldTestSQL(t, dbPath, `INSERT INTO chats
                            (id, title, created_at, updated_at, is_deleted, message_count, current_directory)
                            VALUES (42, 'WAL session', '2026-05-01T10:00:00Z', '2026-05-01T10:01:00Z', 0, 1, '/work/app')`)
			execPiebaldTestSQL(t, dbPath, `INSERT INTO messages
                            (id, parent_chat_id, role, model, created_at, updated_at, status)
                            VALUES (100, 42, 'user', '', '2026-05-01T10:00:00Z', '2026-05-01T10:01:00Z', 'completed')`)
			seedPiebaldTextPart(t, dbPath, 200, 100, 0, "WAL session", false)
		}
		return database, dbPath, insert
	})
}
