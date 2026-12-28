package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/cenkalti/backoff/v7"
	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/codexcloud"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/insight"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/power"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/agentsview/internal/recall/extract"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/telemetry"
	"go.kenn.io/kit/atomicfile"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = ""
	// distribution names who ships this binary, set at link time: a package
	// manager such as "homebrew", or "kenn" for official direct downloads.
	// Empty for source builds.
	distribution = ""
)

const (
	periodicSyncInterval        = 15 * time.Minute
	telemetryDailyCheckInterval = time.Hour
	unwatchedPollInterval       = 2 * time.Minute
	watcherBatchDelay           = 500 * time.Millisecond
)

// deferredStartupSyncGracePeriod is how long a daemon that skipped its initial
// sync waits for a foreground request before syncing anyway.
var deferredStartupSyncGracePeriod = 30 * time.Second

const (
	// archiveAuditInterval is the daily cadence for the full-archive audit: a
	// rare safety net for silent watcher event loss now that the unscoped
	// 15-minute reconcile is gone.
	archiveAuditInterval = 24 * time.Hour
	// archiveAuditRetryInitial is the first retry delay after a failed audit. It
	// doubles on each subsequent failure and is capped at archiveAuditInterval.
	archiveAuditRetryInitial = time.Hour
)

func main() {
	// Hooks must leave application data untouched, including temp-dir fallback.
	if len(os.Args) > 1 && os.Args[1] == "git-trailer" {
		cmd := newGitTrailerCommand()
		cmd.SetArgs(os.Args[2:])
		_ = cmd.Execute()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "git-trailer-prepare" {
		cmd := newGitTrailerPrepareCommand()
		cmd.SetArgs(os.Args[2:])
		if err := cmd.Execute(); err != nil {
			os.Exit(1)
		}
		return
	}
	if handled, code := rawderive.RunParserChild(os.Args[1:]); handled {
		os.Exit(code)
	}
	// Turn on the agentsview-test-fixture deny-list before any scan
	// runs. The secrets package keeps the filter off by default so unit
	// tests in this repo (which use the same random-looking fixtures
	// production scans would suppress) can assert positive rule paths;
	// the binary always wants the filter on.
	secrets.EnableFixtureDeny()
	config.EnsureUsableTempDir(os.Stderr)

	stopOpenTelemetry := telemetry.StartOpenTelemetry(context.Background(), os.Stderr)
	err := executeCLI()
	stopOpenTelemetry()
	if err != nil {
		os.Exit(reportCLIError(err, os.Stderr))
	}
}

// reportCLIError prints a failed command's error unless the command already
// reported it, and returns the process exit code.
func reportCLIError(err error, stderr io.Writer) int {
	if !isSilentExitError(err) {
		writeCLIDiagnostic(stderr, err)
	}
	return exitCodeFromError(err)
}

// warnMissingDirs prints a warning to stderr for each
// configured directory that does not exist or is
// inaccessible.
func warnMissingDirs(dirs []string, label string) {
	for _, d := range dirs {
		if strings.HasPrefix(d, "s3://") {
			continue // remote source has no local path
		}
		_, err := os.Stat(d)
		if err == nil {
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr,
				"warning: %s directory not found: %s\n",
				label, d,
			)
		} else {
			fmt.Fprintf(os.Stderr,
				"warning: %s directory inaccessible: %v\n",
				label, err,
			)
		}
	}
}

type serveOptions struct {
	ReplaceDaemon      bool
	SkipInitialSync    bool
	BasePath           string
	Pprof              bool
	RestartArgs        []string
	providerFactories  []parser.ProviderFactory
	configureIngestion func(*daemonIngestion)
	// ReloadConfig rebuilds the configuration with the same layers and flags
	// as startup so saved provider settings apply without a restart.
	ReloadConfig func() (config.Config, error)
}

// serveMemoryLimitBytes is the default Go soft memory limit for the
// long-running serve daemon. It provides a backstop well above
// the live heap of concurrent large analytics requests, about 350 MB each
// on a 30k-session archive, so normal GC pacing runs during them. A lower
// limit made those requests collect back to back. SQLite memory allocated
// through cgo sits outside the limit.
const serveMemoryLimitBytes = 4 << 30

// applyServeMemoryLimit installs the default soft memory limit unless
// the operator already set one via GOMEMLIMIT. Only the serve daemon
// is capped: one-shot CLI commands exit immediately, and the resync
// worker child returns all memory to the OS when it exits, so a cap
// would only slow its full-archive rebuild down. The serve daemon passes
// debug.SetMemoryLimit as setLimit.
func applyServeMemoryLimit(setLimit func(int64) int64) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return
	}
	setLimit(serveMemoryLimitBytes)
}

