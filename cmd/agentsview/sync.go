// ABOUTME: CLI subcommand that syncs session data into the database
// ABOUTME: through the shared daemon or an explicit offline run.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesource"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
)

// SyncConfig holds parsed CLI options for the sync command.
type SyncConfig struct {
	Full bool
	// Rescan runs a full discovery pass through a running daemon instead of
	// syncing only the changes its file watchers collected.
	Rescan bool
	Host   string
	Target string
	// CPUProfile, MemProfile, and Trace are hidden flags that capture a
	// pprof CPU profile, allocation snapshot, and runtime trace for the
	// sync pass. Empty strings disable each independently.
	CPUProfile string
	MemProfile string
	Trace      string
}

func runSync(ctx context.Context, cfg SyncConfig) {
	if doSync(ctx, cfg) {
		os.Exit(1)
	}
}

// doSync reports whether a remote host or S3 listing failed. It owns the deferred cleanup (profile stop,
// db close) so runSync can translate the result into a non-zero
// exit code without skipping that cleanup.
func doSync(ctx context.Context, cfg SyncConfig) bool {
	if err := validateArtifactSyncConfig(cfg); err != nil {
		cli.Fatal("%v", err)
	}
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		cli.Fatal("loading config: %v", err)
	}
	if appCfg.HostedRawMode() {
		cli.Fatal("%v", config.ErrHostedRawMode)
	}
	archiveOnly, err := daemonctl.ArchiveModeAfterRecovery(ctx, appCfg)
	if err != nil {
		cli.Fatal("reading archive mode: %v", err)
	}
	if archiveOnly {
		cli.Fatal("%v", db.ErrArchiveOnly)
	}

	remoteHosts := appCfg.RemoteHosts
	includeLocal := cfg.Host == ""
	if !includeLocal {
		remoteHosts = nil
		for _, host := range appCfg.RemoteHosts {
			if host.Host == cfg.Host {
				remoteHosts = []config.RemoteHost{host}
				break
			}
		}
		if len(remoteHosts) == 0 {
			cli.Fatal("unknown remote host %q; add an entry in [[remote_hosts]]", cfg.Host)
		}
	}
	if err := (config.Config{RemoteHosts: remoteHosts}).ValidateRemoteHosts(); err != nil {
		cli.Fatal("invalid remote host: %v", err)
	}

	if err := os.MkdirAll(appCfg.DataDir, 0o755); err != nil {
		cli.Fatal("creating data dir: %v", err)
	}

	setupLogFile(appCfg.DataDir)

	stopProfile := startSyncProfile(cfg)
	defer stopProfile()

	cli.ApplyClassifierConfig(appCfg)

	if includeLocal || len(remoteHosts) > 0 {
		operation := "sync"
		if cfg.Full {
			operation = "full sync"
		}
		fmt.Printf("Preparing %s...\n", operation)
		// The follow-up daemon request performs local work only when
		// includeLocal is true. A remote-only request still needs a newly
		// launched daemon to populate its existing local archive at startup.
		appCfg.SkipInitialSync = includeLocal
		tr, err := daemonctl.EnsureTransport(
			ctx, &appCfg, daemonctl.IntentArchiveWrite, 0,
		)
		if err != nil {
			cli.Fatal("detecting daemon: %v", err)
		}
		if tr.Mode == daemonctl.TransportHTTP {
			useDaemon := useDaemonForSync(tr)
			if useDaemon {
				fmt.Printf("Server: %s\n", tr.URL)
				fmt.Println("  Remains running after sync; stop with `agentsview daemon stop`.")
			}
			if useDaemon && len(remoteHosts) > 0 {
				fmt.Println("Running sync with remotes via daemon...")
				progress := newRemoteProgressPrinter(os.Stdout, time.Now)
				failures, err := runDaemonRemoteSync(
					ctx, tr, appCfg.AuthToken,
					remoteHosts, cfg.Full, includeLocal, !cfg.Rescan,
					progress.Print,
				)
				progress.Finish()
				reportRemoteFailures(failures)
				if _, listing := sync.AsListingError(err); listing {
					fmt.Fprintln(os.Stderr, err)
				} else if err != nil {
					cli.Fatal("daemon remote sync: %v", err)
				}
				if cfg.Target != "" {
					result, err := runDaemonArtifactExchange(
						ctx,
						tr,
						appCfg.AuthToken,
						cfg.Target,
						cfg.Full,
					)
					if err != nil {
						cli.Fatal("%v", err)
					}
					printArtifactSyncSummary(os.Stdout, result)
				}
				return err != nil || len(failures) > 0
			}
			if useDaemon {
				start := time.Now()
				var onProgress sync.ProgressFunc
				var progress *resyncProgressPrinter
				if cfg.Full {
					fmt.Println("Running full resync via daemon...")
					progress = newResyncProgressPrinter(os.Stdout, time.Now)
					onProgress = progress.Print
				} else {
					fmt.Println("Running sync via daemon...")
					onProgress = newSyncProgressPrinter(os.Stdout)
				}
				stats, err := runDaemonSync(
					ctx, tr, appCfg.AuthToken, cfg.Full, !cfg.Rescan,
					onProgress,
				)
				if progress != nil {
					if err != nil && !errors.Is(err, errDaemonResyncRequired) {
						progress.Fail()
					} else {
						progress.Finish()
					}
				}
				if errors.Is(err, errDaemonResyncRequired) {
					// The archive's data version changed and the
					// worker-backed daemon refuses to swap it under itself
					// via /sync; the dedicated resync route rebuilds and
					// swaps safely, preserving the previously automatic
					// upgrade behavior.
					fmt.Println(
						"Archive data version changed; running full resync via daemon...",
					)
					progress = newResyncProgressPrinter(os.Stdout, time.Now)
					stats, err = runDaemonSync(
						ctx, tr, appCfg.AuthToken, true, false,
						progress.Print,
					)
					if err != nil {
						progress.Fail()
					} else {
						progress.Finish()
					}
				}
				if _, listing := sync.AsListingError(err); listing {
					fmt.Fprintln(os.Stderr, err)
				} else if err != nil {
					cli.Fatal("daemon sync: %v", err)
				} else {
					printSyncSummary(stats, start)
				}
				if cfg.Target != "" {
					result, err := runDaemonArtifactExchange(
						ctx,
						tr,
						appCfg.AuthToken,
						cfg.Target,
						cfg.Full,
					)
					if err != nil {
						cli.Fatal("%v", errors.Join(stats.RebuildError(), err))
					}
					printArtifactSyncSummary(os.Stdout, result)
				}
				if err := stats.RebuildError(); err != nil {
					cli.Fatal("%v", err)
				}
				return err != nil
			}
			// Read-only mirror daemons do not own the local SQLite
			// archive. Remote sync can still proceed through the direct
			// path below, which will take the write-owner lock before
			// writing imported remote sessions.
		}
		if tr.DirectReadOnly {
			cli.Fatal(
				"local daemon owns the SQLite archive but is not " +
					"responding; refusing to sync directly",
			)
		}
	}

	database, writeLock, err := daemonctl.OpenWriteDB(ctx, appCfg)
	if err != nil {
		cli.Fatal("opening database: %v", err)
	}
	defer daemonctl.CloseWriteDB(database, writeLock)

	if cfg.Host != "" {
		if err := runRemoteSyncOnce(ctx, appCfg, database, remoteHosts[0], cfg.Full); err != nil {
			reportRemoteFailures([]remoteHostFailure{{Host: remoteHosts[0], Err: err}})
			return true
		}
		return false
	}

	if len(appCfg.RemoteHosts) == 0 {
		if cfg.Target == "" {
			if _, err := runLocalSync(ctx, appCfg, database, cfg.Full); err != nil {
				cli.Fatal("local sync: %v", err)
			}
			return false
		}
		_, err := runLocalAndArtifactFolderSync(ctx, appCfg, database, cfg)
		_, skipped := sync.AsListingError(err)
		if skipped {
			cli.Fatal("local sync: %v", err)
		} else if err != nil {
			cli.Fatal("%v", err)
		}
		return false
	}
	progress := newRemoteProgressPrinter(os.Stdout, time.Now)
	_, failures, blocked := runConfiguredLocalAndRemotesCLI(
		ctx, appCfg, database, appCfg.RemoteHosts,
		cfg.Full, progress.Print,
	)
	progress.Finish()
	reportRemoteFailures(failures)
	listing, skipped := sync.AsListingError(blocked)
	if blocked != nil && !skipped {
		if _, ok := errors.AsType[*remotesync.PendingCleanupError](blocked); ok {
			log.Printf("remote HTTP sync blocked by pending cleanup: %v", blocked)
			fmt.Fprintf(os.Stderr,
				"sync: remote HTTP cleanup remains pending: %s\n",
				remotesync.FailureSummary(blocked),
			)
			return true
		}
		cli.Fatal("local sync: %v", blocked)
	}
	if cfg.Target != "" {
		result, err := runArtifactFolderSync(
			ctx, appCfg, database, cfg,
		)
		if err != nil {
			cli.Fatal("%v", err)
		}
		printArtifactSyncSummary(os.Stdout, result)
	}
	if skipped {
		cli.Fatal("local sync: %v", listing)
	}
	return len(failures) > 0
}

