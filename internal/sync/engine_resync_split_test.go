package sync

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// newResyncSplitEngine builds an engine over a fresh archive with three synced
// Claude sessions. It returns the engine, its database, and the source root so
// callers can delete a source file and drive a resync.
func newResyncSplitEngine(t *testing.T) (*Engine, *archivedb.DB, string) {
	t.Helper()

	root := t.TempDir()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	for _, name := range []string{"keep0", "keep1", "orphan"} {
		path := filepath.Join(root, "project", name+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", "hello "+name).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "hi "+name).
			String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	require.Equal(t, 3, engine.SyncAll(t.Context(), nil).Synced)
	return engine, database, root
}

func newResyncFailureEngine(t *testing.T) (
	*Engine, *archivedb.DB, *syncfixture.StreamingProvider, string, string,
) {
	t.Helper()
	root := t.TempDir()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	path := filepath.Join(root, "source.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("source"), 0o600))
	const agent parser.AgentType = "resync-failure"
	source := parser.SourceRef{
		Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	started := time.Unix(1704067200, 0)
	provider := &syncfixture.StreamingProvider{
		Def: parser.AgentDef{Type: agent, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
			WatchSources:       parser.CapabilitySupported,
		}},
		Source:            &source,
		SourceFingerprint: parser.SourceFingerprint{Key: path, MTimeNS: info.ModTime().UnixNano()},
		AllowDiscover:     true,
		ParseOutcome: parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result: parser.ParseResult{Session: parser.ParsedSession{
					ID: "resync-failure", Agent: agent,
					Project: "project", Machine: "local",
					StartedAt: started, EndedAt: started,
					File: parser.FileInfo{Path: path},
				}},
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
		},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{agent: {root}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.StreamingFactory{Provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			agent: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	return engine, database, provider, root, path
}

func TestAbortedResyncKeepsSourceFailures(t *testing.T) {
	t.Parallel()
	for _, useBuild := range []bool{false, true} {
		t.Run(map[bool]string{false: "resync-all", true: "resync-build"}[useBuild], func(t *testing.T) {
			t.Parallel()
			engine, database, provider, root, path := newResyncFailureEngine(t)
			provider.ParseErr = errors.New("malformed source")

			var stats SyncStats
			if useBuild {
				_, buildStats, err := engine.ResyncBuild(t.Context(), nil)
				require.NoError(t, err)
				stats = buildStats
			} else {
				stats = engine.ResyncAll(t.Context(), nil)
			}
			require.True(t, stats.Aborted)

			parsed := provider.ParseCalls.Load()
			next := engine.files.Process(t.Context(), parser.DiscoveredFile{
				Path: path, Agent: provider.Def.Type,
				ProviderSource: provider.Source, ProviderProcess: true,
			})
			require.NoError(t, next.Err)
			assert.True(t, next.Skip)
			assert.True(t, next.CachedFailure)
			assert.Equal(t, parsed, provider.ParseCalls.Load(),
				"the pass after an aborted resync must not reparse the broken source")

			restarted := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{provider.Def.Type: {root}},
				Machine:   "local",
				ProviderFactories: []parser.ProviderFactory{
					syncfixture.StreamingFactory{Provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					provider.Def.Type: parser.ProviderMigrationProviderAuthoritative,
				},
			})
			t.Cleanup(restarted.Close)
			afterRestart := restarted.files.Process(t.Context(), parser.DiscoveredFile{
				Path: path, Agent: provider.Def.Type,
				ProviderSource: provider.Source, ProviderProcess: true,
			})
			require.NoError(t, afterRestart.Err)
			assert.True(t, afterRestart.CachedFailure,
				"the failure must survive a restart after the aborted resync")
		})
	}
}

func TestCanceledResyncDoesNotRecordSourceFailure(t *testing.T) {
	t.Parallel()
	engine, _, provider, _, path := newResyncFailureEngine(t)
	provider.ParseErr = errors.New("malformed source")
	ctx, cancel := context.WithCancel(t.Context())
	provider.ParseCancel = cancel

	_, stats, err := engine.ResyncBuild(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, stats.Aborted)

	provider.ParseCancel = nil
	next := engine.files.Process(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: provider.Def.Type,
		ProviderSource: provider.Source, ProviderProcess: true,
	})
	require.Error(t, next.Err)
	assert.False(t, next.CachedFailure,
		"a failure seen while the pass was being canceled may be an artifact of cancellation")
}

// TestResyncBuildThenSwapMatchesResyncAll drives the split resync path
// end-to-end: build the replacement, swap it in, reset caches. It must preserve
// an orphan session whose source file was deleted, clean up the temp file, and
// hand off warm skip state so an immediate sync is a no-op.
func TestResyncBuildThenSwapMatchesResyncAll(t *testing.T) {
	t.Parallel()
	e, database, root := newResyncSplitEngine(t)
	// Orphaned and trashed sessions are copied, not reparsed, so their stored
	// tool observations must survive both rebuild paths.
	for _, id := range []string{"orphan", "keep1"} {
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		session.TerminationStatus = new("clean")
		require.NoError(t, database.UpsertSession(t.Context(), *session))
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", ResultContent: "No matches found"}}},
			{SessionID: id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ResultContent: "file contents"}}},
		}))
		require.NoError(t, database.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
			HealthScore: new(94), HealthGrade: new("A"),
			QualitySignals:   db.QualitySignals{Version: db.CurrentQualitySignalVersion, ShortPromptCount: 2, MissingVerificationCount: 3},
			ToolObservations: []db.ToolObservation{{Outcome: "empty", Repeat: "none", SequenceEnding: new("recovered")}, {MessageOrdinal: 1, Outcome: "content", Repeat: "none"}},
		}))
	}
	require.NoError(t, database.SoftDeleteSession(t.Context(), "keep1"))
	assertObservations := func(d *archivedb.DB) {
		for _, id := range []string{"orphan", "keep1"} {
			session, err := d.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, new(94), session.HealthScore)
			assert.Equal(t, 2, session.ShortPromptCount)
			assert.Equal(t, 3, session.MissingVerificationCount)
			messages, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, new("empty"), messages[0].ToolCalls[0].ObservedOutcome)
			assert.Equal(t, new("recovered"), messages[0].ToolCalls[0].SequenceEnding)
			assert.Equal(t, new("content"), messages[1].ToolCalls[0].ObservedOutcome)
			assert.Equal(t, new("none"), messages[1].ToolCalls[0].ObservedRepeat)
		}
	}
	require.NoError(t, os.Remove(filepath.Join(root, "project", "orphan.jsonl")))

	tempPath, stats, err := e.ResyncBuild(t.Context(), nil)
	require.NoError(t, err)
	require.False(t, stats.Aborted)
	require.FileExists(t, tempPath)

	installed, err := e.SwapResyncDatabase(t.Context(), tempPath)
	require.NoError(t, err)
	assert.True(t, installed)
	require.NoError(t, e.ResetCachesAfterSwap(t.Context()))

	assert.False(t, database.NeedsResync())
	orphan, err := database.GetSession(t.Context(), "orphan")
	require.NoError(t, err)
	require.NotNil(t, orphan, "orphan sessions must survive the split resync")
	assert.Positive(t, stats.TotalSessions)
	assert.NoFileExists(t, tempPath)

	assertObservations(database)
	second := e.ResyncAll(t.Context(), nil)
	require.False(t, second.Aborted, "warnings: %v", second.Warnings)
	assertObservations(database)
	warm := e.SyncAll(t.Context(), nil)
	assert.Zero(t, warm.Synced, "persisted skip state must survive the swap")
}

