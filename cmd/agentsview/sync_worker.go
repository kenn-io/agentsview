package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	gosync "sync"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/sync"
)

// syncWorkerChildEnvVar marks a process spawned as a sync-worker child by the
// daemon's writer handoff. The daemon closes its writer and releases the write
// lock before spawning, so the child skips the live-writable-daemon rejection
// (the daemon is knowingly yielding); the write-owner flock remains the real
// guard.
const syncWorkerChildEnvVar = "AGENTSVIEW_SYNC_WORKER"

const syncWorkerPrivacyEnvVar = "AGENTSVIEW_SYNC_WORKER_PRIVACY"

type syncWorkerPrivacy struct {
	ArchiveContent   config.ArchiveContent
	Folders          []string
	Blocked          []string
	ToolResultImages config.ToolResultImages
	NoTrailerScan    bool
}

// runningAsSyncWorker reports whether this process is a sync-worker child
// spawned by a daemon that has yielded write ownership for the pass.
func runningAsSyncWorker() bool {
	return os.Getenv(syncWorkerChildEnvVar) == "1"
}

// workerLine is one NDJSON record on the sync-worker's stdout. Every stdout
// line unmarshals to a workerLine; log diagnostics are redirected to debug.log
// (setupLogFile) and anything else lands on inherited stderr, so the parent can
// parse stdout strictly. A run streams progress and session changes followed by
// exactly one Result line.
type workerLine struct {
	Progress        *sync.Progress `json:"progress,omitempty"`
	SessionsChanged bool           `json:"sessionsChanged,omitempty"`
	Result          *workerResult  `json:"result,omitempty"`
}

// workerResult is the single terminal record a sync-worker run emits. Status is
// "ok" only when the pass completed and discovery was authoritative; the parent
// treats anything else, or a missing/duplicate result, as a failed run.
type workerResult struct {
	FileFailure         string               `json:"fileFailure,omitempty"`
	Status              string               `json:"status"` // "ok" | "aborted" | "failed"
	Synced              int                  `json:"synced"`
	Skipped             int                  `json:"skipped"`
	Failed              int                  `json:"failed"`
	Tombstoned          int                  `json:"tombstoned,omitempty"`
	PlaceholdersDeleted int                  `json:"placeholdersDeleted,omitempty"`
	DiscoveryComplete   bool                 `json:"discoveryComplete"`
	OnlyFileFailures    bool                 `json:"onlyFileFailures,omitempty"`
	Error               string               `json:"error,omitempty"`
	Deferred            int                  `json:"deferred,omitempty"`
	FileRetry           filewatch.WatchBatch `json:"fileRetry,omitempty"`
	DeferredRetry       filewatch.WatchBatch `json:"deferredRetry,omitempty"`
	// Stats carries the complete public SyncStats payload so the daemon's
	// /sync and /resync responses keep result parity with in-process passes
	// (total sessions, orphan counts, warnings, anomalies). The summary
	// counters above remain the authoritative status inputs.
	Stats *sync.SyncStats `json:"stats,omitempty"`
	// LinkStateKnown marks an engine snapshot of Stats.LinksPending, even when
	// unrelated source failures make the pass fail. Early failures lack it.
	LinkStateKnown bool `json:"linkStateKnown,omitempty"`
}

// syncWorkerRequest carries the pass and any unfinished linking owned by the
// daemon. An audit must receive that state even when no source has changed.
type syncWorkerRequest struct {
	Mode         string
	LinksPending bool
	Startup      bool
}