func useDaemonForSync(tr daemonctl.Transport) bool {
	if tr.Mode != daemonctl.TransportHTTP {
		return false
	}
	if tr.ReadOnly {
		return false
	}
	return true
}

type remoteProgressPrinter struct {
	w        io.Writer
	now      func() time.Time
	terminal bool
	label    string
	started  time.Time
	inPlace  bool
	finished bool
}

const remoteLocalSyncProgressLabel = "Syncing local sessions"

func newRemoteProgressPrinter(
	w io.Writer, now func() time.Time,
) *remoteProgressPrinter {
	return &remoteProgressPrinter{
		w: w, now: now, terminal: cli.IsTerminalWriter(w),
	}
}

func (p *remoteProgressPrinter) Print(progress sync.Progress) {
	if p.finished {
		return
	}
	label := strings.TrimSpace(progress.Detail)
	if progress.Phase == sync.PhaseDone {
		p.printFinalInPlaceProgress(progress)
		p.finishCurrent()
		return
	}
	if label == "" && progress.SessionsTotal > 0 &&
		progress.Phase == sync.PhaseSyncing {
		label = remoteLocalSyncProgressLabel
		progress.Detail = label
	}
	if label == "" {
		return
	}
	if strings.HasPrefix(label, "Synced ") ||
		strings.HasPrefix(label, "Skipped ") {
		p.finishCurrent()
		fmt.Fprintf(p.w, "  %s\n", label)
		return
	}
	if progress.BytesDone > 0 || progress.BytesTotal > 0 {
		if p.label != label {
			p.finishCurrent()
			p.label = label
			p.started = p.now()
			if !p.terminal {
				fmt.Fprintf(p.w, "  %s...\n", strings.TrimSuffix(label, "."))
			}
		}
		p.inPlace = p.terminal
		if p.terminal {
			fmt.Fprintf(p.w, "\r  %s\x1b[K", runtimestate.FormatSyncProgress(progress))
		}
		return
	}
	if progress.Phase == sync.PhaseSyncing && progress.SessionsTotal > 0 {
		if p.label != label {
			p.finishCurrent()
			p.label = label
			p.started = p.now()
			if !p.terminal {
				fmt.Fprintf(p.w, "  %s...\n", strings.TrimSuffix(label, "."))
			}
		}
		p.inPlace = p.terminal
		if p.terminal {
			fmt.Fprintf(p.w, "\r  %s\x1b[K", runtimestate.FormatSyncProgress(progress))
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
	fmt.Fprintf(p.w, "  %s...\n", strings.TrimSuffix(label, "."))
}

func (p *remoteProgressPrinter) printFinalInPlaceProgress(
	progress sync.Progress,
) {
	if !p.inPlace || p.label == "" || progress.SessionsTotal == 0 {
		return
	}
	if progress.Detail == "" {
		progress.Detail = p.label
	}
	fmt.Fprintf(p.w, "\r  %s\x1b[K", runtimestate.FormatSyncProgress(progress))
}

func (p *remoteProgressPrinter) Finish() {
	p.finished = true
	p.finishCurrent()
}

func (p *remoteProgressPrinter) finishCurrent() {
	if p.label == "" {
		return
	}
	if p.inPlace {
		fmt.Fprint(p.w, "\n")
	}
	elapsed := p.now().Sub(p.started).Round(time.Millisecond)
	// A phase change or Finish also follows failures, so timing alone does not
	// establish that the step completed successfully.
	fmt.Fprintf(p.w, "  %s: %s elapsed\n", p.label, elapsed)
	p.label = ""
	p.started = time.Time{}
	p.inPlace = false
}

// syncLocalAndRemotes runs the local sync, then the configured
// remote hosts. A local resync (forced via --full or an automatic
// data-version resync) forces every remote sync full as well, so
// remote sessions are re-parsed rather than skipped via the remote
// skip cache. localSync and remoteSync are injected for testing;
// localSync returns whether a full resync was performed.
func syncLocalAndRemotes(
	hosts []config.RemoteHost, cfgFull bool,
	localSync func() bool,
	remoteSync func(config.RemoteHost, bool) error,
) ([]remoteHostFailure, error) {
	didResync := localSync()
	full := cfgFull || didResync
	return runRemoteHosts(hosts, full, nil, remoteSync)
}

// runRemoteSyncOnce syncs a single remote host and returns any
// error instead of exiting, so it backs both the single-host
// --host path and the configured-hosts fan-out.
func runRemoteSyncOnce(
	ctx context.Context, appCfg config.Config, database *db.DB,
	rh config.RemoteHost, full bool,
) error {
	progress := newRemoteProgressPrinter(os.Stdout, time.Now)
	defer progress.Finish()
	_, err := runRemoteSyncTransport(
		ctx, appCfg, database, rh, full, progress.Print,
	)
	return err
}

func runRemoteSyncTransport(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	rh config.RemoteHost,
	full bool,
	progress sync.ProgressFunc,
) (remotesync.SyncStats, error) {
	return runRemoteSyncTransportWithCleanup(
		ctx, appCfg, database, rh, full, true, progress,
	)
}

func runRemoteSyncTransportWithCleanup(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	rh config.RemoteHost,
	full bool,
	acquireHTTPCleanup bool,
	progress sync.ProgressFunc,
) (remotesync.SyncStats, error) {
	if !acquireHTTPCleanup {
		return runRemoteHostSync(ctx, appCfg, database, rh, full, progress)
	}
	return httpRemoteCleanupRegistry.Run(func() (remotesync.SyncStats, error) {
		return runRemoteHostSync(ctx, appCfg, database, rh, full, progress)
	})
}

var httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)

var errUnifiedRebuildAborted = sync.ErrUnifiedRebuildAborted

// unifiedRebuildAbortError adds the reason an aborted rebuild recorded as its
// last warning, which names the source that did not finish. An aborted
// incremental pass records no such reason, and its warnings can be unrelated.
func unifiedRebuildAbortError(warnings []string) error {
	if len(warnings) == 0 {
		return errUnifiedRebuildAborted
	}
	reason, ok := strings.CutPrefix(warnings[len(warnings)-1], "resync aborted: ")
	if !ok {
		return errUnifiedRebuildAborted
	}
	return fmt.Errorf("%w: %s", errUnifiedRebuildAborted, reason)
}

type preparedHTTPRebuildCLI interface {
	BorrowRebuildOptions(ctx context.Context) (sync.RebuildOptions, func(), error)
	Close() error
}

var prepareHTTPRebuildCLI = func(
	ctx context.Context, syncs []remotesync.RemoteSync,
) (preparedHTTPRebuildCLI, error) {
	return remotesync.PrepareAvailableRemoteSyncs(ctx, syncs)
}

var (
	runLocalSyncWithRebuildCLI = runLocalSyncWithRebuild
	coordinateLocalSyncRunner  = coordinateLocalSync
)

type preparedHTTPRebuildLeaseCLI struct {
	prepared  preparedHTTPRebuildCLI
	release   func()
	committed bool
}

func (l *preparedHTTPRebuildLeaseCLI) Close() error {
	if l == nil {
		return nil
	}
	if l.release != nil {
		l.release()
		l.release = nil
	}
	return l.prepared.Close()
}

func (l *preparedHTTPRebuildLeaseCLI) Commit() error {
	if l == nil || l.prepared == nil || l.committed {
		return nil
	}
	committer, ok := l.prepared.(sync.RebuildCommitter)
	if !ok {
		return nil
	}
	if err := committer.Commit(); err != nil {
		return err
	}
	l.committed = true
	return nil
}

func runBackgroundRemoteSync(ctx context.Context, cfg config.Config, database *db.DB, host config.RemoteHost, full bool) (remotesync.SyncStats, error) {
	return runRemoteHostSync(ctx, cfg, database, host, full, nil)
}

var runRemoteHostSync = func(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	rh config.RemoteHost,
	full bool,
	progress sync.ProgressFunc,
) (remotesync.SyncStats, error) {
	source, err := remotesource.For(rh, remotesource.Options{
		Version: buildinfo.Version, DataDir: appCfg.DataDir,
	})
	if err != nil {
		return remotesync.SyncStats{}, err
	}
	fullReason := remotesync.FullImportReason("")
	if full {
		fullReason = remotesync.FullImportExplicit
	}
	return remotesync.RemoteSync{
		Progress:                progress,
		Host:                    rh.Host,
		Source:                  source,
		Full:                    full,
		FullReason:              fullReason,
		DataDir:                 appCfg.DataDir,
		DB:                      database,
		BlockedResultCategories: appCfg.ResultContentBlockedCategories,
	}.Run(ctx)
}

// remoteHostFailure records a configured remote host that failed
// to sync, including the configuration used for that attempt.
type remoteHostFailure struct {
	Host config.RemoteHost
	Err  error
	// Summary is already sanitized by the daemon before crossing the API.
	Summary string
}

// runRemoteHosts syncs each configured host in declared order via syncFn and
// continues past host-attributable failures. A pending cleanup from an earlier
// host stops iteration and is returned separately because the callback for the
// current host never ran. Unavailable configured hosts are omitted from
// the returned failures.
func runRemoteHosts(
	hosts []config.RemoteHost, full bool,
	progress sync.ProgressFunc,
	syncFn func(config.RemoteHost, bool) error,
) ([]remoteHostFailure, error) {
	var failures []remoteHostFailure
	for _, rh := range hosts {
		if err := syncFn(rh, full); err != nil {
			if pending, ok := errors.AsType[*remotesync.PendingCleanupError](err); ok {
				return failures, pending
			}
			if remotesync.IsHostUnavailable(err) {
				if progress != nil {
					progress(sync.Progress{
						Detail: "Skipped offline remote host " + rh.Host,
					})
				}
				continue
			}
			failures = append(failures, remoteHostFailure{
				Host: rh,
				Err:  err,
			})
		}
	}
	return failures, nil
}

// reportRemoteFailures writes per-host failures to the debug log
// and a summary to stderr, so unattended (cron) runs surface them
// even though setupLogFile redirects log output to a file. The log
// keeps the raw error for direct syncs; daemon failures arrive already sanitized.
func reportRemoteFailures(failures []remoteHostFailure) {
	if len(failures) == 0 {
		return
	}
	for _, f := range failures {
		log.Printf("remote sync %s failed: %v", f.Host.Host, f.Err)
	}
	fmt.Fprintf(os.Stderr,
		"sync: %d remote host(s) failed:\n", len(failures))
	for _, f := range failures {
		summary := f.Summary
		if summary == "" {
			summary = remotesync.FailureSummary(f.Err)
		}
		fmt.Fprintf(os.Stderr, "  %s: %s\n",
			f.Host.Host, summary)
	}
	fmt.Fprintln(os.Stderr, "hint: check the failed hosts in [[remote_hosts]] in config.toml; run `agentsview sync --help` before retrying")
}

// runConfiguredLocalAndRemotes coordinates a direct local sync with every
// configured remote. Full rebuilds prepare all HTTP mirrors before database
// work and add them to the atomic local rebuild. Incremental runs retain
// the ordinary local-then-remote active-archive path.
func runConfiguredLocalAndRemotes(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	hosts []config.RemoteHost,
	full bool,
	progress sync.ProgressFunc,
) (didResync bool, failures []remoteHostFailure, retErr error) {
	didResync = full || database.NeedsResync()
	fullReason := remotesync.FullImportDataRebuild
	if full {
		fullReason = remotesync.FullImportExplicit
	}
	failures, retErr = runLocalAndRemotes(ctx, hosts, didResync && len(hosts) > 0,
		func(work func(forceFull, rebuilt bool) error) error {
			_, err := runLocalSyncWithRebuildCLI(
				ctx, appCfg, database, full, progress,
				func() (sync.RebuildOptions, sync.RebuildCleanup, error) {
					prepared, err := prepareConfiguredRemoteHosts(
						ctx, appCfg, database, hosts, fullReason, progress,
					)
					if err != nil {
						return sync.RebuildOptions{}, prepared, err
					}
					if prepared == nil {
						return sync.RebuildOptions{}, nil, nil
					}
					options, release, err := prepared.BorrowRebuildOptions(ctx)
					if err != nil {
						return sync.RebuildOptions{}, prepared, err
					}
					return options,
						&preparedHTTPRebuildLeaseCLI{
							prepared: prepared,
							release:  release,
						}, nil
				},
				work,
			)
			return err
		},
		progress,
		func(rh config.RemoteHost, remoteFull bool) error {
			_, err := runRemoteSyncTransport(ctx, appCfg, database, rh, remoteFull, progress)
			return err
		},
	)
	return didResync, failures, retErr
}

func runLocalAndRemotes(
	ctx context.Context,
	hosts []config.RemoteHost,
	outerOwnsHTTP bool,
	runLocal func(work func(forceFull, rebuilt bool) error) error,
	progress sync.ProgressFunc,
	runHost func(config.RemoteHost, bool) error,
) (failures []remoteHostFailure, retErr error) {
	run := func() (remotesync.SyncStats, error) {
		err := runLocal(func(forceFull, rebuilt bool) error {
			if rebuilt {
				return nil
			}
			var blocked error
			failures, blocked = runRemoteHosts(hosts, forceFull, progress, runHost)
			return blocked
		})
		return remotesync.SyncStats{}, err
	}
	var coordinatorErr error
	if outerOwnsHTTP {
		_, coordinatorErr = httpRemoteCleanupRegistry.RunCtx(ctx, run)
	} else {
		_, coordinatorErr = run()
	}
	if coordinatorErr == nil {
		return failures, nil
	}
	if _, ok := errors.AsType[*remotesync.PendingCleanupError](coordinatorErr); ok {
		return failures, coordinatorErr
	}
	if failure, ok := configuredHTTPCoordinatorFailure(hosts, coordinatorErr); ok {
		failures = append(failures, failure)
		if listing, ok := errors.AsType[sync.ListingError](coordinatorErr); ok {
			return failures, listing
		}
		return failures, nil
	}
	return failures, coordinatorErr
}

func pgWatchStartupSync(cfg config.Config, database *db.DB, hosts []config.RemoteHost, fullPulls *remoteFullPulls) func(context.Context, *sync.Engine, bool) (bool, error) {
	return func(ctx context.Context, engine *sync.Engine, full bool) (bool, error) {
		didResync := full || database.NeedsResync()
		// Request every host's full pull before a rebuild can be installed. A
		// rebuild that leaves local processing deferred returns before the
		// remote pulls run, and the next attempt no longer sees full or a
		// pending resync.
		if didResync {
			fullPulls.request(hosts)
		}
		var stats sync.SyncStats
		failures, err := runLocalAndRemotes(ctx, hosts, true,
			func(work func(forceFull, rebuilt bool) error) error {
				var syncErr error
				stats, syncErr = engine.SyncThenRunWithRebuild(ctx, full, nil,
					func() (sync.RebuildOptions, sync.RebuildCleanup, error) { return sync.RebuildOptions{}, nil, nil },
					nil,
					func(_, _ bool) error { return work(false, false) },
				)
				return syncErr
			},
			nil,
			func(host config.RemoteHost, _ bool) error {
				attemptCtx, cancel := context.WithTimeout(ctx, scheduledRemoteSyncTimeout)
				defer cancel()
				_, hostErr := fullPulls.run(runBackgroundRemoteSync)(attemptCtx, cfg, database, host, false)
				if _, ok := errors.AsType[interface {
					error
					RetryCleanup() error
				}](hostErr); ok {
					return &remotesync.PendingCleanupError{Err: hostErr}
				}
				return hostErr
			},
		)
		reportRemoteFailures(failures)
		if err != nil {
			return didResync, err
		}
		if stats.Aborted {
			return didResync, sync.ErrUnifiedRebuildAborted
		}
		if !stats.AuthoritativeDiscoveryComplete() {
			return didResync, errors.New("startup sync discovery incomplete")
		}
		if !stats.ProcessingComplete() {
			return didResync, errors.New("startup sync processing incomplete")
		}
		return didResync, nil
	}
}

var runConfiguredLocalAndRemotesCLI = runConfiguredLocalAndRemotes

func prepareConfiguredRemoteHosts(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	hosts []config.RemoteHost,
	fullReason remotesync.FullImportReason,
	progress sync.ProgressFunc,
) (preparedHTTPRebuildCLI, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	syncs := make([]remotesync.RemoteSync, 0, len(hosts))
	for _, host := range hosts {
		source, err := remotesource.For(host, remotesource.Options{
			Version: buildinfo.Version, DataDir: appCfg.DataDir,
		})
		if err != nil {
			return nil, &remotesync.HostError{Host: host.Host, Operation: "configure", Err: err}
		}
		syncs = append(syncs, remotesync.RemoteSync{
			Host:                    host.Host,
			Source:                  source,
			Full:                    true,
			FullReason:              fullReason,
			DataDir:                 appCfg.DataDir,
			DB:                      database,
			BlockedResultCategories: appCfg.ResultContentBlockedCategories,
			Progress:                progress,
		})
	}
	return prepareHTTPRebuildCLI(ctx, syncs)
}

func configuredHTTPCoordinatorFailure(
	hosts []config.RemoteHost,
	err error,
) (remoteHostFailure, bool) {
	if _, ok := errors.AsType[*remotesync.PendingCleanupError](err); ok {
		return remoteHostFailure{}, false
	}
	primary := primaryCoordinatorError(err)
	var hostName string
	failureErr := primary
	if contributorErr, ok := errors.AsType[*sync.RebuildContributorError](primary); ok {
		hostName = contributorErr.Contributor
		failureErr = contributorErr.Err
	} else {
		if hostErr, ok := errors.AsType[*remotesync.HostError](primary); ok {
			hostName = hostErr.Host
		}
	}
	for _, host := range hosts {
		if host.Host == hostName {
			return remoteHostFailure{Host: host, Err: failureErr}, true
		}
	}
	return remoteHostFailure{}, false
}

func primaryCoordinatorError(err error) error {
	for err != nil {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			var first error
			for _, child := range children {
				if child != nil {
					first = child
					break
				}
			}
			if first == nil {
				return err
			}
			err = first
			continue
		}
		{
			_, hasErrCase0 := errors.AsType[*sync.RebuildContributorError](err)
			_, hasErrCase1 := errors.AsType[*remotesync.HostError](err)
			switch {
			case hasErrCase0, hasErrCase1:
				return err
			}
		}
		unwrapped := errors.Unwrap(err)
		if unwrapped == nil {
			return err
		}
		err = unwrapped
	}
	return nil
}

