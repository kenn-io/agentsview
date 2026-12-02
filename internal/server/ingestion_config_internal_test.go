package server

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestIngestionConfigReadsOneReloadedSnapshot(t *testing.T) {
	// Each reload returns one of two configurations whose disabled providers
	// and roots belong together. A reader must never mix them.
	snapshots := []config.Config{
		{
			AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {"/a"}},
			DisabledAgents: []parser.AgentType{parser.AgentGemini},
		},
		{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {"/b"}},
		},
	}
	var reloads atomic.Int64
	s := &Server{
		ingestionReloader: func(context.Context, bool) (config.Config, error) {
			return snapshots[reloads.Add(1)%2], nil
		},
	}
	s.cfg.AdoptSessionSources(snapshots[0])
	s.activeDisabledAgents = snapshots[0].DisabledAgents

	rollback := map[string]any{"disabled_agents": []parser.AgentType{}}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			assert.NoError(t, s.applyIngestionSettings(t.Context(), rollback))
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 200 {
				cfg := s.ingestionConfig()
				dirs := cfg.AgentDirs[parser.AgentClaude]
				if len(cfg.DisabledAgents) == 0 {
					assert.Equal(t, []string{"/b"}, dirs)
				} else {
					assert.Equal(t, []string{"/a"}, dirs)
				}
			}
		})
	}
	wg.Wait()
}

func TestProviderSettingsReconfigureOnDemandEngine(t *testing.T) {
	root := t.TempDir()
	engine := syncpkg.NewEngine(t.Context(), dbtest.OpenTestDB(t), syncpkg.EngineConfig{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentGemini: {root}},
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
	})
	t.Cleanup(engine.Close)
	require.Empty(t, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))

	s := &Server{
		onDemandEngine: engine,
		ingestionReloader: func(context.Context, bool) (config.Config, error) {
			return config.Config{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}},
			}, nil
		},
	}
	require.NoError(t, s.applyIngestionSettings(t.Context(),
		map[string]any{"disabled_agents": []parser.AgentType{}}))

	assert.Eventually(t, func() bool {
		return slices.Equal(
			engine.ReconciliationRootsForAgent(string(parser.AgentGemini)),
			[]string{root},
		)
	}, 5*time.Second, 10*time.Millisecond,
		"manual syncs use the saved provider selection")
}

func TestProviderUpdateOutlivesRequestAndStopsAtShutdown(t *testing.T) {
	root := t.TempDir()
	engine := syncpkg.NewEngine(t.Context(), dbtest.OpenTestDB(t), syncpkg.EngineConfig{DisabledAgents: []parser.AgentType{parser.AgentGemini}})
	s := &Server{onDemandEngine: engine, ingestionReloader: func(context.Context, bool) (config.Config, error) {
		return config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}, nil
	}}
	s.onDemandReconfigureMu.Lock()
	release := sync.OnceFunc(s.onDemandReconfigureMu.Unlock)
	t.Cleanup(release)
	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, s.applyIngestionSettings(ctx, map[string]any{"disabled_agents": []parser.AgentType{}}))
	cancel()
	release()
	require.Eventually(t, func() bool {
		return slices.Equal(engine.ReconciliationRootsForAgent(string(parser.AgentGemini)), []string{root})
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, s.Shutdown(t.Context()))
}

func TestProviderUpdateStopsWhenServerShutsDown(t *testing.T) {
	engine := syncpkg.NewEngine(t.Context(), dbtest.OpenTestDB(t), syncpkg.EngineConfig{})
	s := &Server{onDemandEngine: engine, ingestionReloader: func(context.Context, bool) (config.Config, error) {
		return config.Config{}, nil
	}}
	s.onDemandReconfigureMu.Lock()
	release := sync.OnceFunc(s.onDemandReconfigureMu.Unlock)
	t.Cleanup(release)
	require.NoError(t, s.applyIngestionSettings(t.Context(), map[string]any{"disabled_agents": []parser.AgentType{}}))
	require.NoError(t, s.Shutdown(t.Context()))
	release()
}

