package warp

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestWarpParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dbPath, seeder, db := newWarpTestDB(t)
	defer db.Close()
	seedWarpConversation(t, seeder)

	sess, msgs, err := parseWarpSession(ctx, dbPath, "conv-001", "testmachine", false)
	require.Error(t, err, "canceled context must abort warp parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, sess)
	assert.Empty(t, msgs)
}

func TestWarpSQLiteReadModes(t *testing.T) {
	parsertest.CheckSQLiteReadModes(t, NewProviderFactory, parser.AgentWarp, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		var seeder *WarpSeeder
		dbPath, seeder, database = newWarpTestDB(t)
		insert = func() {
			seeder.AddConversation(t.Context(), "wal-session", `{}`, "2026-05-01 10:01:00")
			seeder.AddExchange(t.Context(), "ex-1", "wal-session", "2026-05-01 10:00:00",
				`[{"Query":{"text":"WAL session","context":[]}}]`, "/work/app", `"Completed"`, "")
		}
		return database, dbPath, insert
	})
}
