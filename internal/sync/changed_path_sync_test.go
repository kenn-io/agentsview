package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/warp"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSyncChangedPathPlanGrokDeletedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	missingSummary := filepath.Join(root, "D%3A%5CRepos", "session-1", "summary.json")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "grok:session-1", Agent: "grok", Project: "fixture", Machine: "remote", FilePath: &missingSummary,
	}))
	liveSummary := filepath.Join(root, "D%3A%5CRepos", "session-2", "summary.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(liveSummary), 0o755))
	require.NoError(t, os.WriteFile(liveSummary, []byte(`{"summary":"Present session","firstPrompt":"hello"}`), 0o644))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "remote", Ephemeral: true,
	})
	t.Cleanup(engine.Close)
	path := filepath.Join(root, "D%3A%5CRepos", "session-1", "updates.jsonl")
	livePath := filepath.Join(filepath.Dir(liveSummary), "updates.jsonl")
	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path, livePath})
	require.NoError(t, err)
	assert.Empty(t, plan.FallbackProviders)
	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Stats.Failed)
	retained, err := database.GetSession(t.Context(), "grok:session-1")
	require.NoError(t, err)
	require.NotNil(t, retained)
	assert.Nil(t, retained.DeletedAt)
	live, err := database.GetSession(t.Context(), "grok:session-2")
	require.NoError(t, err)
	require.NotNil(t, live)
}

func TestSyncChangedPathPlanSourceRefreshFullParseCause(t *testing.T) {
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	path := fx.writeClaudeSession(t, "proj", "source-refresh.jsonl", "first")
	require.Equal(t, 1, fx.engine.SyncAll(t.Context(), nil).Synced)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.ClaudeUserJSON("second", "2024-01-01T00:00:02Z") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	plan, err := fx.engine.PlanChangedPathsContext(t.Context(), []string{path})
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	scope := plan.PruneScope(map[string]struct{}{path: {}})
	require.Len(t, scope.Files, 1)
	logs := syncfixture.CaptureCompressedRolloutLog(t)
	result, err := fx.engine.SyncChangedPathPlanWithOptionsContext(t.Context(), plan, ChangedPathSyncOptions{ForceFullParse: scope}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Stats.Synced)
	assert.Contains(t, logs.String(), "full parse claude "+path+": source refresh")
	fx.engine.SyncAllForceParse(t.Context(), nil)
	assert.Contains(t, logs.String(), "full parse claude "+path+": forced full sync")
}

func TestSyncChangedPathPlanDoesNotTombstonePendingDeletion(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	deletedPath := filepath.Join(t.TempDir(), "deleted.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "remote:retained", Agent: string(parser.AgentCowork),
		Project: "fixture", Machine: "remote", FilePath: &deletedPath,
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "remote", Ephemeral: true})
	t.Cleanup(engine.Close)
	plan := ChangedPathPlan{attribution: map[string]changedPathAttribution{
		deletedPath: {provenIrrelevant: true},
	}}

	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Zero(t, result.FilesDiscovered)
	retained, err := database.GetSession(t.Context(), "remote:retained")
	require.NoError(t, err)
	require.NotNil(t, retained)
	assert.Nil(t, retained.DeletedAt)
}

func TestSyncChangedPathPlanReportsOnlyMtimeCacheSuppression(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path := filepath.Join(root, "cached.jsonl")
	fingerprint := parser.SourceFingerprint{Key: path, Size: 7, MTimeNS: 42}
	source := parser.SourceRef{
		Provider: parser.AgentCowork, Key: path,
		DisplayPath: path, FingerprintKey: path,
	}
	provider := syncfixture.NewFixtureProvider(source, fingerprint, parser.ParseOutcome{})
	provider.Caps.Sync.SkipCacheFreshWithoutStoredRow = true
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:   "remote", Ephemeral: true,
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	cacheKey := sessionwrite.ProviderAgentSkipCacheKey(path, parser.AgentCowork)
	engine.writer.SkipCache[cacheKey] = fingerprint.MTimeNS
	file := parser.DiscoveredFile{
		Path: path, Agent: parser.AgentCowork,
		ProviderSource: &source, ProviderProcess: true,
	}
	plan := ChangedPathPlan{
		Files: []parser.DiscoveredFile{file},
		attribution: map[string]changedPathAttribution{
			path: {files: []parser.DiscoveredFile{file}},
		},
	}

	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.FilesDiscovered)
	assert.Equal(t, 1, result.FilesProcessed)
	assert.Equal(t, 1, result.Stats.Skipped)
	assert.Equal(t, map[string]struct{}{changedPathSourceKey(file): {}}, result.CachedSourceKeys)
	assert.Empty(t, result.CachedFallbackProviders)
	assert.NotContains(t, provider.Calls, "parse")
}

