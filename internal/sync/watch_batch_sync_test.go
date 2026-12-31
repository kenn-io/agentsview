package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

type watchBatchTestError struct {
	cause     error
	paths     []string
	roots     []string
	deferOnly bool
}

func (e *watchBatchTestError) Error() string { return e.cause.Error() }
func (e *watchBatchTestError) Unwrap() error { return e.cause }
func (e *watchBatchTestError) ReconciliationRetryPaths() []string {
	return append([]string(nil), e.paths...)
}

func (e *watchBatchTestError) ReconciliationRetryRoots() []string {
	return append([]string(nil), e.roots...)
}
func (e *watchBatchTestError) ReconciliationRetryDeferOnly() bool { return e.deferOnly }

type watchBatchTestSyncer struct {
	pathErr     error
	rootErr     error
	rootCalls   int
	plannedPath []string
}

func (s *watchBatchTestSyncer) SyncPathsContext(_ context.Context, paths []string) error {
	s.plannedPath = append([]string(nil), paths...)
	return s.pathErr
}

func (*watchBatchTestSyncer) HasActiveSessionSourceBelow(context.Context, string, string) (bool, error) {
	return false, nil
}
func (*watchBatchTestSyncer) ReconciliationRootsForAgent(string) []string { return nil }
func (s *watchBatchTestSyncer) ReconcileWatchRoots(context.Context, []string, bool) error {
	s.rootCalls++
	return s.rootErr
}

func (s *watchBatchTestSyncer) ReconcileWatchRootsAfterLostEvents(context.Context, []string, bool) error {
	s.rootCalls++
	return s.rootErr
}

func TestWatchBatchDeferOnlyCompositionAndRootScope(t *testing.T) {
	t.Parallel()
	pathCause := errors.New("deferred path")
	rootCause := errors.New("typed root")
	pathPhase := watchBatchReconciliationError(&watchBatchTestError{
		cause: pathCause, paths: []string{"path", "path"}, deferOnly: true,
	}, []string{"fallback"}, nil, false, false, 0)
	rootPhase := watchBatchReconciliationError(&watchBatchTestError{
		cause: rootCause, roots: []string{"failed", "failed"},
	}, nil, []string{"successful", "failed"}, false, true, 0)
	err := composeWatchBatchErrors(pathPhase, rootPhase)
	var retry interface{ WatchRetryBatch() filewatch.WatchBatch }
	require.ErrorAs(t, err, &retry)
	require.ErrorIs(t, err, pathCause)
	require.ErrorIs(t, err, rootCause)
	assert.Equal(t, filewatch.WatchBatch{
		Paths: []string{"path"}, ReconcileRoots: []string{"failed"}, LostEvents: true,
	}, retry.WatchRetryBatch())
	untyped := watchBatchReconciliationError(
		errors.New("untyped root"), nil,
		[]string{"successful", "failed"}, false, false, 0,
	)
	require.ErrorAs(t, untyped, &retry)
	assert.Equal(t, []string{"successful", "failed"}, retry.WatchRetryBatch().ReconcileRoots)

	full := composeWatchBatchErrors(
		&filewatch.BatchError{Cause: pathCause, Retry: filewatch.WatchBatch{Paths: []string{"path"}}},
		&filewatch.BatchError{Cause: rootCause, Retry: filewatch.WatchBatch{FullSync: true, LostEvents: true}},
	)
	require.ErrorAs(t, full, &retry)
	assert.Equal(t, filewatch.WatchBatch{FullSync: true, LostEvents: true}, retry.WatchRetryBatch())
}

func TestWatchBatchKeepsEmptyTypedRootScope(t *testing.T) {
	t.Parallel()
	cause := errors.New("deferred path")
	err := watchBatchReconciliationError(&watchBatchTestError{
		cause: cause, paths: []string{"deferred"}, roots: []string{},
	}, []string{"fallback"}, []string{"original-root"}, false, false, 0)

	var retry interface{ WatchRetryBatch() filewatch.WatchBatch }
	require.ErrorAs(t, err, &retry)
	assert.Equal(t, filewatch.WatchBatch{Paths: []string{"deferred"}}, retry.WatchRetryBatch())
}