func TestResyncRecomputesStaleSourceMissingSignals(t *testing.T) {
	t.Parallel()
	for _, version := range []int{0, db.CurrentQualitySignalVersion - 1} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			t.Parallel()
			e, database, root := newResyncSplitEngine(t)
			for _, id := range []string{"orphan", "keep1"} {
				require.NoError(t, database.ReplaceSessionMessages(t.Context(), id, []db.Message{
					{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ResultContent: "file contents", ResultContentLength: 13}}},
				}))
				require.NoError(t, database.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
					QualitySignals: db.QualitySignals{Version: version},
				}))
			}
			require.NoError(t, database.SoftDeleteSession(t.Context(), "keep1"))
			require.NoError(t, os.Remove(filepath.Join(root, "project", "orphan.jsonl")))

			tempPath, stats, err := e.ResyncBuild(t.Context(), nil)
			require.NoError(t, err)
			require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
			installed, err := e.SwapResyncDatabase(t.Context(), tempPath)
			require.NoError(t, err)
			require.True(t, installed)
			require.NoError(t, e.ResetCachesAfterSwap(t.Context()))

			assertRefreshed := func() {
				for _, id := range []string{"orphan", "keep1"} {
					session, err := database.GetSessionFull(t.Context(), id)
					require.NoError(t, err)
					assert.Equal(t, db.CurrentQualitySignalVersion, session.QualitySignalVersion)
					messages, err := database.GetAllMessages(t.Context(), id)
					require.NoError(t, err)
					require.Len(t, messages, 1)
					require.Len(t, messages[0].ToolCalls, 1)
					assert.Equal(t, "file contents", messages[0].ToolCalls[0].ResultContent)
					assert.Equal(t, new("content"), messages[0].ToolCalls[0].ObservedOutcome)
					assert.Equal(t, new("none"), messages[0].ToolCalls[0].ObservedRepeat)
				}
				tools, err := database.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{})
				require.NoError(t, err)
				require.Len(t, tools.ByTool, 1)
				assert.Equal(t, 1, tools.ByTool[0].AnalyzedCalls)
				assert.Zero(t, tools.ByTool[0].MissingCalls)
			}
			assertRefreshed()
			for _, id := range []string{"orphan", "keep1"} {
				require.NoError(t, database.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
					QualitySignals: db.QualitySignals{Version: version},
				}))
			}
			stats = e.ResyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
			assertRefreshed()
		})
	}
}