// newSyncWorkerCommand registers the hidden self-exec'd worker. The daemon runs
// it as a short-lived child so archive-scale allocation high-water returns to
// the OS when the child exits, instead of pinning the daemon's RSS.
func newSyncWorkerCommand() *cobra.Command {
	var request syncWorkerRequest
	cmd := &cobra.Command{
		Use:          "sync-worker",
		Short:        "Run one heavy sync pass and stream a terminal result",
		Hidden:       true,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Load config the same flag-aware way `serve` does so config flags
			// the daemon forwarded into the child argv (see syncWorkerChildArgs)
			// override env/config.toml identically to a serve --background child.
			cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
			if err != nil {
				return fmt.Errorf("sync-worker: loading config: %w", err)
			}
			if raw := os.Getenv(syncWorkerPrivacyEnvVar); raw != "" {
				var privacy syncWorkerPrivacy
				if err := json.Unmarshal([]byte(raw), &privacy, json.RejectUnknownMembers(true)); err != nil {
					return fmt.Errorf("sync-worker: loading running privacy policy: %w", err)
				}
				cfg.ArchiveContent = privacy.ArchiveContent
				cfg.SyncIncludeCwdPrefixes = privacy.Folders
				cfg.ResultContentBlockedCategories = privacy.Blocked
				cfg.ToolResultImages = privacy.ToolResultImages
				cfg.NoTrailerScan = privacy.NoTrailerScan
			}
			// Route log output to debug.log like every other subcommand.
			// The daemon passes its own stderr to this child, so engine
			// log.Printf diagnostics would otherwise flood the serve
			// console instead of landing in the debug log.
			setupLogFile(cfg.DataDir)
			return runSyncWorkerContext(cmd.Context(), cfg, request, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(
		&request.Mode, "mode", "",
		"worker mode: startup, sync, resync-build, audit",
	)
	cmd.Flags().BoolVar(&request.LinksPending, "links-pending", false,
		"finish parent linking retained by the daemon")
	cmd.Flags().BoolVar(&request.Startup, "startup", false, "run as startup work")
	if err := cmd.MarkFlagRequired("mode"); err != nil {
		panic(err)
	}
	// Register the serve config flags so forwarded overrides parse and apply.
	config.RegisterServePFlags(cmd.Flags())
	return cmd
}

// runSyncWorkerContext dispatches on mode, streaming NDJSON progress and exactly
// one terminal result. It returns nil only when the terminal result is Status
// "ok" with authoritative discovery; the child's exit code follows this error.
func runSyncWorkerContext(
	ctx context.Context, cfg config.Config, request syncWorkerRequest, out io.Writer,
) error {
	mode := request.Mode
	stopProfile := startSyncWorkerProfile(mode)
	defer stopProfile()

	enc := jsontext.NewEncoder(out)
	// Retain the first encode error: a dropped terminal-result line means the
	// parent never sees the outcome, so the worker must exit non-zero even if the
	// pass itself succeeded. The parent also treats a missing result as a
	// protocol failure, but the worker's own exit contract must not lie.
	var encErr error
	var emittedResult bool
	var emitMu gosync.Mutex
	emit := func(line workerLine) {
		emitMu.Lock()
		defer emitMu.Unlock()
		if line.Result != nil {
			emittedResult = true
		}
		if err := json.MarshalEncode(enc, line); err != nil && encErr == nil {
			encErr = err
		}
	}
	onProgress := func(p sync.Progress) { emit(workerLine{Progress: &p}) }
	var archiveOnly bool
	var err error
	if cfg.HostedRawMode() {
		err = config.ErrHostedRawMode
	} else {
		archiveOnly, err = db.ArchiveOnlyAt(ctx, cfg.DBPath)
	}
	if archiveOnly && mode != "resync-build" {
		err = db.ErrArchiveOnly
	}
	if err == nil {
		switch mode {
		case "startup", "sync", "audit":
			// All three share the sync body. Only "startup" may resync-and-swap: it
			// runs before the daemon opens the DB, so no live reader pins the old
			// inode. "sync" (live foreground pass) and "audit" (daily safety net)
			// run inside a writer handoff while the daemon's readers stay open, so
			// they must refuse a stale-version archive rather than swap it out from
			// under those readers; the real resync path is the resync-build flow,
			// which swaps and resets caches daemon-side.
			err = runSyncWorkerStartup(ctx, cfg, request, emit, onProgress)
		case "resync-build":
			if request.Startup {
				ctx = sync.WithStartupReconciliation(ctx)
			}
			err = runSyncWorkerResyncBuild(ctx, cfg, mode, emit, onProgress)
		default:
			return fmt.Errorf("unknown sync-worker mode %q", mode)
		}
	}
	if err != nil {
		if !emittedResult {
			result := resyncBuildResultFromStats(ctx, sync.SyncStats{Aborted: true}, err)
			emit(workerLine{Result: &result})
		}
		return err
	}
	if encErr != nil {
		return fmt.Errorf("sync worker %s: writing terminal result: %w", mode, encErr)
	}
	return nil
}

// prepareScopedConversationExport finishes a pending visible-text backfill
// before a scoped reparse. The first export builds a missing index.
func prepareScopedConversationExport(ctx context.Context, database *db.DB) error {
	if database.NeedsResync() {
		return nil
	}
	pending, err := database.ScopedUpgradePending(ctx)
	if err != nil {
		return fmt.Errorf("checking scoped upgrade: %w", err)
	}
	if pending {
		active, err := database.ConversationExportActive(ctx)
		if err != nil || !active {
			return err
		}
		if _, err := database.EnsureConversationExportInitialized(ctx); err != nil {
			return fmt.Errorf("initializing conversation export: %w", err)
		}
	}
	return nil
}

type workerSessionEmitter func()

func (emit workerSessionEmitter) Emit(scope string) {
	if scope == "sessions" {
		emit()
	}
}

// runSyncWorkerStartup performs a full sync (or full resync when the data
// version changed) as a self-contained pass, then emits the terminal result. It
// mirrors the sync/resync branch in runServe minus daemon-only wiring (watcher,
// emitter, backfills). mode only labels the terminal error.
func runSyncWorkerStartup(
	ctx context.Context,
	cfg config.Config,
	request syncWorkerRequest,
	emit func(workerLine),
	onProgress func(sync.Progress),
) error {
	mode := request.Mode
	reportOpening := func(p db.OpenProgress) {
		onProgress(sync.Progress{Phase: sync.PhaseOpeningDatabase, Detail: p.Detail, Resync: p.ResyncRequired})
	}
	reportOpening(db.OpenProgress{Detail: "Waiting for database write lock"})
	database, writeLock, err := openWorkerWriteDB(ctx, cfg, reportOpening)
	if err != nil {
		return err
	}
	defer closeWriteDB(database, writeLock)
	onProgress(sync.Progress{
		Phase: sync.PhaseDiscovering, Detail: "Preparing session sync",
		Resync: mode == "startup" && database.NeedsResync(),
	})

	// Remove stale temp DB from a prior crashed resync before ResyncAll
	// stages a fresh one, matching runServe's startup cleanup.
	cleanResyncTemp(cfg.DBPath)

	engineConfig := workerEngineConfig(cfg)
	engineConfig.WorkerRetryHandoff = true
	engineConfig.Emitter = workerSessionEmitter(func() { emit(workerLine{SessionsChanged: true}) })
	engine := sync.NewEngine(ctx, database, engineConfig)
	defer engine.Close()
	engine.RetainSubagentLinkRetry(request.LinksPending)
	engine.SetSoleArchiveWriter(mode == "startup")

	if database.NeedsResync() && mode != "startup" {
		// A resync would CloseConnections + rename the archive file, but the
		// daemon's reader pool still points at the old inode and only the writer
		// is reopened by path afterward. Swapping here would strand readers on a
		// deleted file; refuse and let the resync-build flow do the swap.
		return refuseWorkerResync(mode, emit)
	}

	var result workerResult
	switch {
	case database.NeedsResync():
		stats := engine.ResyncAll(ctx, onProgress)
		if stats.Aborted && ctx.Err() == nil {
			// Mirror the in-process startup path (runInitialResync,
			// syncThenRunLocked): a safety-aborted resync still catches up
			// incrementally against the existing archive instead of leaving
			// safely applicable updates unsynchronized.
			stats = engine.SyncAll(ctx, onProgress)
		}
		result = workerResultFromStats(ctx, stats)
	case mode == "audit":
		// The audit is the safety net for watcher deletions the daemon
		// missed, so it must run the authoritative reconciliation that
		// tombstones sessions whose sources disappeared; SyncAll never
		// tombstones. Unavailable scopes are deferred to their probes:
		// reconciling them would read an unmounted or missing subtree as
		// an empty discovery and tombstone every session beneath it.
		var stats sync.SyncStats
		var tombstoned int
		var auditErr error
		// The audit is also the periodic content-verification pass for
		// checkpointed sources: bypass the stat-trust gate so the provider's
		// full-source fingerprint detects and repairs same-stat in-place
		// rewrites that append-trust would otherwise keep stale.
		engine.SetCheckpointAudit(true)
		defer engine.SetCheckpointAudit(false)
		if auditRoots := reconcileRootPaths(cfg); len(auditRoots) > 0 {
			stats, tombstoned, auditErr = engine.ReconcileWatchRootsWithStats(
				ctx, auditRoots, false, onProgress,
			)
		}
		result = workerResultFromStats(ctx, stats)
		result.Tombstoned = tombstoned
		applyAuditError(&result, auditErr)
	default:
		if mode == "sync" {
			// The daemon queues index repair when it takes the writer back.
			prepareFirstImport(ctx, engine, database)
		}
		if mode == "startup" || request.Startup {
			ctx = sync.WithStartupReconciliation(ctx)
		}
		stats := engine.SyncAll(ctx, onProgress)
		result = workerResultFromStats(ctx, stats)
	}
	if (mode == "startup" || request.Startup) && result.Deferred > 0 && result.Failed == 0 && result.DiscoveryComplete && ctx.Err() == nil {
		result.Status = "ok"
		result.Error = ""
	}

	result.Stats.LinksPending = engine.PendingSubagentLinks()
	result.LinkStateKnown = true
	emit(workerLine{Result: &result})
	if result.Status != "ok" || !result.DiscoveryComplete {
		return fmt.Errorf("sync worker %s: %s", mode, workerResultDetail(result))
	}
	return nil
}

func applyAuditError(result *workerResult, auditErr error) {
	if auditErr == nil {
		return
	}
	// Only a direct, file-only or deferred-only reconciliation error proves
	// that the worker's retry batches cover the whole unfinished audit.
	retry, ok := auditErr.(interface {
		ReconciliationRetryFileOnly() bool
		ReconciliationRetryDeferOnly() bool
	})
	if !ok || (!retry.ReconciliationRetryFileOnly() && !retry.ReconciliationRetryDeferOnly()) {
		result.Status = "aborted"
	} else if result.Status == "ok" {
		result.Status = "failed"
	}
	result.Error = auditErr.Error()
}

// runSyncWorkerResyncBuild builds a replacement archive at the resync temp path
// from a read-only view of the original, then emits the terminal result. The
// daemon holds the write barrier and performs the swap, so the worker never
// opens the live archive writable and needs no write-owner flock. It leaves the
// built database on disk at ResyncTempPath for the daemon to install.
func runSyncWorkerResyncBuild(
	ctx context.Context,
	cfg config.Config,
	mode string,
	emit func(workerLine),
	onProgress func(sync.Progress),
) error {
	// Remove a stale temp DB from a prior crashed resync before building a fresh
	// one, matching runServe's startup cleanup and the in-process build.
	cleanResyncTemp(cfg.DBPath)

	// The worker is a fresh process, so the classifier singleton holds only
	// built-in patterns until config is applied. The build classifies every
	// session in the replacement archive (insert-time plus the forced
	// is_automated backfill), so user patterns must be installed first. The
	// other worker modes inherit this through openWorkerWriteDB -> openDB.
	cli.ApplyClassifierConfig(cfg)

	origRO, err := db.OpenReadOnly(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("resync-build: open read-only archive: %w", err)
	}
	defer origRO.Close()
	if err := origRO.BindConfiguredWorktreeMappings(ctx, cfg.WorktreeMappings); err != nil {
		return fmt.Errorf("resync-build: %w", err)
	}

	engine := sync.NewEngine(ctx, origRO, workerEngineConfig(cfg))
	defer engine.Close()

	_, stats, buildErr := engine.ResyncBuild(ctx, onProgress)
	result := resyncBuildResultFromStats(ctx, stats, buildErr)
	result.Stats.LinksPending = engine.PendingSubagentLinks()
	emit(workerLine{Result: &result})
	if result.Status != "ok" || !result.DiscoveryComplete {
		if buildErr != nil {
			return fmt.Errorf("sync worker %s: %w", mode, buildErr)
		}
		return fmt.Errorf("sync worker %s: %s", mode, workerResultDetail(result))
	}
	return nil
}

// resyncBuildResultFromStats maps a resync build outcome to a terminal result.
// Unlike a live sync pass, a completed build tolerates a minority of permanent
// parse failures: resyncSwapAbortReason already folded that judgment into
// stats.Aborted, so Failed alone must not fail the pass and make the daemon
// discard an otherwise valid replacement of a stale-version archive.
//
// Operational failures (buildErr) classify as "failed" even when the engine
// also set stats.Aborted, such as a temp-DB create failure: "aborted" is
// reserved for cancellation and explicit no-error safety aborts, because the
// daemon responds to "aborted" by falling back to an incremental sync.
func resyncBuildResultFromStats(
	ctx context.Context, stats sync.SyncStats, buildErr error,
) workerResult {
	statsCopy := stats
	result := workerResult{
		Synced:              stats.Synced,
		Skipped:             stats.Skipped,
		Failed:              stats.Failed,
		Tombstoned:          stats.Tombstoned,
		PlaceholdersDeleted: stats.PlaceholdersDeleted(),
		DiscoveryComplete:   stats.AuthoritativeDiscoveryComplete(),
		FileFailure:         stats.FileFailure,
		Stats:               &statsCopy,
		Deferred:            stats.Deferred,
		DeferredRetry:       stats.DeferredRetryBatch(),
	}
	switch {
	case ctx.Err() != nil:
		result.Status = "aborted"
		result.DiscoveryComplete = false
		result.Error = ctx.Err().Error()
	case buildErr != nil:
		result.Status = "failed"
		result.Error = buildErr.Error()
	case stats.Aborted:
		result.Status = "aborted"
		result.DiscoveryComplete = false
		result.Error = stats.AbortCause()
	case !result.DiscoveryComplete:
		result.Status = "failed"
		result.Error = "did not read every session: " + stats.IncompleteCause()
	default:
		result.Status = "ok"
	}
	return result
}

// refuseWorkerResync emits a failed terminal result for a live-archive worker
// pass (sync/audit) that found a stale-version archive it must not swap, and
// returns a matching error so the child exits non-zero. The daemon surfaces the
// message: a resync is required and only the resync-build flow may perform it.
func refuseWorkerResync(mode string, emit func(workerLine)) error {
	const msg = "archive data version changed; a full resync is required. " +
		"The live-archive worker will not swap the archive out from under the " +
		"running daemon: restart the daemon to resync at startup, or trigger a " +
		"resync"
	result := workerResult{Status: "failed", Error: msg}
	emit(workerLine{Result: &result})
	return fmt.Errorf("sync worker %s: %s", mode, msg)
}

// workerResultFromStats maps engine stats to a terminal result. Cancellation or
// a safety abort is "aborted"; a completed pass with hard parse failures or
// non-authoritative discovery is "failed"; otherwise "ok".
func workerResultFromStats(
	ctx context.Context, stats sync.SyncStats,
) workerResult {
	statsCopy := stats
	result := workerResult{
		Synced:              stats.Synced,
		Skipped:             stats.Skipped,
		Failed:              stats.Failed,
		FileFailure:         stats.FileFailure,
		Tombstoned:          stats.Tombstoned,
		PlaceholdersDeleted: stats.PlaceholdersDeleted(),
		DiscoveryComplete:   stats.AuthoritativeDiscoveryComplete(),
		OnlyFileFailures:    stats.OnlyFileFailures(),
		FileRetry:           stats.FileRetryBatch(),
		Stats:               &statsCopy,
		Deferred:            stats.Deferred,
		DeferredRetry:       stats.DeferredRetryBatch(),
	}
	switch {
	case ctx.Err() != nil || stats.Aborted:
		result.Status = "aborted"
		// Aborted discovery is never authoritative, even if the counters
		// happened to complete a provider listing before cancellation.
		result.DiscoveryComplete = false
		if ctx.Err() != nil {
			result.Error = ctx.Err().Error()
		} else {
			result.Error = stats.AbortCause()
		}
	case !stats.ProcessingComplete() || !result.DiscoveryComplete:
		result.Status = "failed"
		result.Error = stats.IncompleteCause()
	default:
		result.Status = "ok"
	}
	return result
}

// openWorkerWriteDB reuses the daemon's direct-write open path — including the
// db.write.lock acquisition — but returns errors instead of exiting. Callers
// must tear down through closeWriteDB so a failed database close (undrained
// connections) retains the write-owner flock instead of letting another
// process acquire writer ownership alongside a surviving SQLite connection.
func openWorkerWriteDB(ctx context.Context, cfg config.Config, progress db.OpenProgressFunc) (*db.DB, *runtimestate.WriteOwnerLock, error) {
	return openWriteDBWith(ctx, cfg, func(ctx context.Context, cfg config.Config) (*db.DB, error) {
		return openDBWithOpener(ctx, cfg, db.OpenDaemonWithProgress, progress,
			db.WithEagerRepositoryProjectRepair(),
		)
	})
}

// workerEngineConfig mirrors the sync.EngineConfig literal in runServe minus the
// daemon-only callbacks (emitter, watcher reconciliation, deferred maintenance).
func workerEngineConfig(cfg config.Config) sync.EngineConfig {
	return sync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		RebuildSources: func(ctx context.Context) (sync.RebuildOptions, error) {
			return archivesource.RebuildContributors(ctx, cfg)
		},
		SourceMachines:          cfg.SourceMachines,
		SourceIdentities:        cfg.SourceIdentities,
		ProviderMetadata:        cfg.ProviderMetadata,
		DisabledAgents:          cfg.DisabledAgents,
		IncludeCwdPrefixes:      cfg.SyncIncludeCwdPrefixes,
		ScanProtectedPaths:      cfg.ScanProtectedPaths,
		Machine:                 cfg.LocalSessionMachine(),
		BlockedResultCategories: cfg.ResultContentBlockedCategories,
		ToolResultImages:        cfg.ToolResultImages,
		AssetsDir:               filepath.Join(cfg.DataDir, "assets"),
		ArchiveContent:          cfg.ArchiveContent,
		NoTrailerScan:           cfg.NoTrailerScan,
	}
}