func TestApplyWatchBatchRunsRootsOnlyForDeferOnlyPathErrors(t *testing.T) {
	t.Parallel()
	pathCause := errors.New("deferred path")
	root := t.TempDir()
	syncer := &watchBatchTestSyncer{pathErr: &watchBatchTestError{
		cause: pathCause, paths: []string{filepath.Join(root, "deferred")}, deferOnly: true,
	}}
	err := ApplyWatchBatch(t.Context(), syncer, filewatch.WatchBatch{
		Paths: []string{filepath.Join(root, "changed")}, ReconcileRoots: []string{root},
	}, nil)
	require.Error(t, err)
	assert.Equal(t, 1, syncer.rootCalls)
	var retry interface{ WatchRetryBatch() filewatch.WatchBatch }
	require.ErrorAs(t, err, &retry)
	assert.Equal(t, []string{filepath.Join(root, "deferred")}, retry.WatchRetryBatch().Paths)
	assert.Empty(t, retry.WatchRetryBatch().ReconcileRoots)

	classification := errors.New("classification")
	syncer = &watchBatchTestSyncer{pathErr: &watchBatchTestError{
		cause: classification, paths: []string{"deferred"}, deferOnly: false,
	}}
	err = ApplyWatchBatch(t.Context(), syncer, filewatch.WatchBatch{
		Paths: []string{"changed"}, ReconcileRoots: []string{"root"},
	}, nil)
	require.Error(t, err)
	assert.Zero(t, syncer.rootCalls)
	require.ErrorAs(t, err, &retry)
	assert.Equal(t, filewatch.WatchBatch{Paths: []string{"changed"}, ReconcileRoots: []string{"root"}}, retry.WatchRetryBatch())
	assert.ErrorIs(t, err, classification)
}

func TestApplyWatchBatchComposesDeferredPathAndRootFailure(t *testing.T) {
	t.Parallel()
	pathCause := errors.New("deferred path")
	rootCause := errors.New("root failure")
	root := filepath.Join(t.TempDir(), "root")
	syncer := &watchBatchTestSyncer{
		pathErr: &watchBatchTestError{
			cause: pathCause, paths: []string{"deferred"}, deferOnly: true,
		},
		rootErr: &watchBatchTestError{cause: rootCause, roots: []string{"failed-root"}},
	}
	err := ApplyWatchBatch(t.Context(), syncer, filewatch.WatchBatch{
		Paths: []string{"changed"}, ReconcileRoots: []string{root}, LostEvents: true,
	}, nil)
	require.Error(t, err)
	assert.Equal(t, 1, syncer.rootCalls)
	require.ErrorIs(t, err, pathCause)
	require.ErrorIs(t, err, rootCause)
	var retry interface{ WatchRetryBatch() filewatch.WatchBatch }
	require.ErrorAs(t, err, &retry)
	assert.Equal(t, filewatch.WatchBatch{
		Paths: []string{"deferred"}, ReconcileRoots: []string{"failed-root"}, LostEvents: true,
	}, retry.WatchRetryBatch())
}

func TestValidateWatchBatchRejectsMalformedScope(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	child := filepath.Join(root, "nested")
	tests := []struct {
		name     string
		batch    filewatch.WatchBatch
		recovery *WatchRecoveryScope
	}{
		{name: "empty"},
		{name: "blank path", batch: filewatch.WatchBatch{Paths: []string{""}}},
		{name: "blank reconciliation root", batch: filewatch.WatchBatch{ReconcileRoots: []string{""}}},
		{name: "blank rename path", batch: filewatch.WatchBatch{Renames: []filewatch.WatchRename{{}}}},
		{name: "invalid item type", batch: filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: root, ItemType: filewatch.WatchItemType(99),
		}}}},
		{name: "full retains paths", batch: filewatch.WatchBatch{FullSync: true, Paths: []string{root}}, recovery: &WatchRecoveryScope{}},
		{name: "full retains roots", batch: filewatch.WatchBatch{FullSync: true, ReconcileRoots: []string{root}}, recovery: &WatchRecoveryScope{}},
		{name: "full retains renames", batch: filewatch.WatchBatch{FullSync: true, Renames: []filewatch.WatchRename{{Path: root}}}, recovery: &WatchRecoveryScope{}},
		{name: "full without recovery", batch: filewatch.WatchBatch{FullSync: true}},
		{name: "rename without recovery", batch: filewatch.WatchBatch{Renames: []filewatch.WatchRename{{Path: root, ItemType: filewatch.ItemIsFile}}}},
		{name: "blank available recovery root", batch: filewatch.WatchBatch{FullSync: true}, recovery: &WatchRecoveryScope{AvailableRoots: []string{""}}},
		{name: "blank deferred recovery root", batch: filewatch.WatchBatch{FullSync: true}, recovery: &WatchRecoveryScope{DeferredRoots: []string{""}}},
		{name: "equal recovery roots", batch: filewatch.WatchBatch{FullSync: true}, recovery: &WatchRecoveryScope{AvailableRoots: []string{root}, DeferredRoots: []string{root}}},
		{name: "available ancestor overlaps deferred", batch: filewatch.WatchBatch{FullSync: true}, recovery: &WatchRecoveryScope{AvailableRoots: []string{root}, DeferredRoots: []string{child}}},
		{name: "deferred ancestor overlaps available", batch: filewatch.WatchBatch{FullSync: true}, recovery: &WatchRecoveryScope{AvailableRoots: []string{child}, DeferredRoots: []string{root}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Error(t, ValidateWatchBatch(tt.batch, tt.recovery))
		})
	}
}