// A copied session keeps its termination status, so the resync recompute still
// treats a trailing failed sequence in a finished session as abandoned.
func TestResyncKeepsArchivedTerminationForSequenceEndings(t *testing.T) {
	t.Parallel()
	e, database, root := newResyncSplitEngine(t)
	for _, id := range []string{"orphan", "keep1"} {
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		session.TerminationStatus = new("clean")
		require.NoError(t, database.UpsertSession(t.Context(), *session))
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Grep", Category: "Grep", ResultContent: "No matches found", ResultContentLength: 16}}},
		}))
		require.NoError(t, database.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{}))
	}
	require.NoError(t, database.SoftDeleteSession(t.Context(), "keep1"))
	require.NoError(t, os.Remove(filepath.Join(root, "project", "orphan.jsonl")))

	stats := e.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
	for _, id := range []string{"orphan", "keep1"} {
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, new("clean"), session.TerminationStatus, id)
		assert.Equal(t, db.CurrentQualitySignalVersion, session.QualitySignalVersion, id)
		messages, err := database.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		require.Len(t, messages[0].ToolCalls, 1)
		assert.Equal(t, new("empty"), messages[0].ToolCalls[0].ObservedOutcome, id)
		assert.Equal(t, new("abandoned"), messages[0].ToolCalls[0].SequenceEnding, id)
	}
}

func TestResyncSignalRecomputeFailureKeepsOriginalArchive(t *testing.T) {
	t.Parallel()
	e, database, root := newResyncSplitEngine(t)
	require.NoError(t, os.Remove(filepath.Join(root, "project", "orphan.jsonl")))
	require.NoError(t, database.UpdateSessionSignals(t.Context(), "orphan", db.SessionSignalUpdate{}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stats := e.ResyncAll(ctx, func(p Progress) {
		if p.Detail == "Recomputing archived session signals" {
			cancel()
		}
	})
	require.True(t, stats.Aborted)
	assert.False(t, stats.ArchiveRebuilt)
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, stats.Warnings[len(stats.Warnings)-1], "archived session signal recompute failed")
	assert.NoFileExists(t, e.ResyncTempPath())
	session, err := database.GetSessionFull(t.Context(), "orphan")
	require.NoError(t, err)
	assert.Zero(t, session.QualitySignalVersion)
	assert.Equal(t, database, e.writer.DB)
	requireOriginalArchiveServes(t, e, database)
}

func TestResyncQueuedHierarchyRepairMarksFrictionStale(t *testing.T) {
	t.Parallel()
	e, database, _ := newResyncSplitEngine(t)
	ctx := t.Context()
	missingParent := "deleted-parent"
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "resync-child", Project: "project", Machine: "local",
		Agent: "claude", ParentSessionID: &missingParent,
		RelationshipType: "subagent",
	}))
	require.NoError(t, database.ReplaceSessionMessages(ctx, "resync-child", []db.Message{{
		SessionID: "resync-child", Ordinal: 0, Role: "user", Content: "run the task",
	}}))
	_, err := e.recomputeFrictionFromDatabase(ctx, e.writer.DB, "resync-child")
	require.NoError(t, err)
	require.NoError(t, database.QueueSubagentParentCleanupRepairs(
		ctx, []string{"resync-child"},
	))

	tempPath, stats, err := e.ResyncBuild(ctx, nil)
	require.NoError(t, err)
	require.False(t, stats.Aborted)
	require.FileExists(t, tempPath)

	replacement, err := archivedb.Wrap(db.Open(ctx, tempPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, replacement.Close()) })
	child, err := replacement.GetSessionFull(ctx, "resync-child")
	require.NoError(t, err)
	assert.Nil(t, child.ParentSessionID)
	assert.Empty(t, child.FrictionRulesVersion,
		"queued hierarchy changes leave friction stale for the next backfill",
	)
}

// TestSwapWindowRejectsDirectWrites proves the write barrier rejects a direct write during the swap.
func TestSwapWindowRejectsDirectWrites(t *testing.T) {
	t.Parallel()
	e, database, _ := newResyncSplitEngine(t)

	require.NoError(t, database.CloseWriter())
	_, starErr := database.StarSession(t.Context(), "keep0")
	require.ErrorIs(t, starErr, db.ErrWriterClosed,
		"a direct write during the barrier window must be rejected")

	// The build reads the original and writes only the replacement, so it
	// proceeds while the writer is closed. The swap reopens the writer.
	tempPath, _, err := e.ResyncBuild(t.Context(), nil)
	require.NoError(t, err)
	installed, err := e.SwapResyncDatabase(t.Context(), tempPath)
	require.NoError(t, err)
	assert.True(t, installed)
	require.NoError(t, e.ResetCachesAfterSwap(t.Context()))

	starred, err := database.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.NotContains(t, starred, "keep0",
		"a rejected write must not appear in the swapped archive")

	// The writer is usable again after the swap reopened it.
	ok, err := database.StarSession(t.Context(), "keep0")
	require.NoError(t, err)
	assert.True(t, ok)
}

