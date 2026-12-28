package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/sourcedb"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestTombstoneOwnershipPagesHonorPassTurn(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	sources := make([]db.SessionSourcePath, 0, sourcedb.WatchReconcileSourcePageSize+1)
	for i := range sourcedb.WatchReconcileSourcePageSize + 1 {
		path := filepath.Join(root, fmt.Sprintf("source-%04d.jsonl", i))
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: fmt.Sprintf("session-%04d", i), Agent: "claude", Project: "project", Machine: "local", FilePath: &path}))
		sources = append(sources, db.SessionSourcePath{Agent: "claude", FilePath: path})
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(t.Context(), "local", sources))
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	spool, err := engine.reconciliationSpoolFactory(t.Context(), database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	ctx := withHandoffPass(t.Context())
	state := handoffPassFrom(ctx)
	state.startTurn(time.Hour)
	live := lockLiveOnce(engine)
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	calls := 0
	engine.files.Lstat = func(path string) (os.FileInfo, error) {
		calls++
		if calls == 1 {
			select {
			case <-live:
				assert.Fail(t, "live work ran during the pass turn")
			default:
			}
			state.startTurn(-time.Second)
		}
		if calls == sourcedb.WatchReconcileSourcePageSize+1 {
			select {
			case <-live:
			default:
				assert.Fail(t, "live work did not run after the pass turn")
			}
		}
		return nil, os.ErrNotExist
	}
	scopes := []reconciliationProviderScope{{agent: parser.AgentClaude, roots: []string{root}, proofScopes: []parser.StoredSourceHintScope{{Path: root}}, coverageIdentities: []string{root}, requiredCoverageIdentities: []string{root}}}
	deleted, withheld, err := engine.tombstoneMissingWatchSourceScopesLocked(ctx, scopes, spool)
	require.NoError(t, err)
	assert.Equal(t, sourcedb.WatchReconcileSourcePageSize, deleted)
	assert.Equal(t, []string{root}, withheld)
	assert.True(t, state.yielded.Load())
}

func TestYieldedTombstoneDefersReplacementDiscovery(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	missing := filepath.Join(root, "old", "missing.jsonl")
	oldReplacement := filepath.Join(root, "old", "replacement.jsonl")
	writeClaudeProjectSession(t, root, "new", "replacement")
	for id, path := range map[string]string{"missing": missing, "replacement": oldReplacement} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: id, Agent: "claude", Project: "project", Machine: "local", FilePath: &path}))
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(t.Context(), "local", []db.SessionSourcePath{{Agent: "claude", FilePath: missing}, {Agent: "claude", FilePath: oldReplacement}}))
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	factory := engine.reconciliationSpoolFactory
	spool, err := factory(t.Context(), database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
	builds := 0
	engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
		builds++
		return factory(ctx, path)
	}
	scopes := []reconciliationProviderScope{{agent: parser.AgentClaude, roots: []string{root}, proofScopes: []parser.StoredSourceHintScope{{Path: root}}, coverageIdentities: []string{root}, requiredCoverageIdentities: []string{root}}}
	ctx := withHandoffPass(t.Context())
	handoffPassFrom(ctx).yielded.Store(true)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	deleted, withheld, err := engine.tombstoneMissingWatchSourceScopesLocked(ctx, scopes, spool)
	require.NoError(t, err)
	assert.Zero(t, builds)
	assert.Zero(t, deleted)
	assert.Equal(t, []string{root}, withheld)
	for _, id := range []string{"missing", "replacement"} {
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Nil(t, session.SourceMissingAt)
	}

	handoffPassFrom(ctx).yielded.Store(false)
	deleted, withheld, err = engine.tombstoneMissingWatchSourceScopesLocked(ctx, scopes, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Empty(t, withheld)
	session, err := database.GetSessionFull(t.Context(), "missing")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt)
	session, err = database.GetSessionFull(t.Context(), "replacement")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)
}

func TestDrainedMissingPathDoesNotHandOffAgain(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	root := t.TempDir()
	path := writeClaudeProjectSession(t, root, "project", "missing-session")
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	require.NoError(t, os.Remove(path))

	sink := filewatch.NewEventSink(32, 4096)
	done := make(chan error, 1)
	sink.OfferFlush(&filewatch.FlushWork{Batch: filewatch.WatchBatch{Paths: []string{path}}, Done: done})
	ctx := context.WithValue(withHandoffPass(t.Context()), liveDrainKey{}, &liveDrain{sink: sink})
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	live := lockLiveOnce(engine)
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	checked := false
	engine.files.Lstat = func(path string) (os.FileInfo, error) {
		checked = true
		select {
		case <-live:
			assert.Fail(t, "live work ran inside the drained missing-path check")
		default:
		}
		return os.Lstat(path)
	}
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
	require.True(t, checked, "the drained batch must check the missing source")
	testutil.RequireReceiveWithin(t, live, 10*time.Second)
}

func TestYieldedTombstoneWithholdsMissingAggregateMember(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDB := syncfixture.WriteHermesArchiveStateDB(t, root)
	database := openTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "hermes:child", Agent: "hermes", Project: "project", Machine: "local", FilePath: &stateDB}))
	require.NoError(t, database.BaselineActiveSessionSourcePaths(t.Context(), "local", []db.SessionSourcePath{{Agent: "hermes", FilePath: stateDB}}))
	conn, err := sql.Open("sqlite3", stateDB)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), "DELETE FROM sessions WHERE id = 'child'")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	_, err = os.Stat(stateDB)
	require.NoError(t, err)

	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentHermes: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	spool, err := engine.reconciliationSpoolFactory(t.Context(), database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
	scopes := []reconciliationProviderScope{{agent: parser.AgentHermes, roots: []string{root}, proofScopes: []parser.StoredSourceHintScope{{Path: stateDB, IncludeVirtualMembers: true}}, coverageIdentities: []string{root}, requiredCoverageIdentities: []string{root}}}
	ctx := withHandoffPass(t.Context())
	state := handoffPassFrom(ctx)
	state.yielded.Store(true)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	deleted, withheld, err := engine.tombstoneMissingWatchSourceScopesLocked(ctx, scopes, spool)
	require.NoError(t, err)
	assert.Zero(t, deleted)
	assert.Equal(t, []string{root}, withheld)
	session, err := database.GetSessionFull(t.Context(), "hermes:child")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)

	state.yielded.Store(false)
	deleted, withheld, err = engine.tombstoneMissingWatchSourceScopesLocked(ctx, scopes, spool)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Empty(t, withheld)
	session, err = database.GetSessionFull(t.Context(), "hermes:child")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.NotNil(t, session.SourceMissingAt)
}