func runServe(ctx context.Context, cfg config.Config, opts serveOptions, restartPort int) error {
	hosted := cfg.HostedRawMode()
	parser.SetAllowProtectedPathProbes(cfg.ScanProtectedPaths)
	cfg.PersistentDaemon = !runningAsBackgroundChild() || os.Getenv(persistentDaemonEnvVar) == "true"
	previousLog := log.Writer()
	if writer := setupDebugLogWriter(cfg.DataDir); writer != nil {
		defer func() { log.SetOutput(previousLog); _ = writer.Close() }()
	}
	archiveOnly, err := archiveModeAfterRecovery(ctx, cfg)
	if err != nil {
		if hosted {
			return err
		}
		fatal("reading archive mode: %v", err)
	}
	if archiveOnly {
		cfg.NoSync = true
	}
	start := time.Now()
	applyServeMemoryLimit(debug.SetMemoryLimit)

	if err := managedcaddy.ValidateServeConfig(cfg); err != nil {
		fatal("invalid serve config: %v", err)
	}

	// Remote sync archive endpoints always require bearer auth, even when
	// general API auth is disabled. Ensure a token exists before publishing
	// startup state so daemon probes and remote collectors share one token.
	if err := ensureServeAuthToken(&cfg); err != nil {
		fatal("Failed to generate auth token: %v", withCLIHint(err, "check write permissions for AGENTSVIEW_DATA_DIR and the configured auth token file; run `agentsview serve --help`"))
	}
	if cfg.RequireAuth {
		// Startup output may be captured by service managers or log files,
		// so never write the bearer token itself.
		if cfg.AuthToken != "" && !runningAsBackgroundChild() {
			fmt.Println("Auth enabled. Token is configured.")
		}
	}

	cont, releaseForegroundServeLaunch, err := prepareForegroundServeDaemon(ctx,
		&cfg,
		serveReplacementOptions{
			Replace:            opts.ReplaceDaemon,
			TakeOverBackground: !runningAsBackgroundChild(),
		},
	)
	if err != nil {
		fatal("%v", err)
	}
	if !cont {
		return nil
	}
	defer releaseForegroundServeLaunch()
	rotateLogFile(filepath.Join(cfg.DataDir, "debug.log"), maxLogSize)

	// Acquire the daemon start lock immediately after config setup,
	// before opening the DB, so token-use never sees a window
	// with no lock and no runtime record during startup.
	if err := MarkDaemonStarting(ctx, cfg.DataDir); err != nil {
		return fmt.Errorf("acquiring daemon startup lock: %w", err)
	}
	defer UnmarkDaemonStarting(cfg.DataDir)
	startupProgress := newStartupStateWriter(cfg.DataDir, time.Now)
	startupProgress.state.Persistent = cfg.PersistentDaemon
	startupProgress.state.IdleTimeout = effectiveDaemonIdleTimeout(cfg).String()

	ctx, requestRestart := context.WithCancelCause(ctx)
	defer requestRestart(nil)

	// Run archive-scale startup syncs and rebuilds after the HTTP server is
	// listening and ready. Probe the archive read-only only to detect a first
	// import before opening; authoritative rebuild state comes from
	// database.NeedsResync() once openWriteDBWith finishes O(1) schema checks.
	skipInitialSync := opts.SkipInitialSync
	firstImport := false
	if !hosted && !cfg.NoSync && !archiveOnly {
		needsResync, _, _, probeErr := db.ArchiveResyncState(ctx, cfg.DBPath)
		if probeErr == nil && !needsResync {
			var fiErr error
			firstImport, fiErr = isFirstImport(ctx, cfg)
			if fiErr != nil {
				log.Printf("checking first import: %v", fiErr)
			}
			if firstImport {
				skipInitialSync = true
			}
		}
		if probeErr == nil && skipInitialSync {
			skipInitialSync = !needsResync
		}
	}

	releaseOwnerLock, err := acquireServeDaemonOwnerLock(ctx, cfg)
	if err != nil {
		fatal("opening writable database: %v", err)
	}
	ownerLockManagedByShutdown := false
	defer func() {
		if !ownerLockManagedByShutdown {
			releaseOwnerLock()
		}
	}()

	startupProgress.SetPhase("opening database")
	databaseProgress := newResyncProgressPrinter(os.Stdout, time.Now)
	database, writeLock, err := openServeDBWith(ctx, cfg, func(ctx context.Context, cfg config.Config) (*db.DB, error) {
		return openDBWithOpener(ctx, cfg, db.OpenDaemonWithProgress, func(p db.OpenProgress) {
			if p.ResyncRequired {
				fmt.Println(p.Detail)
			} else {
				databaseProgress.Print(sync.Progress{Phase: sync.PhaseOpeningDatabase, Detail: p.Detail})
			}
			startupProgress.SetPhaseDetail("opening database", p.Detail)
		})
	})
	if err != nil {
		fatal("opening writable database: %v", err)
	}
	databaseProgress.Finish()
	runtimeRecordDataDir := ""
	ownerLockManagedByShutdown = true
	defer func() {
		finishServeWriteOwnership(database, writeLock, runtimeRecordDataDir, releaseOwnerLock)
	}()

	// Route every required full rebuild — data version upgrades, archive-only
	// preservation rebuilds, and schema repairs — through the non-blocking
	// post-listen resync-build worker so HTTP binds and serves the repaired
	// archive immediately while writes return HTTP 503.
	startupRebuild := !hosted && database.NeedsResync() && (!cfg.NoSync || archiveOnly)
	if startupRebuild {
		skipInitialSync = false
	}
	if !hosted && !startupRebuild && !cfg.NoSync && !archiveOnly && skipInitialSync {
		pending, pendingErr := database.ScopedUpgradePending(ctx)
		if pendingErr != nil {
			fatal("checking scoped upgrade before startup: %v", pendingErr)
		}
		if pending {
			skipInitialSync = false
		}
	}
	workerAfterListen := !hosted && !startupRebuild && !skipInitialSync && !cfg.NoSync && !archiveOnly

	if !hosted {
		if notice := noSyncRebuildNotice(cfg.NoSync, archiveOnly, database.NeedsResync()); notice != "" {
			fmt.Println(notice)
			log.Print(notice)
		}
	}

	if hosted {
		log.Print(hostedLocalHistoryWarning)
		if warning := hostedCoverageWarning(cfg); warning != "" {
			fmt.Fprintln(os.Stderr, warning)
			log.Print(warning)
		}
	}

	if n := len(db.UserAutomationPrefixes()); n > 0 {
		log.Printf("loaded %d user automation prefix(es) from config", n)
	}

	for _, def := range parser.Registry {
		if archiveOnly || hosted || !cfg.IsUserConfigured(def.Type) {
			continue
		}
		warnMissingDirs(
			cfg.ResolveDirs(def.Type),
			string(def.Type),
		)
	}

	// Remove stale temp DB from a prior crashed resync.
	if !hosted {
		cleanResyncTemp(cfg.DBPath)
	}

	idleTracker := newDaemonIdleTracker(cfg, func() { requestRestart(nil) })

	telemetryReporter := telemetry.NewReporterOrDisabled(telemetryOptions(cfg))
	defer func() { _ = telemetryReporter.Close() }()

	broadcaster := server.NewBroadcaster(cfg.EventsCoalesceInterval)

	vectorServe, err := newDeferredLiveVectorServing(ctx, cfg, database, idleTracker, opts.ReloadConfig)
	if err != nil {
		fatal("setting up vector index: %v", err)
	}
	defer func() {
		if cerr := vectorServe.Close(); cerr != nil {
			log.Printf("close vectors.db: %v", cerr)
		}
	}()

	emitter := wrapEmbeddingSyncEmitter(broadcaster, vectorServe.Notify)

	extractSched, err := setupRecallExtraction(ctx, cfg, database, idleTracker)
	if err != nil {
		fatal("setting up recall extraction: %v", err)
	}
	if extractSched != nil {
		if cfg.Recall.Extract.Enabled {
			extractSched.onBattery = power.OnBattery
			extractSched.onBatteryMgr = extract.NewReconciler(database)
		}
		extractSched.onPassFinished = func() { vectorServe.Notify(true) }
		emitter = extractTeeEmitter{primary: emitter, scheduler: extractSched}
	}

	imageTextManager, err := setupDaemonImageText(cfg, database)
	if err != nil {
		fatal("setting up image text: %v", err)
	}

	var ingestion *daemonIngestion
	var frictionReviews *frictionReviewer
	if !hosted && !archiveOnly && cfg.Friction.Enabled {
		frictionReviews = newFrictionReviewer()
		emitter = sync.NotifyTeeEmitter{Primary: emitter, Notify: frictionReviews.Notify}
	}

	var engine *sync.Engine
	var attachedSources *archivesource.Manager
	var reloadIngestion server.IngestionReloader
	var completeWorkerStartup func()
	var memoryRefresh *memoryRefreshQueue
	if !hosted && !cfg.NoSync {
		var onStartupReconciled func(sync.SyncStats, error)
		var queueRebuildRetry func(filewatch.WatchBatch) bool
		engine = sync.NewEngine(ctx, database, sync.EngineConfig{
			AgentDirs:         cfg.AgentDirs,
			ProviderFactories: opts.providerFactories,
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
			ArchiveContent:          cfg.ArchiveContent,
			FrictionEnabled:         cfg.Friction.Enabled,
			NoTrailerScan:           cfg.NoTrailerScan,
			Emitter:                 emitter,
			DeferStartupMaintenance: deferStartupMaintenance(
				skipInitialSync || startupRebuild, workerAfterListen,
			),
			OnStartupReconciled: func(stats sync.SyncStats, err error) {
				onStartupReconciled(stats, err)
			},
			OnRebuildDeferred: func(batch filewatch.WatchBatch) bool { return queueRebuildRetry(batch) },
		})
		defer engine.Close()
		if frictionReviews != nil {
			frictionReviews.start(ctx, func() *sync.Engine { return engine }, idleTracker)
			defer frictionReviews.stop()
			// Review sessions left stale before this start, such as an
			// archive that has just enabled the setting.
			frictionReviews.Notify()
		}
		ingestion = newDaemonIngestionDeferred(
			ctx, cfg, engine, database, idleTracker, opts.ReloadConfig,
		)
		if opts.configureIngestion != nil {
			opts.configureIngestion(ingestion)
		}
		queueRebuildRetry = ingestion.QueueWatchRetry
		defer ingestion.Stop()
		if opts.ReloadConfig != nil {
			reloadIngestion = ingestion.ReloadProviders
		}
		attachedSources, err = archivesource.NewManager(ctx, cfg, database, engine, ingestion.FlushPending)
		if err != nil {
			fatal("configuring archive sources: %v", err)
		}
		ingestion.attached = attachedSources
		defer attachedSources.Close()
		acknowledgeStartup := newStartupReconciliationHandler(
			ctx, database.CheckpointWALTruncateWithRetry, ingestion.OpenWatcherDispatch,
		)
		onStartupReconciled = func(stats sync.SyncStats, err error) {
			if stats.Aborted || err != nil {
				ingestion.SkipDeferredWatcherCatchup()
			}
			acknowledgeStartup(stats, err)
			if err == nil && stats.ProcessingCompleteOrRetrying() && !database.NeedsResync() {
				go idleTracker.Do(func() {
					if _, err := attachedSources.Drain(ctx, nil); err != nil && ctx.Err() == nil {
						log.Printf("archive sources: %v", err)
					}
				})
			}
		}

		if workerAfterListen {
			// After the HTTP server is ready, run an incremental startup pass in
			// process with watcher dispatch open. A pending scoped
			// upgrade runs out of process instead, then closes the
			// worker-to-watcher event gap with a bounded streaming
			// reconciliation and opens watcher dispatch. If the worker cannot
			// be spawned, fall back in process rather than blocking startup.
			completeWorkerStartup = func() {
				done, ok := idleTracker.BeginWork()
				if !ok {
					return
				}
				defer done()
				pending, err := database.ScopedUpgradePending(ctx)
				if err != nil {
					log.Printf("checking scoped upgrade before startup sync: %v", err)
				}
				if err == nil && !pending {
					ingestion.OpenWatcherDispatch()
					if _, _, err := engine.RunStartupSyncFallback(ctx, nil); err != nil && ctx.Err() == nil {
						log.Printf("startup sync: %v", err)
					}
					return
				}
				result, err := runWorkerWritePass(ctx, ctx, cfg, engine, database, writeLock, "startup", nil)
				if workerNeverRan(err) {
					_, _, err = engine.RunStartupSyncFallback(ctx, nil)
					if err != nil && ctx.Err() == nil {
						log.Printf("startup sync fallback: %v", err)
					}
					return
				}
				workerStartupResult, _ := startupWorkerOutcome(result, err)
				workerStats := statsFromWorkerResult(workerStartupResult)
				if !queueWorkerRetries(ctx, engine, database, workerStartupResult, &workerStats, err, true) {
					workerStats.Aborted = true
				}
				if err != nil {
					log.Print(formatStartupWorkerIncompleteMessage(err, database.NeedsResync()))
					if emitter != nil {
						// A failed worker may have committed before losing its result.
						emitter.Emit("sync")
					}
				}
				completeWorkerStartupReconciliation(
					ctx,
					reconcileRootPaths(ingestion.Config()),
					workerStats,
					engine.RetainSubagentLinkRetry,
					engine,
					ingestion.QueueWatchRetry,
					engine.RecordStartupReconciled,
				)
			}
		}
		if database.NeedsResync() && !startupRebuild {
			log.Printf("ERROR: required archive rebuild did not complete for data version %d; serving the existing archive, retrying in %s", db.CurrentDataVersion(), archiveAuditRetryInitial)
		}

		// Backfill runs in the background. On a large DB (e.g.
		// after copying tens of thousands of orphaned sessions
		// during a resync), walking every row to recompute
		// signals would otherwise block the HTTP server from
		// listening for minutes. Startup maintenance waits for
		// a deferred foreground sync and shares its lock with
		// later sync/resync database swaps.
		go idleTracker.Do(func() {
			err := engine.RunStartupSignalBackfill(ctx, database)
			if err != nil && ctx.Err() == nil {
				log.Printf("signals backfill: %v", err)
			}
		})
		validRemotes := true
		if err := cfg.ValidateRemoteHosts(); err != nil {
			log.Printf("warning: remote_hosts config invalid, skipping periodic remote sync: %v", err)
			validRemotes = false
		}
		ingestion.StartLiveActivity()
		if idleTracker != nil {
			idleTracker.SetSyncIdle(cfg.SyncIdleAfter, ingestion.Suspend)
		}
		go startPeriodicSync(
			ctx, cfg, ingestion, engine, database, writeLock, idleTracker,
			validRemotes, emitter, attachedSources,
		)
		memoryRefresh = newMemoryRefreshQueue()
		go runMemoryRefreshScheduler(
			ctx, memoryRefresh.requests, memoryRefreshDebounce,
			func() {
				idleTracker.Do(func() {
					runScheduledSyncPass(
						ctx, engine, scheduledReconcileTargets(ingestion.Config()),
					)
				})
			},
		)
	} else if !hosted && opts.ReloadConfig != nil {
		// Without a background engine the server reconfigures its own
		// on-demand engine from the reloaded settings.
		reloadIngestion = func(context.Context) (config.Config, error) {
			return opts.ReloadConfig()
		}
	}

	if archiveOnly && startupRebuild {
		engine = sync.NewEngine(ctx, database, sync.EngineConfig{Ephemeral: true, ArchiveContent: cfg.ArchiveContent})
		defer engine.Close()
	}

	if closeScan := enableExtractScan(ctx, extractSched, cfg, database, engine); closeScan != nil {
		defer closeScan()
	}

	var identityBackfillFailure atomic.Pointer[string]
	if !archiveOnly && !hosted {
		identityBackfillEngine := engine
		if identityBackfillEngine == nil {
			identityBackfillEngine = sync.NewEngine(ctx, database, sync.EngineConfig{
				Machine:            cfg.LocalSessionMachine(),
				ScanProtectedPaths: cfg.ScanProtectedPaths,
				ArchiveContent:     cfg.ArchiveContent,
			})
		}
		go idleTracker.Do(func() {
			err := identityBackfillEngine.RunStartupMaintenance(ctx, func() error {
				return identityBackfillEngine.BackfillProjectIdentitySnapshots(ctx)
			})
			if err != nil && ctx.Err() == nil {
				message := err.Error()
				identityBackfillFailure.Store(&message)
				log.Printf("project identity backfill: %v", err)
			}
		})
	}

	// Seed model_pricing so a fresh database (first run, or a
	// resync whose pricing copy failed) is populated before
	// the dashboard starts answering requests. Resyncs also
	// copy pricing across the swap themselves, since this seed
	// only runs once per daemon lifetime. Synchronous fallback
	// upsert so the first usage page load does not observe an
	// empty table; the scheduler's background LiteLLM refresh
	// follows immediately.
	if !hosted {
		seedPricing(ctx, database, engine)
	}
	rawSyncBoard := rawwatch.NewStatusBoard(cfg.RawSyncUploadEnabled())
	var rawSyncRunner *daemonRawSync
	if cfg.RawSyncUploadEnabled() {
		switch {
		case archiveOnly:
			rawSyncBoard.SetState(rawwatch.StateOffArchive, "raw sync upload is off in archive-only mode")
		case cfg.NoSync:
			rawSyncBoard.SetState(rawwatch.StateOffNoSync, "raw sync upload is off because --no-sync is set")
		default:
			rawSyncRunner = newDaemonRawSync(cfg, rawSyncBoard, idleTracker)
			defer rawSyncRunner.Stop()
			if ingestion != nil {
				ingestion.rawSync = rawSyncRunner
			}
		}
	}

	codexCloudStatus := codexcloud.NewStatusBoard()
	codexCloudSync := newCodexCloudSyncer(cfg, config.LoadReadOnly, codexCloudStatus)
	codexCloudTrigger := &codexCloudTrigger{}
	codexCloudMonitor := newCodexCloudMonitor(codexCloudSync, codexCloudTrigger, idleTracker)
	jobs := []poller.Job{codexCloudSyncJob(codexCloudSync, idleTracker), codexCloudLiveJob(codexCloudMonitor, idleTracker)}
	if !hosted {
		jobs = append(jobs, pricingRefreshJob(database, engine))
	}
	if job := branchPushLinksJob(cfg, database, idleTracker); job != nil {
		jobs = append(jobs, *job)
	}
	if imageTextManager != nil {
		jobs = append(jobs, imageTextJob(imageTextManager, idleTracker))
	}
	if !database.ReadOnly() {
		jobs = append(jobs, conversationPruneJob(database, idleTracker), launchParentJob(cfg.DataDir, database, emitter, idleTracker))
		if engine != nil && ingestion != nil && !cfg.NoSync && !archiveOnly {
			jobs = append(jobs,
				codexRetryLogJob(engine, idleTracker, ingestion.Active),
				t3DelegationsJob(config.T3StateDBPath(), cfg.DataDir, database, emitter, idleTracker, ingestion.Active),
			)
		}
	}
	var restartExplicitPort *int
	if cfg.PortExplicit {
		restartExplicitPort = new(cfg.Port)
	}
	preparedCfg, rtOpts, prepErr := prepareRunServeRuntimeConfig(ctx,
		cfg, restartPort, startupProgress.SetCaddyProcess,
	)
	if prepErr != nil {
		fatal("%v", prepErr)
	}
	// The server closes this listener when it shuts down; this covers the
	// returns before it starts serving.
	defer rtOpts.Listener.Close()
	cfg = preparedCfg
	rtOpts.BasePath = opts.BasePath

	telemetryCapture, startScreenClaimMigration := telemetryCaptureHandler(cfg, telemetryReporter.Enabled(), telemetryReporter.CaptureHandler())
	srvOpts := []server.Option{
		server.WithCodexCloudStatus(codexCloudStatus),
		server.WithRawCaptureStatus(rawSyncBoard),
		server.WithVersion(server.VersionInfo{
			Version:   version,
			Commit:    commit,
			BuildDate: buildDate,
			ReadOnly:  database.ReadOnly(),
		}),
		server.WithDataDir(cfg.DataDir),
		server.WithBaseContext(ctx),
		server.WithBroadcaster(broadcaster),
		server.WithIdleTracker(idleTracker),
		server.WithProjectIdentityBackfillFailure(func() string {
			if message := identityBackfillFailure.Load(); message != nil {
				return *message
			}
			return ""
		}),
		server.WithDaemonPersistence(func() error {
			err := publishPersistentDaemon(cfg.DataDir)
			if err == nil || errors.Is(err, atomicfile.ErrPublished) {
				err = errors.Join(err, os.Setenv(persistentDaemonEnvVar, "true"))
			}
			return err
		}),
		server.WithHTTPRemoteCleanupRegistry(httpRemoteCleanupRegistry),
		server.WithPprof(opts.Pprof),
		server.WithTelemetryCapture(telemetryCapture),
	}
	serverContext := ctx
	// Declared before the restart option so its replan can read the final
	// settings of the server built below.
	var srv *server.Server
	if opts.ReloadConfig != nil {
		// planRestart builds and checks the replacement for the given
		// settings. The request runs it to refuse a bad config while this
		// server still answers; the serve loop runs it again with the final
		// settings once this server has stopped.
		planRestart := func(ctx context.Context, current config.Config) (*foregroundRestartError, error) {
			args := serveBackgroundArgsWithNoSync(serveReplacementArgs(opts.RestartArgs, current), cfg.NoSync)
			args = append(args, serveHandoffPortArgs(0, restartExplicitPort)...)
			flags, replacement, err := loadServeReplacement(args, current)
			if err != nil {
				return nil, err
			}
			if err := prepareBackgroundReplacement(ctx, &replacement, nil, false); err != nil {
				return nil, err
			}
			if err := checkRestartAddress(ctx, cfg, replacement); err != nil {
				return nil, err
			}
			nextOpts := opts
			nextOpts.ReplaceDaemon = false
			nextOpts.RestartArgs = serveRestartArgs(flags)
			nextOpts.ReloadConfig = func() (config.Config, error) { return config.LoadPFlags(flags) }
			nextPort := cfg.Port
			if restartExplicitPort != nil && *restartExplicitPort > 0 {
				nextPort = 0
			}
			return &foregroundRestartError{args: append([]string{"serve"}, args...), cfg: replacement, opts: nextOpts, port: nextPort}, nil
		}
		srvOpts = append(srvOpts, server.WithDaemonRestart(func(ctx context.Context, current config.Config) error {
			release, err := waitForegroundServeLaunchLock(ctx, cfg)
			if err != nil {
				return err
			}
			restart, err := planRestart(ctx, current)
			if err != nil {
				release()
				return err
			}
			restart.release = release
			restart.replan = func(ctx context.Context) (*foregroundRestartError, error) {
				return planRestart(ctx, srv.ConfigSnapshot())
			}
			// Let the HTTP response finish before draining its server.
			context.AfterFunc(ctx, func() {
				requestRestart(restart)
				if !errors.Is(context.Cause(serverContext), restart) {
					release()
				}
			})
			return nil
		}))
	}
	srvOpts = append(srvOpts, server.WithChromeSetup(chromeSetupServing(ctx, cfg.DataDir, func() *server.Server { return srv }, setupInstalledChrome)))
	if rtOpts.BasePath != "" {
		srvOpts = append(srvOpts, server.WithBasePath(rtOpts.BasePath))
	}
	if ingestion != nil {
		srvOpts = append(srvOpts, server.WithSyncIntervalOverride(ingestion.SyncIntervalOverride()))
	}
	srvOpts = append(srvOpts, pushBackendOptions()...)
	if !cfg.ArchiveContent.UsageOnly() && !database.ArchiveContent().UsageOnly() {
		srvOpts = append(srvOpts, vectorServe.ServerOptions()...)
	}
	if extractSched != nil {
		// Trash, restore, and permanent-delete routes change extraction
		// eligibility; the retraction pass must hear about them even when
		// no sync activity follows. Notify never blocks.
		srvOpts = append(srvOpts,
			server.WithSessionMutationNotifier(extractSched.Notify))
		if manager, ok := extractSched.mgr.(*extract.Manager); ok {
			srvOpts = append(srvOpts,
				server.WithRecallExtractionStatusProvider(manager))
		}
	}
	if engine != nil {
		srvOpts = append(srvOpts, server.WithArchiveSources(attachedSources))
		srvOpts = append(srvOpts, server.WithLocalSyncRunner(
			ingestion.foregroundSync(withAttachedSources(attachedSources, newForegroundSyncRunner(ctx, cfg, engine, database, writeLock))),
		))
		srvOpts = append(srvOpts, server.WithLocalResyncRunner(
			server.LocalResyncRunner(ingestion.foregroundSync(withAttachedSources(attachedSources, server.LocalSyncRunner(newForegroundResyncRunner(ctx, cfg, engine, database))))),
		))
	}
	if memoryRefresh != nil {
		srvOpts = append(srvOpts,
			server.WithMemoryRefreshRequester(memoryRefresh.Notify))
	}
	if engine != nil {
		srvOpts = append(srvOpts, server.WithLocalCompactRunner(
			newForegroundCompactRunner(engine, database),
		))
	}
	if reloadIngestion != nil {
		srvOpts = append(srvOpts, server.WithIngestionReloader(reloadIngestion))
	}
	if !hosted {
		srvOpts = append(srvOpts, server.WithArtifactExchangeRunner(
			newDaemonArtifactExchangeRunner(cfg, database, engine, emitter),
		))
	}
	if ingestion != nil {
		srvOpts = append(srvOpts, server.WithIngestionFreshness(ingestion))
	}
	if frictionReviews != nil && engine == nil {
		srvOpts = append(srvOpts, server.WithOnDemandSyncDone(frictionReviews.Notify))
	}
	srv = server.New(cfg, database, engine, srvOpts...)
	if !hosted && !database.ReadOnly() && cfg.AssetsMaxMB > 0 {
		jobs = append(jobs, assetsCapJob(cfg.DataDir, cfg.AssetsMaxMB, database, srv))
	}
	scheduler := poller.Start(ctx, jobs...)
	codexCloudTrigger.scheduler.Store(scheduler)
	defer func() {
		requestRestart(nil)
		scheduler.Wait()
		// After the jobs stop, so no discovery run adds a join; each
		// joined thread flushes its buffered token records.
		codexCloudMonitor.CloseAll()
	}()

	waitFriction := func() {}
	if !hosted {
		waitFriction = startLocalFrictionReview(ctx, cfg, database, srv, idleTracker)
	}
	defer func() {
		requestRestart(nil)
		waitFriction()
	}()

	if frictionReviews != nil && engine == nil {
		frictionReviews.start(ctx, srv.OnDemandSyncEngine, idleTracker)
		defer frictionReviews.stop()
		// Review sessions left stale before this start.
		frictionReviews.Notify()
	}

	stopAudit := func() {}
	if engine != nil {
		auditCtx, cancelAudit := context.WithCancel(ctx)
		auditDone := make(chan struct{})
		stopAudit = func() { cancelAudit(); <-auditDone }
		defer stopAudit()
		var startupReady chan struct{}
		if startupRebuild {
			startupReady = make(chan struct{})
		}
		go func() {
			defer close(auditDone)
			startArchiveAudit(auditCtx, cfg, engine, database, writeLock, idleTracker, emitter, startupReady, ingestion, power.OnBattery)
		}()
		if startupRebuild {
			select {
			case <-startupReady:
			case <-ctx.Done():
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	startupProgress.SetPhase("starting HTTP server")
	rt, err := startServerWithOptionalCaddy(ctx, cfg, srv, rtOpts)
	if err != nil {
		stopAudit()
		if errors.Is(err, context.Canceled) {
			return nil
		}
		fatal("%v", err)
	}
	startScreenClaimMigration()

	// Server is ready — write the definitive kit runtime record with the
	// final port and release the start lock. If the runtime record
	// write fails, keep the start lock as a fallback "server
	// is active" marker so token-use doesn't start a competing
	// on-demand sync against our live DB.
	if recordPath, sfErr := writeDaemonRuntimeWithAuthAndNoSync(
		&daemonLifetime{Persistent: rt.Cfg.PersistentDaemon, IdleTimeout: effectiveDaemonIdleTimeout(rt.Cfg)},
		rt.Cfg.DataDir, rt.Cfg.Host, rt.Cfg.Port, version, rt.PublicURL, false,
		rt.Cfg.RequireAuth, rt.Cfg.NoSync, restartExplicitPort,
		rt.Caddy.Pid(),
	); sfErr != nil {
		reportRuntimeRecordWrite(
			os.Stdout, sfErr, "keeping start lock as fallback",
			"To fix permissions, run: icacls <dir> /setowner <user>",
		)
	} else {
		runtimeRecordDataDir = rt.Cfg.DataDir
		UnmarkDaemonStarting(rt.Cfg.DataDir)
		recordWatchDone := make(chan struct{})
		go func() {
			defer close(recordWatchDone)
			watchRuntimeRecord(ctx, recordPath, runtimeRecordCheckInterval, func() { requestRestart(nil) })
		}()
		defer func() { requestRestart(nil); <-recordWatchDone }()
	}
	releaseForegroundServeLaunch()
	if idleTracker != nil {
		idleTracker.Touch()
	}
	vectorServe.Start()
	if ingestion != nil {
		ingestion.StartWatchers()
	}
	if rawSyncRunner != nil {
		rawSyncRunner.Start(ctx)
	}
	if idleTracker != nil {
		go idleTracker.Run(ctx)
	}
	workerStartupDone := make(chan struct{})
	if completeWorkerStartup == nil {
		close(workerStartupDone)
	}
	if !hosted && !database.ReadOnly() {
		startDaemonUsageCacheBackfill(ctx, database, idleTracker)
		defer startAnalyticsPrewarm(ctx, database, broadcaster)()
		repairDone := make(chan struct{})
		go func() {
			defer close(repairDone)
			select {
			case <-ctx.Done():
				return
			case <-workerStartupDone:
			}
			for {
				repairMessageFTS(ctx, idleTracker, database.RepairMessageFTS)
				select {
				case <-ctx.Done():
					return
				case <-database.SearchRepairQueued():
				}
			}
		}()
		defer func() { requestRestart(nil); <-repairDone }()
		maintenanceDone := make(chan struct{})
		go func() {
			defer close(maintenanceDone)
			if !database.DeferredMaintenancePending() {
				runDeferredArchiveTask(ctx, idleTracker, "archive maintenance", database.RunDeferredStartupRepairs)
				return
			}
			fmt.Println("Finishing background archive maintenance...")
			if err := runDeferredArchiveTaskFn(ctx, idleTracker, "archive maintenance", database.RunDeferredMaintenance); err == nil {
				fmt.Println("Background archive maintenance complete.")
			}
		}()
		defer func() { requestRestart(nil); <-maintenanceDone }()
		prLinksDone := startDeferredArchiveTaskAfter(ctx, workerStartupDone, idleTracker, "pull request link backfill", database.BackfillPRLinks)
		defer func() { requestRestart(nil); <-prLinksDone }()
		if imageTextManager == nil {
			imageTextClearDone := make(chan struct{})
			go func() {
				defer close(imageTextClearDone)
				runDeferredArchiveTask(ctx, idleTracker, "image text cleanup", database.ClearImageText)
			}()
			defer func() { requestRestart(nil); <-imageTextClearDone }()
		}
	}
	if onServePostListenScheduled != nil {
		onServePostListenScheduled()
	}
	if engine != nil && !cfg.NoSync && skipInitialSync {
		fallbackCtx, cancelFallback := context.WithCancel(ctx)
		fallbackDone := make(chan struct{})
		defer func() {
			cancelFallback()
			<-fallbackDone
		}()
		go func() {
			defer close(fallbackDone)
			grace := deferredStartupSyncGracePeriod
			if firstImport && !opts.SkipInitialSync {
				grace = 0
			}
			timer := time.NewTimer(grace)
			defer timer.Stop()
			ran, fallbackErr := runDeferredStartupSyncFallback(
				fallbackCtx, engine, idleTracker, timer.C, firstImport, ingestion.OpenWatcherDispatch,
			)
			if fallbackErr != nil && ctx.Err() == nil {
				log.Printf("deferred startup sync: %v", fallbackErr)
			} else if ran {
				log.Printf(
					"deferred startup sync completed after no foreground request arrived",
				)
			}
		}()
	}

	if rt.PublicURL == rt.LocalURL {
		fmt.Printf(
			"agentsview %s listening at %s (started in %s)\n",
			version, rt.LocalURL,
			time.Since(start).Round(time.Millisecond),
		)
	} else {
		fmt.Printf(
			"agentsview %s listening at %s, browser URL: %s (started in %s)\n",
			version, rt.LocalURL, rt.PublicURL,
			time.Since(start).Round(time.Millisecond),
		)
	}
	fmt.Printf("Database: %s\n", cfg.DBPath)

	startTelemetryPings(ctx, telemetryReporter, cfg)
	defer startSetupTelemetry(ctx, telemetryReporter, cfg, database, broadcaster)()

	if extractSched != nil {
		go extractSched.Run(ctx)
		// Stop waits for any in-flight extraction pass, so the archive
		// is never closed under one.
		defer extractSched.Stop()
	}

	// Run the deferred worker startup sync and gap reconciliation in the
	// background now that the URL banner is out and every background service
	// is started, joining it on shutdown.
	if completeWorkerStartup != nil {
		go func() {
			defer close(workerStartupDone)
			completeWorkerStartup()
		}()
		defer func() { requestRestart(nil); <-workerStartupDone }()
	}

	err = waitForServerRuntime(ctx, srv, rt)
	if restart, ok := errors.AsType[*foregroundRestartError](context.Cause(ctx)); ok {
		if err != nil {
			log.Printf("restart cleanup: %v", err)
		}
		return restart
	}
	return err
}

func startDeferredArchiveTaskAfter(
	ctx context.Context,
	ready <-chan struct{},
	idleTracker *server.IdleTracker,
	label string,
	run func(context.Context) error,
) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if ready != nil {
			select {
			case <-ctx.Done():
				return
			case <-ready:
			}
		}
		runDeferredArchiveTask(ctx, idleTracker, label, run)
	}()
	return done
}

func repairMessageFTS(ctx context.Context, idleTracker *server.IdleTracker, repair func(context.Context) error) {
	runDeferredArchiveTask(ctx, idleTracker, "search index repair", repair)
}

var (
	runDeferredArchiveTaskFn   = runDeferredArchiveTaskWithNotice
	onServePostListenScheduled func()
)

func runDeferredArchiveTask(ctx context.Context, idleTracker *server.IdleTracker, name string, task func(context.Context) error) {
	_ = runDeferredArchiveTaskFn(ctx, idleTracker, name, task)
}

func runDeferredArchiveTaskWithNotice(ctx context.Context, idleTracker *server.IdleTracker, name string, task func(context.Context) error) error {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = time.Minute
	policy.MaxInterval = time.Hour
	warned := false
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		done, ok := idleTracker.BeginWork()
		if !ok {
			return struct{}{}, backoff.Permanent(context.Canceled)
		}
		err := task(ctx)
		done()
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", name, err)
			if !warned {
				fmt.Fprintf(os.Stderr, "warning: background %s failed: %v (retrying)\n", name, err)
				warned = true
			}
		}
		return struct{}{}, err
	}, backoff.WithBackOff(policy), backoff.WithMaxElapsedTime(0))
	return err
}