// TestResyncAbortsWhenBarrierCannotBeEstablished pins the CloseWriter failure
// posture: a resync that cannot establish a clean write barrier must abort
// before building instead of proceeding toward an unsafe swap, and the original
// archive must be left untouched.
func TestResyncAbortsWhenBarrierCannotBeEstablished(t *testing.T) {
	e, database, _ := newResyncSplitEngine(t)

	prev := closeWriterForResyncBarrier
	closeWriterForResyncBarrier = func(*archivedb.DB) error {
		return errors.New("barrier boom")
	}
	defer func() { closeWriterForResyncBarrier = prev }()

	stats := e.ResyncAll(t.Context(), nil)
	assert.True(t, stats.Aborted, "resync must abort without a clean barrier")
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, stats.Warnings[0], "close writer for barrier")
	assert.Zero(t, stats.Synced, "no build may run without the barrier")

	page, err := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 3, "original archive must be untouched")
	assert.NoFileExists(t, e.ResyncTempPath(),
		"no replacement build may be left behind")
}

// TestResyncBarrierCloseFailureRestoresWriter pins recovery after the abort in
// TestResyncAbortsWhenBarrierCannotBeEstablished: CloseWriter's failure posture
// leaves the writer closed (barrier active, undrained pool retained), and the
// aborted resync must reopen it so the daemon keeps serving writes instead of
// returning ErrWriterClosed until restart. Reopening is safe — this process
// never released write ownership.
func TestResyncBarrierCloseFailureRestoresWriter(t *testing.T) {
	e, database, _ := newResyncSplitEngine(t)

	prev := closeWriterForResyncBarrier
	closeWriterForResyncBarrier = func(d *archivedb.DB) error {
		// Reproduce the drain-timeout posture: the writer really closes,
		// then the failure is reported.
		if err := d.CloseWriter(); err != nil {
			return err
		}
		return errors.New("barrier boom")
	}
	defer func() { closeWriterForResyncBarrier = prev }()

	stats := e.ResyncAll(t.Context(), nil)
	require.True(t, stats.Aborted, "resync must abort without a clean barrier")

	ok, err := database.StarSession(t.Context(), "keep0")
	require.NoError(t, err,
		"writes must recover after the aborted resync without a restart")
	assert.True(t, ok)
}

func TestResyncMappingFailureKeepsOriginalArchive(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"discovery", "apply"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			worktreePrefix := filepath.Join(t.TempDir(), "worktrees")
			sessionCwd := filepath.Join(worktreePrefix, "feature")
			sourcePath := filepath.Join(root, "source", "mapped.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
			require.NoError(t, os.WriteFile(sourcePath, []byte(
				testjsonl.NewSessionBuilder().
					AddClaudeUser(
						"2026-01-01T00:00:00Z", "mapped session", sessionCwd,
					).
					AddClaudeAssistant(
						"2026-01-01T00:00:01Z", "mapped reply",
					).
					String(),
			), 0o644))

			database, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "archive.db")))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, err = database.CreateWorktreeProjectMapping(
				ctx, db.WorktreeProjectMapping{
					Machine: "local", PathPrefix: worktreePrefix,
					Layout:  db.WorktreeMappingLayoutExplicit,
					Project: "canonical_project", Enabled: true,
				},
			)
			require.NoError(t, err)
			engine := NewEngine(ctx, database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentClaude: {root},
				},
				Machine: "local",
			})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			before, err := database.GetSession(ctx, "mapped")
			require.NoError(t, err)
			require.NotNil(t, before)
			require.Equal(t, "canonical_project", before.Project)

			sentinel := errors.New("mapping " + failure + " failed")
			operations := rebuildOperations{}
			appliedMachines := []string{}
			switch failure {
			case "discovery":
				operations.listActiveWorktreeMappingMachines = func(
					context.Context, *archivedb.DB,
				) ([]string, error) {
					return nil, sentinel
				}
			case "apply":
				operations.applyWorktreeMappings = func(
					_ context.Context, _ *archivedb.DB, machine string,
				) (projectdb.ApplyWorktreeProjectMappingsResult, error) {
					appliedMachines = append(appliedMachines, machine)
					return projectdb.ApplyWorktreeProjectMappingsResult{}, sentinel
				}
			}

			stats, err := engine.resyncAllWithOptionsAndOperations(
				ctx, nil, RebuildOptions{}, operations,
			)
			require.ErrorIs(t, err, sentinel)
			assert.True(t, stats.Aborted)
			require.NotEmpty(t, stats.Warnings)
			assert.Contains(t, stats.Warnings[len(stats.Warnings)-1],
				"aborting swap")
			if failure == "apply" {
				assert.Equal(t, []string{"local"}, appliedMachines)
			}

			after, err := database.GetSession(ctx, "mapped")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, "canonical_project", after.Project,
				"failed mapping reconciliation must retain the active archive")
			starred, err := database.StarSession(ctx, "mapped")
			require.NoError(t, err,
				"the original archive must remain writable after the abort")
			assert.True(t, starred)
			assert.NoFileExists(t, engine.ResyncTempPath())
		})
	}
}