// runLocalSync runs a local sync (incremental or full resync). didResync
// reports whether a full resync was attempted. Unfinished attachment
// ingestion is a warning, since later syncs retry it; any other failure is
// returned so the command exits non-zero.
func runLocalSync(
	ctx context.Context, appCfg config.Config, database *db.DB, full bool,
) (didResync bool, err error) {
	didResync, stats, err := runLocalSyncResult(ctx, appCfg, database, full)
	if _, pending := errors.AsType[archivesource.DrainError](err); pending {
		log.Printf("attachment ingestion warning: %v", err)
		fmt.Fprintf(os.Stderr, "warning: attachment ingestion unfinished: %v\n", err)
		err = nil
	}
	return didResync, errors.Join(err, stats.RebuildError(), stats.S3ListingError())
}

// runLocalSyncAuthoritative requires complete local ingestion before a direct
// push. Pending attachments can retry without blocking a current archive's copy.
func runLocalSyncAuthoritative(
	ctx context.Context, appCfg config.Config, database *db.DB, full bool,
) (bool, error) {
	didResync, stats, err := runLocalSyncResult(ctx, appCfg, database, full)
	if _, pending := errors.AsType[archivesource.DrainError](err); pending && ctx.Err() == nil && !database.NeedsResync() && stats.Deferred == 0 {
		// The coordinator drains attachments only after local ingestion
		// completes. Its merged statistics may include attachment failures.
		// An installed rebuild can still hold deferred sources, which must
		// not reach an authoritative push.
		log.Printf("attachment ingestion warning: %v", err)
		return didResync, nil
	}
	if err != nil {
		return didResync, err
	}
	if !stats.AuthoritativeDiscoveryComplete() {
		return didResync, errors.New("local sync discovery incomplete")
	}
	if !stats.ProcessingComplete() {
		return didResync, errors.New("local sync processing incomplete")
	}
	return didResync, nil
}

