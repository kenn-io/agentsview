package sync_test

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestFirstImportOrdersFilesAndDatabaseSessions(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupFocused(t, parser.AgentClaude, parser.AgentWarp)
	t.Cleanup(env.Engine.Close)
	warp := syncenv.CreateWarpDB(t, env.WarpDir)
	warp.AddConversation(t, "newest", "2026-04-07 14:00:00", "newest")
	warp.AddConversation(t, "newer", "2026-04-07 13:00:00", "newer")
	warp.AddConversation(t, "oldest", "2026-04-07 11:00:00", "oldest")
	path := env.WriteClaudeSession(t, "project", "claude-middle.jsonl", testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "middle").String())
	mtime := time.Date(2026, 4, 7, 12, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, mtime, mtime))
	raw, err := sql.Open("sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER check_import_order BEFORE INSERT ON sessions
		WHEN (NEW.id = 'claude-middle' AND NOT EXISTS (SELECT 1 FROM sessions WHERE id = 'warp:newer'))
		  OR (NEW.id = 'warp:oldest' AND NOT EXISTS (SELECT 1 FROM sessions WHERE id = 'claude-middle'))
		BEGIN SELECT RAISE(ABORT, 'source imported out of order'); END`)
	require.NoError(t, err)
	var final syncpkg.Progress
	stats, ran, err := env.Engine.RunFirstImport(t.Context(), func(progress syncpkg.Progress) {
		if progress.Phase == syncpkg.PhaseDone {
			final = progress
		}
	})
	require.NoError(t, err)
	require.True(t, ran)
	require.Zero(t, stats.Failed)
	require.Equal(t, 4, final.SessionsTotal)
	for _, id := range []string{"warp:newest", "warp:newer", "claude-middle", "warp:oldest"} {
		session, err := env.DB.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session, id)
	}
}