// TestResyncAbortsWhenReplacementCloseFails pins the replacement-close failure
// posture: when the freshly built temp database cannot drain its connections,
// committed rows may still sit uncheckpointed in the temp WAL. The build must
// surface the close error and abort the swap — renaming only the main file and
// deleting the temp WAL would discard those rows from the installed archive.
// The original archive stays in place and keeps serving reads and writes.
func TestResyncAbortsWhenReplacementCloseFails(t *testing.T) {
	e, database, _ := newResyncSplitEngine(t)
	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()

	// Pin a connection on the replacement from inside the build (the FTS
	// rebuild hook is the last ops seam that sees the open temp DB), so the
	// build's final Close cannot drain.
	var pinned *sql.Rows
	stats, err := e.resyncAllWithOptionsAndOperations(
		t.Context(), nil, RebuildOptions{}, rebuildOperations{
			rebuildFTS: func(ctx context.Context, newDB *archivedb.DB) error {
				if err := newDB.RebuildFTS(t.Context()); err != nil {
					return err
				}
				rows, qerr := newDB.Reader().Query(t.Context(), "SELECT 1")
				if qerr != nil {
					return qerr
				}
				pinned = rows
				t.Cleanup(func() {
					require.NoError(t, rows.Err())
					require.NoError(t, rows.Close())
				})
				return nil
			},
		},
	)
	require.Error(t, err,
		"an undrained replacement close must abort the resync with an error")
	assert.True(t, stats.Aborted)
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, stats.Warnings[len(stats.Warnings)-1], "aborting swap")

	// The original archive was not swapped and still serves reads and writes.
	page, listErr := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, listErr)
	assert.Len(t, page.Sessions, 3, "original archive must be untouched")
	ok, starErr := database.StarSession(t.Context(), "keep0")
	require.NoError(t, starErr,
		"writes must recover after the aborted resync without a restart")
	assert.True(t, ok)

	require.NotNil(t, pinned, "the FTS hook must have pinned a connection")
	require.NoError(t, pinned.Err())
	require.NoError(t, pinned.Close())
}