func TestScanFolderReloadDuringFirstManualSync(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	database := dbtest.OpenTestDB(t)
	reloaded := make(chan struct{})
	s := &Server{db: database, cfg: config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {oldRoot}}}, ingestionReloader: func(context.Context, bool) (config.Config, error) {
		close(reloaded)
		return config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {newRoot}}}, nil
	}}
	s.onDemandReconfigureMu.Lock()
	release := sync.OnceFunc(s.onDemandReconfigureMu.Unlock)
	t.Cleanup(release)
	result := make(chan error, 1)
	go func() {
		result <- s.applyIngestionSettings(t.Context(), map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}})
	}()
	<-reloaded
	select {
	case err := <-result:
		require.FailNow(t, "folder update finished before the ordering lock was released", "error: %v", err)
	case <-time.After(time.Second):
	}
	engine := s.syncEngineForLocal(t.Context(), database)
	t.Cleanup(engine.Close)
	assert.Equal(t, []string{oldRoot}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
	release()
	require.NoError(t, <-result)
	assert.Equal(t, []string{newRoot}, engine.ReconciliationRootsForAgent(string(parser.AgentGemini)))
}

func TestProviderOnlySaveUsesAsyncReload(t *testing.T) {
	var async bool
	s := &Server{db: dbtest.OpenTestDB(t), cfg: config.Config{DataDir: t.TempDir()}, ingestionReloader: func(_ context.Context, gotAsync bool) (config.Config, error) {
		async = gotAsync
		return config.Config{}, nil
	}}
	disabled := []string{"gemini"}
	_, err := s.humaUpdateSettings(t.Context(), &settingsInput{Body: settingsUpdateRequest{DisabledAgents: &disabled}})
	require.NoError(t, err)
	assert.True(t, async)
}

func TestProviderSettingsTimeoutDuringSyncSaysSyncIsRunning(t *testing.T) {
	s := &Server{
		ingestionReloader: func(_ context.Context, async bool) (config.Config, error) {
			assert.False(t, async)
			return config.Config{}, context.DeadlineExceeded
		},
	}
	s.cfg.DataDir = t.TempDir()

	err := s.applyIngestionSettings(t.Context(),
		map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}})

	var apiErr *apiResponseError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusConflict, apiErr.Status)
	assert.Equal(t, "A sync is still running. Save again when it finishes.", apiErr.Message)
}

func TestScanFolderAdoptionKeepsOrderingLock(t *testing.T) {
	root := t.TempDir()
	engine := syncpkg.NewEngine(t.Context(), dbtest.OpenTestDB(t), syncpkg.EngineConfig{})
	t.Cleanup(engine.Close)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() { releaseOnce(); <-finished })
	go func() {
		defer close(finished)
		_ = engine.RunExclusive(func() error { close(entered); <-release; return nil })
	}()
	<-entered
	s := &Server{onDemandEngine: engine, ingestionReloader: func(context.Context, bool) (config.Config, error) {
		return config.Config{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}, nil
	}}
	result := make(chan error, 1)
	go func() {
		result <- s.applyIngestionSettings(t.Context(), map[string]any{"restore_agent_dirs": map[parser.AgentType][]string{}})
	}()
	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("lockctx.Lock.func1")
	}, 5*time.Second, 10*time.Millisecond)
	s.mu.Lock()
	unlock := sync.OnceFunc(s.mu.Unlock)
	t.Cleanup(unlock)
	releaseOnce()
	require.Eventually(t, func() bool {
		return slices.Equal(engine.ReconciliationRootsForAgent(string(parser.AgentGemini)), []string{root})
	}, 5*time.Second, 10*time.Millisecond)
	acquired := s.onDemandReconfigureMu.TryLock()
	if acquired {
		s.onDemandReconfigureMu.Unlock()
	}
	unlock()
	assert.False(t, acquired, "ordering lock must cover adoption")
	require.NoError(t, <-result)
	assert.Equal(t, []string{root}, s.ingestionConfig().AgentDirs[parser.AgentGemini])
}