type foregroundRestartError struct {
	args    []string
	release func()
	cfg     config.Config
	opts    serveOptions
	port    int
	// replan rebuilds the replacement from the stopped server's final
	// settings. Nil keeps the plan checked when the restart was accepted.
	replan func(context.Context) (*foregroundRestartError, error)
}

func (r *foregroundRestartError) Error() string { return "restart foreground server" }

type usageCacheBackfiller interface {
	StartUsageCacheBackfill(context.Context) error
	WaitUsageCacheBackfill(context.Context) error
	SetUsageCacheBackfillStarted(func())
	SetUsageCacheNotificationWork(func() (func(), bool))
}

func startDaemonUsageCacheBackfill(
	ctx context.Context, backfiller usageCacheBackfiller,
	idleTracker *server.IdleTracker,
) {
	backfiller.SetUsageCacheNotificationWork(idleTracker.BeginWork)
	backfiller.SetUsageCacheBackfillStarted(func() {
		done, ok := idleTracker.BeginWork()
		if !ok {
			return
		}
		go func() {
			defer done()
			if err := backfiller.WaitUsageCacheBackfill(ctx); err != nil &&
				ctx.Err() == nil {
				log.Printf("usage cache backfill: %v", err)
			}
		}()
	})
	if err := backfiller.StartUsageCacheBackfill(ctx); err != nil && ctx.Err() == nil {
		log.Printf("usage cache backfill: %v", err)
	}
}

func isFirstImport(ctx context.Context, cfg config.Config) (bool, error) {
	if _, err := os.Stat(cfg.DBPath); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	database, err := openReadOnlyDB(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer database.Close()
	pending, err := database.GetSyncState(ctx, sync.FirstImportPendingKey)
	if err != nil || pending == "1" {
		return pending == "1", err
	}
	var exists bool
	err = database.Reader().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions)").Scan(&exists)
	return !exists, err
}

func runDeferredStartupSyncFallback(
	ctx context.Context,
	engine *sync.Engine,
	idleTracker *server.IdleTracker,
	timeout <-chan time.Time,
	firstImport bool,
	openWatcherDispatch func(),
) (bool, error) {
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timeout:
	}

	done, ok := idleTracker.BeginWork()
	if !ok {
		return false, nil
	}
	defer done()

	// A foreground sync may already have completed startup reconciliation.
	// RunStartupSyncFallback checks again after acquiring the sync lock.
	if engine.StartupReconciled() {
		return false, nil
	}

	if firstImport {
		_, ran, err := engine.RunFirstImport(ctx, nil)
		return ran, err
	}

	// Open dispatch before the pass so watched changes can use its handoffs.
	openWatcherDispatch()
	_, ran, err := engine.RunStartupSyncFallback(ctx, nil)
	return ran, err
}

// runStartupSyncViaWorker runs the daemon's startup sync in a short-lived
// worker process, relaying its progress phases into the startup-state writer so
// `serve status` reports live phases, and to the console so database upgrades
// are visible before the first session counter arrives.
// It must run before the daemon takes the write lock so the worker can acquire
// it. It returns the worker's terminal result (used to acknowledge startup) and
// any launch/protocol error.
//
// The brief specifies a plain error return; it returns the result too so the
// caller can pass the worker's discovery outcome to RecordStartupReconciled.
func runStartupSyncViaWorker(
	ctx context.Context, cfg config.Config, progress *startupStateWriter,
) (workerResult, error) {
	t := time.Now()
	resyncAnnounced := false
	syncAnnounced := false
	progressShown := false
	terminal := isTerminalWriter(os.Stdout)
	databaseProgress := newResyncProgressPrinter(os.Stdout, time.Now)
	onLine := func(l workerLine) {
		if l.Progress == nil {
			return
		}
		p := *l.Progress
		if p.Phase == sync.PhaseOpeningDatabase {
			if p.Resync {
				resyncAnnounced = true
				fmt.Println(p.Detail)
			} else {
				databaseProgress.Print(p)
			}
			progress.SetPhaseDetail("opening database", startupProgressDetail(p))
			return
		}
		databaseProgress.Finish()
		// Database opening ends before either the full resync or incremental
		// session sync begins.
		if p.Resync {
			if !resyncAnnounced {
				resyncAnnounced = true
				fmt.Println("Data version changed, running full resync...")
			}
		} else {
			if !syncAnnounced {
				syncAnnounced = true
				fmt.Println("Running initial sync...")
			}
		}
		if writeSyncProgress(os.Stdout, terminal, p) {
			progressShown = true
		}
		progress.SetSyncProgress(p)
	}
	result, err := launchSyncWorker(ctx, cfg, syncWorkerRequest{Mode: "startup"}, onLine)
	if err == nil && result.Stats != nil {
		printSyncSummary(*result.Stats, t)
	} else if progressShown {
		// Terminate the in-place \r progress line so the next console
		// output (fallback messages, the startup banner) starts clean.
		fmt.Println()
	}
	return result, err
}

// formatStartupWorkerIncompleteMessage explains both that the daemon will not
// re-run the archive-scale pass in process and what happens to partial work on
// the next restart or sync.
func formatStartupWorkerIncompleteMessage(syncErr error, fullRebuild bool) string {
	if fullRebuild {
		return fmt.Sprintf(
			"ERROR: startup sync worker ran but did not complete: %v "+
				"(not re-syncing in process; full archive rebuilds write to a "+
				"temporary database and restart from scratch on the next retry or restart)",
			syncErr,
		)
	}
	return fmt.Sprintf(
		"ERROR: startup sync worker ran but did not complete: %v "+
			"(not re-syncing in process; already committed batches stay saved and "+
			"are skipped on the next sync or restart, while remaining stale or "+
			"changed sources are processed then)",
		syncErr,
	)
}

// startupWorkerOutcome decides how runServe proceeds after the startup worker.
// It discriminates a spawn failure (the worker never ran) from a ran-and-failed
// worker (a valid terminal result reporting incomplete discovery).
//
//   - err == nil: the worker completed; carry its result, done = true.
//   - errors.Is(err, errWorkerSpawn): the worker never ran; done = false so the
//     caller runs the in-process initial sync fallback.
//   - any other err: the worker ran but did not complete; done = true with an
//     aborted result (synthesized when the terminal record is unusable) so the
//     caller surfaces the incomplete pass through gap reconciliation rather than
//     re-running the archive-scale sync in process.
func startupWorkerOutcome(result workerResult, err error) (workerResult, bool) {
	switch {
	case err == nil:
		return result, true
	case errors.Is(err, errWorkerSpawn):
		return workerResult{}, false
	case workerRetryableResult(result, err):
		return result, true
	default:
		if result.Status == "" {
			result.Status = "aborted"
		}
		result.DiscoveryComplete = false
		if result.Stats == nil {
			// The worker may have committed sessions before losing its result.
			// Keep linking pending for recovery even when sources are unchanged.
			result.Stats = new(statsFromWorkerResult(result))
			result.Stats.LinksPending = true
		}
		return result, true
	}
}

// deferStartupMaintenance reports whether archive-wide startup backfills must
// wait for RecordStartupReconciled instead of starting immediately. Two paths
// defer them: a daemon launched with the initial sync skipped (a foreground
// client drives startup, released by its sync or the bounded fallback), and
// the worker path, where the gap reconciliation runs only after the HTTP
// server is up — maintenance released at construction would grab the sync
// mutex first and stall that reconciliation, keeping watcher dispatch in
// collecting mode. RecordStartupReconciled releases the gate in both cases.
func deferStartupMaintenance(skipInitialSync, workerSyncDone bool) bool {
	return skipInitialSync || workerSyncDone
}

// statsFromWorkerResult maps a worker terminal result onto SyncStats. The
// worker carries the complete public SyncStats payload so /sync and /resync
// responses keep parity with in-process passes; the summary counters are the
// fallback for a terminal record without one. Either way, Aborted mirrors the
// worker's DiscoveryComplete verdict: providerFailures does not cross the
// worker protocol, and AuthoritativeDiscoveryComplete() must stay accurate on
// the daemon side.
func statsFromWorkerResult(r workerResult) sync.SyncStats {
	if r.Stats != nil {
		stats := *r.Stats
		stats.FileFailure = r.FileFailure
		stats.SetDeferredRetryBatch(r.Deferred, r.DeferredRetry)
		stats.SetFileRetryBatch(r.FileRetry)
		if r.Tombstoned > stats.Tombstoned {
			stats.Tombstoned = r.Tombstoned
		}
		stats.SetPlaceholdersDeleted(r.PlaceholdersDeleted)
		stats.Aborted = !r.DiscoveryComplete
		return stats
	}
	stats := sync.SyncStats{
		Synced:     r.Synced,
		Skipped:    r.Skipped,
		Failed:     r.Failed,
		Tombstoned: r.Tombstoned,
		Aborted:    !r.DiscoveryComplete,
	}
	stats.SetPlaceholdersDeleted(r.PlaceholdersDeleted)
	stats.SetDeferredRetryBatch(r.Deferred, r.DeferredRetry)
	stats.SetFileRetryBatch(r.FileRetry)
	return stats
}

// reconcileRootPaths returns the scope for the startup gap reconciliation,
// the archive audit, and the watcher's full recovery: every watch-root path
// whose physical probe is currently present, plus present unwatched polling
// dirs. Scopes gated by an unavailable
// physical path are deferred, mirroring the watcher's polling-obligation
// probes: an unmounted volume or a missing nested session subtree (e.g.
// Gemini's <root>/tmp) streams an empty discovery without error, and an
// authoritative pass over it would tombstone every active session beneath it.
func reconcileRootPaths(cfg config.Config) []string {
	return probeWatchRecoveryScope(cfg).available
}

// watchRecoveryScope is one probed availability snapshot of the configured
// watch scope: the currently available reconciliation paths plus the
// configured dirs whose physical scope is missing and therefore deferred to
// their polling probes.
type watchRecoveryScope struct {
	available []string
	deferred  map[string]struct{}
}

// probeWatchRecoveryScope computes the probed reconciliation scope backing
// reconcileRootPaths; see that function for the deferral semantics.
func probeWatchRecoveryScope(cfg config.Config) watchRecoveryScope {
	roots, unwatchedDirs, symlinkGatedDirs, _ := collectWatchRoots(cfg)
	deferred := make(map[string]struct{})
	// A recursive symlink root never joins the watch roots, so its exact
	// availability probe is the symlink target itself: os.Stat follows the
	// link and fails while the target is gone, deferring the configured
	// scope before an overlapping present path could expand into it.
	for symRoot, scopes := range symlinkGatedDirs {
		if _, err := os.Stat(symRoot); err == nil {
			continue
		}
		for _, scope := range scopes {
			deferred[filepath.Clean(scope.syncDir)] = struct{}{}
		}
	}
	for _, r := range roots {
		if r.exists {
			continue
		}
		for _, dir := range r.pendingPollingDirs {
			deferred[filepath.Clean(dir)] = struct{}{}
		}
	}
	seen := make(map[string]struct{})
	var paths []string
	add := func(path string) {
		path = filepath.Clean(path)
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	for _, r := range roots {
		if !r.exists {
			continue
		}
		// A present root sharing a configured dir with a missing physical
		// subtree (Gemini's shallow <root> next to a missing <root>/tmp,
		// a provider parent dir over missing session dirs) would expand to
		// that dir's full provider scope; defer it with the subtree.
		if slices.ContainsFunc(r.syncDirs(), func(dir string) bool {
			_, gated := deferred[filepath.Clean(dir)]
			return gated
		}) {
			continue
		}
		if overlapsDeferredScope(r.path, deferred) {
			continue
		}
		add(r.path)
	}
	for _, dir := range unwatchedDirs {
		if overlapsDeferredScope(filepath.Clean(dir), deferred) {
			continue
		}
		if _, err := os.Stat(dir); err == nil {
			add(dir)
		}
	}
	return watchRecoveryScope{available: paths, deferred: deferred}
}

// overlapsDeferredScope reports whether the engine-side expansion of a
// present reconciliation path would pull a deferred configured scope back
// into an authoritative pass. The engine expands a requested root to every
// configured dir that is its ancestor or descendant, and the tombstone pass
// sweeps stored paths by root prefix, so a present path related to a deferred
// dir in either direction (an outer root over an unmounted nested root, or
// Codex's shallow parent probe over a sibling provider's missing dir) would
// read that scope as an empty discovery and tombstone every baselined
// session beneath it. Both sides are normalized to absolute form here because
// the engine expands roots against configured dirs after filepath.Abs
// (cleanRootPath): a scope configured relative and a path configured absolute
// still overlap on the engine side, so they must overlap here too.
func overlapsDeferredScope(path string, deferred map[string]struct{}) bool {
	path = absRootPath(path)
	for dir := range deferred {
		dir = absRootPath(dir)
		if path == dir || pathWithinRoot(path, dir) || pathWithinRoot(dir, path) {
			return true
		}
	}
	return false
}

// pollingObligationKey returns a reason-namespaced key so different reasons
// over one physical root produce independent obligations. The reason argument
// is required so a missing reason is a compile error rather than a silent
// key collision.
func pollingObligationKey(reason, path string) string {
	return reason + ":" + path
}

// syncObligationToPoller converts a sync.PollingObligation to the local
// pollingObligation type used by the coordinator.
func syncObligationToPoller(o filewatch.PollingObligation) pollingObligation {
	scopes := make([]pollingScope, 0, len(o.Scopes))
	for _, s := range o.Scopes {
		scopes = append(scopes, pollingScope{Agent: parser.AgentType(s.Agent), Root: s.Root})
	}
	releaseScopes := make([]pollingScope, 0, len(o.ReleaseScopes))
	for _, s := range o.ReleaseScopes {
		releaseScopes = append(releaseScopes, pollingScope{Agent: parser.AgentType(s.Agent), Root: s.Root})
	}
	return pollingObligation{Key: o.Key, Scopes: scopes, ReleaseScopes: releaseScopes, Probe: o.Probe}
}

// absRootPath mirrors the engine's cleanRootPath so daemon-side scope-overlap
// checks compare the same path form the engine's root expansion uses.
func absRootPath(path string) string {
	cleaned := filepath.Clean(path)
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return cleaned
	}
	return abs
}

// pathWithinRoot reports whether the cleaned path lies strictly below the
// cleaned root. A cleaned filesystem root ("/" on Unix, a volume root on
// Windows) already ends in the separator, so the descendant prefix is only
// suffixed when missing.
func pathWithinRoot(path, root string) bool {
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return path != root && strings.HasPrefix(path, prefix)
}

// newForegroundSyncRunner builds the daemon's foreground local-sync runner used
// by the sync HTTP handler. It routes through the worker so a foreground
// `agentsview sync` never runs the archive-scale pass in the daemon. A failure
// in which no worker ran — a spawn or pre-launch handoff failure — (or a test
// binary) falls back to the in-process SyncThenRun; a worker that ran and
// reported failure is surfaced without re-running.
func newForegroundSyncRunner(
	daemonCtx context.Context,
	cfg config.Config, engine *sync.Engine, database *db.DB, lock *writeOwnerLock,
) server.LocalSyncRunner {
	return func(
		ctx context.Context, progress func(sync.Progress),
	) (sync.SyncStats, error) {
		if !testing.Testing() {
			onLine := func(l workerLine) {
				if l.Progress != nil && progress != nil {
					progress(*l.Progress)
				}
			}
			// runWorkerSyncPass records completion with SyncThenRun parity:
			// startup acknowledgement (watcher dispatch, startup maintenance)
			// closes before the exclusive lock is released, and last-sync
			// state plus the "sync" emit fire after it, so /sync/status and
			// SSE subscribers observe the worker-backed pass.
			stats, _, err := runForegroundWorkerSyncPass(
				ctx, daemonCtx, cfg, engine, database, lock, onLine,
			)
			if err == nil || !workerNeverRan(err) {
				return stats, err
			}
			log.Printf(
				"foreground sync worker did not run: %v "+
					"(falling back in-process)", err,
			)
		}
		return engine.SyncThenRun(
			ctx, false, progress, func(bool) error { return nil },
		)
	}
}

