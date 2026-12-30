package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAiderEmptiedTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := syncfixture.WriteAiderHistory(t)
	d := dbtest.OpenTestDB(t)
	e := NewEngine(ctx, d, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {filepath.Dir(filepath.Dir(path))}},
		Machine:   "local",
	})
	t.Cleanup(e.Close)
	require.Equal(t, 2, e.SyncAll(ctx, nil).Synced)
	var ids []string
	for i := range 2 {
		raw, ok := aider.AiderRawIDAt(path, i)
		require.True(t, ok)
		ids = append(ids, "aider:"+raw)
	}
	require.NoError(t, d.BulkStarSessions(ctx, ids))
	require.NoError(t, os.Truncate(path, 0))
	e.SyncPaths([]string{path})
	check := func() {
		t.Helper()
		stars, err := d.ListStarredSessionIDs(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, ids, stars)
		for _, id := range ids {
			session, err := d.GetSessionFull(ctx, id)
			require.NoError(t, err)
			syncfixture.AssertSourceMissingState(t, session)
			assert.Equal(t, 2, session.MessageCount)
		}
	}
	check()
	stats := e.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	check()
}

func TestReconcileWatchRootsAiderOverlappingRootsReuseStableRunIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, aider.AiderHistoryFileName())
	require.NoError(t, os.WriteFile(
		historyPath,
		[]byte("# aider chat started at 2026-06-09 14:01:00\n#### prompt  \nanswer\n"),
		0o644,
	))
	expectedRawID, ok := aider.AiderRawIDAt(historyPath, 0)
	require.True(t, ok)
	expectedID := "aider:" + expectedRawID

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAider: {root, repo},
		},
		Machine: "test-machine",
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	active, err := database.GetSession(t.Context(), expectedID)
	require.NoError(t, err)
	assert.NotNil(t, active, "the physical run keeps its parser-derived identity")
	page, err := database.ListSessions(t.Context(), db.SessionFilter{
		Agent: string(parser.AgentAider), Limit: 10,
	})
	require.NoError(t, err)
	activeIDs := make([]string, 0, len(page.Sessions))
	for _, session := range page.Sessions {
		activeIDs = append(activeIDs, session.ID)
	}
	assert.Equal(t, []string{expectedID}, activeIDs,
		"overlapping roots must produce exactly one active Aider session")
	assert.Equal(t, 1, engine.LastReconciliationResult().Metrics.SharedContainerScans)
}

func TestReconcileWatchRootsAiderScansOneLargeContainerOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	var history strings.Builder
	const pageSize = 2
	for i := range pageSize*2 + 1 {
		history.WriteString("# aider chat started at 2026-06-09 14:01:00\n")
		history.WriteString("#### prompt ")
		history.WriteString(strings.Repeat("x", i%17+1))
		history.WriteString("  \nanswer\n")
	}
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, aider.AiderHistoryFileName()),
		[]byte(history.String()), 0o644,
	))
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	defer engine.Close()
	engine.reconcilePageSize = pageSize

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	result := engine.LastReconciliationResult()
	assert.True(t, result.Complete)
	assert.Equal(t, 1, result.Metrics.SharedContainerScans)
	assert.Positive(t, result.Metrics.MaxProviderRetainedBytes)
	assert.Less(t, result.Metrics.MaxProviderRetainedBytes, int64(1<<20))
}

func TestReconcileWatchRootsAiderTombstonesDeletedVirtualRun(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, aider.AiderHistoryFileName())
	firstRun := "# aider chat started at 2026-06-09 14:01:00\n" +
		"#### keep this run  \nkept answer\n"
	secondRun := "# aider chat started at 2026-06-09 15:30:00\n" +
		"#### delete this run  \ndeleted answer\n"
	require.NoError(t, os.WriteFile(historyPath, []byte(firstRun+secondRun), 0o644))
	survivingRawID, ok := aider.AiderRawIDAt(historyPath, 0)
	require.True(t, ok)
	deletedRawID, ok := aider.AiderRawIDAt(historyPath, 1)
	require.True(t, ok)
	survivingID := "aider:" + survivingRawID
	deletedID := "aider:" + deletedRawID

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.WriteFile(historyPath, []byte(firstRun), 0o644))

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	active, err := database.GetSession(t.Context(), deletedID)
	require.NoError(t, err)
	assert.NotNil(t, active)
	archived, err := database.GetSessionFull(t.Context(), deletedID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archived)
	surviving, err := database.GetSession(t.Context(), survivingID)
	require.NoError(t, err)
	assert.NotNil(t, surviving)
}