func TestSyncChangedPathPlanFullParseScopeUsesDurableAttemptCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		plan           func(parser.DiscoveredFile) ChangedPathPlan
		options        func(parser.DiscoveredFile) ChangedPathSyncOptions
		fallback       bool
		cached         bool
		planForceParse bool
	}{
		{
			name: "exact source",
			plan: func(file parser.DiscoveredFile) ChangedPathPlan {
				return ChangedPathPlan{Files: []parser.DiscoveredFile{file}}
			},
			options: func(file parser.DiscoveredFile) ChangedPathSyncOptions {
				return ChangedPathSyncOptions{ForceFullParse: ChangedPathPruneScope{
					Files: []parser.DiscoveredFile{file},
				}}
			},
		},
		{
			name: "fallback provider",
			plan: func(parser.DiscoveredFile) ChangedPathPlan {
				return ChangedPathPlan{FallbackProviders: []parser.AgentType{
					parser.AgentCowork,
				}}
			},
			options: func(parser.DiscoveredFile) ChangedPathSyncOptions {
				return ChangedPathSyncOptions{ForceFullParse: ChangedPathPruneScope{
					FallbackProviders: []parser.AgentType{parser.AgentCowork},
				}}
			},
			fallback: true,
		},
		{
			name: "exact source already attempted",
			plan: func(file parser.DiscoveredFile) ChangedPathPlan {
				return ChangedPathPlan{Files: []parser.DiscoveredFile{file}}
			},
			options: func(file parser.DiscoveredFile) ChangedPathSyncOptions {
				return ChangedPathSyncOptions{ForceFullParse: ChangedPathPruneScope{
					Files: []parser.DiscoveredFile{file},
				}}
			},
			cached:         true,
			planForceParse: true,
		},
		{
			name: "fallback source already attempted",
			plan: func(parser.DiscoveredFile) ChangedPathPlan {
				return ChangedPathPlan{FallbackProviders: []parser.AgentType{
					parser.AgentCowork,
				}}
			},
			options: func(parser.DiscoveredFile) ChangedPathSyncOptions {
				return ChangedPathSyncOptions{ForceFullParse: ChangedPathPruneScope{
					FallbackProviders: []parser.AgentType{parser.AgentCowork},
				}}
			},
			fallback: true,
			cached:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			path, fingerprint := syncfixture.WriteProviderSource(t, root, "armed.jsonl")
			source := syncfixture.FixtureSource(path)
			provider := syncfixture.NewFixtureProvider(
				source, fingerprint, parser.ParseOutcome{ResultSetComplete: true},
			)
			provider.Caps.Sync.SkipCacheFreshWithoutStoredRow = true
			if tc.fallback {
				provider.Discovered = []parser.SourceRef{source}
			}
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentCowork: {root},
				},
				Machine: "remote", Ephemeral: true,
				ProviderFactories: []parser.ProviderFactory{
					syncfixture.FixtureFactory{Provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
				},
			})
			t.Cleanup(engine.Close)
			if tc.cached {
				engine.writer.SkipCache[sessionwrite.ProviderAgentSkipCacheKey(path, parser.AgentCowork)] = fingerprint.MTimeNS
			}
			file := parser.DiscoveredFile{
				Path: path, Agent: parser.AgentCowork,
				ProviderSource: &source, ProviderProcess: true,
				ForceParse: tc.planForceParse,
			}

			result, err := engine.SyncChangedPathPlanWithOptionsContext(
				t.Context(), tc.plan(file), tc.options(file), nil,
			)
			require.NoError(t, err)
			assert.Equal(t, 1, result.FilesProcessed)
			if tc.cached {
				assert.Equal(t, 1, result.Stats.Skipped)
				assert.Empty(t, provider.ParseRequests)
			} else {
				assert.Zero(t, result.Stats.Skipped)
				require.Len(t, provider.ParseRequests, 1)
				assert.True(t, provider.ParseRequests[0].ForceParse)
			}
		})
	}
}

func TestSyncChangedPathPlanCancelledProviderAdvancesEachPass(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	t.Cleanup(fx.engine.Close)
	for _, name := range []string{"one", "two", "three"} {
		fx.writeClaudeSession(t, "project", name+".jsonl", name)
	}
	fx.engine.pendingBatchOverride = 1
	fx.engine.remoteProgress = make(RemoteImportProgress)
	providers := []parser.AgentType{parser.AgentClaude}
	plan := ChangedPathPlan{FallbackProviders: providers}
	options := ChangedPathSyncOptions{ForceFullParse: ChangedPathPruneScope{FallbackProviders: providers}}
	for _, remaining := range []int{3, 2} {
		ctx, cancel := context.WithCancel(t.Context())
		result, _ := fx.engine.SyncChangedPathPlanWithOptionsContext(ctx, plan, options, func(p Progress) {
			if p.SessionsDone == 1 {
				cancel()
			}
		})
		cancel()
		require.True(t, result.Stats.Aborted)
		require.Equal(t, 1, result.Stats.Synced)
		require.Equal(t, remaining, result.Stats.TotalSessions)
	}
	result, err := fx.engine.SyncChangedPathPlanWithOptionsContext(t.Context(), plan, options, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.FilesProcessed)
	assert.Equal(t, 1, result.Stats.Synced)
	for _, name := range []string{"one", "two", "three"} {
		session, err := fx.db.GetSession(t.Context(), name)
		require.NoError(t, err)
		require.NotNil(t, session)
	}
}