func TestSyncWatchBatchThenRunChangedPathCardinalityAndSerialization(t *testing.T) {
	const agent parser.AgentType = "watch-batch-cardinality"
	type outcome struct {
		classifications int32
		parses          int32
	}
	var outcomes []outcome
	for _, unrelated := range []int{1, 40} {
		t.Run(fmt.Sprintf("unrelated-%d", unrelated), func(t *testing.T) {
			database, engine, provider, _, path := newChangedPathOutcomeEngine(
				t, agent, func(path string) parser.ParseOutcome {
					started := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
					return parser.ParseOutcome{
						Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
							Session: parser.ParsedSession{
								ID: "changed", Agent: agent, Project: "project",
								Machine: "local", StartedAt: started, EndedAt: started,
								File: parser.FileInfo{Path: path},
							},
						}, DataVersion: parser.DataVersionCurrent}},
						ResultSetComplete: true,
					}
				},
			)
			syncfixture.SeedUnrelatedSessions(t, database, unrelated, "unrelated-")

			callbackEntered := make(chan struct{})
			releaseCallback := make(chan struct{})
			firstDone := make(chan error, 1)
			go func() {
				_, err := engine.SyncWatchBatchThenRun(
					t.Context(), filewatch.WatchBatch{Paths: []string{path}}, nil,
					func() error {
						stored, getErr := database.GetSession(t.Context(), "changed")
						if getErr != nil {
							return getErr
						}
						if stored == nil {
							return errors.New("changed session unavailable to callback")
						}
						close(callbackEntered)
						<-releaseCallback
						return nil
					},
				)
				firstDone <- err
			}()
			require.Eventually(t, func() bool {
				select {
				case <-callbackEntered:
					return true
				default:
					return false
				}
			}, time.Second, time.Millisecond)

			secondDone := make(chan error, 1)
			go func() {
				secondDone <- engine.SyncPathsContext(t.Context(), []string{path})
			}()
			select {
			case err := <-secondDone:
				require.Failf(t, "concurrent sync entered callback critical section", "%v", err)
			case <-time.After(25 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held callback keeps the second sync out
			}
			close(releaseCallback)
			require.NoError(t, <-firstDone)
			require.NoError(t, <-secondDone)
			outcomes = append(outcomes, outcome{
				classifications: provider.ChangedPathCalls.Load(),
				parses:          provider.ParseCalls.Load(),
			})
		})
	}
	require.Len(t, outcomes, 2)
	assert.Equal(t, outcomes[0], outcomes[1])
	assert.Positive(t, outcomes[0].parses)
}