// newResyncSwapFailureEngine builds an engine over a Claude root with two
// synced sessions plus an empty Kimi root. The Kimi root lets failed-swap
// tests stage a source whose skip-cache identity is purely path+mtime (Kimi
// uses neither hash-keyed skip entries nor hash-based freshness healing), so a
// wrongly retained replacement-build skip entry is observable.
func newResyncSwapFailureEngine(t *testing.T) (*Engine, *archivedb.DB, string) {
	t.Helper()

	claudeRoot := t.TempDir()
	kimiRoot := t.TempDir()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentKimi:   {kimiRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	for _, name := range []string{"keep0", "keep1"} {
		path := filepath.Join(claudeRoot, "project", name+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", "hello "+name).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "hi "+name).
			String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	require.Equal(t, 2, engine.SyncAll(t.Context(), nil).Synced)
	return engine, database, kimiRoot
}

// writeKimiGhost stages a Kimi wire.jsonl that parses to no sessions, so the
// next resync build records a fresh in-memory skip entry for it. It returns
// the transcript path, the session ID a real session at that path would get,
// and the file mtime the skip entry will be keyed on.
func writeKimiGhost(t *testing.T, kimiRoot string) (string, string, time.Time) {
	t.Helper()

	workdir := "wd_kimi-code_057f5c09ee3f"
	sessionDir := "session_cf2c3d74-c9d2-4ae4-95b7-d1d817298382"
	wirePath := filepath.Join(
		kimiRoot, workdir, sessionDir, "agents", "main", "wire.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(wirePath), 0o755))
	require.NoError(t, os.WriteFile(wirePath, []byte(
		`{"type": "metadata", "protocol_version": "1.3"}`+"\n",
	), 0o644))
	info, err := os.Stat(wirePath)
	require.NoError(t, err)
	sessionID := "kimi:" + workdir + ":main:" + sessionDir
	return wirePath, sessionID, info.ModTime()
}

// requireGhostSyncsAfterFailedSwap rewrites the ghost with a real session at
// the pre-resync mtime and requires the next pass to sync it. The discarded
// replacement's skip entry (path at that mtime) was never persisted in the
// original archive, so it must not survive the failed swap and suppress the
// source.
func requireGhostSyncsAfterFailedSwap(
	t *testing.T, e *Engine, database *archivedb.DB,
	wirePath, sessionID string, mtime time.Time,
) {
	t.Helper()

	session := `{"type": "metadata", "protocol_version": "1.3"}` + "\n" +
		`{"timestamp": 1704067200.0, "message": {"type": "TurnBegin", ` +
		`"payload": {"user_input": [{"type": "text", "text": "Hello Kimi"}]}}}` + "\n" +
		`{"timestamp": 1704067202.0, "message": {"type": "TurnEnd", "payload": {}}}` + "\n"
	require.NoError(t, os.WriteFile(wirePath, []byte(session), 0o644))
	require.NoError(t, os.Chtimes(wirePath, mtime, mtime))

	synced := e.SyncAll(t.Context(), nil)
	require.False(t, synced.Aborted)
	sess, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess,
		"a skip entry from the discarded replacement build must not "+
			"suppress syncing this source into the original archive")
}

// TestResyncSwapRenameFailureRestoresSkipCache pins the rename-failure posture
// of the in-process swap: when the replacement cannot be renamed into place,
// the engine reopens the original archive, and the in-memory skip cache must
// return to its pre-build state. Keeping the replacement build's entries would
// suppress sources whose data never reached the original.
func TestResyncSwapRenameFailureRestoresSkipCache(t *testing.T) {
	t.Parallel()
	e, database, kimiRoot := newResyncSwapFailureEngine(t)
	wirePath, sessionID, mtime := writeKimiGhost(t, kimiRoot)

	var removed atomic.Bool
	stats := e.ResyncAll(t.Context(), func(p Progress) {
		if p.Phase == PhaseSwappingDatabase &&
			removed.CompareAndSwap(false, true) {
			// Deleting the staged replacement makes the swap's os.Rename
			// fail after the original database is already closed.
			require.NoError(t, os.Remove(e.ResyncTempPath()))
		}
	})
	require.True(t, removed.Load(), "the swap phase must have been reached")
	require.True(t, stats.Aborted, "a failed rename must abort the resync")
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, stats.Warnings[len(stats.Warnings)-1],
		"resync swap failed")

	// The original archive is still in place and serving.
	page, err := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 2, "original archive must be untouched")

	requireGhostSyncsAfterFailedSwap(t, e, database, wirePath, sessionID, mtime)
}

// TestResyncSwapCloseFailureRestoresSkipCache pins the close-failure posture
// of the in-process swap: when the original database cannot drain its
// connections before the rename, the swap aborts pre-install and the original
// is reopened. As with the rename failure, the replacement build's skip cache
// must not survive against the original archive.
func TestResyncSwapCloseFailureRestoresSkipCache(t *testing.T) {
	e, database, kimiRoot := newResyncSwapFailureEngine(t)
	wirePath, sessionID, mtime := writeKimiGhost(t, kimiRoot)

	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()

	// Pin a reader connection on the original so its pre-swap
	// CloseConnections cannot drain and the swap aborts before the rename.
	pinned, err := database.Reader().Query(t.Context(), "SELECT 1")
	require.NoError(t, err)
	pinnedOpen := true
	defer func() {
		if pinnedOpen {
			require.NoError(t, pinned.Err())
			require.NoError(t, pinned.Close())
		}
	}()

	stats := e.ResyncAll(t.Context(), nil)
	require.True(t, stats.Aborted,
		"a failed close before the swap must abort the resync")
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, stats.Warnings[len(stats.Warnings)-1],
		"close before swap failed")

	require.NoError(t, pinned.Err())
	require.NoError(t, pinned.Close())
	pinnedOpen = false

	// The original archive is still in place and serving.
	page, err := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 2, "original archive must be untouched")

	requireGhostSyncsAfterFailedSwap(t, e, database, wirePath, sessionID, mtime)
}

// TestInProcessResyncRejectsConcurrentDirectWrite is the regression for the
// in-process fallback barrier. It fires a direct write (StarSession) during the
// reclassify phase, which runs after every preserved-state copy and before the
// swap's rename. Without the barrier that write lands in the original and is
// discarded by the swap (silently lost); with it the write is rejected with
// ErrWriterClosed. The progress hook blocks the resync until the write returns,
// so the write is guaranteed to land inside that window.
func TestInProcessResyncRejectsConcurrentDirectWrite(t *testing.T) {
	t.Parallel()
	e, database, _ := newResyncSplitEngine(t)

	var starErr error
	var fired atomic.Bool
	done := make(chan struct{})
	onProgress := func(p Progress) {
		if p.Phase == PhaseReclassifying && fired.CompareAndSwap(false, true) {
			go func() {
				_, starErr = database.StarSession(t.Context(), "keep0")
				close(done)
			}()
			<-done
		}
	}

	stats := e.ResyncAll(t.Context(), onProgress)
	require.False(t, stats.Aborted)
	require.True(t, fired.Load(), "the concurrent write must have fired mid-resync")

	require.ErrorIs(t, starErr, db.ErrWriterClosed,
		"a direct write in the copy-to-swap window must be rejected, not lost")
	starred, err := database.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.NotContains(t, starred, "keep0",
		"a rejected write must not silently land in the swapped archive")
}