func TestSyncChangedPathPlanDiscoveryFailureStillImportsOtherProviders(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root, broken := t.TempDir(), t.TempDir()
	dbtest.WriteTestFile(t, filepath.Join(broken, warp.WarpDBFilename), []byte("unreadable"))
	path := filepath.Join(root, "proj", "healthy.jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.ClaudeUserJSON("hello", "2026-01-01T00:00:00Z")))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}, parser.AgentWarp: {broken}},
		Machine:   "remote", Ephemeral: true,
	})
	t.Cleanup(engine.Close)
	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{path})
	require.NoError(t, err)
	require.Len(t, plan.Files, 1)
	plan.FallbackProviders = []parser.AgentType{parser.AgentWarp}
	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.Error(t, err)
	assert.False(t, result.Stats.ProcessingComplete())
	assert.Equal(t, 1, result.Stats.Synced)
	session, err := database.GetSession(t.Context(), "healthy")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestSyncChangedPathPlanFallbackDiscoveryStaysProviderBounded(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	var callsA, callsB int
	caps := changedPathPlanCapabilities()
	sourcePath := filepath.Join(rootA, "fallback.jsonl")
	factoryA := changedPathPlanFactory{agent: "fallback-a", caps: caps}
	factoryA.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{
			discoveries: &callsA,
			discovered: []parser.SourceRef{{
				Provider: factoryA.agent, Key: sourcePath,
				DisplayPath: sourcePath, FingerprintKey: sourcePath,
			}},
		}
	}
	factoryB := changedPathPlanFactory{agent: "fallback-b", caps: caps}
	factoryB.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
		return &changedPathPlanProvider{discoveries: &callsB}
	}
	engine := newChangedPathPlanEngine(t, map[parser.AgentType][]string{
		factoryA.agent: {rootA}, factoryB.agent: {rootB},
	}, factoryA, factoryB)
	t.Cleanup(engine.Close)
	plan := ChangedPathPlan{FallbackProviders: []parser.AgentType{factoryA.agent}}

	result, err := engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	require.Error(t, err, "the fake has no fingerprint implementation")
	assert.Equal(t, 1, result.FilesDiscovered)
	assert.Equal(t, 1, result.FilesProcessed)
	assert.Equal(t, 1, result.Stats.Failed)
	assert.Equal(t, 1, callsA)
	assert.Zero(t, callsB)
}

func TestSyncChangedPathPlanRemoteForceReplacePreservesMissingOwnedMember(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	path, fingerprint := syncfixture.WriteProviderSource(t, root, "container.jsonl")
	source := syncfixture.FixtureSource(path)
	provider := syncfixture.NewFixtureProvider(source, fingerprint, parser.ParseOutcome{
		SkipReason:        parser.SkipNonInteractive,
		ResultSetComplete: true,
		ForceReplace:      true,
	})
	storedPath := "remote:" + path
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "cowork:missing", Agent: string(parser.AgentCowork),
		Project: "fixture-project", Machine: "remote", FilePath: &storedPath,
	}))
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		Machine:   "remote", Ephemeral: true,
		ProviderFactories: []parser.ProviderFactory{syncfixture.FixtureFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
		PathRewriter: func(value string) string { return "remote:" + value },
	})
	t.Cleanup(engine.Close)
	file := parser.DiscoveredFile{
		Path: path, Agent: parser.AgentCowork,
		ProviderSource: &source, ProviderProcess: true,
	}

	result, err := engine.SyncChangedPathPlanContext(t.Context(), ChangedPathPlan{
		Files: []parser.DiscoveredFile{file},
	}, nil)
	require.NoError(t, err)
	assert.Zero(t, result.Stats.Failed)
	retained, err := database.GetSession(t.Context(), "cowork:missing")
	require.NoError(t, err)
	require.NotNil(t, retained)
	assert.Nil(t, retained.DeletedAt)
}

