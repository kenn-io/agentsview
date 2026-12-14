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

func TestYieldedReconciliationWithholdsReplacementProof(t *testing.T) {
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
			engine.reconciliationSpoolFactory = func(ctx context.Context, path string) (reconciliationSpoolStore, error) {
				spool, err := factory(ctx, path)
				if err != nil {
					return nil, err
				}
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
			err := engine.ReconcileWatchRoots(t.Context(), []string{root, otherRoot}, false)
			var retryRoots []string
			if tc.live {
				// The live sync repoints ownership, so no stale proof remains.
				require.NoError(t, err)
			} else {
				var incomplete *incompleteReconciliationError
				require.ErrorAs(t, err, &incomplete)
				assert.True(t, incomplete.ReconciliationRetryYieldOnly())
				retryRoots = incomplete.ReconciliationRetryRoots()
				assert.ElementsMatch(t, []string{root, otherRoot}, retryRoots)
				plans, _ := engine.resolveReconciliationPlans(t.Context(), "", retryRoots, false, false)
				var scopes []reconciliationProviderScope
				for _, plan := range plans {
					require.NoError(t, plan.err)
					for _, scope := range plan.plan.Scopes {
						scopes = append(scopes, reconciliationProviderScope{
							agent: plan.agent, roots: scope.RetryRoots,
							proofScopes:                scope.PhysicalProofScopes,
							coverageIdentities:         scope.CoverageIdentities,
							requiredCoverageIdentities: plan.plan.RequiredCoverageIdentities,
						})
					}
				}
				spool, err := factory(t.Context(), database.Path())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, spool.CloseAndRemove(t.Context())) })
				ctx := withHandoffPass(t.Context())
				handoffPassFrom(ctx).yielded.Store(true)
				engine.syncMu.Lock()
				_, withheld, err := engine.tombstoneMissingWatchSourceScopesLocked(ctx, scopes, spool)
				engine.syncMu.Unlock()
				require.NoError(t, err)
				assert.ElementsMatch(t, []string{root, otherRoot}, withheld)
			}
			session, err := database.GetSessionFull(t.Context(), "moved-session")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Nil(t, session.SourceMissingAt)
			if tc.live {
				assert.Equal(t, filepath.Join(root, "new", "moved-session.jsonl"), *session.FilePath)
			}
			engine.reconciliationSpoolFactory = factory
			if !tc.live {
				require.NoError(t, engine.ReconcileWatchRoots(t.Context(), retryRoots, false))
				session, err = database.GetSessionFull(t.Context(), "moved-session")
				require.NoError(t, err)
				assertSourceMissingState(t, session)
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
	assert.Equal(t, 2*db.WatchReconcileSourcePageSize, deleted)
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
	assert.Equal(t, db.WatchReconcileSourcePageSize, deleted)
	assert.True(t, handoffPassFrom(ctx).yielded.Load())
	session, err := database.GetSessionFull(t.Context(), fmt.Sprintf("session-%04d", db.WatchReconcileSourcePageSize))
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
