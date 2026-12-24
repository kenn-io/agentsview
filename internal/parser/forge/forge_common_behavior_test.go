package forge

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestForgeParsePropagatesCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	dbPath, seeder, db := newForgeTestDB(t)
	defer db.Close()
	seedForgeConversation(t, seeder)

	sess, msgs, err := parseForgeSession(ctx, dbPath, "conv-001", "testmachine", false)
	require.Error(t, err, "canceled context must abort forge parsing")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, sess)
	assert.Empty(t, msgs)
}

func TestForgeSQLiteReadModes(t *testing.T) {
	parsertest.CheckSQLiteReadModes(t, NewProviderFactory, parser.AgentForge, "wal-session", func(t *testing.T) (*sql.DB, string, func()) {
		t.Helper()
		var database *sql.DB
		var dbPath string
		var insert func()
		var seeder *ForgeSeeder
		dbPath, seeder, database = newForgeTestDB(t)
		insert = func() {
			seeder.AddConversation(t.Context(), "wal-session", "WAL session", 1,
				`{"messages":[{"message":{"text":{"role":"User","content":"WAL session"}}}]}`,
				"2026-05-01T10:00:00Z", "2026-05-01T10:01:00Z", "")
		}
		return database, dbPath, insert
	})
}

func TestForgeStoredSourceHintScopes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	forge, ok := newTestProvider(parser.AgentForge, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	forgeScopes := forge.(parser.StoredSourceHintScopeProvider)
	dbPath := filepath.Join(root, ForgeDBFilename)
	assert.Equal(t, []parser.StoredSourceHintScope{{
		Path: dbPath, IncludeVirtualMembers: true,
	}}, forgeScopes.StoredSourceHintScopes(parser.ChangedPathRequest{
		Path: dbPath + "-wal", WatchRoot: root,
	}))
	virtualPath := parser.VirtualSourcePath(dbPath, "conversation-a")
	assert.Equal(t, []parser.StoredSourceHintScope{{Path: virtualPath}},
		forgeScopes.StoredSourceHintScopes(parser.ChangedPathRequest{
			Path: virtualPath, WatchRoot: root,
		}))
}