func TestRemoteChangedPathWorkBoundedByPlannedSources(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, unrelatedRoots int) (
		providerCalls, unrelatedProviders, unrelatedDiscoveries, globalLinkPasses int,
	) {
		t.Helper()
		database := dbtest.OpenTestDB(t)
		root := t.TempDir()
		path := filepath.Join(root, "planned.jsonl")
		fingerprint := parser.SourceFingerprint{Key: path, Size: 7, MTimeNS: 42}
		source := parser.SourceRef{
			Provider: parser.AgentCowork, Key: path,
			DisplayPath: path, FingerprintKey: path,
		}
		provider := syncfixture.NewFixtureProvider(source, fingerprint, parser.ParseOutcome{})
		provider.Caps.Sync.SkipCacheFreshWithoutStoredRow = true
		unrelatedAgent := parser.AgentType("unrelated-provider")
		unrelatedFactory := changedPathPlanFactory{
			agent: unrelatedAgent, caps: changedPathPlanCapabilities(),
		}
		unrelatedFactory.provider = func(parser.ProviderConfig) *changedPathPlanProvider {
			unrelatedProviders++
			return &changedPathPlanProvider{discoveries: &unrelatedDiscoveries}
		}
		roots := make([]string, 0, unrelatedRoots)
		for i := range unrelatedRoots {
			roots = append(roots, filepath.Join(root, "unrelated", fmt.Sprintf("%04d", i)))
		}
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCowork: {root}, unrelatedAgent: roots,
			},
			Machine: "remote", Ephemeral: true,
			ProviderFactories: []parser.ProviderFactory{
				syncfixture.FixtureFactory{Provider: provider}, unrelatedFactory,
			},
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
				unrelatedAgent:     parser.ProviderMigrationProviderAuthoritative,
			},
		})
		t.Cleanup(engine.Close)
		engine.writer.SkipCache[sessionwrite.ProviderAgentSkipCacheKey(path, parser.AgentCowork)] = fingerprint.MTimeNS
		file := parser.DiscoveredFile{
			Path: path, Agent: parser.AgentCowork,
			ProviderSource: &source, ProviderProcess: true,
		}
		metrics := &sessionwrite.ReconciliationRuntimeMetrics{}
		ctx := context.WithValue(
			t.Context(), sessionwrite.ReconciliationMetricsContextKey{}, metrics,
		)
		unrelatedProviders = 0 // the engine constructs each provider once at start
		result, err := engine.SyncChangedPathPlanContext(ctx, ChangedPathPlan{
			Files: []parser.DiscoveredFile{file},
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, result.FilesProcessed)
		return len(provider.Calls), unrelatedProviders, unrelatedDiscoveries,
			metrics.Snapshot(sessionwrite.ReconciliationMetrics{}).GlobalLinkPasses
	}

	var baselineCalls int
	for _, cardinality := range []int{1, 1_000, 10_000} {
		calls, providers, unrelated, globalLinks := run(t, cardinality)
		if cardinality == 1 {
			baselineCalls = calls
		}
		assert.Equal(t, baselineCalls, calls)
		assert.Zero(t, providers, "a planned source must not construct unrelated providers")
		assert.Zero(t, unrelated)
		assert.Zero(t, globalLinks,
			"bounded changed-path work must not invoke archive-wide linking")
	}
}

func TestClaudeSubagentIndexAttachedInChangedPathPasses(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(t *testing.T, engine *Engine, fixture *syncfixture.ClaudeIndexFixture){
		"syncChangedPathsLocked": func(t *testing.T, engine *Engine, fixture *syncfixture.ClaudeIndexFixture) {
			t.Helper()
			engine.syncMu.Lock()
			_, _, err := engine.syncChangedPathsLocked(t.Context(), []string{fixture.First, fixture.Second})
			engine.syncMu.Unlock()
			require.NoError(t, err)
		},
		"SyncChangedPathPlanWithOptionsContext": func(t *testing.T, engine *Engine, fixture *syncfixture.ClaudeIndexFixture) {
			t.Helper()
			var plan ChangedPathPlan
			for _, path := range []string{fixture.First, fixture.Second} {
				plan.Files = append(plan.Files, parser.DiscoveredFile{
					Path: path, Agent: parser.AgentClaude, ProviderProcess: true,
					ProviderSource: &parser.SourceRef{
						Provider: parser.AgentClaude, Key: path,
						DisplayPath: path, FingerprintKey: path,
					},
				})
			}
			_, err := engine.SyncChangedPathPlanWithOptionsContext(
				t.Context(), plan, ChangedPathSyncOptions{}, nil,
			)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := syncfixture.NewClaudeIndexFixture(t)
			engine := NewEngine(t.Context(), dbtest.OpenTestDB(t), claudeIndexConfig(fixture))
			t.Cleanup(engine.Close)
			run(t, engine, fixture)
			fixture.AssertSharedIndex(t)
		})
	}
}

func claudeIndexConfig(fixture *syncfixture.ClaudeIndexFixture) EngineConfig {
	return EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fixture.Root},
		},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{fixture.Factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	}
}