// resyncPublicationState is the archive content a replacement must carry
// through publication: literal messages, revisions and user metadata.
type resyncPublicationState struct {
	content  []string
	revision *string
	starred  []string
	trashed  bool
	orphan   bool
}

func readResyncPublicationState(t *testing.T, database *archivedb.DB) resyncPublicationState {
	t.Helper()
	var state resyncPublicationState
	msgs, err := database.GetMessages(t.Context(), "keep0", 0, 100, true)
	require.NoError(t, err)
	orphanMsgs, err := database.GetMessages(t.Context(), "orphan", 0, 100, true)
	require.NoError(t, err)
	for _, m := range append(msgs, orphanMsgs...) {
		state.content = append(state.content, m.Content)
	}
	keep, err := database.GetSession(t.Context(), "keep0")
	require.NoError(t, err)
	require.NotNil(t, keep)
	state.revision = keep.TranscriptRevision
	state.starred, err = database.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	trashed, err := database.GetSessionFull(t.Context(), "keep1")
	require.NoError(t, err)
	state.trashed = trashed != nil && trashed.DeletedAt != nil
	orphan, err := database.GetSession(t.Context(), "orphan")
	require.NoError(t, err)
	state.orphan = orphan != nil
	return state
}

func newResyncPublicationEngine(t *testing.T) (*Engine, *archivedb.DB, resyncPublicationState) {
	t.Helper()
	e, database, root := newResyncSplitEngine(t)
	_, err := database.StarSession(t.Context(), "keep0")
	require.NoError(t, err)
	require.NoError(t, database.SoftDeleteSession(t.Context(), "keep1"))
	require.NoError(t, os.Remove(filepath.Join(root, "project", "orphan.jsonl")))
	want := readResyncPublicationState(t, database)
	require.Equal(t,
		[]string{"hello keep0", "hi keep0", "hello orphan", "hi orphan"},
		want.content)
	require.Equal(t, []string{"keep0"}, want.starred)
	require.True(t, want.trashed)
	require.True(t, want.orphan)
	return e, database, want
}

func isResyncPublicationDetail(detail string) bool {
	return slices.Contains([]string{
		"Checkpointing rebuilt database",
		"Closing rebuilt database",
		"Swapping rebuilt database into place",
	}, detail)
}

// TestResyncPublishesCompleteReplacementMainFile pins the publication
// contract: the swap installs only the replacement's main file, so every
// committed row must be checkpointed into it before the build returns.
func TestResyncPublishesCompleteReplacementMainFile(t *testing.T) {
	t.Parallel()
	t.Run("worker handoff", func(t *testing.T) {
		t.Parallel()
		e, database, want := newResyncPublicationEngine(t)
		tempPath, stats, err := e.ResyncBuild(t.Context(), nil)
		require.NoError(t, err)
		require.False(t, stats.Aborted)
		if info, statErr := os.Stat(tempPath + "-wal"); statErr == nil {
			assert.Zero(t, info.Size(), "the replacement WAL must be empty")
		}

		mainOnly := filepath.Join(t.TempDir(), "main-only.db")
		data, err := os.ReadFile(tempPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(mainOnly, data, 0o600))
		copied, err := archivedb.Wrap(db.Open(t.Context(), mainOnly))
		require.NoError(t, err)
		assert.Equal(t, want, readResyncPublicationState(t, copied))
		require.NoError(t, copied.Close())

		installed, err := e.SwapResyncDatabase(t.Context(), tempPath)
		require.NoError(t, err)
		require.True(t, installed)
		require.NoError(t, e.ResetCachesAfterSwap(t.Context()))
		assert.Equal(t, want, readResyncPublicationState(t, database))
	})

	t.Run("in-process", func(t *testing.T) {
		t.Parallel()
		e, database, want := newResyncPublicationEngine(t)
		var details []string
		stats := e.ResyncAll(t.Context(), func(p Progress) {
			if isResyncPublicationDetail(p.Detail) {
				details = append(details, p.Detail)
			}
		})
		require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
		require.True(t, stats.ArchiveRebuilt)
		assert.Equal(t, []string{
			"Checkpointing rebuilt database",
			"Closing rebuilt database",
			"Swapping rebuilt database into place",
		}, details)
		assert.Equal(t, want, readResyncPublicationState(t, database))
	})
}

// requireOriginalArchiveServes checks that an aborted build left the original
// archive in place, readable and writable.
func requireOriginalArchiveServes(t *testing.T, e *Engine, database *archivedb.DB) {
	t.Helper()
	page, err := database.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 3, "original archive must be untouched")
	ok, err := database.StarSession(t.Context(), "keep0")
	require.NoError(t, err,
		"writes must recover after the aborted resync without a restart")
	assert.True(t, ok)
}