// newForegroundResyncRunner builds the daemon's foreground resync runner used by
// the resync HTTP handler. It builds the replacement archive in a worker process
// behind the write barrier, then swaps it in and resets caches. A spawn failure
// (or a test binary) falls back to the in-process resync; a worker that ran and
// reported failure is surfaced without re-running.
func newForegroundResyncRunner(
	daemonCtx context.Context,
	cfg config.Config, engine *sync.Engine, database *db.DB,
) server.LocalResyncRunner {
	return func(
		ctx context.Context, progress func(sync.Progress),
	) (sync.SyncStats, error) {
		if !testing.Testing() {
			result, err, spawnFailed := runWorkerResyncBuild(
				ctx, daemonCtx, cfg, engine, database, progress, true, nil,
			)
			if !spawnFailed {
				if result.Status == "aborted" && ctx.Err() == nil {
					// Mirror syncThenRunLocked: a safety-aborted resync still
					// catches up incrementally so safely applicable updates
					// land instead of surfacing the bare abort. The worker
					// "sync" mode refuses stale archives, so this warm,
					// skip-cache-bounded pass runs in process like the
					// pre-worker path it preserves. Only the worker's explicit
					// "aborted" verdict takes this path: operational build
					// failures report "failed" and must surface their error
					// rather than masquerade as a successful incremental sync.
					//
					// The worker reset its own failure cache. That copy died
					// with the discarded rebuild, so forget the parent's copy
					// too. Otherwise previously failed sources stay skipped
					// and a parser upgrade cannot reach them.
					engine.ResetFailureCache(ctx)
					stats := syncAllReleasingStartupMaintenance(ctx, engine, progress)
					stats.RebuildRefused = result.Error
					return stats, nil
				}
				return statsFromWorkerResult(result), err
			}
			log.Printf(
				"foreground resync worker spawn failed: %v "+
					"(falling back in-process)", err,
			)
		}
		// SyncThenRun, not ResyncAll: it keeps the abort-to-incremental
		// fallback for a safely aborted in-process resync and releases
		// startup maintenance on success, matching the handler's no-runner
		// arm (runResyncWithFallback) and the sync runner's fallback above.
		return engine.SyncThenRun(
			ctx, true, progress, func(bool) error { return nil },
		)
	}
}

// newForegroundCompactRunner keeps archive compaction behind the same
// non-blocking maintenance barrier as user-triggered sync and resync.
func newForegroundCompactRunner(
	engine *sync.Engine, database *db.DB,
) server.LocalCompactRunner {
	return func(
		ctx context.Context, options db.CompactOptions,
	) (db.CompactResult, error) {
		options.RunExclusive = engine.TryRunExclusive
		return database.Compact(ctx, options)
	}
}

// syncAllReleasingStartupMaintenance runs an incremental pass and, mirroring
// SyncThenRun, releases startup maintenance when the pass was not cancelled.
// SyncAll records startup reconciliation on its own but never releases the
// maintenance gate; without the explicit release, a skip-initial-sync daemon
// whose foreground resync took this arm would keep archive-wide backfills
// gated until shutdown, because the deferred startup fallback observes the
// closed reconciliation gate and returns without releasing. A cancelled pass
// that never reconciled leaves the gate closed so the deferred fallback still
// owns recovery; once startup is reconciled the release is owed regardless of
// ctx — cancellation can land between SyncAll recording reconciliation and
// this check, and the deferred fallback skips on the closed reconciliation
// gate without ever releasing.
func syncAllReleasingStartupMaintenance(
	ctx context.Context, engine *sync.Engine, progress func(sync.Progress),
) sync.SyncStats {
	stats := engine.SyncAll(ctx, progress)
	if ctx.Err() == nil || engine.StartupReconciled() {
		engine.ReleaseStartupMaintenance()
	}
	return stats
}

// runWorkerResyncBuild builds a resync replacement in a worker process behind the
// write barrier, then swaps it in and resets caches. It closes the writer for the
// whole build-and-swap window (readers keep serving, direct writes fail with
// ErrWriterClosed) without releasing the write-owner flock: the worker never
// opens the live archive writable. The worker's terminal result is returned so
// the caller can distinguish an explicit safety abort (Status "aborted") from
// an operational failure. spawnFailed is true only when the worker could not
// be launched, so the caller falls back in process.
func runWorkerResyncBuild(
	ctx context.Context,
	recoveryCtx context.Context,
	cfg config.Config,
	engine *sync.Engine,
	database *db.DB,
	progress func(sync.Progress),
	full bool,
	startupReady chan struct{},
) (workerResult, error, bool) {
	var result workerResult
	var launchErr error
	var doneStats sync.SyncStats
	startup := startupReady != nil
	notifyReady := func() {
		if startupReady != nil {
			close(startupReady)
			startupReady = nil
		}
	}
	defer notifyReady()
	barrierErr := engine.RunExclusive(func() (err error) {
		if !full && !database.NeedsResync() {
			return nil
		}
		engine.UpdateProgress(sync.Progress{
			Phase:  sync.PhasePreparingResync,
			Resync: true,
			Detail: "Starting resync worker",
		})
		defer engine.FinishProgress()
		relay := func(line workerLine) {
			if line.Progress != nil {
				engine.UpdateProgress(*line.Progress)
			}
			if progress != nil && line.Progress != nil {
				progress(*line.Progress)
			}
		}
		if cerr := closeWriterForPass(
			recoveryCtx, database, "resync build",
		); cerr != nil {
			return cerr
		}
		notifyReady()
		result, launchErr = launchSyncWorker(ctx, cfg, syncWorkerRequest{Mode: "resync-build", Startup: startup}, relay)
		if launchErr != nil {
			if result.Stats != nil {
				result.Stats.LinksUpdated = 0
			}
			// The worker never swapped; restore the writer the barrier closed.
			// Restoration is mandatory — abandoning it would leave every write
			// endpoint failing until restart.
			if rerr := restoreArchiveAccess(
				recoveryCtx,
				"reopen writer after failed resync build",
				database.ReopenWriter,
			); rerr != nil {
				launchErr = errors.Join(launchErr, rerr)
			}
			return launchErr
		}
		installed, serr := engine.SwapResyncDatabase(recoveryCtx, engine.ResyncTempPath())
		if installed {
			doneStats = statsFromWorkerResult(result)
			doneStats.ArchiveRebuilt = true
			if result.Stats != nil {
				engine.SetSubagentLinkRetryExclusive(doneStats.LinksPending)
			}
			// Record installed changes even when later recovery fails. The
			// completion notification runs after releasing the exclusive lock.
			defer func() {
				doneStats.Aborted = doneStats.Aborted || err != nil
				engine.RecordStartupReconciledExclusive(doneStats, err)
			}()
		}
		if serr != nil {
			if !installed {
				// The replacement was discarded, so its changes never
				// reached the archive. A post-install failure keeps them:
				// the replacement is the live archive there.
				result.Tombstoned = 0
				result.PlaceholdersDeleted = 0
				if result.Stats != nil {
					result.Stats.Tombstoned = 0
					result.Stats.LinksUpdated = 0
					result.Stats.SetPlaceholdersDeleted(0)
				}
			}
			// Swap failures happen at or after CloseConnections closed the
			// reader pool, so when the swap's own recovery did not restore
			// the archive only a full Reopen brings reads back; ReopenWriter
			// alone would leave every read on a closed pool until restart.
			if database.WriterClosed() {
				if rerr := restoreArchiveAccess(
					recoveryCtx,
					"reopen archive after failed resync swap",
					database.Reopen,
				); rerr != nil {
					serr = errors.Join(
						serr, fmt.Errorf("recovery reopen: %w", rerr),
					)
				}
			}
			return fmt.Errorf("swap resync database: %w", serr)
		}
		// The swap's reopen restored the writer and cleared the barrier;
		// re-baseline the caches that referenced the replaced database.
		if cerr := engine.ResetCachesAfterSwap(ctx); cerr != nil {
			return cerr
		}
		return nil
	})
	if doneStats.ArchiveRebuilt {
		// Only the parent knows the replacement was installed. Return that
		// fact to foreground callers as well as notifying the watcher.
		result.Stats = &doneStats
		engine.NotifyRebuildDeferred(doneStats)
		engine.FinishStartupReconciled(doneStats)
	} else if startup {
		engine.RecordStartupReconciled(statsFromWorkerResult(result), barrierErr)
	}
	if barrierErr != nil {
		if errors.Is(barrierErr, errWorkerSpawn) {
			return workerResult{}, barrierErr, true
		}
		return result, barrierErr, false
	}
	return result, nil, false
}

func newStartupReconciliationHandler(
	ctx context.Context,
	checkpoint func(context.Context) error,
	openDispatch func(),
) func(sync.SyncStats, error) {
	return func(_ sync.SyncStats, reconciliationErr error) {
		if ctx.Err() != nil {
			return
		}
		if reconciliationErr == nil {
			err := checkpoint(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Printf("post-sync wal checkpoint: %v", err)
			}
		} else {
			log.Printf(
				"startup sync incomplete; opening watcher dispatch with retry coverage: %v",
				reconciliationErr,
			)
		}
		openDispatch()
	}
}

func ensureServeAuthToken(cfg *config.Config) error {
	if cfg == nil || cfg.AuthToken != "" {
		return nil
	}
	return cfg.EnsureAuthToken()
}

func effectiveDaemonIdleTimeout(cfg config.Config) time.Duration {
	if cfg.PersistentDaemon {
		return 0
	}
	timeout := time.Duration(0)
	if runningAsBackgroundChild() {
		timeout = cfg.DaemonIdleTimeout
	}
	if raw := os.Getenv("AGENTSVIEW_DAEMON_IDLE_TIMEOUT"); runningAsBackgroundChild() && raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			log.Printf(
				"invalid AGENTSVIEW_DAEMON_IDLE_TIMEOUT %q: %v",
				raw, err,
			)
		} else {
			timeout = parsed
		}
	}
	return max(timeout, 0)
}

func newDaemonIdleTracker(cfg config.Config, stop context.CancelFunc) *server.IdleTracker {
	timeout := effectiveDaemonIdleTimeout(cfg)
	if timeout <= 0 && (cfg.NoSync || cfg.SyncIdleAfter <= 0) {
		return nil
	}
	return server.NewIdleTracker(timeout, func() {
		log.Printf("idle timeout elapsed; shutting down daemon")
		stop()
	})
}

func telemetryOptions(cfg config.Config) telemetry.Options {
	opts := telemetry.Options{
		InstallationID:   cfg.InstallationID,
		InstalledAt:      cfg.InstallationCreatedAt,
		ScreenClaimsPath: cfg.TelemetryScreenClaimsPath(),
		Version:          version,
		Commit:           commit,
	}
	for _, def := range parser.Registry {
		opts.AgentTypes = append(opts.AgentTypes, string(def.Type))
	}
	// Freebuff shares Codebuff's registry entry but keeps its own agent type.
	opts.AgentTypes = append(opts.AgentTypes, string(parser.AgentFreebuff))
	// Canned insights report their template; other insights report their type.
	for kind, valid := range insight.ValidTypes {
		if valid && kind != insight.CannedType {
			opts.InsightKinds = append(opts.InsightKinds, kind)
		}
	}
	for kind, valid := range insight.ValidCannedKinds {
		if valid {
			opts.InsightKinds = append(opts.InsightKinds, string(kind))
		}
	}
	return opts
}

// telemetryCaptureHandler converts screen claims once before forwarding a
// capture. startMigration begins that conversion in the background so a
// restart converts claims without waiting for a browser report.
func telemetryCaptureHandler(cfg config.Config, enabled bool, next http.Handler) (handler http.Handler, startMigration func()) {
	if !enabled {
		return next, func() {}
	}
	migrated := make(chan struct{})
	startMigration = stdsync.OnceFunc(func() {
		go func() {
			defer close(migrated)
			_ = cfg.MigrateTelemetryScreenClaims()
		}()
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startMigration()
		select {
		case <-r.Context().Done():
			return
		case <-migrated:
		}
		if r.Context().Err() != nil {
			return
		}
		next.ServeHTTP(w, r)
	}), startMigration
}

func startTelemetryPings(ctx context.Context, reporter *telemetry.Reporter, cfg config.Config) {
	if reporter == nil || !reporter.Enabled() {
		return
	}
	go runDailyTelemetryPings(ctx, telemetryDailyCheckInterval, cfg, func() error {
		return reporter.CaptureDaemonActive(ctx)
	})
}