func runLocalSyncResult(
	ctx context.Context, appCfg config.Config, database *db.DB, full bool,
) (bool, sync.SyncStats, error) {
	didResync := full || database.NeedsResync()
	var progress sync.ProgressFunc
	var resyncProgress *resyncProgressPrinter
	if didResync {
		fmt.Println("Data version changed, running full resync...")
		resyncProgress = newResyncProgressPrinter(os.Stdout, time.Now)
		progress = resyncProgress.Print
	} else {
		fmt.Println("Running initial sync...")
		progress = newSyncProgressPrinter(os.Stdout)
	}
	started := time.Now()
	didResync, stats, err := coordinateLocalSyncRunner(
		ctx, appCfg, database, full, progress, true,
		func() (sync.RebuildOptions, sync.RebuildCleanup, error) {
			return sync.RebuildOptions{}, nil, nil
		},
		func(bool, bool) error { return nil },
	)
	// A failed sync must not print "Sync complete". Unfinished attachment
	// ingestion still committed the session history, so it keeps the summary.
	_, pending := errors.AsType[archivesource.DrainError](err)
	failed := err != nil && !pending
	if resyncProgress != nil {
		if failed {
			resyncProgress.Fail()
		} else {
			resyncProgress.Finish()
		}
	}
	if !failed {
		if appCfg.AssetsMaxMB > 0 {
			if capErr := enforceAssetsCap(ctx, appCfg.DataDir, appCfg.AssetsMaxMB, database); capErr != nil {
				log.Printf("asset storage: %v", capErr)
			}
		}
		printDirectSyncResult(ctx, database, stats, started)
	}
	return didResync, stats, err
}