func TestSyncWatchBatchThenRunMissingPathTombstoneIsCardinalityBounded(t *testing.T) {
	const agent parser.AgentType = "watch-batch-delete"
	var classifications []int32
	for _, unrelated := range []int{1, 40} {
		t.Run(fmt.Sprintf("unrelated-%d", unrelated), func(t *testing.T) {
			database, engine, provider, _, path := newChangedPathOutcomeEngine(
				t, agent, func(path string) parser.ParseOutcome {
					started := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
					return parser.ParseOutcome{
						Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
							Session: parser.ParsedSession{
								ID: "deleted", Agent: agent, Project: "project",
								Machine: "local", StartedAt: started, EndedAt: started,
								File: parser.FileInfo{Path: path},
							},
						}, DataVersion: parser.DataVersionCurrent}},
						ResultSetComplete: true,
					}
				},
			)
			_, err := engine.SyncWatchBatchThenRun(
				t.Context(), filewatch.WatchBatch{Paths: []string{path}}, nil, func() error { return nil },
			)
			require.NoError(t, err)
			syncfixture.SeedUnrelatedSessions(t, database, unrelated, "delete-unrelated-")
			provider.ChangedPathCalls.Store(0)
			provider.Source = nil
			require.NoError(t, os.Remove(path))
			_, err = engine.SyncWatchBatchThenRun(
				t.Context(), filewatch.WatchBatch{Paths: []string{path}}, nil,
				func() error {
					stored, getErr := database.GetSession(t.Context(), "deleted")
					require.NoError(t, getErr)
					assert.NotNil(t, stored)
					full, fullErr := database.GetSessionFull(t.Context(), "deleted")
					require.NoError(t, fullErr)
					syncfixture.AssertSourceMissingState(t, full)
					return nil
				},
			)
			require.NoError(t, err)
			classifications = append(classifications, provider.ChangedPathCalls.Load())
		})
	}
	require.Len(t, classifications, 2)
	assert.Equal(t, classifications[0], classifications[1])
	assert.Equal(t, int32(1), classifications[0])
}

func TestSyncWatchBatchThenRunReportsProgressBeforeReconciliationDiscoveryReturns(
	t *testing.T,
) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const agent parser.AgentType = "watch-batch-blocked-discovery"
		root := t.TempDir()
		started := make(chan struct{}, 1)
		release := make(chan struct{}, 1)
		defer func() {
			select {
			case release <- struct{}{}:
			default:
			}
		}()
		provider := &syncfixture.StreamingProvider{
			Def: parser.AgentDef{Type: agent, FileBased: true},
			Caps: parser.Capabilities{Source: parser.SourceCapabilities{
				DiscoverSources:    parser.CapabilitySupported,
				StreamingDiscovery: parser.CapabilitySupported,
				WatchSources:       parser.CapabilitySupported,
			}},
			DiscoverStarted: started,
			DiscoverRelease: release,
		}
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
			AgentDirs:          map[parser.AgentType][]string{agent: {root}},
			Machine:            "local",
			ProgressStallAfter: time.Nanosecond,
			ProviderFactories: []parser.ProviderFactory{
				syncfixture.StreamingFactory{Provider: provider},
			},
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				agent: parser.ProviderMigrationProviderAuthoritative,
			},
		})
		t.Cleanup(engine.Close)
		done := make(chan error, 1)
		go func() {
			_, err := engine.SyncWatchBatchThenRun(
				t.Context(), filewatch.WatchBatch{ReconcileRoots: []string{root}}, nil, nil,
			)
			done <- err
		}()
		synctest.Wait()
		select {
		case <-started:
		default:
			require.FailNow(t, "watch batch did not enter reconciliation discovery")
		}

		progress := requireStalledCurrentProgress(t, engine)
		assert.Equal(t, PhaseDiscovering, progress.Phase)

		release <- struct{}{}
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			require.FailNow(t, "watch batch did not finish after discovery resumed")
		}
	})
}

func TestSyncWatchBatchThenRunReportsProgressBeforeChangedPathParseReturns(
	t *testing.T,
) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const agent parser.AgentType = "watch-batch-blocked-changed-path"
		root := t.TempDir()
		path := filepath.Join(root, "source.jsonl")
		require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
		started := make(chan struct{}, 1)
		release := make(chan struct{}, 1)
		defer func() {
			select {
			case release <- struct{}{}:
			default:
			}
		}()
		source := parser.SourceRef{
			Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
		}
		provider := &syncfixture.StreamingProvider{
			Def: parser.AgentDef{Type: agent, FileBased: true},
			Caps: parser.Capabilities{Source: parser.SourceCapabilities{
				DiscoverSources:    parser.CapabilitySupported,
				StreamingDiscovery: parser.CapabilitySupported,
				WatchSources:       parser.CapabilitySupported,
				FindSource:         parser.CapabilitySupported,
			}},
			Source:       &source,
			ParseStarted: started,
			ParseRelease: release,
			ParseOutcome: parser.ParseOutcome{ResultSetComplete: true},
		}
		engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
			AgentDirs:          map[parser.AgentType][]string{agent: {root}},
			Machine:            "local",
			ProgressStallAfter: time.Nanosecond,
			ProviderFactories: []parser.ProviderFactory{
				syncfixture.StreamingFactory{Provider: provider},
			},
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				agent: parser.ProviderMigrationProviderAuthoritative,
			},
		})
		t.Cleanup(engine.Close)
		done := make(chan error, 1)
		go func() {
			_, err := engine.SyncWatchBatchThenRun(
				t.Context(), filewatch.WatchBatch{Paths: []string{path}}, nil, nil,
			)
			done <- err
		}()
		synctest.Wait()
		select {
		case <-started:
		default:
			require.FailNow(t, "watch batch did not enter changed-path parsing")
		}

		progress := requireStalledCurrentProgress(t, engine)
		assert.Equal(t, PhaseSyncing, progress.Phase)

		release <- struct{}{}
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			require.FailNow(t, "watch batch did not finish after parsing resumed")
		}
	})
}

