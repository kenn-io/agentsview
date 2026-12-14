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
