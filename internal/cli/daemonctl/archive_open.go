package daemonctl

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

func ArchiveModeAfterRecovery(ctx context.Context, cfg config.Config) (bool, error) {
	if cfg.HostedRawMode() {
		if err := RequireNoPendingCompaction(cfg.DBPath); err != nil {
			return false, err
		}
		return db.ArchiveOnlyAt(ctx, cfg.DBPath)
	}
	pending, err := rebuilddb.CompactRecoveryPending(cfg.DBPath)
	if err != nil {
		return false, err
	}
	if pending {
		lock, err := runtimestate.AcquireWriteOwnerLock(ctx, runtimestate.WriteLockDataDir(cfg))
		if err != nil {
			return false, err
		}
		defer lock.Close()
		if err := rebuilddb.RecoverCompactManifest(cfg.DBPath); err != nil {
			return false, err
		}
		return db.ArchiveOnlyAt(ctx, cfg.DBPath)
	}
	return db.ArchiveOnlyAt(ctx, cfg.DBPath)
}

// VectorsWriteLockRetryInterval and VectorsWriteLockRetryTimeout bound how
// long setupVectorServing waits for vectors.write.lock before giving up and
// disabling vector serving for this daemon run. Package vars so tests can
// shrink them.
var (
	VectorsWriteLockRetryInterval = 200 * time.Millisecond
	VectorsWriteLockRetryTimeout  = 5 * time.Second
)

// AcquireVectorsWriteLockWithRetry tries to acquire vectors.write.lock,
// retrying briefly if another process (typically a long-running direct
// `embeddings build`) currently holds it. It returns ok=false, err=nil — not
// an error — once the retry window elapses with the lock still held, so
// setupVectorServing can degrade (disable vector serving for this run)
// rather than fail daemon startup: a long direct build must never block the
// daemon from booting.
func AcquireVectorsWriteLockWithRetry(
	ctx context.Context, dataDir string,
) (*runtimestate.WriteOwnerLock, bool, error) {
	deadline := time.Now().Add(VectorsWriteLockRetryTimeout)
	lock, err := backoff.Retry(ctx, func() (*runtimestate.WriteOwnerLock, error) {
		lock, err := runtimestate.TryAcquireNamedLock(dataDir, runtimestate.VectorsWriteLockFile)
		if err == nil {
			return lock, nil
		}
		if _, ok := errors.AsType[runtimestate.WriteOwnerLockHeldError](err); !ok {
			return nil, backoff.Permanent(err)
		}
		if !time.Now().Before(deadline) {
			return nil, backoff.Permanent(err)
		}
		return nil, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(VectorsWriteLockRetryInterval)),
		backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err == nil {
		return lock, true, nil
	}
	retryErr := backoff.AsRetryError(err)
	if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
		if _, ok := errors.AsType[runtimestate.WriteOwnerLockHeldError](retryErr.LastErr); !ok {
			return nil, false, retryErr.LastErr
		}
	}
	return nil, false, nil
}

func OpenDB(ctx context.Context, cfg config.Config) (*archivedb.DB, error) {
	return OpenDBWithProgress(ctx, cfg, nil)
}

func OpenDBWithProgress(ctx context.Context, cfg config.Config, progress db.OpenProgressFunc) (*archivedb.DB, error) {
	return OpenDBWithOpener(ctx, cfg, db.OpenWithProgress, progress)
}

func OpenDBWithOpener(
	ctx context.Context, cfg config.Config,
	open func(context.Context, string, config.ArchiveContent, db.OpenProgressFunc, ...db.OpenOption) (*db.DB, error),
	progress db.OpenProgressFunc, opts ...db.OpenOption,
) (*archivedb.DB, error) {
	if err := clearUsageOnlyVectors(ctx, cfg); err != nil {
		return nil, err
	}
	cli.ApplyClassifierConfig(cfg)
	options := append(localArchiveOpenOptions(cfg), opts...)
	database, err := archivedb.Wrap(open(ctx, cfg.DBPath, cfg.ArchiveContent, progress, options...))
	if err != nil {
		return nil, err
	}
	database.SetToolResultImages(cfg.ToolResultImages)
	database.ToolPayloadRetentionDays = cfg.ToolPayloadRetentionDays
	database.SetBlockedResultFilter(ingest.BlockedResultFilter(cfg.ResultContentBlockedCategories), ingest.ComputeSignalsAndSecrets)
	database.SetAssetsDir(filepath.Join(cfg.DataDir, "assets"))
	if cfg.InstallationID != "" && cfg.LocalMachineName != "" {
		if err := database.SetSyncState(ctx, db.MachineLabelKeyPrefix+cfg.InstallationID, cfg.LocalMachineName); err != nil {
			database.Close()
			return nil, fmt.Errorf("recording installation display name: %w", err)
		}
	}
	ApplyCustomPricing(database, cfg)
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
	return append(options, db.WithArchiveOwnership(AdoptLocalInstallation(cfg)))
}