func TestSyncWatchBatchThenRunClearsProgressBeforePostSyncWork(t *testing.T) {
	t.Parallel()
	const agent parser.AgentType = "watch-batch-post-sync-work"
	_, engine, _, _, path := newChangedPathOutcomeEngine(
		t, agent, func(string) parser.ParseOutcome {
			return parser.ParseOutcome{ResultSetComplete: true}
		},
	)
	workCalled := false

	_, err := engine.SyncWatchBatchThenRun(
		t.Context(), filewatch.WatchBatch{Paths: []string{path}}, nil,
		func() error {
			workCalled = true
			_, active := engine.CurrentProgress()
			assert.False(t, active,
				"post-sync work must not inherit completed sync progress")
			return nil
		},
	)

	require.NoError(t, err)
	assert.True(t, workCalled)
}

func TestApplyWatchBatchReportsProgressBeforeUnknownRenameStatReturns(
	t *testing.T,
) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const agent parser.AgentType = "watch-batch-blocked-rename-plan"
		_, engine, _, _, path := newChangedPathOutcomeEngine(
			t, agent, func(string) parser.ParseOutcome {
				return parser.ParseOutcome{ResultSetComplete: true}
			},
		)
		engine.progressStallAfter = time.Nanosecond
		started := make(chan struct{}, 1)
		release := make(chan struct{}, 1)
		defer func() {
			select {
			case release <- struct{}{}:
			default:
			}
		}()
		realStat := engine.writer.Stat
		engine.writer.Stat = func(got string) (os.FileInfo, error) {
			assert.Equal(t, path, got)
			started <- struct{}{}
			<-release
			return realStat(got)
		}
		done := make(chan error, 1)
		go func() {
			err := ApplyWatchBatch(
				t.Context(), engine, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
					Path: path, Agent: string(agent), ItemType: filewatch.ItemIsUnknown,
				}}}, &WatchRecoveryScope{},
			)
			done <- err
		}()
		synctest.Wait()
		select {
		case <-started:
		case err := <-done:
			require.FailNow(t, "watch batch bypassed the owned planning stat", "%v", err)
		default:
			require.FailNow(t, "watch batch did not enter rename planning stat")
		}

		progress := requireStalledCurrentProgress(t, engine)
		assert.Equal(t, PhaseDiscovering, progress.Phase)

		release <- struct{}{}
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			require.FailNow(t, "watch batch did not finish after planning resumed")
		}
		_, active := engine.CurrentProgress()
		assert.False(t, active)
	})
}

func TestValidateWatchBatchAcceptsBoundedAndAuthoritativeScopes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	other := t.TempDir()
	tests := []struct {
		name     string
		batch    filewatch.WatchBatch
		recovery *WatchRecoveryScope
	}{
		{name: "path", batch: filewatch.WatchBatch{Paths: []string{filepath.Join(root, "session.jsonl")}}},
		{name: "root", batch: filewatch.WatchBatch{ReconcileRoots: []string{root}, LostEvents: true}},
		{name: "full", batch: filewatch.WatchBatch{FullSync: true, LostEvents: true}, recovery: &WatchRecoveryScope{AvailableRoots: []string{root}, DeferredRoots: []string{other}}},
		{name: "rename", batch: filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: filepath.Join(root, "old"), Root: root, ItemType: filewatch.ItemIsDir,
		}}}, recovery: &WatchRecoveryScope{AvailableRoots: []string{root}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.NoError(t, ValidateWatchBatch(tt.batch, tt.recovery))
		})
	}
}