// runDailyTelemetryPings sends daemon_active at most once per installation
// per UTC day. It checks at start and every interval, so a daemon that runs
// across midnight UTC reports the new day within one interval, and a daemon
// that restarts repeatedly finds the day already recorded.
func runDailyTelemetryPings(ctx context.Context, interval time.Duration, cfg config.Config, send func() error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		_ = cfg.ClaimDaemonActive(time.Now(), send)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func mustLoadConfig(cmd *cobra.Command) config.Config {
	cfg, err := config.LoadPFlags(cmd.Flags())
	if err != nil {
		fatal("loading config: %v", withCLIHint(err, configRecoveryHint))
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		fatal("creating data dir: %v", withCLIHint(err, "check write permissions for AGENTSVIEW_DATA_DIR, or select a writable directory with that variable"))
	}
	return cfg
}

// maxLogSize is the threshold at which the debug log file is
// rotated when opened to preserve recent diagnostic messages.
const maxLogSize = 10 * 1024 * 1024 // 10 MB

func setupLogFile(dataDir string) {
	rotateLogFile(filepath.Join(dataDir, "debug.log"), maxLogSize)
	setupDebugLogWriter(dataDir)
}

// setupDebugLogWriter captures startup messages without rotating an incumbent's log.
func setupDebugLogWriter(dataDir string) *lockedLogWriter {
	path := filepath.Join(dataDir, "debug.log")
	if f := openLogFile(path); f != nil {
		writer := &lockedLogWriter{file: f, lock: flock.New(logRotationLockPath(path))}
		log.SetOutput(writer)
		return writer
	}
	return nil
}

// setupLogFileNamed redirects the standard logger to the named file
// in dataDir, truncating it first if it exceeds maxLogSize.
func setupLogFileNamed(dataDir, name string) {
	logPath := filepath.Join(dataDir, name)
	truncateLogFile(logPath, maxLogSize)
	if f := openLogFile(logPath); f != nil {
		log.SetOutput(f)
	}
}

func openLogFile(path string) *os.File {
	f, err := os.OpenFile(
		path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644,
	)
	if err != nil {
		log.Printf("warning: cannot open log file: %v", err)
	}
	return f
}

// truncateLogFile clears oversized logs, skipping symlinks and ignoring errors.
func truncateLogFile(path string, limit int64) {
	if oversizedLogInfo(path, limit) != nil {
		_ = os.Truncate(path, 0)
	}
}

func oversizedLogInfo(path string, limit int64) os.FileInfo {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Size() <= limit {
		return nil
	}
	return info
}

func logRotationLockPath(path string) string {
	return path + ".rotate.lock"
}

type lockedLogWriter struct {
	file *os.File
	lock *flock.Flock
}

func (w *lockedLogWriter) Write(p []byte) (int, error) {
	// The standard logger serializes calls to Write.
	if err := w.lock.RLock(); err != nil {
		return w.file.Write(p)
	}
	n, err := w.file.Write(p)
	return n, errors.Join(err, w.lock.Unlock())
}

func (w *lockedLogWriter) Close() error {
	return errors.Join(w.file.Close(), w.lock.Close())
}

// rotateLogFile saves the tail of an oversized log to path+".1" before clearing it.
// Copying keeps existing writers on the active file. Symlinks are skipped.
// Errors are best-effort; a failed backup leaves the active log intact.
func rotateLogFile(path string, limit int64) {
	if oversizedLogInfo(path, limit) == nil {
		return
	}
	lockPath := logRotationLockPath(path)
	lock, err := tryAcquireNamedLock(filepath.Dir(lockPath), filepath.Base(lockPath))
	if err != nil {
		return
	}
	defer lock.Close()
	info := oversizedLogInfo(path, limit)
	if info == nil {
		return
	}
	source, err := os.Open(path)
	if err != nil {
		return
	}
	defer source.Close()
	tail := io.NewSectionReader(source, info.Size()-limit, limit)
	backup, err := atomicfile.Create(path+".1", atomicfile.WithPerm(info.Mode().Perm()))
	if err != nil {
		return
	}
	defer func() { _ = backup.Abort() }()
	if _, err := backup.ReadFrom(tail); err != nil {
		return
	}
	if err := backup.Commit(); err != nil {
		return
	}
	_ = os.Truncate(path, 0)
}

func openDB(ctx context.Context, cfg config.Config) (*db.DB, error) {
	return openDBWithProgress(ctx, cfg, nil)
}

func openDBWithProgress(ctx context.Context, cfg config.Config, progress db.OpenProgressFunc) (*db.DB, error) {
	return openDBWithOpener(ctx, cfg, db.OpenWithProgress, progress)
}

func openDBWithOpener(
	ctx context.Context, cfg config.Config,
	open func(context.Context, string, config.ArchiveContent, db.OpenProgressFunc, ...db.OpenOption) (*db.DB, error),
	progress db.OpenProgressFunc, opts ...db.OpenOption,
) (*db.DB, error) {
	if err := clearUsageOnlyVectors(ctx, cfg); err != nil {
		return nil, err
	}
	applyClassifierConfig(cfg)
	options := append(localArchiveOpenOptions(cfg), opts...)
	database, err := open(ctx, cfg.DBPath, cfg.ArchiveContent, progress, options...)
	if err != nil {
		return nil, err
	}
	database.SetToolResultImages(cfg.ToolResultImages)
	database.SetBlockedResultFilter(ingest.BlockedResultFilter(cfg.ResultContentBlockedCategories), ingest.ComputeSignalsAndSecrets)
	database.SetAssetsDir(filepath.Join(cfg.DataDir, "assets"))
	if cfg.InstallationID != "" && cfg.LocalMachineName != "" {
		if err := database.SetSyncState(ctx, db.MachineLabelKeyPrefix+cfg.InstallationID, cfg.LocalMachineName); err != nil {
			database.Close()
			return nil, fmt.Errorf("recording installation display name: %w", err)
		}
	}
	applyCustomPricing(database, cfg)
	return database, nil
}

// localArchiveOpenOptions adopts the archive's recorded local owner and binds
// config.toml worktree rules to that owner's machine key before startup
// repairs repository project names.
func localArchiveOpenOptions(cfg config.Config) []db.OpenOption {
	options := []db.OpenOption{db.WithConfiguredWorktreeMappings(cfg.WorktreeMappings)}
	if cfg.InstallationID == "" {
		return options
	}
	return append(options, db.WithArchiveOwnership(adoptLocalInstallation(cfg)))
}

// adoptLocalInstallation records this installation as the archive's local
// owner on a writable open.
func adoptLocalInstallation(cfg config.Config) func(context.Context, *db.DB) error {
	return func(ctx context.Context, database *db.DB) error {
		unowned, err := database.EnsureInstallationIdentity(ctx, cfg.InstallationID)
		if err != nil {
			return fmt.Errorf("adopting installation identity: %w", err)
		}
		if len(unowned) > 0 {
			log.Printf("archive has sessions under machine keys %q with no recorded local owner; "+
				"they stay separate until you run `agentsview db adopt-machine` with the keys you own",
				unowned)
		}
		return nil
	}
}

func openReadOnlyDB(ctx context.Context, cfg config.Config) (*db.DB, error) {
	return openReadOnlyDBWithScopedUpgrade(ctx, cfg, false)
}

func openReadOnlyDBAllowScoped(ctx context.Context, cfg config.Config) (*db.DB, error) {
	return openReadOnlyDBWithScopedUpgrade(ctx, cfg, true)
}

func openReadOnlyDBWithScopedUpgrade(ctx context.Context, cfg config.Config, allowScoped bool) (*db.DB, error) {
	applyClassifierConfig(cfg)
	hosted := cfg.HostedRawMode()
	if hosted {
		if err := requireNoPendingCompaction(cfg.DBPath); err != nil {
			return nil, err
		}
	}
	database, err := db.OpenReadOnly(ctx, cfg.DBPath)
	if hosted && errors.Is(err, os.ErrNotExist) {
		database, err = db.OpenEmptyReadOnly(ctx)
	}
	if err != nil {
		if db.IsSchemaUpgradeRequired(err) {
			if hosted {
				return nil, fmt.Errorf("%w\n\nDisable [raw_sync] hosted and the AGENTSVIEW_RAW_SYNC_HOSTED override, restart local ingestion to upgrade the archive, then re-enable hosted mode", err)
			}
			return nil, appendReadOnlyUpgradeHint(ctx, cfg, err)
		}
		return nil, err
	}
	database.SetArchiveContent(cfg.ArchiveContent)
	if err := database.BindConfiguredWorktreeMappings(ctx, cfg.WorktreeMappings); err != nil {
		database.Close()
		return nil, err
	}
	if database.NeedsResync() && !hosted {
		if !allowScoped || !database.ScopedUpgradeReadable() {
			database.Close()
			err := errors.New("opening read-only database: archive data needs resync")
			dataDir := writeLockDataDir(cfg)
			if isExternalDaemonOwnerLockHeld(dataDir) && hasCompatibleWritableDaemon(dataDir) {
				return nil, upgradeHintedError{fmt.Errorf("%w\n\nTry again once the archive rebuild finishes. If no rebuild is running, run `agentsview source sync`", err)}
			}
			return nil, appendReadOnlyUpgradeHint(ctx, cfg, err)
		}
	}
	applyCustomPricing(database, cfg)
	if hosted {
		applyEmptyCatalogPricing(database, cfg.CustomModelPricing)
		database.UseTemporaryUsageCache()
	}
	if err := applyCursorSecret(database, cfg); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// appendReadOnlyUpgradeHint tells a reader refused by an archive older than
// this binary how it gets upgraded. Only a writable daemon start runs the
// upgrade (issue #929), so the advice is to restart the daemon, unless another
// process is already starting it: a restart then throws away the upgrade that
// startup is running, so the advice is to wait.
func appendReadOnlyUpgradeHint(ctx context.Context, cfg config.Config, err error) error {
	dir := writeLockDataDir(cfg)
	if !isExternalDaemonStartingReadOnly(ctx, dir) {
		return appendDaemonRestartUpgradeHint(err)
	}
	return upgradeHintedError{fmt.Errorf("%w\n\n%s", err, "AgentsView is starting and upgrading this archive. Try again once it's running.")}
}

// upgradeHintedError marks an error that already carries upgrade advice.
type upgradeHintedError struct{ error }

func (e upgradeHintedError) Unwrap() error { return e.error }

func appendDaemonRestartUpgradeHint(err error) error {
	return upgradeHintedError{fmt.Errorf("%w\n\n%s", err, daemonRestartUpgradeHint())}
}

func daemonRestartUpgradeHint() string {
	return "This database was written by an older agentsview version and " +
		"must be upgraded before it can be read. The upgrade runs when a " +
		"writable daemon starts, so restart the daemon to let it run:\n" +
		"  - desktop app: quit and relaunch it\n" +
		"  - CLI: run `agentsview daemon restart`"
}

// staleClientUpgradeHint is the counterpart of daemonRestartUpgradeHint for
// the direction where the daemon has already been upgraded and the process
// running this command is the one left behind, typically a `pg push
// --watch` started before the upgrade.
func staleClientUpgradeHint() string {
	return "The running daemon is newer than this agentsview binary, so " +
		"this command cannot use it until both run the same version. " +
		"Restarting the daemon will not help. Upgrade this agentsview " +
		"install and rerun the command. If this command is a " +
		"long-running background process started before the upgrade " +
		"(`pg push --watch`, `clickhouse push --watch`, or a service " +
		"installed with `agentsview replica pg service`), restart it so it " +
		"picks up the current binary."
}

func openWriteDB(
	ctx context.Context,
	cfg config.Config,
) (*db.DB, *writeOwnerLock, error) {
	return openWriteDBWith(ctx, cfg, openDB)
}

// Explicit ownership adoption uses the same writer exclusion and interrupted
// compaction recovery as every other direct archive write, before normal
// startup can require an ownership choice.
func openWriteDBWith(
	ctx context.Context, cfg config.Config,
	openArchive func(context.Context, config.Config) (*db.DB, error),
) (*db.DB, *writeOwnerLock, error) {
	if cfg.HostedRawMode() {
		return nil, nil, config.ErrHostedRawMode
	}
	if err := rejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return nil, nil, err
	}
	lock, err := acquireWriteOwnerLock(ctx, writeLockDataDir(cfg))
	if err != nil {
		return nil, nil, err
	}
	// Settle any interrupted staged compaction before the archive is probed.
	// Only the canonical archive under the write lock runs this: derived
	// databases (resync temps, isolated imports) must not interpret the
	// archive's recovery manifest.
	if err := db.RecoverCompactManifest(cfg.DBPath); err != nil {
		_ = lock.Close()
		return nil, nil, fmt.Errorf(
			"recovering interrupted archive compaction: %w", err,
		)
	}
	database, err := openArchive(ctx, cfg)
	if err != nil {
		_ = lock.Close()
		return nil, nil, err
	}
	if err := applyCursorSecret(database, cfg); err != nil {
		database.Close()
		_ = lock.Close()
		return nil, nil, err
	}
	if !runningAsSyncWorker() {
		if err := launchParentJob(cfg.DataDir, database, nil, nil).Run(ctx); err != nil {
			log.Printf("replay launcher links: %v", err)
		}
		// Same gate as runServe: no_sync and archive-only archives never
		// read T3 state.
		if archiveOnly, err := database.IsArchiveOnly(ctx); err != nil {
			log.Printf("read archive mode for T3 links: %v", err)
		} else if !cfg.NoSync && !archiveOnly {
			if err := t3DelegationsJob(
				config.T3StateDBPath(), cfg.DataDir, database, nil, nil, nil,
			).Run(ctx); err != nil {
				log.Printf("link T3 delegated runs: %v", err)
			}
		}
	}
	return database, lock, nil
}

func rejectLiveWritableDaemonBeforeDirectWrite(ctx context.Context, cfg config.Config) error {
	if runningAsSyncWorker() {
		// The daemon spawned this worker after closing its writer and
		// releasing the write lock for the pass, so its still-live runtime
		// record does not mean it owns the archive. The write-owner flock
		// acquired next is the real guard: if the daemon has not actually
		// yielded it, acquireWriteOwnerLock refuses.
		return nil
	}
	dataDir := writeLockDataDir(cfg)
	if isExternalDaemonStarting(ctx, dataDir) || isLegacyDaemonStarting(dataDir, true) {
		return errors.New("local daemon is starting and owns the SQLite archive; " +
			"refusing to write directly. Retry once it is ready",
		)
	}
	if isBackgroundLaunchActive(dataDir) &&
		!ownsForegroundServeLaunchLock(dataDir) &&
		!runningAsBackgroundChild() {
		return errors.New("local daemon launch is in progress and owns the SQLite archive; " +
			"refusing to write directly. Retry once it is ready",
		)
	}
	if !hasLiveWritableDaemonRuntime(ctx, dataDir, cfg.AuthToken) {
		if isExternalDaemonOwnerLockHeld(dataDir) {
			return fmt.Errorf(
				"%s; refusing to write directly. Retry through the daemon or "+
					"run `agentsview daemon stop` first",
				errLocalDaemonUnreachable.Error(),
			)
		}
		return nil
	}
	// hasLiveWritableDaemonRuntime intentionally ignores API/data
	// compatibility so direct writers still refuse when any live local
	// writable daemon owns the archive. FindDaemonRuntime returns only
	// compatible daemons; incompatible ones fall through to the detailed
	// error below.
	if rt := FindDaemonRuntime(ctx, dataDir, cfg.AuthToken); rt != nil && !rt.ReadOnly {
		return fmt.Errorf(
			"local daemon at %s owns the SQLite archive; refusing "+
				"to write directly. Retry through the daemon or run "+
				"`agentsview daemon stop` first",
			urlFromDaemonRuntime(rt),
		)
	}
	reason := errLocalDaemonUnreachable.Error()
	if _, err := FindIncompatibleDaemonRuntime(ctx, dataDir, cfg.AuthToken); err != nil {
		reason = err.Error()
	}
	return fmt.Errorf(
		"%s; refusing to write directly. Retry through the daemon or "+
			"run `agentsview daemon stop` first",
		reason,
	)
}

func writeLockDataDir(cfg config.Config) string {
	if cfg.DataDir != "" {
		return cfg.DataDir
	}
	if cfg.DBPath != "" {
		return filepath.Dir(cfg.DBPath)
	}
	return "."
}

func acquireServeDaemonOwnerLock(ctx context.Context, cfg config.Config) (func(), error) {
	if err := rejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return nil, err
	}
	dataDir := writeLockDataDir(cfg)
	release, acquired, err := tryAcquireDaemonOwnerLock(ctx, dataDir)
	if err != nil {
		return nil, err
	}
	if acquired {
		return release, nil
	}
	if err := rejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf(
		"daemon owner lock %s is held by another writable agentsview daemon; "+
			"refusing to write directly. Retry through the daemon or run "+
			"`agentsview daemon stop` first",
		daemonOwnerLockPath(dataDir),
	)
}

// finishServeWriteOwnership tears down the daemon's SQLite writer, runtime
// record, and lifetime owner lock in order. RemoveDaemonRuntime runs before
// releasing daemon.lock.owner so another process can never observe the record
// on disk with the owner lock already free while this daemon is still alive.
// If database.Close fails, both locks and the runtime record remain held until
// process exit while the surviving SQLite connection stays open.
func finishServeWriteOwnership(
	database *db.DB,
	writeLock *writeOwnerLock,
	runtimeRecordDataDir string,
	releaseOwnerLock func(),
) {
	if !closeWriteDBResult(database, writeLock) {
		return
	}
	if runtimeRecordDataDir != "" {
		RemoveDaemonRuntime(runtimeRecordDataDir)
	}
	if releaseOwnerLock != nil {
		releaseOwnerLock()
	}
}

func closeWriteDB(database *db.DB, lock *writeOwnerLock) {
	_ = closeWriteDBResult(database, lock)
}

func closeWriteDBResult(database *db.DB, lock *writeOwnerLock) bool {
	if database != nil {
		if err := database.Close(); err != nil {
			// A failed close means a connection may still hold the SQLite
			// file. Keep the write-owner flock so another process cannot
			// acquire writer ownership alongside the surviving connection;
			// process exit releases both the connection and the flock.
			log.Printf(
				"close sqlite database: %v; keeping write-owner lock", err,
			)
			return false
		}
	}
	if lock != nil {
		if err := lock.Close(); err != nil {
			log.Printf("release sqlite write-owner lock: %v", err)
		}
	}
	return true
}

func mustOpenWriteDB(
	ctx context.Context,
	cfg config.Config,
) (*db.DB, *writeOwnerLock) {
	database, lock, err := openWriteDB(ctx, cfg)
	if err != nil {
		fatal("opening writable database: %v", err)
	}
	return database, lock
}

type cursorSecretStore interface {
	SetCursorSecret(secret []byte)
}

func applyCursorSecret(database cursorSecretStore, cfg config.Config) error {
	if cfg.CursorSecret != "" {
		secret, err := base64.StdEncoding.DecodeString(cfg.CursorSecret)
		if err != nil {
			return fmt.Errorf("invalid cursor secret: %w", err)
		}
		database.SetCursorSecret(secret)
	}
	return nil
}

func applyRequiredCursorSecret(database cursorSecretStore, cfg config.Config) error {
	if cfg.CursorSecret == "" {
		return errors.New("cursor secret is not configured")
	}
	return applyCursorSecret(database, cfg)
}

// fatal prints a formatted error to stderr and exits.
// Use instead of log.Fatalf after setupLogFile redirects
// log output to the debug log file.
func fatal(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	cause := errors.New(message)
	for _, arg := range args {
		if err, ok := arg.(error); ok {
			cause = err
			break
		}
	}
	err := processCLIError(cause)
	if diagnostic, ok := errors.AsType[*cliDiagnosticError](err); ok && diagnostic.display == "" {
		diagnostic.display = message
	}
	os.Exit(reportCLIError(withExitCode(err, 1), os.Stderr))
}

// cleanResyncTemp removes leftover temp database files from
// a prior crashed resync.
func cleanResyncTemp(dbPath string) {
	tempPath := dbPath + "-resync"
	for _, suffix := range []string{"", "-wal", "-shm"} {
		os.Remove(tempPath + suffix)
	}
}

func runInitialSync(
	ctx context.Context, engine *sync.Engine,
	startupProgress *startupStateWriter,
) sync.SyncStats {
	fmt.Println("Running initial sync...")
	t := time.Now()
	progress := newSyncProgressPrinter(os.Stdout)
	stats := engine.SyncAll(ctx, func(p sync.Progress) {
		progress(p)
		startupProgress.SetSyncProgress(p)
	})
	printSyncSummary(stats, t)
	return stats
}

// noSyncRebuildNotice tells a --no-sync operator that the archive needs a
// rebuild that startup skipped. Archive-only archives rebuild at startup
// without reading sources, so they never need it.
func noSyncRebuildNotice(noSync, archiveOnly, needsResync bool) string {
	if !noSync || archiveOnly || !needsResync {
		return ""
	}
	return "The archive needs a full rebuild for this version, and --no-sync " +
		"skips it at startup. Until it runs, sessions that need the new " +
		"parsers stay missing. Click Sync in the web UI or run " +
		"`agentsview source sync` to rebuild it."
}

// runInitialResync runs ResyncAll, falling back to incremental
// sync when the resync aborts. Returns true only when every
// session in the resulting DB went through the inline signal
// path -- see resyncCoversSignals.
func runInitialResync(
	ctx context.Context, engine *sync.Engine,
	startupProgress *startupStateWriter,
) (bool, sync.SyncStats) {
	fmt.Println("Data version changed, running full resync...")
	t := time.Now()
	progress := newResyncProgressPrinter(os.Stdout, time.Now)
	stats := engine.ResyncAll(ctx, func(p sync.Progress) {
		progress.Print(p)
		startupProgress.SetSyncProgress(p)
	})
	progress.Finish()
	printSyncSummary(stats, t)
	resyncStats := stats

	fellBack := false
	if stats.Aborted && ctx.Err() == nil {
		fmt.Println("Resync incomplete, running incremental sync...")
		t = time.Now()
		progress := newSyncProgressPrinter(os.Stdout)
		stats = engine.SyncAll(ctx, func(p sync.Progress) {
			progress(p)
			startupProgress.SetSyncProgress(p)
		})
		printSyncSummary(stats, t)
		fellBack = true
	}

	if ctx.Err() != nil {
		return false, stats
	}
	return resyncCoversSignals(resyncStats, fellBack), stats
}

type signalsBackfillMarker interface {
	MarkSignalsBackfillDone(ctx context.Context) error
}

func finishInitialResync(ctx context.Context,
	marker signalsBackfillMarker, signalsCovered bool,
) {
	// Only short-circuit BackfillSignals when resync rewrote every
	// session through the inline signal path. Aborted resyncs fall
	// back to incremental sync (existing rows untouched) and orphans
	// are copied as-is from the previous DB without recompute -- both
	// leave sessions that still need backfill.
	if !signalsCovered {
		return
	}
	if err := marker.MarkSignalsBackfillDone(ctx); err != nil {
		log.Printf("mark signals backfill done: %v", err)
	}
}

// resyncCoversSignals returns true only when every session in
// the resulting DB went through the inline signal path:
//   - resync completed cleanly (no abort fallback to incremental
//     sync, which leaves existing rows untouched), AND
//   - no orphaned sessions were copied from the previous DB
//     (CopyOrphanedDataFrom carries existing signal columns
//     verbatim, which may be stale or missing).
//
// When false, the caller must run BackfillSignals.
func resyncCoversSignals(
	stats sync.SyncStats, fellBack bool,
) bool {
	if fellBack {
		return false
	}
	if stats.OrphanedCopied > 0 {
		return false
	}
	return true
}

func printSyncSummary(stats sync.SyncStats, t time.Time) {
	summary := fmt.Sprintf("Sync complete: %d sessions synced", stats.Synced)
	if stats.RebuildRefused != "" {
		summary = fmt.Sprintf("Full rebuild refused; ran an incremental sync instead: %d sessions synced", stats.Synced)
	} else if len(stats.S3ListingErrors) > 0 {
		summary = fmt.Sprintf("Sync incomplete: %d sessions synced", stats.Synced)
	} else if stats.ChangesOnly {
		summary = "Sync complete: applied the changes the daemon's file watchers collected"
	}
	if isTerminalWriter(os.Stdout) {
		summary = "\n" + summary
	}
	if stats.OrphanedCopied > 0 {
		summary += fmt.Sprintf(
			", %d archived sessions preserved",
			stats.OrphanedCopied,
		)
	}
	if stats.Failed > 0 {
		summary += fmt.Sprintf(", %d failed", stats.Failed)
	}
	summary += fmt.Sprintf(
		" in %s\n", time.Since(t).Round(time.Millisecond),
	)
	summary += formatAnomalySummary(stats.Anomalies)
	fmt.Print(summary)
	for _, w := range stats.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
}

