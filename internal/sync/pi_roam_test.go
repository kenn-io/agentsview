package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/piroamfixture"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSyncPiRoamReadsWALOfRunningPi(t *testing.T) {
	t.Parallel()
	const id = "01a2a8b5-9759-7720-8710-bd6a984e29f6"
	root := t.TempDir()
	corpus := filepath.Join("..", "parser", "testdata", "data-version-corpus", "pi-roam")
	require.NoError(t, os.CopyFS(root, os.DirFS(corpus)))
	path := filepath.Join(root, "default", "workers", id, "store.sqlite")
	writer, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	_, err = writer.ExecContext(t.Context(), "PRAGMA journal_mode = WAL")
	require.NoError(t, err)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPiRoam: {root}}, Machine: "test",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced, "unchanged store")

	before, err := database.GetSessionFull(t.Context(), "pi-roam:"+id)
	require.NoError(t, err)
	require.NotNil(t, before)
	sub, err := database.GetSessionFull(t.Context(), "pi-roam:"+id+"-23")
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.NotNil(t, sub.ParentSessionID)
	assert.Equal(t, before.ID, *sub.ParentSessionID)

	_, err = writer.ExecContext(t.Context(), `INSERT INTO "pi.harness.durable:entries" VALUES (200, 1, 9, ?, 1, 1)`,
		`{"kind":"pi.assistant","model":[{"role":"assistant","content":[{"type":"text","text":"Still in the WAL"}],"timestamp":1798126900000}]}`)
	require.NoError(t, err)
	require.FileExists(t, path+"-wal")
	engine.SyncPaths([]string{path + "-wal"})
	msgs, err := database.GetMessages(t.Context(), before.ID, 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, before.MessageCount+1)
	assert.Equal(t, "Still in the WAL", msgs[len(msgs)-1].Content)

	// Scheduled reconciliation finds a write that no file event reported.
	def, ok := parser.AgentByType(parser.AgentPiRoam)
	require.True(t, ok)
	require.True(t, def.PeriodicReconcile)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO "pi.harness.durable:entries" VALUES (201, 1, 10, ?, 1, 1)`,
		`{"kind":"pi.assistant","model":[{"role":"assistant","content":[{"type":"text","text":"Not reported"}],"timestamp":1798126960000}]}`)
	require.NoError(t, err)
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentPiRoam, []string{root}))
	msgs, err = database.GetMessages(t.Context(), before.ID, 0, 100, true)
	require.NoError(t, err)
	require.Len(t, msgs, before.MessageCount+2)
	assert.Equal(t, "Not reported", msgs[len(msgs)-1].Content)
}

func TestSyncPiRoamSkipsUnchangedReadOnlyFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	corpus := filepath.Join("..", "parser", "testdata", "data-version-corpus", "pi-roam")
	require.NoError(t, os.CopyFS(root, os.DirFS(corpus)))
	path := filepath.Join(root, "default", "workers", "01a2a8b5-9759-7720-8710-bd6a984e29f6", "store.sqlite")
	// A writer left a partial rollback journal after the last commit.
	committed := time.Now().Add(-time.Minute)
	require.NoError(t, os.Chtimes(path, committed, committed))
	require.NoError(t, os.WriteFile(path+"-journal", []byte{0xd9, 0xd5, 0x05, 0xf9}, 0o600))

	engine := sync.NewEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPiRoam: {root}}, Machine: "test",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Failed)
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentPiRoam, []string{root}))

	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), "SELECT count(*) FROM sqlite_schema")
	require.NoError(t, store.Close())
	require.NoError(t, err)
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
}

// Entry IDs start over in every store, so two sessions repeat them.
func TestSyncPiRoamCountsUsageOfEverySession(t *testing.T) {
	t.Parallel()
	corpus := filepath.Join("..", "parser", "testdata", "data-version-corpus", "pi-roam", "default", "workers", "01a2a8b5-9759-7720-8710-bd6a984e29f6")
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPiRoam: {root}}, Machine: "test",
	})
	t.Cleanup(engine.Close)
	totals := func(session string) usagedb.UsageTotals {
		require.NoError(t, os.CopyFS(filepath.Join(root, "default", "workers", session), os.DirFS(corpus)))
		require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
		daily, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{Timezone: "UTC"})
		require.NoError(t, err)
		return daily.Totals
	}

	one := totals("s1")
	require.Positive(t, one.OutputTokens)
	require.Positive(t, one.TotalCost.Microdollars)
	two := totals("s2")
	assert.Equal(t, 2*one.OutputTokens, two.OutputTokens)
	assert.Equal(t, 2*one.TotalCost.Microdollars, two.TotalCost.Microdollars)
}

// Pi Roam writes a tool's result as its own entry, often after a sync has
// stored the call.
func TestSyncPiRoamFillsLateToolResult(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "default", "workers", "s1", "store.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = store.ExecContext(t.Context(), piroamfixture.Schema)
	require.NoError(t, err)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPiRoam: {root}}, Machine: "test",
	})
	t.Cleanup(engine.Close)
	result := func() string {
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		msgs, err := database.GetAllMessages(t.Context(), "pi-roam:s1")
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		require.Len(t, msgs[0].ToolCalls, 1)
		return msgs[0].ToolCalls[0].ResultContent
	}

	piroamfixture.InsertEntry(t, store, 7, 1, `{"kind":"pi.assistant","model":[{"role":"assistant","content":[{"type":"toolCall","id":"call-1","name":"bash","arguments":{"command":"make"}}],"timestamp":1798126900000}]}`)
	require.Empty(t, result())
	piroamfixture.InsertEntry(t, store, 8, 1, `{"kind":"pi.tool-result","model":[{"role":"toolResult","toolCallId":"call-1","toolName":"bash","content":[{"type":"text","text":"build passed"}],"isError":false,"timestamp":1798126960000}]}`)
	assert.Equal(t, "build passed", result())
}

// On a filesystem with coarse timestamps, a reply written right after a sync
// leaves the modification times as they were.
func TestSyncPiRoamSeesWALGrowthWithinOneTimestamp(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "default", "workers", "s1", "store.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = store.ExecContext(t.Context(), "PRAGMA journal_mode = WAL;"+piroamfixture.Schema)
	require.NoError(t, err)
	written := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	insert := func(id int64, text string) {
		piroamfixture.InsertEntry(t, store, id, 1, `{"kind":"pi.assistant","model":[{"role":"assistant","content":[{"type":"text","text":"`+text+`"}],"timestamp":1798126900000}]}`)
		for _, file := range []string{path, path + "-wal"} {
			require.NoError(t, os.Chtimes(file, written, written))
		}
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPiRoam: {root}}, Machine: "test",
	})
	t.Cleanup(engine.Close)

	insert(7, "First")
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	insert(8, "Second")
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	msgs, err := database.GetAllMessages(t.Context(), "pi-roam:s1")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Second", msgs[1].Content)
}