// AdoptLocalInstallation records this installation as the archive's local
// owner on a writable open.
func AdoptLocalInstallation(cfg config.Config) func(context.Context, *db.DB) error {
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

func OpenReadOnlyDB(ctx context.Context, cfg config.Config) (*archivedb.DB, error) {
	return openReadOnlyDBWithScopedUpgrade(ctx, cfg, false)
}

func OpenReadOnlyDBAllowScoped(ctx context.Context, cfg config.Config) (*archivedb.DB, error) {
	return openReadOnlyDBWithScopedUpgrade(ctx, cfg, true)
}

func openReadOnlyDBWithScopedUpgrade(ctx context.Context, cfg config.Config, allowScoped bool) (*archivedb.DB, error) {
	cli.ApplyClassifierConfig(cfg)
	hosted := cfg.HostedRawMode()
	if hosted {
		if err := RequireNoPendingCompaction(cfg.DBPath); err != nil {
			return nil, err
		}
	}
	database, err := archivedb.Wrap(db.OpenReadOnly(ctx, cfg.DBPath))
	if hosted && errors.Is(err, os.ErrNotExist) {
		database, err = archivedb.Wrap(db.OpenEmptyReadOnly(ctx))
	}
	if err != nil {
		if db.IsSchemaUpgradeRequired(err) {
			if hosted {
				return nil, fmt.Errorf("%w\n\nDisable [raw_sync] hosted and the AGENTSVIEW_RAW_SYNC_HOSTED override, restart local ingestion to upgrade the archive, then re-enable hosted mode", err)
			}
			return nil, AppendReadOnlyUpgradeHint(ctx, cfg, err)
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
			dataDir := runtimestate.WriteLockDataDir(cfg)
			if runtimestate.IsExternalDaemonOwnerLockHeld(dataDir) && runtimestate.HasCompatibleWritableDaemon(dataDir) {
				return nil, UpgradeHintedError{fmt.Errorf("%w\n\nTry again once the archive rebuild finishes. If no rebuild is running, run `agentsview source sync`", err)}
			}
			return nil, AppendReadOnlyUpgradeHint(ctx, cfg, err)
		}
	}
	ApplyCustomPricing(database, cfg)
	if hosted {
		ApplyEmptyCatalogPricing(database, cfg.CustomModelPricing)
		database.UseTemporaryUsageCache()
	}
	if err := applyCursorSecret(database, cfg); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// AppendReadOnlyUpgradeHint tells a reader refused by an archive older than
// this binary how it gets upgraded. Only a writable daemon start runs the
// upgrade (issue #929), so the advice is to restart the daemon, unless another
// process is already starting it: a restart then throws away the upgrade that
// startup is running, so the advice is to wait.
func AppendReadOnlyUpgradeHint(ctx context.Context, cfg config.Config, err error) error {
	dir := runtimestate.WriteLockDataDir(cfg)
	if !runtimestate.IsExternalDaemonStartingReadOnly(ctx, dir) {
		return AppendDaemonRestartUpgradeHint(err)
	}
	return UpgradeHintedError{fmt.Errorf("%w\n\n%s", err, "AgentsView is starting and upgrading this archive. Try again once it's running.")}
}

// UpgradeHintedError marks an error that already carries upgrade advice.
type UpgradeHintedError struct{ error }

func (e UpgradeHintedError) Unwrap() error { return e.error }

func AppendDaemonRestartUpgradeHint(err error) error {
	return UpgradeHintedError{fmt.Errorf("%w\n\n%s", err, daemonRestartUpgradeHint())}
}

func daemonRestartUpgradeHint() string {
	return "This database was written by an older agentsview version and " +
		"must be upgraded before it can be read. The upgrade runs when a " +
		"writable daemon starts, so restart the daemon to let it run:\n" +
		"  - desktop app: quit and relaunch it\n" +
		"  - CLI: run `agentsview daemon restart`"
}

// StaleClientUpgradeHint is the counterpart of daemonRestartUpgradeHint for
// the direction where the daemon has already been upgraded and the process
// running this command is the one left behind, typically a `pg push
// --watch` started before the upgrade.
func StaleClientUpgradeHint() string {
	return "The running daemon is newer than this agentsview binary, so " +
		"this command cannot use it until both run the same version. " +
		"Restarting the daemon will not help. Upgrade this agentsview " +
		"install and rerun the command. If this command is a " +
		"long-running background process started before the upgrade " +
		"(`pg push --watch`, `clickhouse push --watch`, or a service " +
		"installed with `agentsview replica pg service`), restart it so it " +
		"picks up the current binary."
}

func OpenWriteDB(
	ctx context.Context,
	cfg config.Config,
) (*archivedb.DB, *runtimestate.WriteOwnerLock, error) {
	return OpenWriteDBWith(ctx, cfg, OpenDB)
}

// Explicit ownership adoption uses the same writer exclusion and interrupted
// compaction recovery as every other direct archive write, before normal
// startup can require an ownership choice.
func openLockedArchive(
	ctx context.Context, cfg config.Config,
	openArchive func(context.Context, config.Config) (*archivedb.DB, error),
) (*archivedb.DB, *runtimestate.WriteOwnerLock, error) {
	if cfg.HostedRawMode() {
		return nil, nil, config.ErrHostedRawMode
	}
	if err := RejectLiveWritableDaemonBeforeDirectWrite(ctx, cfg); err != nil {
		return nil, nil, err
	}
	lock, err := runtimestate.AcquireWriteOwnerLock(ctx, runtimestate.WriteLockDataDir(cfg))
	if err != nil {
		return nil, nil, err
	}
	// Settle any interrupted staged compaction before the archive is probed.
	// Only the canonical archive under the write lock runs this: derived
	// databases (resync temps, isolated imports) must not interpret the
	// archive's recovery manifest.
	if err := rebuilddb.RecoverCompactManifest(cfg.DBPath); err != nil {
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
	// Pending launcher links must win before the T3 poller can claim a run.
	if !runningAsSyncWorker() {
		if err := LaunchParentJob(cfg.DataDir, database, nil, nil).Run(ctx); err != nil {
			log.Printf("replay launcher links: %v", err)
		}
	}
	return database, lock, nil
}

// OpenWriteDBWith replays T3 links for direct commands that have no poller.
func OpenWriteDBWith(
	ctx context.Context, cfg config.Config,
	openArchive func(context.Context, config.Config) (*archivedb.DB, error),
) (*archivedb.DB, *runtimestate.WriteOwnerLock, error) {
	database, lock, err := openLockedArchive(ctx, cfg, openArchive)
	if err != nil {
		return nil, nil, err
	}
	if !runningAsSyncWorker() {
		// Same gate as runServe: no_sync and archive-only archives never
		// read T3 state.
		if archiveOnly, err := database.IsArchiveOnly(ctx); err != nil {
			log.Printf("read archive mode for T3 links: %v", err)
		} else if !cfg.NoSync && !archiveOnly {
			if err := T3DelegationsJob(
				config.T3StateDBPath(), cfg.DataDir, database, nil, nil, nil,
			).Run(ctx); err != nil {
				log.Printf("link T3 delegated runs: %v", err)
			}
		}
	}
	return database, lock, nil
}

func RejectLiveWritableDaemonBeforeDirectWrite(ctx context.Context, cfg config.Config) error {
	if runningAsSyncWorker() {
		// The daemon spawned this worker after closing its writer and
		// releasing the write lock for the pass, so its still-live runtime
		// record does not mean it owns the archive. The write-owner flock
		// acquired next is the real guard: if the daemon has not actually
		// yielded it, AcquireWriteOwnerLock refuses.
		return nil
	}
	dataDir := runtimestate.WriteLockDataDir(cfg)
	if runtimestate.IsExternalDaemonStarting(ctx, dataDir) || runtimestate.IsLegacyDaemonStarting(dataDir, true) {
		return errors.New("local daemon is starting and owns the SQLite archive; " +
			"refusing to write directly. Retry once it is ready",
		)
	}
	if isBackgroundLaunchActive(dataDir) &&
		!ownsForegroundServeLaunchLock(dataDir) &&
		!runtimestate.RunningAsBackgroundChild() {
		return errors.New("local daemon launch is in progress and owns the SQLite archive; " +
			"refusing to write directly. Retry once it is ready",
		)
	}
	if !runtimestate.HasLiveWritableDaemonRuntime(ctx, dataDir, cfg.AuthToken) {
		if runtimestate.IsExternalDaemonOwnerLockHeld(dataDir) {
			return fmt.Errorf(
				"%s; refusing to write directly. Retry through the daemon or "+
					"run `agentsview daemon stop` first",
				cli.ErrLocalDaemonUnreachable.Error(),
			)
		}
		return nil
	}
	// HasLiveWritableDaemonRuntime intentionally ignores API/data
	// compatibility so direct writers still refuse when any live local
	// writable daemon owns the archive. FindDaemonRuntime returns only
	// compatible daemons; incompatible ones fall through to the detailed
	// error below.
	if rt := runtimestate.FindDaemonRuntime(ctx, dataDir, cfg.AuthToken); rt != nil && !rt.ReadOnly {
		return fmt.Errorf(
			"local daemon at %s owns the SQLite archive; refusing "+
				"to write directly. Retry through the daemon or run "+
				"`agentsview daemon stop` first",
			URLFromDaemonRuntime(rt),
		)
	}
	reason := cli.ErrLocalDaemonUnreachable.Error()
	if _, err := runtimestate.FindIncompatibleDaemonRuntime(ctx, dataDir, cfg.AuthToken); err != nil {
		reason = err.Error()
	}
	return fmt.Errorf(
		"%s; refusing to write directly. Retry through the daemon or "+
			"run `agentsview daemon stop` first",
		reason,
	)
}

func CloseWriteDB(database *archivedb.DB, lock *runtimestate.WriteOwnerLock) {
	_ = closeWriteDBResult(database, lock)
}

func closeWriteDBResult(database *archivedb.DB, lock *runtimestate.WriteOwnerLock) bool {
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

func MustOpenWriteDB(
	ctx context.Context,
	cfg config.Config,
) (*archivedb.DB, *runtimestate.WriteOwnerLock) {
	database, lock, err := OpenWriteDB(ctx, cfg)
	if err != nil {
		cli.Fatal("opening writable database: %v", err)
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

func ApplyRequiredCursorSecret(database cursorSecretStore, cfg config.Config) error {
	if cfg.CursorSecret == "" {
		return errors.New("cursor secret is not configured")
	}
	return applyCursorSecret(database, cfg)
}

// SyncWorkerChildEnvVar marks a process spawned as a sync-worker child by the
// daemon's writer handoff. The daemon closes its writer and releases the write
// lock before spawning, so the child skips the live-writable-daemon rejection
// (the daemon is knowingly yielding); the write-owner flock remains the real
// guard.
const SyncWorkerChildEnvVar = "AGENTSVIEW_SYNC_WORKER"

// runningAsSyncWorker reports whether this process is a sync-worker child
// spawned by a daemon that has yielded write ownership for the pass.
func runningAsSyncWorker() bool {
	return os.Getenv(SyncWorkerChildEnvVar) == "1"
}

// T3DelegationsJob lists each run T3 Code's delegate tool started under the
// session that started it, as a launcher-supplied parent. A run whose parent
// the user edited with `agentsview session parent` is left alone. active, when set, skips ticks while local collection is
// paused for idleness.
func T3DelegationsJob(path, dataDir string, database *archivedb.DB, emitter sync.Emitter, idle *server.IdleTracker, active func() bool) poller.Job {
	return poller.Job{Name: "t3-delegated-runs", Interval: time.Minute, RunAtStart: true, Run: func(ctx context.Context) error {
		if path == "" || (active != nil && !active()) {
			return nil
		}
		done, ok := idle.BeginWork()
		if !ok {
			return nil
		}
		defer done()
		moved, err := service.ReplayT3Delegations(ctx, path, dataDir, database)
		if moved && emitter != nil {
			emitter.Emit("sessions")
		}
		return err
	}}
}

func ApplyCustomPricing(database *archivedb.DB, cfg config.Config) {
	if len(cfg.CustomModelPricing) == 0 {
		return
	}
	database.SetCustomPricing(cfg.CustomModelPricing)
}

func ApplyEmptyCatalogPricing(
	database *archivedb.DB, custom map[string]config.CustomModelRate,
) {
	database.SetEmptyCatalogPricing(FallbackPricingRates(custom))
}

func FallbackPricingRates(
	custom map[string]config.CustomModelRate,
) map[string]export.ModelRates {
	// These keys are the same concrete model-pattern keys that the
	// model_pricing table stores. SQLite usage lookups run the merged map
	// through pricing.Resolve, so normalized/canonical aliases still match
	// when this read-only path cannot seed model_pricing rows.
	rates := db.FallbackRateMap()
	for model, rate := range custom {
		if rate.PriceAs != "" {
			continue
		}
		rates[model] = export.ModelRates{
			InputPerMTok: money.Money{
				Microdollars: rate.InputMicrodollarsPerMTok,
			},
			OutputPerMTok: money.Money{
				Microdollars: rate.OutputMicrodollarsPerMTok,
			},
			CacheWritePerMTok: money.Money{
				Microdollars: rate.CacheCreationMicrodollarsPerMTok,
			},
			CacheWrite1hPerMTok: money.Money{
				Microdollars: rate.CacheCreation1hMicrodollarsPerMTok,
			},
			CacheReadPerMTok: money.Money{
				Microdollars: rate.CacheReadMicrodollarsPerMTok,
			},
			Source: export.PricingRowSourceCustom,
		}
	}
	return rates
}