// TestResyncAbortsWhenReplacementCheckpointFails pins a real read snapshot on
// the replacement while later build steps commit, so the final truncate
// checkpoint reports busy. The build must abort before closing or installing.
func TestResyncAbortsWhenReplacementCheckpointFails(t *testing.T) {
	e, database, _ := newResyncSplitEngine(t)
	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()

	var pinned *sql.Rows
	var details []string
	stats, err := e.resyncAllWithOptionsAndOperations(
		t.Context(), func(p Progress) {
			if isResyncPublicationDetail(p.Detail) {
				details = append(details, p.Detail)
			}
		}, RebuildOptions{}, rebuildOperations{
			rebuildUsageIndexes: func(ctx context.Context, newDB *archivedb.DB) error {
				if err := newDB.RebuildBulkImportIndexes(ctx); err != nil {
					return err
				}
				rows, qerr := newDB.Reader().Query(t.Context(), "SELECT id FROM sessions")
				if qerr != nil {
					return qerr
				}
				t.Cleanup(func() {
					require.NoError(t, rows.Err())
					require.NoError(t, rows.Close())
				})
				require.True(t, rows.Next())
				pinned = rows
				// The pinned reader never leaves, so the checkpoint need not
				// wait the usual five seconds for it.
				return newDB.Update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, "PRAGMA busy_timeout = 20")
					return err
				})
			},
		},
	)
	require.NotNil(t, pinned, "the usage-index hook must have pinned a snapshot")
	require.NoError(t, pinned.Close())
	require.ErrorIs(t, err, db.ErrWALCheckpointBusy)
	assert.True(t, stats.Aborted)
	assert.False(t, stats.ArchiveRebuilt)
	require.NotEmpty(t, stats.Warnings)
	assert.Contains(t, stats.Warnings[len(stats.Warnings)-1],
		"replacement checkpoint failed")
	assert.Equal(t, []string{"Checkpointing rebuilt database"}, details)
	requireOriginalArchiveServes(t, e, database)
}

// TestResyncCanceledDuringFinalizationAborts cancels the rebuild before the
// checkpoint and before the close. Either way the build must abort without
// publishing the replacement, through both the worker and in-process paths.
func TestResyncCanceledDuringFinalizationAborts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ detail, warning string }{
		{"Checkpointing rebuilt database", "replacement checkpoint failed"},
		{"Closing rebuilt database", "resync canceled before swap"},
	} {
		t.Run(tc.detail, func(t *testing.T) {
			t.Parallel()
			e, database, _ := newResyncSplitEngine(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancelAt := func(p Progress) {
				if p.Detail == tc.detail {
					cancel()
				}
			}

			_, buildStats, err := e.ResyncBuild(ctx, cancelAt)
			require.ErrorIs(t, err, context.Canceled)
			assert.True(t, buildStats.Aborted)
			assert.NoFileExists(t, e.ResyncTempPath())

			ctx, cancel = context.WithCancel(t.Context())
			defer cancel()
			stats := e.ResyncAll(ctx, cancelAt)
			assert.True(t, stats.Aborted)
			assert.False(t, stats.ArchiveRebuilt)
			require.NotEmpty(t, stats.Warnings)
			assert.Contains(t, stats.Warnings[len(stats.Warnings)-1], tc.warning)
			requireOriginalArchiveServes(t, e, database)
			assert.NoFileExists(t, e.ResyncTempPath())
		})
	}
}

func TestSwapResyncDatabaseConcurrentReadsDoNotFail(t *testing.T) {
	t.Parallel()
	e, database, _ := newResyncSplitEngine(t)
	tempPath, stats, err := e.ResyncBuild(t.Context(), nil)
	require.NoError(t, err)
	require.False(t, stats.Aborted)

	readCtx, cancelReads := context.WithCancel(t.Context())
	defer cancelReads()

	errCh := make(chan error, 8)
	started := make(chan struct{}, 4)
	var wg gosync.WaitGroup
	for range 4 {
		wg.Go(func() {
			first := true
			for readCtx.Err() == nil {
				msgs, readErr := database.GetMessagesWindow(readCtx, "keep0", db.MessageWindow{Limit: 10, Asc: true})
				if readErr != nil {
					if readCtx.Err() == nil {
						select {
						case errCh <- readErr:
						default:
						}
					}
					return
				}
				if len(msgs) == 0 {
					select {
					case errCh <- errors.New("expected messages for keep0"):
					default:
					}
					return
				}
				if first {
					first = false
					started <- struct{}{}
				}
			}
		})
	}
	for range 4 {
		<-started
	}

	installed, err := e.SwapResyncDatabase(t.Context(), tempPath)
	require.NoError(t, err)
	require.True(t, installed)

	cancelReads()
	wg.Wait()
	close(errCh)
	for readErr := range errCh {
		require.NoError(t, readErr, "concurrent read failed during resync database swap")
	}
}