func runLocalSyncWithRebuild(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	full bool,
	progress sync.ProgressFunc,
	prepare func() (sync.RebuildOptions, sync.RebuildCleanup, error),
	work func(forceFull, rebuilt bool) error,
) (didResync bool, err error) {
	started := time.Now()
	didResync, stats, err := coordinateLocalSync(
		ctx, appCfg, database, full, progress, false, prepare, work,
	)
	if err != nil {
		return didResync, errors.Join(err, stats.S3ListingError())
	}
	if appCfg.AssetsMaxMB > 0 {
		if capErr := enforceAssetsCap(ctx, appCfg.DataDir, appCfg.AssetsMaxMB, database); capErr != nil {
			log.Printf("asset storage: %v", capErr)
		}
	}
	if err := stats.S3ListingError(); err != nil {
		return didResync, err
	}
	printDirectSyncResult(ctx, database, stats, started)
	return didResync, nil
}

// prepareFirstImport runs only under exclusive archive write ownership.
func prepareFirstImport(ctx context.Context, engine *sync.Engine, database *db.DB) bool {
	if !database.CanSuspendFTSForImport(ctx) {
		return false
	}
	engine.SetSoleArchiveWriter(true)
	if err := database.SuspendImportIndexes(ctx); err != nil {
		// The indexes may already be dropped when setting writer limits fails.
		log.Printf("suspend import indexes: %v", err)
	}
	return true
}