func TestReconcileWatchRootsAiderTombstonesDeletedRunWhenPositionIsReused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	historyPath := filepath.Join(repo, aider.AiderHistoryFileName())
	runs := []string{
		"# aider chat started at 2026-06-09 14:01:00\n#### first run  \nfirst answer\n",
		"# aider chat started at 2026-06-09 15:30:00\n#### deleted run  \ndeleted answer\n",
		"# aider chat started at 2026-06-09 16:45:00\n#### shifted run  \nshifted answer\n",
	}
	require.NoError(t, os.WriteFile(historyPath, []byte(strings.Join(runs, "")), 0o644))
	deletedRawID, ok := aider.AiderRawIDAt(historyPath, 1)
	require.True(t, ok)
	shiftedRawID, ok := aider.AiderRawIDAt(historyPath, 2)
	require.True(t, ok)
	deletedID := "aider:" + deletedRawID
	shiftedID := "aider:" + shiftedRawID

	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.WriteFile(historyPath, []byte(runs[0]+runs[2]), 0o644))

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	deleted, err := database.GetSession(t.Context(), deletedID)
	require.NoError(t, err)
	assert.NotNil(t, deleted)
	archived, err := database.GetSessionFull(t.Context(), deletedID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archived)
	shifted, err := database.GetSessionFull(t.Context(), shiftedID)
	require.NoError(t, err)
	require.NotNil(t, shifted)
	assert.Nil(t, shifted.DeletedAt)
	require.NotNil(t, shifted.FilePath)
	assert.Equal(t, aider.AiderVirtualPath(historyPath, 1), *shifted.FilePath)
}

func TestAiderReparseKeepsPinnedReplyFragmentInTrash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, aider.AiderHistoryFileName())
	const start = "# aider chat started at 2026-06-09 14:01:00\n\n#### explain  \nPlan:\n"
	require.NoError(t, os.WriteFile(path, []byte(start+"\n#### Step 1  \nWrap the call.\n"), 0o644))
	rawID, ok := aider.AiderRawIDAt(path, 0)
	require.True(t, ok)
	id := "aider:" + rawID
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	old, err := database.GetMessages(ctx, id, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, old, 4)
	_, err = database.PinMessage(ctx, id, old[3].ID, new("keep this note"))
	require.NoError(t, err)
	require.NoError(t, database.SetSessionDataVersion(ctx, id, 240))

	require.NoError(t, os.WriteFile(path, []byte(start+"#### Step 1\nWrap the call.\n"), 0o644))
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	active, err := database.GetMessages(ctx, id, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, active, 2)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	pins, err := database.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 3, pins[0].Ordinal)
	assert.Equal(t, new("keep this note"), pins[0].Note)
}

func TestAiderAppendKeepsPinnedRepeatedPrompt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, aider.AiderHistoryFileName())
	const start = "# aider chat started at 2026-06-09 14:01:00\n\n#### explain  \nPlan:\n"
	require.NoError(t, os.WriteFile(path, []byte(start), 0o644))
	rawID, ok := aider.AiderRawIDAt(path, 0)
	require.True(t, ok)
	id := "aider:" + rawID
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:   "test-machine",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	old, err := database.GetMessages(ctx, id, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, old, 2)
	_, err = database.PinMessage(ctx, id, old[0].ID, new("keep this note"))
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte(start+"\n#### explain  \nMore detail.\n"), 0o644))
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	active, err := database.GetMessages(ctx, id, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, active, 4)
	trashed, err := database.ListTrashedSessions(ctx)
	require.NoError(t, err)
	assert.Empty(t, trashed)
	pins, err := database.ListPinnedMessages(ctx, id, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 0, pins[0].Ordinal)
	assert.Equal(t, new("keep this note"), pins[0].Note)
}

func TestAiderLocalTimeUpgradeReparsesUnchangedHistory(t *testing.T) {
	local := time.Local                           //nolint:forbidigo // Aider headers use the process time zone.
	t.Cleanup(func() { time.Local = local })      //nolint:forbidigo // Restore the process time zone.
	time.Local = time.FixedZone("UTC+9", 9*60*60) //nolint:forbidigo // Distinguish local Aider headers from legacy UTC values.

	require.Equal(t, []parser.AgentType{parser.AgentAider}, db.ScopedDataVersionProviders(270, 271))
	database := openTestDB(t)
	path := syncfixture.WriteAiderHistory(t)
	file := parser.DiscoveredFile{Agent: parser.AgentAider, Path: path}
	before := newAiderProviderTestEngine(database, path, false).files.Process(t.Context(), file)
	require.NoError(t, before.Err)
	require.Len(t, before.Results, 2)
	persistAiderProviderResults(t, database, before.Results, func(i int, session *db.Session, version *int) {
		*version = 270
		session.StartedAt = sessionwrite.StrPtr([]string{"2026-06-09T14:01:00Z", "2026-06-09T15:30:00Z"}[i])
		session.EndedAt = session.StartedAt
	})

	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {filepath.Dir(filepath.Dir(path))}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	want := []string{"2026-06-09T05:01:00Z", "2026-06-09T06:30:00Z"}
	for i, run := range before.Results {
		after, err := database.GetSessionFull(t.Context(), run.Session.ID)
		require.NoError(t, err)
		require.NotNil(t, after)
		assert.Equal(t, run.Session.File.Path, *after.FilePath)
		assert.Equal(t, want[i], *after.StartedAt)
		assert.Equal(t, after.StartedAt, after.EndedAt)
		assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), run.Session.ID))
	}
}