type resyncProgressPrinter struct {
	w         io.Writer
	now       func() time.Time
	terminal  bool
	label     string
	started   time.Time
	inPlace   bool
	finished  bool
	lastPrint time.Time
}

func newResyncProgressPrinter(
	w io.Writer, now func() time.Time,
) *resyncProgressPrinter {
	return &resyncProgressPrinter{
		w: w, now: now, terminal: isTerminalWriter(w),
	}
}

func (p *resyncProgressPrinter) Print(progress sync.Progress) {
	if p.finished {
		return
	}
	if progress.Phase == sync.PhaseDone {
		p.printFinalInPlaceProgress(progress)
		p.finishCurrent()
		return
	}
	label := resyncProgressLabel(progress)
	if label == "" {
		return
	}

	if progress.Phase == sync.PhaseFinalizing && progress.SessionsTotal > 0 {
		if p.label != label {
			p.finishCurrent()
			p.label = label
			p.started = p.now()
		}
		p.inPlace = p.terminal
		if p.terminal {
			fmt.Fprintf(p.w, "\r  %s\x1b[K", formatSyncProgress(progress))
		} else if p.lastPrint.IsZero() || p.now().Sub(p.lastPrint) >= 5*time.Second ||
			progress.SessionsDone == progress.SessionsTotal {
			fmt.Fprintf(p.w, "  %s\n", formatSyncProgress(progress))
			p.lastPrint = p.now()
		}
		return
	}

	if progress.Phase == sync.PhaseSyncing && progress.SessionsTotal > 0 {
		if p.label != progress.Detail {
			p.finishCurrent()
			p.label = progress.Detail
			p.started = p.now()
			if !p.terminal {
				fmt.Fprintf(
					p.w, "  %s...\n",
					strings.TrimSuffix(resyncProgressDisplayLabel(progress), "."),
				)
			}
		}
		p.inPlace = p.terminal
		if p.terminal {
			fmt.Fprintf(p.w, "\r  %s\x1b[K", formatSyncProgress(progress))
		}
		return
	}

	if p.label == label {
		return
	}
	p.finishCurrent()
	p.label = label
	p.started = p.now()
	p.inPlace = false
	fmt.Fprintf(
		p.w, "  %s...\n",
		strings.TrimSuffix(resyncProgressDisplayLabel(progress), "."),
	)
}

func (p *resyncProgressPrinter) printFinalInPlaceProgress(progress sync.Progress) {
	if !p.inPlace || p.label == "" || progress.SessionsTotal == 0 {
		return
	}
	if progress.Detail == "" {
		progress.Detail = p.label
	}
	fmt.Fprintf(p.w, "\r  %s\x1b[K", formatSyncProgress(progress))
}

func (p *resyncProgressPrinter) Finish() {
	p.finished = true
	p.finishCurrent()
}

// Fail ends the output for a resync that failed, so its last phase does not
// read as completed.
func (p *resyncProgressPrinter) Fail() {
	p.finished = true
	p.endCurrent("stopped after")
}

func (p *resyncProgressPrinter) finishCurrent() {
	p.endCurrent("completed in")
}

func (p *resyncProgressPrinter) endCurrent(outcome string) {
	if p.label == "" {
		return
	}
	if p.inPlace {
		fmt.Fprint(p.w, "\n")
	}
	elapsed := p.now().Sub(p.started).Round(time.Millisecond)
	fmt.Fprintf(p.w, "  %s %s %s\n", p.label, outcome, elapsed)
	p.label = ""
	p.started = time.Time{}
	p.inPlace = false
	p.lastPrint = time.Time{}
}

func resyncProgressLabel(p sync.Progress) string {
	return p.Detail
}

func resyncProgressDisplayLabel(p sync.Progress) string {
	if p.Detail == "" {
		return ""
	}
	if p.Hint == "" {
		return p.Detail
	}
	return p.Detail + " - " + p.Hint
}

// formatAnomalySummary renders the parser/sanitizer anomaly section of a
// sync summary. It returns an empty string on a clean run so the section
// is omitted entirely; otherwise it returns a concise, indented block
// listing per-agent parser malformed lines and the central-validation fix
// counts observed during the run.
func formatAnomalySummary(a sessionwrite.AnomalyStats) string {
	if a.IsZero() {
		return ""
	}
	var b strings.Builder
	b.WriteString("Parser anomalies (this run):\n")
	if a.UnsupportedSourceLayoutsTotal > 0 {
		fmt.Fprintf(&b, "  unsupported source layouts: %d total\n", a.UnsupportedSourceLayoutsTotal)
		for _, agent := range slices.Sorted(maps.Keys(a.UnsupportedSourceLayoutsByAgent)) {
			fmt.Fprintf(&b, "    %s: %d\n", agent, a.UnsupportedSourceLayoutsByAgent[agent])
		}
	}
	if a.MalformedLinesTotal > 0 {
		fmt.Fprintf(&b,
			"  malformed lines: %d total\n", a.MalformedLinesTotal,
		)
		for _, agent := range slices.Sorted(
			maps.Keys(a.MalformedLinesByAgent),
		) {
			fmt.Fprintf(&b,
				"    %s: %d\n", agent, a.MalformedLinesByAgent[agent],
			)
		}
	}
	if a.UnknownSchemaSessionsTotal > 0 {
		fmt.Fprintf(&b,
			"  unrecognized schema sessions: %d total\n",
			a.UnknownSchemaSessionsTotal,
		)
		for _, agent := range slices.Sorted(
			maps.Keys(a.UnknownSchemaSessionsByAgent),
		) {
			fmt.Fprintf(&b,
				"    %s: %d\n", agent, a.UnknownSchemaSessionsByAgent[agent],
			)
		}
	}
	if a.GenMetadataWithoutUsageTotal > 0 {
		fmt.Fprintf(&b,
			"  gen_metadata without usage: %d total\n",
			a.GenMetadataWithoutUsageTotal,
		)
		for _, agent := range slices.Sorted(
			maps.Keys(a.GenMetadataWithoutUsageByAgent),
		) {
			fmt.Fprintf(&b,
				"    %s: %d\n", agent, a.GenMetadataWithoutUsageByAgent[agent],
			)
		}
	}
	if !a.Sanitize.IsZero() {
		fmt.Fprintf(&b,
			"  sanitized fields: %d total\n", a.Sanitize.Total(),
		)
		for _, line := range sanitizeBreakdownLines(a.Sanitize) {
			b.WriteString("    " + line + "\n")
		}
	}
	return b.String()
}

// sanitizeBreakdownLines returns the non-zero per-category sanitize counts
// as "label: n" lines in a fixed, deterministic order.
func sanitizeBreakdownLines(s sessionwrite.SanitizeStats) []string {
	cats := []struct {
		label string
		count int
	}{
		{"control chars stripped", s.ControlCharsStripped},
		{"model clamped", s.ModelClamped},
		{"tokens clamped", s.TokensClamped},
		{"role coerced", s.RoleCoerced},
		{"timestamps blanked", s.TimestampsBlanked},
	}
	var out []string
	for _, c := range cats {
		if c.count > 0 {
			out = append(out, fmt.Sprintf("%s: %d", c.label, c.count))
		}
	}
	return out
}

// startupProgressDetail renders a one-line sync progress snapshot for
// the startup state file: the counted progress line when available,
// otherwise the bare resync step label.
func startupProgressDetail(p sync.Progress) string {
	if detail := formatSyncProgress(p); detail != "" {
		return detail
	}
	return resyncProgressDisplayLabel(p)
}

func writeSyncProgress(w io.Writer, terminal bool, p sync.Progress) bool {
	if !terminal {
		return false
	}
	if detail := formatSyncProgress(p); detail != "" {
		fmt.Fprintf(w, "\r  %s\x1b[K", detail)
		return true
	}
	return false
}

func newSyncProgressPrinter(w io.Writer) sync.ProgressFunc {
	terminal := isTerminalWriter(w)
	return func(p sync.Progress) {
		writeSyncProgress(w, terminal, p)
	}
}

func formatSyncProgress(p sync.Progress) string {
	if p.Detail != "" {
		detail := p.Detail
		if p.BytesDone > 0 || p.BytesTotal > 0 {
			detail = fmt.Sprintf("%s: %s", detail, formatByteProgress(p))
		}
		if p.SessionsTotal > 0 {
			if p.Phase == sync.PhaseFinalizing {
				detail = fmt.Sprintf("%s: %d/%d sessions checked (%.0f%%)",
					detail, p.SessionsDone, p.SessionsTotal, p.Percent())
			} else {
				detail = fmt.Sprintf(
					"%s: %d/%d sessions (%.0f%%) · %d messages",
					detail, p.SessionsDone, p.SessionsTotal,
					p.Percent(), p.MessagesIndexed,
				)
			}
		}
		if p.Hint != "" {
			detail += " - " + p.Hint
		}
		return detail
	}
	if p.SessionsTotal > 0 {
		return fmt.Sprintf(
			"%d/%d sessions (%.0f%%) · %d messages",
			p.SessionsDone, p.SessionsTotal,
			p.Percent(), p.MessagesIndexed,
		)
	}
	return ""
}

func formatByteProgress(p sync.Progress) string {
	if p.BytesTotal > 0 {
		return fmt.Sprintf(
			"%s/%s (%.0f%%)",
			formatBytes(p.BytesDone), formatBytes(p.BytesTotal),
			float64(p.BytesDone)/float64(p.BytesTotal)*100,
		)
	}
	return formatBytes(p.BytesDone)
}

// fileWatcher holds the controls of a started file watcher. A watcher that
// could not start leaves every control a no-op and reports all roots as
// unwatched.
type fileWatcher struct {
	stop          func()
	openDispatch  func()
	pauseDispatch func()
	queueRetry    func(filewatch.WatchBatch)
	flushPending  func(context.Context) error
	// flushRetry also syncs work that waits for its retry.
	flushRetry    func(context.Context) error
	unwatchedDirs []string
}

// newFileWatcher is replaced by tests that check the watcher's settings.
var (
	newFileWatcher             = filewatch.NewWatcherWithCallback
	startFileWatcherCollection = (*filewatch.Watcher).StartCollecting
)

// startFileWatcher watches cfg's session roots and delivers change batches
// whose starts are at least minInterval apart.
func startFileWatcher(
	cfg config.Config, minInterval time.Duration, engine *sync.Engine,
	onChange filewatch.WatchCallback, options filewatch.WatcherOptions,
) fileWatcher {
	t := time.Now()
	roots, unwatchedDirs, symlinkGatedDirs, persistentDirAgents := collectWatchRoots(cfg)
	if engine != nil {
		options.LivePathHandoffs = true
	}
	if engine != nil && options.OnNativeEventsLost == nil {
		options.OnNativeEventsLost = engine.InvalidateEventDependentTrust
	}
	watcher, err := newFileWatcher(
		watcherBatchDelay,
		minInterval,
		onChange,
		cfg.WatchExcludePatterns,
		options,
	)
	if err != nil {
		for _, root := range roots {
			unwatchedDirs = appendUniqueStrings(unwatchedDirs, root.syncDirs()...)
		}
		if coverageErr := registerWatcherUnavailableObligations(
			options, roots, unwatchedDirs, symlinkGatedDirs, persistentDirAgents,
		); coverageErr != nil {
			err = errors.Join(err, coverageErr)
		}
		log.Printf(
			"warning: file watcher unavailable: %v"+
				"; will poll every %s",
			err, unwatchedPollInterval,
		)
		return fileWatcher{
			stop: func() {}, openDispatch: func() {}, pauseDispatch: func() {},
			queueRetry:    nil,
			flushPending:  func(context.Context) error { return nil },
			flushRetry:    func(context.Context) error { return nil },
			unwatchedDirs: []string{"all"},
		}
	}

	var totalWatched int
	var shallowWatched int
	registeredRoots := make([]filewatch.WatchRoot, 0, len(roots))
	for _, root := range roots {
		registeredRoots = append(registeredRoots, root.registeredRoot())
	}
	results := watcher.RegisterRoots(registeredRoots, recursiveWatchBudget)
	unwatchedDirs = accountRegisteredWatchRoots(unwatchedDirs, roots, results)
	for i, r := range roots {
		result := results[i]
		if !r.exists {
			continue
		}
		totalWatched += result.Watched
		if !r.recursive {
			if result.Err == nil {
				shallowWatched++
			} else {
				unwatchedDirs = appendUniqueStrings(unwatchedDirs, r.syncDirs()...)
			}
			continue
		}
		if result.Unwatched > 0 || result.BudgetExhausted ||
			result.ResourceExhausted || result.Err != nil {
			unwatchedDirs = appendUniqueStrings(unwatchedDirs, r.syncDirs()...)
			log.Printf(
				"Couldn't watch %d directories under %s, will poll every %s",
				result.Unwatched, r.path, unwatchedPollInterval,
			)
			if result.Err != nil {
				log.Printf("watching %s: %v", r.path, result.Err)
			}
		}
	}
	if options.OnPollingRequired != nil {
		obligations := watchPollingObligations(roots, results, unwatchedDirs, persistentDirAgents)
		obligations = append(obligations, symlinkPollingObligations(symlinkGatedDirs)...)
		for _, obligation := range obligations {
			if err := options.OnPollingRequired(obligation); err != nil {
				log.Printf("register polling obligation %q: %v", obligation.Key, err)
			}
		}
	}

	if shallowWatched > 0 {
		fmt.Printf(
			"Watching %d directories for changes (%d shallow) (%s)\n",
			totalWatched, shallowWatched, time.Since(t).Round(time.Millisecond),
		)
	} else {
		fmt.Printf(
			"Watching %d directories for changes (%s)\n",
			totalWatched, time.Since(t).Round(time.Millisecond),
		)
	}
	if len(unwatchedDirs) > 0 {
		fmt.Printf(
			"Polling %d roots every %s for changes\n",
			len(unwatchedDirs), unwatchedPollInterval,
		)
	}
	collecting := false
	flushPending := startWatcherCollection(func() error {
		err := startFileWatcherCollection(watcher)
		collecting = err == nil
		return err
	}, watcher.FlushPending)
	flushRetry := watcher.FlushPendingAndRetry
	queueRetry := watcher.QueueRetryBatch
	if !collecting {
		flushRetry = flushPending
		queueRetry = nil
	}
	return fileWatcher{
		stop:          watcher.Stop,
		openDispatch:  watcher.OpenDispatch,
		pauseDispatch: watcher.PauseDispatch,
		queueRetry:    queueRetry,
		flushPending:  flushPending,
		flushRetry:    flushRetry,
		unwatchedDirs: unwatchedDirs,
	}
}

func startWatcherCollection(start func() error, flush func(context.Context) error) func(context.Context) error {
	if err := start(); err != nil {
		log.Printf("warning: file watcher startup failed: %v", err)
		// Polling owns local ingestion after startup fails; there is no
		// watcher work for an attachment drain to hand off.
		return func(context.Context) error { return nil }
	}
	return flush
}

// watchPollingObligations builds the polling obligations for the watch plan.
// persistentDirAgents maps each clean persistent-polling dir to the providers
// that requested persistent polling for it (from collectWatchRoots); persistent
// obligations carry scopes only for those requesters. Other agents that merely
// share the configured dir are covered by their own watch results, and pulling
// them into another provider's persistent poll would reconcile them
// authoritatively — tombstoning sessions under a lifecycle-owned missing root.
func watchPollingObligations(
	roots []watchRoot,
	results []filewatch.RecursiveWatchResult,
	unwatchedDirs []string,
	persistentDirAgents map[string][]parser.AgentType,
) []filewatch.PollingObligation {
	type draft struct {
		probe  string
		scopes []pollingScope
	}
	byKey := make(map[string]*draft)
	represented := make(map[string]struct{})

	addScope := func(key, probe string, scopes ...pollingScope) {
		if key == "" {
			return
		}
		probe = filepath.Clean(probe)
		if _, ok := byKey[key]; !ok {
			byKey[key] = &draft{probe: probe}
		}
		for _, scope := range scopes {
			if scope.Root == "" {
				continue
			}
			scope.Root = filepath.Clean(scope.Root)
			if !slices.Contains(byKey[key].scopes, scope) {
				byKey[key].scopes = append(byKey[key].scopes, scope)
			}
			represented[scope.Root] = struct{}{}
		}
	}

	for i, root := range roots {
		var result filewatch.RecursiveWatchResult
		if i < len(results) {
			result = results[i]
		}
		if !result.MissingRootLifecycleOwned {
			// Pending dirs: keyed on the physical root path; derive agent from scopes.
			addScope(root.path, root.path, root.pollingScopesForDirs(root.pendingPollingDirs)...)
		}
		for _, dir := range root.persistentPollingDirs {
			cleanDir := filepath.Clean(dir)
			agents := persistentDirAgents[cleanDir]
			if len(agents) == 0 {
				addScope(pollingObligationKey("persistent", cleanDir), dir,
					pollingScope{Root: dir})
			} else {
				for _, agent := range agents {
					addScope(pollingObligationKey("persistent", cleanDir), dir,
						pollingScope{Agent: agent, Root: dir})
				}
			}
		}
		if i >= len(results) {
			// No watcher constructed: gate sync scopes on the physical root path,
			// one obligation per agent so releases are independent.
			for _, scope := range root.scopes {
				key := pollingObligationKey("nowatcher:"+string(scope.agent), root.path)
				addScope(key, root.path, pollingScope{Agent: scope.agent, Root: scope.syncDir})
			}
			continue
		}
		if result.Unwatched > 0 || result.BudgetExhausted ||
			result.ResourceExhausted || result.Err != nil {
			for _, scope := range root.scopes {
				key := pollingObligationKey("degraded:"+string(scope.agent), root.path)
				addScope(key, root.path, pollingScope{Agent: scope.agent, Root: scope.syncDir})
			}
		}
	}
	for _, dir := range unwatchedDirs {
		cleanDir := filepath.Clean(dir)
		if _, ok := represented[cleanDir]; !ok {
			agents := persistentDirAgents[cleanDir]
			if len(agents) == 0 {
				addScope(pollingObligationKey("persistent", cleanDir), cleanDir,
					pollingScope{Root: dir})
			} else {
				for _, agent := range agents {
					addScope(pollingObligationKey("persistent", cleanDir), cleanDir,
						pollingScope{Agent: agent, Root: dir})
				}
			}
		}
	}

	obligations := make([]filewatch.PollingObligation, 0, len(byKey))
	for key, d := range byKey {
		if len(d.scopes) == 0 {
			continue
		}
		ps := make([]filewatch.PollingScope, 0, len(d.scopes))
		for _, scope := range d.scopes {
			ps = append(ps, filewatch.PollingScope{Agent: string(scope.Agent), Root: scope.Root})
		}
		slices.SortFunc(ps, func(a, b filewatch.PollingScope) int {
			if a.Agent != b.Agent {
				return strings.Compare(a.Agent, b.Agent)
			}
			return strings.Compare(a.Root, b.Root)
		})
		obligations = append(obligations, filewatch.PollingObligation{
			Key: key, Scopes: ps, Probe: d.probe,
		})
	}
	slices.SortFunc(obligations, func(a, b filewatch.PollingObligation) int {
		return strings.Compare(a.Key, b.Key)
	})
	return obligations
}