func TestChangedPathSavePrecedesSearchRepair(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const agent parser.AgentType = "watch-search-repair"
		const content = "saved before search repair"
		d, engine, provider, _, path := newChangedPathOutcomeEngine(t, agent, func(path string) parser.ParseOutcome {
			return parser.ParseOutcome{
				Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
					Session: parser.ParsedSession{
						ID: "changed", Agent: agent, Project: "project", Machine: "local",
						File: parser.FileInfo{Path: path},
					},
					Messages: []parser.ParsedMessage{{Role: parser.RoleUser, Content: content}},
				}, DataVersion: parser.DataVersionCurrent}},
				ResultSetComplete: true,
			}
		})
		started, release := make(chan struct{}, 1), make(chan struct{})
		provider.ParseStarted, provider.ParseRelease = started, release
		saved := make(chan error, 1)
		go func() {
			engine.syncMu.Lock()
			_, _, err := engine.syncChangedPathsLocked(t.Context(), []string{path})
			engine.syncMu.Unlock()
			saved <- err
		}()
		synctest.Wait()
		assert.Len(t, started, 1)

		d.MessageFTSRepairPending.Store(true)
		batches := 0
		var got string
		var readErr error
		d.SetRepairBatchHookForTest(func() {
			batches++
			if batches == 1 {
				readErr = d.Reader().QueryRowContext(t.Context(), "SELECT content FROM messages WHERE session_id='changed'").Scan(&got)
			}
		})
		repaired := make(chan error, 1)
		go func() { repaired <- d.RepairMessageFTS(t.Context()) }()
		synctest.Wait()
		assert.Zero(t, batches)
		close(release)
		require.NoError(t, <-saved)
		require.NoError(t, <-repaired)
		require.Positive(t, batches)
		require.NoError(t, readErr)
		assert.Equal(t, content, got)
		progress, ok := engine.CurrentProgress()
		require.True(t, ok)
		require.Equal(t, 1, progress.SessionsDone)
		assert.Equal(t, "Syncing changed session paths", progress.Detail)
	})
}

func TestChangedPathProgressDuringRepair(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := openTestDB(t)
		engine := NewEngine(t.Context(), d, EngineConfig{})
		t.Cleanup(engine.Close)
		for _, search := range []bool{true, false} {
			_, err := d.Writer().Exec(t.Context(), "INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)")
			require.NoError(t, err)
			endRead := d.HoldUsageRollup()
			done := make(chan error, 1)
			go func() { done <- d.RepairMessageFTS(t.Context()) }()
			synctest.Wait()
			if search {
				// A worker leaves a missing index while the counter fill waits.
				require.NoError(t, d.SuspendImportIndexes(t.Context()))
				coretest.SeedSearchSession(t, d.DB, "changed", "project", [][2]string{{"user", "new message"}})
				require.NoError(t, d.QueueToolIndexRepair(t.Context()))
				require.True(t, d.SearchRepairPending())
			}
			// Keep the batch inside the writer lock while we read progress.
			conn, err := d.RawWriter().Conn(t.Context())
			require.NoError(t, err)
			waits := d.RawWriter().Stats().WaitCount
			endRead()
			synctest.Wait()
			assert.Greater(t, d.RawWriter().Stats().WaitCount, waits)
			updating := map[string]string{
				"Preparing changed session paths": "Updating search index; preparing to sync changes",
				"Syncing changed session paths":   "Updating search index; syncing changes",
				"Other work":                      "Other work",
			}
			for detail, want := range updating {
				engine.UpdateProgress(Progress{Detail: detail})
				p, ok := engine.CurrentProgress()
				assert.True(t, ok)
				if !search {
					want = detail
				}
				assert.Equal(t, want, p.Detail)
			}
			require.NoError(t, conn.Close())
			require.NoError(t, <-done)
			assert.False(t, d.SearchRepairWriting())
		}
	})
}

func TestChangedPathProgressKeepsDetailAfterEmptyFile(t *testing.T) {
	t.Parallel()
	_, engine, _, _, path := newChangedPathOutcomeEngine(t, "watch-progress", func(string) parser.ParseOutcome {
		return parser.ParseOutcome{ResultSetComplete: true}
	})
	engine.syncMu.Lock()
	_, _, err := engine.syncChangedPathsLocked(t.Context(), []string{path})
	engine.syncMu.Unlock()
	require.NoError(t, err)
	p, ok := engine.CurrentProgress()
	require.True(t, ok)
	require.Equal(t, 1, p.SessionsDone)
	assert.Equal(t, "Syncing changed session paths", p.Detail)
}
