package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	sessionsync "go.kenn.io/agentsview/internal/sync"
)

func TestOpenHandsToolFailureUpgrade(t *testing.T) {
	ctx := t.Context()
	require.Equal(t, []parser.AgentType{parser.AgentOpenHands}, db.ScopedDataVersionProviders(242, 243))
	root := filepath.Join(t.TempDir(), "openhands")
	require.NoError(t, os.CopyFS(root, os.DirFS("../parser/testdata/data-version-corpus/openhands")))
	path := filepath.Join(t.TempDir(), "archive.db")
	cfg := sessionsync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}}, Machine: "local", DisableSignalRecomputation: true}
	database, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	engine := sessionsync.NewEngine(ctx, database, cfg)
	stats := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Equal(t, 2, stats.Synced)
	const sid = "openhands:086c7ecf-6cb7-46b6-9fbc-b900358d1247"
	before, err := database.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, before)
	// Simulate the missing results without changing the source fingerprint.
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM tool_result_events;
			UPDATE tool_calls SET result_content = '', result_content_length = 0;
			UPDATE sessions SET data_version = 242;
			PRAGMA user_version = 242`)
		return err
	}))
	require.NoError(t, database.Close())

	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	upgraded := sessionsync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(upgraded.Close)
	require.Equal(t, 2, upgraded.SyncAll(ctx, nil).Synced)
	after, err := reopened.GetSessionFull(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.Equal(t, before.FilePath, after.FilePath)
	require.Equal(t, db.CurrentDataVersion(), after.DataVersion)
	for _, tc := range []struct{ id, status, content string }{
		{"call-4", "errored", "Invalid argument"},
		{"call-6", "denied", "Keep the original"},
	} {
		var status, content string
		require.NoError(t, reopened.Reader().QueryRow(ctx,
			"SELECT status, content FROM tool_result_events WHERE session_id = ? AND tool_use_id = ?", sid, tc.id,
		).Scan(&status, &content))
		require.Equal(t, tc.status, status)
		require.Equal(t, tc.content, content)
	}
}
