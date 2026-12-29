package sync_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/almafixture"
	"go.kenn.io/agentsview/internal/sync"
)

func newAlmaSyncEngine(t *testing.T, root string) (*sync.Engine, *archivedb.DB) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAlma: {root}},
		Machine:   "local",
	})
	return engine, database
}

func almaContents(t *testing.T, database *archivedb.DB, id string) []string {
	t.Helper()
	messages, err := database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	var out []string
	for _, m := range messages {
		out = append(out, m.Content)
	}
	return out
}

func TestSyncAlmaDatabaseEventUpdatesChangedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "one")
	source.AddTaskThread(t, "two")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 4, engine.SyncAll(t.Context(), nil).Synced)

	child, err := database.GetSessionFull(t.Context(), "alma:one:subagent:task-one")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "alma:one", *child.ParentSessionID)

	source.Run(t, `UPDATE chat_messages SET message = replace(message, 'is fine', 'has a bug')
		WHERE id = 'one--reply'`)
	engine.SyncPaths([]string{source.Path})
	assert.Equal(t, []string{"Review the parser", "The parser has a bug."},
		almaContents(t, database, "alma:one"))
	assert.Equal(t, []string{"Review the parser", "The parser is fine."},
		almaContents(t, database, "alma:two"))
}

func TestSyncAlmaSameSizeEditIsCaughtByFullSync(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	before := engine.SourceMtime(t.Context(), "alma:th")
	require.NotZero(t, before)

	source.Run(t, `UPDATE chat_messages SET message = replace(message, 'fine', 'good') WHERE id = 'th--reply'`)
	assert.NotEqual(t, before, engine.SourceMtime(t.Context(), "alma:th"),
		"the session watcher polls this value")
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, []string{"Review the parser", "The parser is good."},
		almaContents(t, database, "alma:th"))
}

func TestSyncAlmaDeletedThreadKeepsArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "gone")
	source.AddTaskThread(t, "kept")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 4, engine.SyncAll(t.Context(), nil).Synced)

	source.Run(t, `DELETE FROM chat_threads WHERE id = 'gone'`)
	engine.SyncPaths([]string{source.Path})
	for _, id := range []string{"alma:gone", "alma:gone:subagent:task-gone"} {
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.NotNil(t, session.SourceMissingAt)
	}
	assert.Equal(t, []string{"Review the parser", "The parser is fine."},
		almaContents(t, database, "alma:gone"))
	kept, err := database.GetSessionFull(t.Context(), "alma:kept")
	require.NoError(t, err)
	assert.Nil(t, kept.SourceMissingAt)
}

func TestSyncAlmaRemovedDatabaseKeepsArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)

	require.NoError(t, source.Close())
	require.NoError(t, os.Remove(source.Path))
	engine.SyncPaths([]string{source.Path})
	assert.Len(t, almaContents(t, database, "alma:th"), 2)
}

// Alma deletes auxiliary usage rows after 90 days. The spend stays archived.
func TestSyncAlmaPrunedAuxiliaryUsageStaysArchived(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := almafixture.Open(t, root)
	source.AddTaskThread(t, "th")
	engine, database := newAlmaSyncEngine(t, root)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	before, err := database.GetSessionFull(t.Context(), "alma:th")
	require.NoError(t, err)

	source.Run(t, `DELETE FROM aux_usage_records`)
	source.AddAuxUsage(t, "th", "aux-new", "tool", almafixture.Usage{
		Model: "p2:gpt-5-mini", Input: 50, Output: 7, Timestamp: almafixture.Updated,
	})
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	events, err := database.GetUsageEvents(t.Context(), "alma:th")
	require.NoError(t, err)
	var keys []string
	for _, event := range events {
		keys = append(keys, event.DedupKey)
	}
	assert.ElementsMatch(t, []string{"aux:aux-th", "aux:aux-new"}, keys)
	after, err := database.GetSessionFull(t.Context(), "alma:th")
	require.NoError(t, err)
	assert.Equal(t, before.TotalOutputTokens+7, after.TotalOutputTokens)
}
