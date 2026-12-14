package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

type yieldedHookSpool struct {
	reconciliationSpoolStore
	once         sync.Once
	hook         func(context.Context)
	oldCandidate string
}

func (s *yieldedHookSpool) Page(ctx context.Context, cursor reconciliationCursor, limit int) ([]reconciliationCandidate, error) {
	s.once.Do(func() { s.hook(ctx) })
	return s.reconciliationSpoolStore.Page(ctx, cursor, limit)
}

func (s *yieldedHookSpool) Candidate(ctx context.Context, agent parser.AgentType, identity string) (reconciliationCandidate, bool, error) {
	if s.oldCandidate != "" {
		return reconciliationCandidate{Path: s.oldCandidate}, true, nil
	}
	return s.reconciliationSpoolStore.Candidate(ctx, agent, identity)
}

func TestYieldedReconciliationRefreshesReplacementProof(t *testing.T) {
	for _, tc := range []struct {
		name               string
		live, oldCandidate bool
	}{
		{name: "missing"},
		{name: "old candidate", oldCandidate: true},
		{name: "live replacement", live: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := openTestDB(t)
			root := t.TempDir()
			otherRoot := t.TempDir()
			writeGroupedClaudeFixture(t, otherRoot, "other-root-session")
			old := writeClaudeProjectSession(t, root, "old", "moved-session")
			writeGroupedClaudeFixture(t, root, "other-session")
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root, otherRoot}}, Machine: "local"})
			t.Cleanup(engine.Close)
			require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root, otherRoot}, false))
			require.NoError(t, os.Remove(old))
			if !tc.live {
				require.NoError(t, os.Remove(filepath.Join(otherRoot, "project", "other-root-session.jsonl")))
			}
			factory := engine.reconciliationSpoolFactory
			firstSpool := true
			engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
				spool, err := factory(ctx, path)
				if err != nil {
					return nil, err
				}
				if !firstSpool {
					return spool, nil
				}
				firstSpool = false
				candidate := ""
				if tc.oldCandidate {
					candidate = old
				}
				return &yieldedHookSpool{reconciliationSpoolStore: spool, oldCandidate: candidate, hook: func(ctx context.Context) {
					if !tc.live {
						handoffPassFrom(ctx).yielded.Store(true)
						return
					}
					replacement := writeClaudeProjectSession(t, root, "new", "moved-session")
					done := make(chan error, 1)
					go func() { done <- engine.SyncPathsContext(t.Context(), []string{replacement}) }()
					require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
					require.True(t, engine.handoffLive(ctx))
					require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
				}}, nil
			}
			require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root, otherRoot}, false))
			session, err := database.GetSessionFull(t.Context(), "moved-session")
			require.NoError(t, err)
			require.NotNil(t, session)
			if tc.live {
				assert.Nil(t, session.SourceMissingAt)
				assert.Equal(t, filepath.Join(root, "new", "moved-session.jsonl"), *session.FilePath)
			} else {
				assertSourceMissingState(t, session)
				other, err := database.GetSessionFull(t.Context(), "other-root-session")
				require.NoError(t, err)
				assertSourceMissingState(t, other)
			}
		})
	}
}

func TestTombstoneOwnershipPagesHonorPassTurn(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	sources := make([]db.SessionSourcePath, 0, 2*db.WatchReconcileSourcePageSize+1)
	for i := range 2*db.WatchReconcileSourcePageSize + 1 {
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
		if calls == db.WatchReconcileSourcePageSize+1 {
			select {
			case <-live:
				t.Error("live work ran during the pass turn")
			default:
			}
			state.startTurn(-time.Second)
		}
		if calls == 2*db.WatchReconcileSourcePageSize+1 {
			select {
			case <-live:
			default:
				t.Error("live work did not run after the pass turn")
			}
		}
		return nil, os.ErrNotExist
	}
	deleted, err := engine.tombstoneMissingWatchSourcesLocked(ctx, []string{root}, spool)
	require.NoError(t, err)
	assert.Equal(t, 2*db.WatchReconcileSourcePageSize+1, deleted)
	assert.True(t, state.yielded.Load())
}

func TestTombstoneOwnershipPagesHandOffLiveWork(t *testing.T) {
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
	var live <-chan struct{}
	calls := 0
	engine.lstat = func(path string) (os.FileInfo, error) {
		calls++
		if calls == 1 {
			live = lockLiveOnce(engine)
			require.Eventually(t, engine.syncMu.liveWaiting, 10*time.Second, time.Millisecond)
		}
		if calls == db.WatchReconcileSourcePageSize+1 {
			select {
			case <-live:
			default:
				t.Error("live work did not run between ownership pages")
			}
		}
		return nil, os.ErrNotExist
	}
	ctx := withHandoffPass(t.Context())
	deleted, err := engine.tombstoneMissingWatchSourcesLocked(ctx, []string{root}, spool)
	require.NoError(t, err)
	assert.Equal(t, db.WatchReconcileSourcePageSize+1, deleted)
	assert.True(t, handoffPassFrom(ctx).yielded.Load())
	session, err := database.GetSessionFull(t.Context(), fmt.Sprintf("session-%04d", db.WatchReconcileSourcePageSize))
	require.NoError(t, err)
	require.NotNil(t, session)
	assertSourceMissingState(t, session)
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
			t.Error("live work ran inside the drained missing-path check")
		default:
		}
		return os.Lstat(path)
	}
	require.True(t, engine.handoffLive(ctx))
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
	require.True(t, checked, "the drained batch must check the missing source")
	requireReceiveWithin(t, live, 10*time.Second)
}
