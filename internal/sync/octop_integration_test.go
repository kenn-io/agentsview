package sync_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/octopfixture"
	"go.kenn.io/agentsview/internal/sync"
)

const (
	octopPrompt = `{"type":"human","data":{"content":"Hello"}}`
	octopReply  = `{"type":"ai","data":{"content":"Hi there."}}`
)

func newOctopSync(
	t *testing.T, threads ...string,
) (octopfixture.DB, *sync.Engine, *archivedb.DB) {
	t.Helper()
	root := t.TempDir()
	octopDB := octopfixture.Create(t, root)
	for _, id := range threads {
		octopDB.AddThread(t, id, "Thread "+id)
		octopDB.AddMessage(t, id, "m1", "human", octopPrompt, 1)
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOctop: {root}},
		Machine:   "local",
	})
	require.Equal(t, len(threads), engine.SyncAll(t.Context(), nil).Synced)
	return octopDB, engine, database
}

func TestOctopWatcherEventSyncsOnlyTheChangedThread(t *testing.T) {
	t.Parallel()
	octopDB, engine, database := newOctopSync(t, "thr_a", "thr_b", "thr_c")

	// Octop appends the reply without moving last_active.
	octopDB.AddMessage(t, "thr_b", "m2", "ai", octopReply, 1)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{octopDB.Path}))
	assert.Equal(t, 1, engine.LastSyncStats().Synced)
	messages, err := database.GetAllMessages(t.Context(), "octop:thr_b")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "Hi there.", messages[1].Content)

	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced, "an unchanged database syncs nothing")
}

func reconcileOctop(t *testing.T, engine *sync.Engine, path string) sync.SyncStats {
	t.Helper()
	stats, _, err := engine.ReconcileWatchRootsWithStats(
		t.Context(), []string{filepath.Dir(path)}, true, nil,
	)
	require.NoError(t, err)
	return stats
}

func TestOctopReconciliationReadsOnlyReplacedRows(t *testing.T) {
	t.Parallel()
	octopDB, engine, database := newOctopSync(t, "thr_a", "thr_b")

	// Octop can replace a thread's rows without changing their number, order,
	// or times.
	octopDB.Run(t, `DELETE FROM thread_messages WHERE thread_id = 'thr_a'`)
	octopDB.AddMessage(t, "thr_a", "m1", "human", `{"type":"human","data":{"content":"Rewritten"}}`, 1)
	stats := reconcileOctop(t, engine, octopDB.Path)
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 1, stats.Skipped, "the unchanged thread is not parsed")
	messages, err := database.GetAllMessages(t.Context(), "octop:thr_a")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "Rewritten", messages[0].Content)
}

func TestOctopReconciliationSkipsUnchangedThreadsWhenDatabaseGrows(t *testing.T) {
	t.Parallel()
	octopDB, engine, _ := newOctopSync(t, "thr_a", "thr_b")
	before, err := os.Stat(octopDB.Path)
	require.NoError(t, err)

	// Parsing thr_b now fails on this row, which its change token ignores.
	octopDB.Run(t, `INSERT INTO thread_messages(thread_id, seq, role, message_json, created_at)
		VALUES ('thr_b', 0, 'human', '{}', 'unreadable')`)
	octopDB.AddMessage(t, "thr_a", "m2", "ai",
		`{"type":"ai","data":{"content":"`+strings.Repeat("Long reply. ", 5000)+`"}}`, 2)
	after, err := os.Stat(octopDB.Path)
	require.NoError(t, err)
	require.Greater(t, after.Size(), before.Size())

	stats := reconcileOctop(t, engine, octopDB.Path)
	assert.Equal(t, 1, stats.Synced)
	assert.Zero(t, stats.Failed, "the unchanged thread is not parsed")
}

func TestOctopFullSyncPicksUpRename(t *testing.T) {
	t.Parallel()
	octopDB, engine, database := newOctopSync(t, "thr_a", "thr_b")

	octopDB.Run(t, `UPDATE threads SET title = 'Renamed' WHERE thread_id = 'thr_a'`)
	assert.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	session, err := database.GetSessionFull(t.Context(), "octop:thr_a")
	require.NoError(t, err)
	require.NotNil(t, session.SessionName)
	assert.Equal(t, "Renamed", *session.SessionName)
}

func TestOctopSessionWatchTokenChangesWithThread(t *testing.T) {
	t.Parallel()
	octopDB, engine, _ := newOctopSync(t, "thr_a", "thr_b")
	before := engine.SourceMtime(t.Context(), "octop:thr_a")
	other := engine.SourceMtime(t.Context(), "octop:thr_b")
	require.NotZero(t, before)

	octopDB.AddMessage(t, "thr_a", "m2", "ai", octopReply, 1)
	assert.NotEqual(t, before, engine.SourceMtime(t.Context(), "octop:thr_a"))
	assert.Equal(t, other, engine.SourceMtime(t.Context(), "octop:thr_b"))
}

func TestOctopKeepsArchiveAfterSourceDeletion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		sync func(*testing.T, *sync.Engine, string)
	}{
		{"watcher event", func(t *testing.T, engine *sync.Engine, path string) {
			t.Helper()
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
		}},
		{"full sync", func(t *testing.T, engine *sync.Engine, _ string) {
			t.Helper()
			engine.SyncAll(t.Context(), nil)
		}},
		{"reconciliation", func(t *testing.T, engine *sync.Engine, path string) {
			t.Helper()
			reconcileOctop(t, engine, path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			octopDB, engine, database := newOctopSync(t, "thr_deleted", "thr_kept")
			octopDB.Run(t, `DELETE FROM thread_messages WHERE thread_id = 'thr_deleted'`)
			octopDB.Run(t, `DELETE FROM threads WHERE thread_id = 'thr_deleted'`)
			tc.sync(t, engine, octopDB.Path)

			deleted, err := database.GetSessionFull(t.Context(), "octop:thr_deleted")
			require.NoError(t, err)
			require.NotNil(t, deleted)
			assert.NotNil(t, deleted.SourceMissingAt)
			assert.Equal(t, 1, deleted.MessageCount)
			kept, err := database.GetSessionFull(t.Context(), "octop:thr_kept")
			require.NoError(t, err)
			assert.Nil(t, kept.SourceMissingAt)

			require.NoError(t, octopDB.Close())
			require.NoError(t, os.Remove(octopDB.Path))
			tc.sync(t, engine, octopDB.Path)
			kept, err = database.GetSessionFull(t.Context(), "octop:thr_kept")
			require.NoError(t, err)
			require.NotNil(t, kept)
			assert.Equal(t, 1, kept.MessageCount)
		})
	}
}
