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
	"go.kenn.io/agentsview/internal/parser"
)

func TestTombstoneOwnershipPagesHonorPassTurn(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	sources := make([]db.SessionSourcePath, 0, db.WatchReconcileSourcePageSize+1)
	for i := range db.WatchReconcileSourcePageSize + 1 {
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
	engine.lstat = func(path string) (os.FileInfo, error) {
		calls++
		if calls == 1 {
			select {
			case <-live:
				assert.Fail(t, "live work ran during the pass turn")
			default:
			}
			state.startTurn(-time.Second)
		}
		if calls == db.WatchReconcileSourcePageSize+1 {
			select {
			case <-live:
			default:
				assert.Fail(t, "live work did not run after the pass turn")
			}
		}
		return nil, os.ErrNotExist
	}
	deleted, err := engine.tombstoneMissingWatchSourcesLocked(ctx, []string{root}, spool)
	require.NoError(t, err)
	assert.Equal(t, db.WatchReconcileSourcePageSize+1, deleted)
	assert.True(t, state.yielded.Load())
}

func TestTombstoneOwnershipPagesRefreshReplacementAfterHandoff(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	sources := make([]db.SessionSourcePath, 0, db.WatchReconcileSourcePageSize+1)
	for i := range db.WatchReconcileSourcePageSize + 1 {
		id := fmt.Sprintf("session-%04d", i)
		path := filepath.Join(root, "old", id+".jsonl")
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: id, Agent: "claude", Project: "project", Machine: "local", FilePath: &path}))
		sources = append(sources, db.SessionSourcePath{Agent: "claude", FilePath: path})
	}
	require.NoError(t, database.BaselineActiveSessionSourcePaths(t.Context(), "local", sources))
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	spool, err := engine.reconciliationSpoolFactory(t.Context(), database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
	id := fmt.Sprintf("session-%04d", db.WatchReconcileSourcePageSize)
	staged := writeClaudeProjectSession(t, t.TempDir(), "new", id)
	replacement := filepath.Join(root, "new", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(replacement), 0o755))
	done := make(chan error, 1)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	calls := 0
	engine.lstat = func(path string) (os.FileInfo, error) {
		calls++
		if calls == 1 {
			go func() {
				engine.syncMu.LockLive()
				defer engine.syncMu.Unlock()
				done <- os.Rename(staged, replacement)
			}()
			require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
		}
		return os.Lstat(path)
	}
	ctx := withHandoffPass(t.Context())
	handoffPassFrom(ctx).yielded.Store(true)
	deleted, err := engine.tombstoneMissingWatchSourcesLocked(ctx, []string{root}, spool)
	require.NoError(t, err)
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
	assert.Equal(t, db.WatchReconcileSourcePageSize, deleted)
	session, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)
}

func TestDrainedMissingPathDoesNotHandOffAgain(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	path := writeClaudeProjectSession(t, root, "project", "missing-session")
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	require.NoError(t, os.Remove(path))

	sink := newWatchEventSink(32, 4096)
	done := make(chan error, 1)
	sink.offerFlushLive(&flushLiveWork{batch: WatchBatch{Paths: []string{path}}, done: done})
	ctx := context.WithValue(withHandoffPass(t.Context()), liveDrainKey{}, &liveDrain{sink: sink})
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	live := lockLiveOnce(engine)
	require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
	checked := false
	engine.lstat = func(path string) (os.FileInfo, error) {
		checked = true
		select {
		case <-live:
			assert.Fail(t, "live work ran inside the drained missing-path check")
		default:
		}
		return os.Lstat(path)
	}
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
	require.True(t, checked, "the drained batch must check the missing source")
	requireReceiveWithin(t, live, 10*time.Second)
}

func TestYieldedTombstoneWithholdsMissingAggregateMember(t *testing.T) {
	root := t.TempDir()
	stateDB := writeHermesArchiveStateDB(t, root)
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