// registerWatcherUnavailableObligations installs the polling obligations for
// a daemon whose file watcher could not be constructed: the coverage-degraded
// fallback poll over every sync dir plus the same probe gates the success
// path registers, from watchPollingObligations (root-keyed gates on every
// physical watch root and persistent dirs) and symlinkPollingObligations
// (symlink target gates). Without the gates, the fallback would poll a
// configured dir that still exists while the nested root or symlink target
// holding every session is gone, and authoritative reconciliation would
// tombstone every baselined session beneath it. watchPollingObligations gets
// nil results because no watcher registered any roots: no per-root
// registration outcome exists, no missing-root lifecycle can be natively
// owned, and every root therefore gates its sync scopes on its own path.
// The probe gates are registered before the ungated coverage fallback: the
// poll coordinator's ticker is already live, so a tick landing between two
// synchronous registrations polls whatever is installed at that instant, and
// a fallback installed first would reconcile a scope whose gate has not
// landed yet. Returns the coverage callback's error so the caller can join
// it with the construction failure.
func registerWatcherUnavailableObligations(
	options filewatch.WatcherOptions,
	roots []watchRoot,
	unwatchedDirs []string,
	symlinkGatedDirs map[string][]watchScope,
	persistentDirAgents map[string][]parser.AgentType,
) error {
	obligations := watchPollingObligations(roots, nil, unwatchedDirs, persistentDirAgents)
	obligations = append(obligations, symlinkPollingObligations(symlinkGatedDirs)...)
	if options.OnPollingRequired != nil {
		for _, obligation := range obligations {
			if err := options.OnPollingRequired(obligation); err != nil {
				log.Printf(
					"register polling obligation %q: %v", obligation.Key, err,
				)
			}
		}
	}
	if options.OnCoverageDegraded == nil {
		return nil
	}
	// Exclude dirs already covered by probe-gated obligations so the empty-agent
	// coverage-degraded fallback does not bypass per-agent probe gates. Only
	// apply this exclusion when OnPollingRequired is set: the probe-gated
	// obligations are only installed when OnPollingRequired is non-nil, so when
	// it is nil the exclusion would silently drop every dir (all obligations have
	// probes) and coverage-degraded would never fire — breaking archive-watch
	// call sites that set only OnCoverageDegraded.
	fallbackDirs := unwatchedDirs
	if options.OnPollingRequired != nil {
		probeGated := make(map[string]struct{})
		for _, ob := range obligations {
			if ob.Probe != "" {
				for _, scope := range ob.Scopes {
					probeGated[scope.Root] = struct{}{}
				}
			}
		}
		filtered := make([]string, 0, len(unwatchedDirs))
		for _, dir := range unwatchedDirs {
			if _, ok := probeGated[filepath.Clean(dir)]; !ok {
				filtered = append(filtered, dir)
			}
		}
		fallbackDirs = filtered
	}
	if len(fallbackDirs) == 0 {
		return nil
	}
	return options.OnCoverageDegraded(fallbackDirs)
}

// symlinkPollingObligations gates persistent polling of dirs whose recursive
// provider root is a symlink on the symlink target itself. The persistent
// obligation's probe is the configured dir, which can still exist while the
// symlink target holding every session is gone; polling the dir then would
// read the broken link as an empty discovery and tombstone every baselined
// session beneath it. The poll coordinator blocks a root when any obligation
// referencing it has a missing probe, so this composes with the dir's own
// persistent obligation.
func symlinkPollingObligations(
	symlinkGatedDirs map[string][]watchScope,
) []filewatch.PollingObligation {
	obligations := make([]filewatch.PollingObligation, 0, len(symlinkGatedDirs))
	for symRoot, gatedScopes := range symlinkGatedDirs {
		scopes := make([]filewatch.PollingScope, 0, len(gatedScopes))
		for _, scope := range gatedScopes {
			ps := filewatch.PollingScope{
				Agent: string(scope.agent),
				Root:  filepath.Clean(scope.syncDir),
			}
			if !slices.Contains(scopes, ps) {
				scopes = append(scopes, ps)
			}
		}
		slices.SortFunc(scopes, func(a, b filewatch.PollingScope) int {
			if a.Agent != b.Agent {
				return strings.Compare(a.Agent, b.Agent)
			}
			return strings.Compare(a.Root, b.Root)
		})
		obligations = append(obligations, filewatch.PollingObligation{
			Key:    "symlink:" + filepath.Clean(symRoot),
			Scopes: scopes,
			Probe:  filepath.Clean(symRoot),
		})
	}
	slices.SortFunc(obligations, func(a, b filewatch.PollingObligation) int {
		return strings.Compare(a.Key, b.Key)
	})
	return obligations
}

func accountRegisteredWatchRoots(
	unwatchedDirs []string,
	roots []watchRoot,
	results []filewatch.RecursiveWatchResult,
) []string {
	persistent := make(map[string]bool)
	for _, root := range roots {
		for _, dir := range root.persistentPollingDirs {
			persistent[dir] = true
		}
	}
	covered := make(map[string]bool)
	seen := make(map[string]bool)
	for i, root := range roots {
		if root.exists {
			continue
		}
		pollingDirs := root.pendingPollingDirs
		if len(pollingDirs) == 0 {
			// Preserve the helper's historical behavior for callers that construct
			// watch roots directly without collection metadata.
			pollingDirs = root.syncDirs()
		}
		owned := i < len(results) && results[i].MissingRootLifecycleOwned
		for _, dir := range pollingDirs {
			if !seen[dir] {
				seen[dir] = true
				covered[dir] = owned
			} else {
				covered[dir] = covered[dir] && owned
			}
		}
	}
	return slices.DeleteFunc(unwatchedDirs, func(dir string) bool {
		return covered[dir] && !persistent[dir]
	})
}

type watchSyncer = sync.WatchBatchSyncer

// gapReconciliationRetryBatch classifies a failed worker-to-watcher gap
// reconciliation the same way the watcher callback path does: scoped retry
// roots when the error carries them, otherwise an authoritative full sync.
// The daemon queues the batch on the watcher before opening dispatch so the
// affected roots re-reconcile with backoff.
func gapReconciliationRetryBatch(gapErr error) filewatch.WatchBatch {
	var paths, roots []string
	if pathsSource, ok := errors.AsType[interface {
		error
		ReconciliationRetryPaths() []string
	}](gapErr); ok {
		paths = deduplicateStrings(pathsSource.ReconciliationRetryPaths())
	}
	if rootsSource, ok := errors.AsType[interface {
		error
		ReconciliationRetryRoots() []string
	}](gapErr); ok {
		roots = deduplicateStrings(rootsSource.ReconciliationRetryRoots())
	}
	if overflowSource, ok := errors.AsType[interface {
		error
		ReconciliationRetryOverflow() bool
	}](gapErr); ok && overflowSource.ReconciliationRetryOverflow() {
		return filewatch.WatchBatch{FullSync: true}
	}
	if len(paths) > 0 || len(roots) > 0 {
		return filewatch.WatchBatch{Paths: paths, ReconcileRoots: roots}
	}
	return filewatch.WatchBatch{FullSync: true}
}

// syncWatchBatch applies one watcher batch to the engine. recoveryScope
// supplies the probed availability snapshot used by a full recovery
// (overflow or unscoped rename) and by directory-rename promotion, per
// probeWatchRecoveryScope. Probing at call time keeps unavailable scopes (an
// unmounted volume, a missing provider subtree) out of authoritative
// reconciliation, which would otherwise read them as empty discoveries and
// tombstone every baselined session beneath them.
func syncWatchBatch(
	ctx context.Context,
	engine watchSyncer,
	batch filewatch.WatchBatch,
	recoveryScope func() watchRecoveryScope,
) error {
	var recovery *sync.WatchRecoveryScope
	if batch.FullSync || len(batch.Renames) > 0 {
		probed := recoveryScope()
		deferred := make([]string, 0, len(probed.deferred))
		for root := range probed.deferred {
			deferred = append(deferred, root)
		}
		sort.Strings(deferred)
		recovery = &sync.WatchRecoveryScope{
			AvailableRoots: append([]string(nil), probed.available...),
			DeferredRoots:  deferred,
		}
	}
	return sync.ApplyWatchBatch(ctx, engine, batch, recovery)
}

func deduplicateStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

type watchScope struct {
	agent   parser.AgentType
	syncDir string
}

type watchRoot struct {
	path                  string
	recursive             bool
	maxDepth              int
	extraDirectories      []string
	exists                bool
	scopes                []watchScope
	pendingPollingDirs    []string
	persistentPollingDirs []string
}

func (r watchRoot) registeredRoot() filewatch.WatchRoot {
	scopes := make([]filewatch.WatchScope, 0, len(r.scopes))
	for _, scope := range r.scopes {
		scopes = append(scopes, filewatch.WatchScope{
			Agent:   string(scope.agent),
			SyncDir: scope.syncDir,
		})
	}
	return filewatch.WatchRoot{
		Path:             r.path,
		Recursive:        r.recursive,
		MaxDepth:         r.maxDepth,
		ExtraDirectories: append([]string(nil), r.extraDirectories...),
		Exists:           r.exists,
		Scopes:           scopes,
	}
}

func (r watchRoot) syncDirs() []string {
	dirs := make([]string, 0, len(r.scopes))
	for _, scope := range r.scopes {
		dirs = appendUniqueString(dirs, scope.syncDir)
	}
	return dirs
}

// pollingScopesForDirs resolves pollingScope values for the given configured
// dirs by matching against the root's scopes. Each dir emits one scope per
// matching agent; dirs not matched by any scope use an empty agent.
func (r watchRoot) pollingScopesForDirs(dirs []string) []pollingScope {
	agentsByDir := make(map[string][]parser.AgentType, len(r.scopes))
	for _, scope := range r.scopes {
		if scope.syncDir != "" {
			cleanDir := filepath.Clean(scope.syncDir)
			if !slices.Contains(agentsByDir[cleanDir], scope.agent) {
				agentsByDir[cleanDir] = append(agentsByDir[cleanDir], scope.agent)
			}
		}
	}
	var scopes []pollingScope
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		agents := agentsByDir[filepath.Clean(dir)]
		if len(agents) == 0 {
			ps := pollingScope{Root: dir}
			if !slices.Contains(scopes, ps) {
				scopes = append(scopes, ps)
			}
		} else {
			for _, agent := range agents {
				ps := pollingScope{Agent: agent, Root: dir}
				if !slices.Contains(scopes, ps) {
					scopes = append(scopes, ps)
				}
			}
		}
	}
	return scopes
}

// collectWatchRoots resolves the configured watch plan. symlinkGatedDirs maps
// each recursive provider root skipped because it is a symlink to the
// configured dirs whose reconciliation scope its target availability gates;
// those roots never join the watcher plan or the returned roots.
// persistentDirAgents maps each clean persistent-polling dir to the providers
// that requested persistent polling for it, so obligation scopes can stay
// limited to the owning providers rather than every agent sharing the dir.
func collectWatchRoots(cfg config.Config) (
	roots []watchRoot,
	unwatchedDirs []string,
	symlinkGatedDirs map[string][]watchScope,
	persistentDirAgents map[string][]parser.AgentType,
) {
	rootIndexes := make(map[string]int)
	persistentPollingDirs := make(map[string]struct{})
	symlinkGatedDirs = make(map[string][]watchScope)
	persistentDirAgents = make(map[string][]parser.AgentType)
	addPersistent := func(agent parser.AgentType, dir string) {
		persistentPollingDirs[dir] = struct{}{}
		unwatchedDirs = appendUniqueString(unwatchedDirs, dir)
		cleanDir := filepath.Clean(dir)
		if !slices.Contains(persistentDirAgents[cleanDir], agent) {
			persistentDirAgents[cleanDir] = append(persistentDirAgents[cleanDir], agent)
		}
	}
	addRoot := func(
		agent parser.AgentType, dir, path string,
		recursive bool, maxDepth int, extra []string, exists bool,
	) {
		path = filepath.Clean(path)
		scope := watchScope{agent: agent, syncDir: dir}
		if idx, ok := rootIndexes[path]; ok {
			roots[idx].maxDepth = filewatch.MergeWatchDepth(
				roots[idx].recursive, roots[idx].maxDepth, recursive, maxDepth,
			)
			roots[idx].extraDirectories = filewatch.MergeExtraDirectories(
				roots[idx].extraDirectories, extra,
			)
			roots[idx].recursive = roots[idx].recursive || recursive
			roots[idx].exists = roots[idx].exists || exists
			if !slices.Contains(roots[idx].scopes, scope) {
				roots[idx].scopes = append(roots[idx].scopes, scope)
			}
			return
		}
		rootIndexes[path] = len(roots)
		roots = append(roots, watchRoot{
			path:             path,
			recursive:        recursive,
			maxDepth:         filewatch.MergeWatchDepth(recursive, maxDepth, false, 0),
			extraDirectories: filewatch.MergeExtraDirectories(nil, extra),
			exists:           exists,
			scopes:           []watchScope{scope},
		})
	}
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		def := factory.Definition()
		for _, d := range cfg.ResolveDirs(def.Type) {
			addAgentRoot := func(
				dir, root string, recursive bool, maxDepth int, extra []string, exists bool,
			) {
				addRoot(def.Type, dir, root, recursive, maxDepth, extra, exists)
			}
			if providerWatched, polling := collectProviderWatchRoots(factory, d, addAgentRoot); providerWatched {
				if polling.persistent {
					addPersistent(def.Type, d)
				}
				for _, symRoot := range polling.symlinkRoots {
					scope := watchScope{agent: def.Type, syncDir: d}
					if !slices.Contains(symlinkGatedDirs[symRoot], scope) {
						symlinkGatedDirs[symRoot] = append(symlinkGatedDirs[symRoot], scope)
					}
				}
				for _, missing := range polling.missingRoots {
					idx, ok := rootIndexes[filepath.Clean(missing)]
					if !ok || idx < 0 || idx >= len(roots) {
						continue
					}
					roots[idx].pendingPollingDirs = appendUniqueString(
						roots[idx].pendingPollingDirs, d,
					)
					unwatchedDirs = appendUniqueString(unwatchedDirs, d)
				}
				continue
			}
			if !def.FileBased {
				addPersistent(def.Type, d)
				continue
			}
			fallbackUnwatched := collectLegacyWatchRoots(
				def, d, func(dir, root string, recursive, exists bool) {
					addAgentRoot(dir, root, recursive, 0, nil, exists)
				},
			)
			for _, pollingDir := range fallbackUnwatched {
				addPersistent(def.Type, pollingDir)
			}
		}
	}
	for dir := range persistentPollingDirs {
		for i := range roots {
			if slices.Contains(roots[i].syncDirs(), dir) {
				roots[i].persistentPollingDirs = appendUniqueString(
					roots[i].persistentPollingDirs, dir,
				)
				break
			}
		}
	}
	return roots, unwatchedDirs, symlinkGatedDirs, persistentDirAgents
}

type providerPollingReasons struct {
	missingRoots []string
	// symlinkRoots are recursive provider roots skipped from watching because
	// the root itself is a symlink. They are served by persistent polling, and
	// their target availability gates the configured dir's reconciliation
	// scope: a broken symlink streams an empty discovery without error.
	symlinkRoots []string
	persistent   bool
}

func collectProviderWatchRoots(
	factory parser.ProviderFactory,
	dir string,
	addRoot func(dir, root string, recursive bool, maxDepth int, extra []string, exists bool),
) (bool, providerPollingReasons) {
	def := factory.Definition()
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots: []string{dir},
	})
	roots, err := parser.ResolveWatchRoots(context.Background(), provider)
	if err != nil || len(roots) == 0 {
		if err != nil && !errors.Is(err, parser.ErrUnsupportedProviderFeature) {
			log.Printf("%s provider watch plan: %v", def.Type, err)
		}
		return false, providerPollingReasons{}
	}
	planned := false
	var missingRoots []string
	var polling providerPollingReasons
	for _, providerRoot := range roots {
		root := filepath.Clean(providerRoot.Path)
		if root == "" || root == "." {
			continue
		}
		planned = true
		if providerRoot.Recursive && isSymlinkPath(root) {
			polling.persistent = true
			polling.symlinkRoots = append(polling.symlinkRoots, root)
			continue
		}
		_, err := os.Stat(root)
		exists := err == nil
		addRoot(
			dir, root, providerRoot.Recursive, providerRoot.MaxDepth,
			providerRoot.ExtraDirectories, exists,
		)
		if exists {
			continue
		}
		missingRoots = append(missingRoots, root)
	}
	if !planned {
		return false, providerPollingReasons{}
	}
	// Portable backends need polling for missing targets. Lifecycle-aware
	// backends can claim each target after acquiring bounded ancestor coverage;
	// their activation gate reconciles the target before opening native dispatch.
	polling.missingRoots = append(polling.missingRoots, missingRoots...)
	return true, polling
}

func isSymlinkPath(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info == nil {
		return false
	}
	return info.Mode()&os.ModeSymlink != 0
}