func coordinateLocalSync(
	ctx context.Context,
	appCfg config.Config,
	database *db.DB,
	full bool,
	progress sync.ProgressFunc,
	fallbackOnAbort bool,
	prepare func() (sync.RebuildOptions, sync.RebuildCleanup, error),
	work func(forceFull, rebuilt bool) error,
) (didResync bool, stats sync.SyncStats, err error) {
	didResync = full || database.NeedsResync()
	for _, def := range parser.Registry {
		if !appCfg.IsUserConfigured(def.Type) {
			continue
		}
		warnMissingDirs(
			appCfg.ResolveDirs(def.Type),
			string(def.Type),
		)
	}

	cleanResyncTemp(appCfg.DBPath)

	engine := sync.NewEngine(ctx, database, localSyncEngineConfig(appCfg))
	defer engine.Close()
	attached, err := archivesource.NewManager(ctx, appCfg, database, engine, nil)
	if err != nil {
		return didResync, stats, err
	}
	defer attached.Close()

	if !didResync && prepareFirstImport(ctx, engine, database) {
		defer func() {
			// Restore writer limits even if the import was interrupted.
			if err := database.ResumeImportIndexes(context.WithoutCancel(ctx)); err != nil {
				log.Printf("resume import indexes: %v", err)
			}
			if ctx.Err() != nil {
				return
			}
			if progress != nil {
				progress(sync.Progress{Phase: sync.PhaseRebuildingSearch, Detail: "Building search index"})
			}
			if err := database.RepairMessageFTS(ctx); err != nil {
				log.Printf("build search index: %v", err)
			}
		}()
	}

	if fallbackOnAbort {
		stats, err = engine.SyncThenRun(
			ctx, full, progress,
			func(forceFull bool) error { return work(forceFull, didResync) },
		)
	} else {
		stats, err = engine.SyncThenRunWithRebuild(
			ctx, full, progress, prepare, nil, work,
		)
	}
	engine.PhaseStats().Log("sync")
	if err != nil {
		return didResync, stats, err
	}
	if stats.Aborted && !fallbackOnAbort {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return didResync, stats, ctxErr
		}
		return didResync, stats, unifiedRebuildAbortError(stats.Warnings)
	}
	if !stats.ProcessingCompleteOrRetrying() {
		return didResync, stats, stats.ProcessingError()
	}
	archiveStats, err := attached.Drain(ctx, progress)
	stats.Merge(archiveStats)
	return didResync, stats, err
}

