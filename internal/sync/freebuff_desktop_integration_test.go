package sync

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestSyncFreebuffDesktopLifecycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncfixture.SeedFreebuffDesktopStore(t, root, "demo-a", "thread-001", "/workspace/demo")
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentFreebuffDesktop: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)

	// Dedicated DB pass imports session, per-message tokens, and rolled-up totals.
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	sess, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, dbPath+"#thread-001", archive.GetSessionFilePath(t.Context(), "freebuff-desktop:thread-001"))
	assert.Equal(t, 120, sess.TotalOutputTokens)
	assert.Equal(t, 4000, sess.PeakContextTokens)
	require.NotNil(t, sess.TranscriptRevision)
	initialRev := *sess.TranscriptRevision

	// Warm sync is a no-op.
	runSyncAndAssert(t, engine, SyncStats{})

	// Bookkeeping updated_at restamp alone does not reparse or bump TranscriptRevision.
	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	syncfixture.MustExec(t, store, `UPDATE threads SET updated_at = updated_at + 600000 WHERE id = 'thread-001'`)
	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced)
	afterRestamp, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	assert.Equal(t, initialRev, *afterRestamp.TranscriptRevision)

	// In-place metrics_json edit with unchanged timestamp triggers reparse.
	syncfixture.MustExec(t, store, `UPDATE messages SET metrics_json = '{"usage":{"inputTokens":8000,"cachedInputTokens":3000,"outputTokens":450},"costUsd":0,"usageIncomplete":0}' WHERE thread_id = 'thread-001' AND role = 'assistant'`)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	updated, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	assert.Equal(t, 450, updated.TotalOutputTokens)
	assert.Equal(t, 8000, updated.PeakContextTokens)

	// When the project moves, the app rewrites threads.project_path, and the
	// next sync picks up the new Cwd.
	syncfixture.MustExec(t, store, `UPDATE threads SET project_path = '/workspace/renamed' WHERE id = 'thread-001'`)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	renamed, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	assert.Equal(t, "/workspace/renamed", renamed.Cwd)

	// Deleting the thread from desktop-v2.db keeps the archived session (ExplicitDeletionOnly).
	syncfixture.MustExec(t, store, `DELETE FROM messages WHERE thread_id = 'thread-001'; DELETE FROM threads WHERE id = 'thread-001'`)
	runSyncAndAssert(t, engine, SyncStats{})
	preserved, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	require.NotNil(t, preserved)
	assert.Nil(t, preserved.DeletedAt)
}

// Each project has its own desktop-v2.db whose messages.seq restarts at 1, so
// two projects' turns share seq values. Usage reports dedupe on agent plus
// source ID across sessions, so both turns count only when the ID names its
// thread.
func TestSyncFreebuffDesktopUsageCountsTurnsAcrossProjects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.SeedFreebuffDesktopStore(t, root, "proj-a", "thread-a", "/workspace/a")
	syncfixture.SeedFreebuffDesktopStore(t, root, "proj-b", "thread-b", "/workspace/b")
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentFreebuffDesktop: {root}},
		Machine:   "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 2, Synced: 2})

	day := time.UnixMilli(syncfixture.FreebuffDesktopSyncTS).UTC().Format("2006-01-02")
	daily, err := archive.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From: day, To: day, Agent: string(parser.AgentFreebuffDesktop), Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 240, daily.Totals.OutputTokens)
}