func appendUniqueString(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

func appendUniqueStrings(values []string, additions ...string) []string {
	for _, value := range additions {
		values = appendUniqueString(values, value)
	}
	return values
}

// pathCoveredByAnyWatchRootCreation reports whether path is covered by an
// existing watch root strongly enough to observe creation of the missing root.
// Recursive roots cover the whole subtree. Shallow roots only cover direct
// children because fsnotify can report that immediate directory creation, after
// which the next watcher setup can add the provider's deeper watch root.
func pathCoveredByAnyWatchRootCreation(path string, roots []watchRoot) bool {
	for _, root := range roots {
		if !root.exists {
			continue
		}
		if !root.recursive {
			if filepath.Dir(path) == root.path {
				return true
			}
			continue
		}
		if path == root.path ||
			strings.HasPrefix(path, root.path+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func collectLegacyWatchRoots(
	def parser.AgentDef,
	dir string,
	addRoot func(dir, root string, recursive, exists bool),
) []string {
	var unwatchedDirs []string
	if def.ShallowWatchRootsFunc != nil {
		for _, watchDir := range def.ShallowWatchRootsFunc(dir) {
			if _, err := os.Stat(watchDir); err == nil {
				addRoot(dir, watchDir, false, true)
			}
		}
	}
	if def.WatchRootsFunc != nil {
		watchDirs := def.WatchRootsFunc(dir)
		if len(watchDirs) == 0 {
			return append(unwatchedDirs, dir)
		}
		for _, watchDir := range watchDirs {
			if _, err := os.Stat(watchDir); err == nil {
				addRoot(dir, watchDir, !def.ShallowWatch, true)
				continue
			}
			unwatchedDirs = append(unwatchedDirs, dir)
		}
		return unwatchedDirs
	}
	if len(def.WatchSubdirs) == 0 {
		if _, err := os.Stat(dir); err == nil {
			addRoot(dir, dir, !def.ShallowWatch, true)
		}
		return unwatchedDirs
	}
	for _, sub := range def.WatchSubdirs {
		watchDir := filepath.Join(dir, sub)
		if _, err := os.Stat(watchDir); err == nil {
			addRoot(dir, watchDir, !def.ShallowWatch, true)
		}
	}
	return unwatchedDirs
}

func startPeriodicSync(
	ctx context.Context,
	cfg config.Config,
	ingestion *daemonIngestion,
	engine *sync.Engine,
	database *db.DB,
	lock *writeOwnerLock,
	idleTracker *server.IdleTracker,
	validRemotes bool,
	emitter sync.Emitter,
	attachedSources *archivesource.Manager,
) {
	if validRemotes {
		for _, rh := range cfg.RemoteHosts {
			if rh.Interval > 0 {
				go startRemoteHostSync(
					ctx, cfg, database, engine, rh, emitter, idleTracker,
				)
			}
		}
	}

	// Roots follow provider settings changes, and the scheduled reconcile
	// targets are re-probed each pass because disk availability changes.
	runScheduled := func(ctx context.Context) {
		log.Println("Running scheduled reconciliation...")
		current := ingestion.Config()
		engine.RefreshSourceIdentities(ctx)
		runScheduledSyncPass(ctx, engine, scheduledReconcileTargets(current))
		runRemoteSourceSyncPass(ctx, engine, remoteSourceSyncRoots(current))
		if _, err := attachedSources.DrainScheduled(ctx); err != nil && ctx.Err() == nil {
			log.Printf("archive sources: %v", err)
		}
		recomputePendingSessions(ctx, engine, database)
		engine.ReconcileCommitTrailers(ctx)
		recomputeStaleFriction(ctx, engine)
	}
	ingestion.setScheduled(runScheduled)

	ticker := time.NewTicker(periodicSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !ingestion.AdmitScheduled() {
			continue
		}
		idleTracker.Do(func() { runScheduled(ctx) })
	}
}

// startArchiveAudit drives the daily archive audit with retry-and-backoff
// scheduling, retrying a pending rebuild sooner than a routine audit.
func startArchiveAudit(
	ctx context.Context,
	cfg config.Config,
	engine *sync.Engine,
	database *db.DB,
	lock *writeOwnerLock,
	idleTracker *server.IdleTracker,
	emitter sync.Emitter,
	startupReady chan struct{},
	ingestion *daemonIngestion,
	onBattery func() bool,
) {
	first := archiveAuditInterval
	if database.NeedsResync() {
		first = archiveAuditRetryInitial
	}
	if startupReady != nil {
		first = 0
	}
	firstWait := true
	runArchiveAuditLoop(
		ctx,
		first,
		func(ctx context.Context, delay time.Duration) bool {
			step := delay
			if firstWait && delay == archiveAuditInterval && !cfg.NoSync {
				step = archiveAuditRetryInitial
			}
			firstWait = false
			timer := time.NewTimer(step)
			defer timer.Stop()
			for {
				select {
				case <-ctx.Done():
					return false
				case <-timer.C:
					if step == archiveAuditRetryInitial && delay == archiveAuditInterval {
						step = 0
						pending, err := database.ScopedUpgradePending(ctx)
						if err == nil && engine.StartupReconciled() && !pending {
							timer.Reset(archiveAuditInterval - archiveAuditRetryInitial)
							continue
						}
					}
					if ingestion != nil && !ingestion.Active() {
						timer.Reset(batteryRecheckInterval)
						continue
					}
					if startupReady != nil || database.NeedsResync() || onBattery == nil || !onBattery() {
						return true
					}
					timer.Reset(batteryRecheckInterval)
				}
			}
		},
		func(ctx context.Context) bool {
			return runArchiveAuditAttempt(ctx, idleTracker, func(ctx context.Context) error {
				firstReady := startupReady
				startupReady = nil
				if firstReady != nil {
					log.Print("startup archive rebuild started")
				}
				err := runArchiveAudit(ctx, cfg, engine, database, lock, emitter, firstReady)
				if firstReady != nil {
					if err != nil {
						log.Printf("startup archive rebuild failed: %v", err)
					} else {
						log.Print("startup archive rebuild finished")
					}
				}
				return err
			})
		},
	)
}

// runArchiveAuditAttempt runs one audit attempt as idle-tracked work and reports
// success. It logs the worker's actual error on failure so the terminal Error
// string is visible in debug.log, but stays quiet once the context is cancelled
// so shutdown does not emit a spurious failure line.
func runArchiveAuditAttempt(
	ctx context.Context,
	idleTracker *server.IdleTracker,
	audit func(context.Context) error,
) bool {
	ok := false
	idleTracker.Do(func() {
		if err := audit(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("archive audit attempt failed: %v", err)
			}
			return
		}
		ok = true
	})
	return ok
}

// runArchiveAuditLoop waits, runs one audit attempt, then reschedules from the
// outcome: success returns to the daily interval; failure retries after a delay
// that doubles each time and caps at archiveAuditInterval. wait blocks for the
// delay and reports false when the context is done; audit reports whether the
// attempt succeeded.
func runArchiveAuditLoop(
	ctx context.Context,
	first time.Duration,
	wait func(context.Context, time.Duration) bool,
	audit func(context.Context) bool,
) {
	delay := first
	retry := archiveAuditRetryInitial
	if first > 0 && first < archiveAuditInterval {
		retry = min(first*2, archiveAuditInterval)
	}
	for {
		if !wait(ctx, delay) {
			return
		}
		if audit(ctx) {
			delay = archiveAuditInterval
			retry = archiveAuditRetryInitial
			continue
		}
		delay = retry
		if ctx.Err() == nil {
			log.Printf("archive audit failed; next attempt in %s", retry)
		}
		retry = min(retry*2, archiveAuditInterval)
	}
}

// runArchiveAudit retries a required rebuild in a resync worker, which
// publishes committed changes. Like the audit itself, the rebuild never falls
// back to an archive-scale pass in the daemon. Current archives use the audit
// worker; committed changes emit "sessions" even when the worker also fails,
// since retries won't repeat those writes. Errors retain the retry obligation.
func runArchiveAudit(
	ctx context.Context,
	cfg config.Config,
	engine *sync.Engine,
	database *db.DB,
	lock *writeOwnerLock,
	emitter sync.Emitter,
	startupReady chan struct{},
) error {
	if database.NeedsResync() {
		_, err, _ := runWorkerResyncBuild(ctx, ctx, cfg, engine, database, nil, false, startupReady)
		if err != nil {
			return err
		}
		if database.NeedsResync() {
			return errors.New("required archive rebuild did not complete")
		}
		return nil
	}
	if startupReady != nil {
		close(startupReady)
	}
	if cfg.NoSync {
		return nil
	}
	pending, err := database.ScopedUpgradePending(ctx)
	if err != nil {
		return err
	}
	var pendingErr error
	var auditResult workerResult
	var auditErr error
	audit := func(locked bool) error {
		if locked {
			auditResult, auditErr = workerWritePassLocked(ctx, ctx, cfg, engine, database, lock, "audit", func(line workerLine) {
				if line.Progress != nil {
					engine.UpdateProgress(*line.Progress)
				}
			})
		} else {
			auditResult, auditErr = runWorkerWritePass(ctx, ctx, cfg, engine, database, lock, "audit", nil)
		}
		stats := statsFromWorkerResult(auditResult)
		if queueWorkerRetries(ctx, engine, database, auditResult, &stats, auditErr, false) {
			auditErr = nil
			return nil
		}
		if auditErr == nil {
			auditErr = errors.New("archive audit did not complete")
		}
		return auditErr
	}
	audited := false
	if !engine.StartupReconciled() || pending {
		_, _, syncErr := runWorkerSyncPassExclusive(ctx, ctx, cfg, engine, database, lock, !engine.StartupReconciled() && !pending, nil, engine.RunExclusive, func() error {
			audited = true
			return audit(true)
		})
		pending, err = database.ScopedUpgradePending(ctx)
		if err != nil {
			return err
		}
		if !engine.StartupReconciled() || pending {
			pendingErr = syncErr
			if pendingErr == nil {
				pendingErr = errors.New("startup or upgrade reconciliation remains pending")
			}
		}
	}
	if !audited {
		_ = audit(false)
	}
	if workerResultHasSessionChanges(auditResult) && emitter != nil {
		emitter.Emit("sessions")
	}
	return errors.Join(pendingErr, auditErr)
}

// workerResultHasSessionChanges reports whether a worker pass changed rows
// clients must refetch. Cwd-only changes and parent-link repairs ride the
// serialized SyncStats payload rather than the summary counters, so the audit
// emit must consult it or a metadata-only pass would leave the UI stale.
func workerResultHasSessionChanges(result workerResult) bool {
	if result.Synced > 0 || result.Tombstoned > 0 || result.PlaceholdersDeleted > 0 {
		return true
	}
	return result.Stats != nil && (result.Stats.CwdUpdated > 0 || result.Stats.TitlesUpdated > 0 || result.Stats.LinksUpdated > 0)
}

// scheduledSyncEngine is the reconciliation surface the scheduled pass needs.
// Native-watched providers already get event-driven sync plus degraded-coverage
// polling, so the scheduled pass only reconciles the opted-in providers.
type scheduledSyncEngine interface {
	ReconcileProviderRoots(ctx context.Context, agent parser.AgentType, roots []string) error
}

// scheduledReconcileTarget pairs an opted-in provider with the configured roots
// the scheduled pass must reconcile for it.
type scheduledReconcileTarget struct {
	Agent parser.AgentType
	Roots []string
}

// scheduledReconcileTargets selects the configured roots for providers that
// declare PeriodicReconcile. Every other provider is covered by the watcher and
// the degraded-coverage poller, so the scheduled pass leaves them untouched.
// A candidate scope overlapping a missing same-agent scope in either direction
// is deferred with it: the engine expands a requested root to every configured
// same-agent dir that is its ancestor or descendant, so reconciling the
// present scope would read the missing one as an authoritative empty discovery
// and tombstone every session beneath it.
func scheduledReconcileTargets(cfg config.Config) []scheduledReconcileTarget {
	roots, _, _, _ := collectWatchRoots(cfg)
	deferred := make(map[parser.AgentType]map[string]struct{})
	for _, root := range roots {
		if root.exists {
			continue
		}
		for _, scope := range root.scopes {
			if deferred[scope.agent] == nil {
				deferred[scope.agent] = make(map[string]struct{})
			}
			deferred[scope.agent][scope.syncDir] = struct{}{}
		}
	}
	byAgent := make(map[parser.AgentType][]string)
	for _, root := range roots {
		if !root.exists {
			continue
		}
		for _, scope := range root.scopes {
			if overlapsDeferredScope(scope.syncDir, deferred[scope.agent]) {
				continue
			}
			byAgent[scope.agent] = appendUniqueString(byAgent[scope.agent], scope.syncDir)
		}
	}
	var targets []scheduledReconcileTarget
	for _, def := range parser.Registry {
		if !def.PeriodicReconcile {
			continue
		}
		dirs := byAgent[def.Type]
		if len(dirs) == 0 {
			continue
		}
		targets = append(targets, scheduledReconcileTarget{Agent: def.Type, Roots: dirs})
	}
	return targets
}

// runScheduledSyncPass reconciles each opted-in provider within its own scope.
// A failure for one provider is logged and does not block the others.
func runScheduledSyncPass(
	ctx context.Context, engine scheduledSyncEngine, targets []scheduledReconcileTarget,
) {
	started := time.Now()
	log.Printf("scheduled reconciliation started: targets=%d", len(targets))
	var firstErr error
	failed := 0
	for _, target := range targets {
		if err := engine.ReconcileProviderRoots(ctx, target.Agent, target.Roots); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			failed++
			log.Printf(
				"scheduled reconciliation for %s failed: error_type=%T",
				target.Agent, err,
			)
		}
	}
	log.Printf(
		"scheduled reconciliation finished: targets=%d failed=%d duration=%s outcome=%s",
		len(targets), failed, time.Since(started).Round(time.Millisecond),
		syncLifecycleOutcome(ctx, firstErr),
	)
}

func startRemoteHostSync(
	ctx context.Context,
	cfg config.Config,
	database *db.DB,
	engine *sync.Engine,
	rh config.RemoteHost,
	emitter sync.Emitter,
	idleTracker *server.IdleTracker,
) {
	syncFn := remoteHostSyncFunc(
		ctx, cfg, database, engine, rh,
		func(
			ctx context.Context,
			cfg config.Config,
			database *db.DB,
			rh config.RemoteHost,
			full bool,
		) (remotesync.SyncStats, error) {
			return runRemoteSyncTransportWithCleanup(
				ctx, cfg, database, rh, full, false, nil,
			)
		},
	)
	runRemoteHostSyncLoop(ctx, rh.Host, rh.Interval, syncFn, emitter, idleTracker, nil)
}

type remoteSyncExclusiveRunner interface {
	HoldExclusiveCtx(context.Context) (func(), error)
}

type remoteSyncRunner func(
	context.Context,
	config.Config,
	*db.DB,
	config.RemoteHost,
	bool,
) (remotesync.SyncStats, error)

const scheduledRemoteSyncTimeout = time.Hour

// remoteHostSyncFunc owns the HTTP cleanup registry, bounds each scheduled
// pull to scheduledRemoteSyncTimeout after registry admission, and supplies
// the archive write turn to the transport without acquiring the registry
// recursively.
func remoteHostSyncFunc(
	ctx context.Context,
	cfg config.Config,
	database *db.DB,
	runner remoteSyncExclusiveRunner,
	rh config.RemoteHost,
	runRemote remoteSyncRunner,
) func() (bool, error) {
	return func() (bool, error) {
		if runner == nil {
			return false, errors.New("scheduled remote sync missing exclusive runner")
		}
		stats, err := httpRemoteCleanupRegistry.RunCtx(ctx, func() (remotesync.SyncStats, error) {
			attemptCtx, cancel := context.WithTimeout(ctx, scheduledRemoteSyncTimeout)
			defer cancel()
			return runRemote(sync.WithWriteTurn(attemptCtx, runner.HoldExclusiveCtx), cfg, database, rh, false)
		})
		return stats.ChangedArchive(), err
	}
}

// runRemoteHostSyncLoop drives the per-host sync ticker. syncFn reports
// whether the archive changed so we only emit when data changed.
// When done is non-nil, closing it stops the loop.
func runRemoteHostSyncLoop(
	ctx context.Context,
	host string,
	interval time.Duration,
	syncFn func() (bool, error),
	emitter sync.Emitter,
	idleTracker *server.IdleTracker,
	done <-chan struct{},
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
		}
		log.Printf("Running scheduled remote sync for %s...", host)
		finishWork, ok := idleTracker.BeginWork()
		if !ok {
			log.Printf("scheduled remote sync %s skipped: daemon is shutting down", host)
			continue
		}
		var changed bool
		var err error
		func() {
			defer finishWork()
			changed, err = syncFn()
		}()
		if err != nil {
			log.Printf("scheduled remote sync %s: %v", host, err)
			continue
		}
		if changed && emitter != nil {
			emitter.Emit("sessions")
		}
	}
}

func recomputePendingSessions(
	ctx context.Context, engine *sync.Engine, database *db.DB,
) {
	cutoff := time.Now().Add(-signals.RecencyWindow).
		UTC().Format(time.RFC3339)
	ids, err := database.PendingSignalSessions(
		ctx, cutoff,
	)
	if err != nil {
		log.Printf("deferred recompute query: %v", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	log.Printf(
		"recomputing signals for %d deferred sessions",
		len(ids),
	)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		// Errors are already logged by RecomputeSignals; the
		// deferred-recompute loop is best-effort, the next
		// pass will retry any that failed.
		_ = engine.RecomputeSignals(ctx, id)
	}
}

// recomputeStaleFriction retries the guarded friction backfill on the
// scheduled reconcile tick. A current archive or disabled setting is a cheap
// no-op.
func recomputeStaleFriction(ctx context.Context, engine *sync.Engine) {
	if _, err := engine.BackfillFriction(ctx); err != nil && ctx.Err() == nil {
		log.Printf("friction backfill: %v", err)
	}
}

// frictionReviewer reviews stale sessions in the background after each sync,
// so enabling the Friction Log never delays a sync. Notify never blocks.
type frictionReviewer struct {
	kick   chan struct{}
	cancel context.CancelFunc
	done   chan struct{}
}

func newFrictionReviewer() *frictionReviewer {
	return &frictionReviewer{kick: make(chan struct{}, 1), done: make(chan struct{})}
}

// Notify requests a review pass. Requests made during a pass coalesce into
// one more pass.
func (r *frictionReviewer) Notify() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// start runs reviews for engine. Each drain holds an idle work lease, so a
// detached daemon does not shut down partway through a review backlog.
func (r *frictionReviewer) start(
	ctx context.Context, engine func() *sync.Engine, idle *server.IdleTracker,
) {
	ctx, r.cancel = context.WithCancel(ctx)
	go func() {
		defer close(r.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.kick:
			}
			idle.Do(func() {
				if e := engine(); e != nil {
					drainFrictionReviews(ctx, e)
				}
			})
		}
	}()
}

// drainFrictionReviews repeats time-bounded passes while they make progress,
// so a newly enabled archive catches up without waiting for reconcile ticks.
// Each pass takes the sync lock once per session.
func drainFrictionReviews(ctx context.Context, engine *sync.Engine) {
	for ctx.Err() == nil {
		processed, err := engine.BackfillFriction(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("friction review: %v", err)
		}
		if processed == 0 {
			return
		}
	}
}

// stop cancels any running pass and waits for it, so the engine can close.
func (r *frictionReviewer) stop() {
	r.cancel()
	<-r.done
}