func localSyncEngineConfig(appCfg config.Config) sync.EngineConfig {
	return sync.EngineConfig{
		AgentDirs: appCfg.AgentDirs,
		RebuildSources: func(ctx context.Context) (sync.RebuildOptions, error) {
			return archivesource.RebuildContributors(ctx, appCfg)
		},
		SourceMachines:          appCfg.SourceMachines,
		SourceIdentities:        appCfg.SourceIdentities,
		ProviderMetadata:        appCfg.ProviderMetadata,
		DisabledAgents:          appCfg.DisabledAgents,
		IncludeCwdPrefixes:      appCfg.SyncIncludeCwdPrefixes,
		ScanProtectedPaths:      appCfg.ScanProtectedPaths,
		Machine:                 appCfg.LocalSessionMachine(),
		BlockedResultCategories: appCfg.ResultContentBlockedCategories,
		ArchiveContent:          appCfg.ArchiveContent,
		FrictionEnabled:         appCfg.Friction.Enabled,
		NoTrailerScan:           appCfg.NoTrailerScan,
	}
}

// backfillFrictionBeforePush brings stale findings current so a replica push
// sends them. Plain syncs leave this to the daemon's reconcile tick.
func backfillFrictionBeforePush(ctx context.Context, appCfg config.Config, database *db.DB) {
	engine := sync.NewEngine(ctx, database, localSyncEngineConfig(appCfg))
	defer engine.Close()
	drainStaleFriction(ctx, engine)
}

// drainStaleFriction finishes the friction backfill so a push sends current
// findings. It holds the sync lock, which push processes own.
func drainStaleFriction(ctx context.Context, engine *sync.Engine) {
	err := engine.RunExclusive(func() error { return engine.DrainStaleFrictionLocked(ctx) })
	if err != nil && ctx.Err() == nil {
		log.Printf("friction backfill: %v", err)
	}
}

func printDirectSyncResult(
	ctx context.Context,
	database *db.DB,
	stats sync.SyncStats,
	started time.Time,
) {
	printSyncSummary(stats, started)
	fmt.Println()
	databaseStats, err := database.GetStats(
		ctx, false, false,
	)
	if err == nil {
		fmt.Printf(
			"Database: %d sessions, %d messages\n",
			databaseStats.SessionCount, databaseStats.MessageCount,
		)
	}
}

// errDaemonResyncRequired marks a /sync rejected because the archive's data
// version changed: the worker-backed daemon will not swap a stale archive
// under itself, so the CLI must retry through /api/v1/resync.
var errDaemonResyncRequired = errors.New("daemon requires a full resync")

type daemonSyncError struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}

// runDaemonSync asks the daemon to sync the local archive. A full request
// rebuilds it. Otherwise changesOnly syncs only what the daemon's file watchers
// collected, and the daemon falls back to a discovery pass when they cannot
// cover the archive.
func runDaemonSync(
	ctx context.Context,
	tr daemonctl.Transport,
	authToken string,
	full, changesOnly bool,
	onProgress sync.ProgressFunc,
) (sync.SyncStats, error) {
	api, err := apiclient.NewHTTPClient(tr.URL, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return sync.SyncStats{}, err
	}
	var resp *http.Response
	var body []byte
	var stream *runtime.Stream[[]byte]
	if full {
		response, requestErr := api.PostAPIV1ResyncStreamWithResponse(ctx)
		if response == nil {
			return sync.SyncStats{}, requestErr
		}
		resp, body, stream = response.HTTPResponse, response.Body, response.Stream200
	} else {
		query := &apiclient.PostAPIV1SyncQuery{Wait: new(true)}
		if changesOnly {
			query.ChangesOnly = new(true)
		}
		response, requestErr := api.PostAPIV1SyncStreamWithResponse(ctx, &apiclient.PostAPIV1SyncRequestOptions{Query: query})
		if response == nil {
			return sync.SyncStats{}, requestErr
		}
		resp, body, stream = response.HTTPResponse, response.Body, response.Stream200
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var payload daemonSyncError
		if json.Unmarshal(body, &payload) == nil && payload.Code == server.S3ListingFailedCode {
			return sync.SyncStats{}, sync.ListingError(payload.Error)
		}
		msg := body
		httpErr := fmt.Errorf(
			"HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)),
		)
		if !full && resp.Header.Get(server.ResyncRequiredHeader) != "" {
			return sync.SyncStats{}, fmt.Errorf(
				"%w: %w", errDaemonResyncRequired, httpErr,
			)
		}
		return sync.SyncStats{}, httpErr
	}
	if strings.HasPrefix(
		resp.Header.Get("Content-Type"), "application/json",
	) {
		var stats sync.SyncStats
		if err := json.Unmarshal(body, &stats); err != nil {
			return sync.SyncStats{}, err
		}
		return stats, nil
	}
	return consumeDaemonSyncEvents(stream, onProgress)
}

func runDaemonRemoteSync(
	ctx context.Context,
	tr daemonctl.Transport,
	authToken string,
	hosts []config.RemoteHost,
	full bool,
	includeLocal bool,
	localChangesOnly bool,
	onProgress sync.ProgressFunc,
) ([]remoteHostFailure, error) {
	api, err := apiclient.NewHTTPClient(tr.URL, authToken, &http.Client{Timeout: 0})
	if err != nil {
		return nil, err
	}
	body := apiclient.RemoteSyncRequest{Full: full, IncludeLocal: includeLocal}
	if includeLocal && localChangesOnly {
		body.LocalChangesOnly = new(true)
	}
	for _, host := range hosts {
		body.Hosts = append(body.Hosts, apiclient.ConfigRemoteHost{Host: host.Host, Transport: new(string(host.Transport)), URL: new(host.URL), Interval: new(int64(host.Interval))})
	}
	response, err := api.PostAPIV1SyncRemotesStreamWithResponse(ctx, &apiclient.PostAPIV1SyncRemotesRequestOptions{Body: &body})
	if response == nil {
		return nil, err
	}
	resp := response.HTTPResponse
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg := response.Body
		return nil, fmt.Errorf(
			"HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)),
		)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return consumeDaemonRemoteSyncEvents(response.Stream200, onProgress)
	}
	// The daemon can answer synchronously even when SSE was requested.
	// The streaming method leaves that JSON in Body without decoding it.
	var out apiclient.RemoteSyncResponse
	if err := json.Unmarshal(response.Body, &out); err != nil {
		return nil, err
	}
	return daemonRemoteSyncResult(out)
}

func daemonRemoteSyncResult(
	out apiclient.RemoteSyncResponse,
) ([]remoteHostFailure, error) {
	failures := remoteFailuresFromResponse(out)
	if out.ErrorData != nil && *out.ErrorData != "" {
		if (out.ErrorCode != nil && *out.ErrorCode == "unified_rebuild_aborted") ||
			(out.LocalStats != nil && out.LocalStats.Aborted != nil && *out.LocalStats.Aborted) {
			err := errUnifiedRebuildAborted
			if out.LocalStats != nil {
				err = unifiedRebuildAbortError(out.LocalStats.Warnings)
			}
			if extra, ok := strings.CutPrefix(*out.ErrorData, sync.ErrUnifiedRebuildAborted.Error()); ok && extra != "" {
				return failures, fmt.Errorf("%w%s", err, extra)
			}
			return failures, err
		}
		if out.ErrorCode != nil && *out.ErrorCode == server.S3ListingFailedCode {
			return failures, sync.ListingError(*out.ErrorData)
		}
		return failures, errors.New(*out.ErrorData)
	}
	return failures, nil
}

func remoteFailuresFromResponse(
	out apiclient.RemoteSyncResponse,
) []remoteHostFailure {
	failures := make([]remoteHostFailure, 0, len(out.Failures))
	for _, f := range out.Failures {
		host := config.RemoteHost{Host: f.Host.Host}
		if f.Host.Interval != nil {
			host.Interval = time.Duration(*f.Host.Interval)
		}
		if f.Host.URL != nil {
			host.URL = *f.Host.URL
		}
		if f.Host.Transport != nil {
			host.Transport = config.RemoteTransport(*f.Host.Transport)
		}
		failures = append(failures, remoteHostFailure{
			Host: host, Err: errors.New(f.ErrorData), Summary: f.ErrorData,
		})
	}
	return failures
}

func consumeDaemonRemoteSyncEvents(stream *runtime.Stream[[]byte], onProgress sync.ProgressFunc) ([]remoteHostFailure, error) {
	defer stream.Close()
	var lastNonDoneData string
	for stream.Next() {
		frame := stream.Event()
		switch frame.Type {
		case "done":
			var out apiclient.RemoteSyncResponse
			if err := json.Unmarshal(frame.Data, &out); err != nil {
				return nil, err
			}
			return daemonRemoteSyncResult(out)
		case "progress":
			if len(frame.Data) > 0 {
				if err := reportDaemonSyncProgress(string(frame.Data), onProgress); err != nil {
					return nil, err
				}
			}
		default:
			if len(frame.Data) > 0 {
				lastNonDoneData = string(frame.Data)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	if lastNonDoneData != "" {
		return nil, fmt.Errorf("daemon remote sync error: %s", lastNonDoneData)
	}
	return nil, errors.New("daemon remote sync response missing done event")
}

func consumeDaemonSyncEvents(stream *runtime.Stream[[]byte], progressFns ...sync.ProgressFunc) (sync.SyncStats, error) {
	defer stream.Close()
	var onProgress sync.ProgressFunc
	if len(progressFns) > 0 {
		onProgress = progressFns[0]
	}
	var lastNonDoneData string
	for stream.Next() {
		frame := stream.Event()
		switch frame.Type {
		case "done":
			var stats sync.SyncStats
			if err := json.Unmarshal(frame.Data, &stats); err != nil {
				return sync.SyncStats{}, err
			}
			return stats, nil
		case "progress":
			if len(frame.Data) > 0 {
				if err := reportDaemonSyncProgress(string(frame.Data), onProgress); err != nil {
					return sync.SyncStats{}, err
				}
			}
		default:
			if len(frame.Data) > 0 {
				lastNonDoneData = string(frame.Data)
			}
		}
	}
	if err := stream.Err(); err != nil {
		return sync.SyncStats{}, err
	}
	if lastNonDoneData != "" {
		var payload daemonSyncError
		if json.Unmarshal([]byte(lastNonDoneData), &payload) == nil {
			switch payload.Code {
			case server.S3ListingFailedCode:
				return sync.SyncStats{}, sync.ListingError(payload.Error)
			case "archive_busy":
				return sync.SyncStats{}, fmt.Errorf(
					"daemon sync error: %s: %w", lastNonDoneData, db.ErrWALCheckpointBusy,
				)
			}
		}
		return sync.SyncStats{}, fmt.Errorf("daemon sync error: %s", lastNonDoneData)
	}
	return sync.SyncStats{}, errors.New("daemon sync response missing done event")
}

func reportDaemonSyncProgress(raw string, onProgress sync.ProgressFunc) error {
	if onProgress == nil {
		return nil
	}
	var progress sync.Progress
	if err := json.Unmarshal([]byte(raw), &progress); err != nil {
		return fmt.Errorf("decoding daemon sync progress: %w", err)
	}
	onProgress(progress)
	return nil
}
