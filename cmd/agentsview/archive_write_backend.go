package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	stdsync "sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/pricingrefresh"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// archiveWriteBackend runs pushes from the SQLite archive: in process when
// this CLI owns the archive, or delegated to the daemon that does.
type archiveWriteBackend interface {
	// ReplicaPush runs one push from the archive into target through backend.
	ReplicaPush(
		ctx context.Context,
		backend storage.Replica,
		target storage.ConfiguredReplica,
		cfg ReplicaPushConfig,
		projects []string,
		excludeProjects []string,
	) (storage.PushResult, error)
	// ReplicaPushWatch runs the long-lived watch loop that pushes into
	// target through backend on change and on a periodic floor.
	ReplicaPushWatch(
		ctx context.Context,
		backend storage.Replica,
		target storage.ConfiguredReplica,
		cfg ReplicaPushConfig,
		projects []string,
		excludeProjects []string,
		debounce time.Duration,
		interval time.Duration,
	) error
}

// archivePushWatchHooks exposes only the slow/nondeterministic owner boundaries
// needed to verify production startup ordering. Nil hooks use the real watcher,
// timers, push implementations, and local startup sync.
type archivePushWatchHooks struct {
	startArchiveNotifications func(context.Context, func()) (stop, open func())
	startWatcher              func(
		config.Config, *syncpkg.Engine, filewatch.WatchCallback, filewatch.WatcherOptions,
	) (func(), func(), []string)
	newLoop func(
		string, time.Duration, time.Duration,
		func(context.Context, pushReason, *filewatch.WatchBatch) error,
	) (*pushLoop, func())
	replicaPush func(
		context.Context, pushReason, ReplicaPushConfig,
	) (storage.PushResult, error)
	startupSync func(
		context.Context, *syncpkg.Engine, bool,
	) (bool, error)
	newReplicaPusher     func(*syncpkg.Engine) *replicaPusher
	newUnwatchedPoller   func(context.Context, unwatchedPollSyncer) unwatchedRootPoller
	probeInstalledBinary func(context.Context) (version, commit string, ok bool)
}

// unwatchedRootPoller owns probe-gated authoritative polling for scopes the
// watcher cannot cover: roots missing at startup, coverage lost at runtime,
// and persistent polling dirs. sharedUnwatchedPollCoordinator implements it.
type unwatchedRootPoller interface {
	AddObligation(pollingObligation) error
	RemoveObligation(string) error
	Stop()
}

// newArchivePushUnwatchedPoller builds the archive push-watch polling owner
// for deferred scopes. The watcher's full recovery and rename promotion defer
// unavailable scopes to their polling probes, and the interval push runs a
// plain SyncAll that never tombstones missed deletions, so without this owner
// a deletion lost while a root was unavailable would stay active in the
// archive (and every pushed replica) indefinitely after the root returns.
func newArchivePushUnwatchedPoller(
	ctx context.Context,
	hooks *archivePushWatchHooks,
	engine unwatchedPollSyncer,
) unwatchedRootPoller {
	if hooks != nil && hooks.newUnwatchedPoller != nil {
		return hooks.newUnwatchedPoller(ctx, engine)
	}
	ticker := time.NewTicker(unwatchedPollInterval)
	return newUnwatchedPollCoordinatorWithTicks(
		ctx, engine, ticker.C, ticker.Stop, func(work func()) { work() }, nil,
		time.Now, time.After,
	)
}

func startArchivePushWatcher(
	hooks *archivePushWatchHooks,
	cfg config.Config,
	engine *syncpkg.Engine,
	callback filewatch.WatchCallback,
	options filewatch.WatcherOptions,
) (func(), func(), []string, func(context.Context) error) {
	if hooks != nil && hooks.startWatcher != nil {
		stop, open, unwatched := hooks.startWatcher(cfg, engine, callback, options)
		return stop, open, unwatched, nil
	}
	watcher := startFileWatcher(cfg, cfg.SyncInterval, engine, callback, options)
	return watcher.stop, watcher.openDispatch, watcher.unwatchedDirs, watcher.flushPending
}

func newArchivePushLoop(
	hooks *archivePushWatchHooks,
	label string,
	debounce, interval time.Duration,
	push func(context.Context, pushReason, *filewatch.WatchBatch) error,
) (*pushLoop, func()) {
	if hooks != nil && hooks.newLoop != nil {
		return hooks.newLoop(label, debounce, interval, push)
	}
	loop, ticker := newPushLoopWithLabel(label, debounce, interval, push)
	return loop, ticker.Stop
}

func archivePushWatchWatcherOptions(
	notifyCoverageDegraded func([]string) error, poller unwatchedRootPoller,
) filewatch.WatcherOptions {
	return filewatch.WatcherOptions{
		OnCoverageDegraded: func(roots []string) error {
			// Degraded coverage needs both owners: the poller reconciles
			// the affected roots authoritatively (including tombstoning
			// missed deletions) and the notifier gets the refreshed archive
			// pushed.
			scopes := make([]pollingScope, 0, len(roots))
			for _, r := range roots {
				scopes = append(scopes, pollingScope{Root: r})
			}
			if err := poller.AddObligation(pollingObligation{
				Key: "watcher-fallback", Scopes: scopes,
			}); err != nil {
				return err
			}
			return notifyCoverageDegraded(roots)
		},
		OnPollingRequired: func(obligation filewatch.PollingObligation) error {
			return poller.AddObligation(syncObligationToPoller(obligation))
		},
		OnPollingReleased: poller.RemoveObligation,
	}
}

func completeReplicaWatchPush(
	label, displayName string, res storage.PushResult, reason pushReason,
) error {
	logReplicaWatchPushResult(label, displayName, res, reason)
	if n := res.Vectors.SessionsUncleared; n > 0 {
		log.Printf("%s: %s", label, unclearedVectorsMessage(n,
			"`agentsview replica pg vectors drop <id>` for the same target"))
	}
	if res.Errors > 0 {
		log.Printf("%s: %d session(s) failed to push; will retry", label, res.Errors)
		return fmt.Errorf("%d session(s) failed to push", res.Errors)
	}
	return nil
}

func notifyPushForWatchBatch(
	ctx context.Context, loop *pushLoop, batch filewatch.WatchBatch,
) error {
	if !watchBatchNeedsPushAck(batch) {
		loop.NotifyBatch(batch)
		return nil
	}
	ack := loop.NotifyBatchWithAck(batch)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-ack:
		return err
	}
}

func notifyPushForWatchBatchWithConfig(
	ctx context.Context,
	loop *pushLoop,
	cfg config.Config,
	batch filewatch.WatchBatch,
) error {
	if watchBatchIsAffirmativelyNonData(ctx, cfg, batch) {
		return nil
	}
	return notifyPushForWatchBatch(ctx, loop, batch)
}

type watchPathRelevanceProvider struct {
	provider           parser.Provider
	root               string
	relevanceSupported bool
}

func watchBatchIsAffirmativelyNonData(
	ctx context.Context,
	cfg config.Config,
	batch filewatch.WatchBatch,
) bool {
	if ctx.Err() != nil || len(batch.Paths) == 0 || batch.FullSync ||
		batch.LostEvents || len(batch.ReconcileRoots) > 0 ||
		len(batch.Renames) > 0 {
		return false
	}

	providers, err := configuredWatchPathRelevanceProviders(ctx, cfg)
	if err != nil || len(providers) == 0 {
		return false
	}
	for _, path := range batch.Paths {
		if path == "" {
			return false
		}
		path = absRootPath(path)
		matched := false
		for _, candidate := range providers {
			if !pathWithinRoot(path, candidate.root) {
				continue
			}
			matched = true
			if !candidate.relevanceSupported {
				return false
			}
			relevance, err := parser.ResolveChangedPathRelevance(
				ctx, candidate.provider, parser.ChangedPathRequest{
					Path: path, WatchRoot: candidate.root,
				},
			)
			if err != nil || relevance != parser.ChangedPathNonData {
				return false
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func configuredWatchPathRelevanceProviders(
	ctx context.Context,
	cfg config.Config,
) ([]watchPathRelevanceProvider, error) {
	var found []watchPathRelevanceProvider
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		relevanceSupported := factory.Capabilities().Source.ChangedPathRelevance ==
			parser.CapabilitySupported
		roots := cfg.ResolveDirs(factory.Definition().Type)
		for _, root := range roots {
			if root == "" {
				continue
			}
			root = absRootPath(root)
			if !relevanceSupported {
				found = append(found, watchPathRelevanceProvider{root: root})
				continue
			}
			provider := factory.NewProvider(parser.ProviderConfig{
				Roots: []string{root},
			})
			found = append(found, watchPathRelevanceProvider{
				provider:           provider,
				root:               root,
				relevanceSupported: true,
			})
			// A provider can watch directories outside its configured root,
			// as Codex watches its home directory for the title index. Events
			// there match the provider only through those watch roots.
			watchRoots, err := parser.ResolveWatchRoots(ctx, provider)
			if err != nil {
				return nil, err
			}
			for _, watchRoot := range watchRoots {
				path := absRootPath(watchRoot.Path)
				if path == root {
					continue
				}
				found = append(found, watchPathRelevanceProvider{
					provider:           provider,
					root:               path,
					relevanceSupported: true,
				})
			}
		}
	}
	return found, nil
}

func watchBatchNeedsPushAck(batch filewatch.WatchBatch) bool {
	if batch.FullSync || len(batch.ReconcileRoots) > 0 {
		return true
	}
	for _, rename := range batch.Renames {
		if rename.ItemType != filewatch.ItemIsFile {
			return true
		}
	}
	return false
}

var errNoWritableDaemon = errors.New("no writable agentsview daemon is running; start the agentsview collector or server")

func resolveArchiveWriteBackend(
	ctx context.Context,
	appCfg config.Config,
	intent daemonctl.TransportIntent,
) (archiveWriteBackend, func(), error) {
	if appCfg.HostedRawMode() {
		return nil, nil, config.ErrHostedRawMode
	}
	tr, err := daemonctl.EnsureTransport(
		ctx, &appCfg, intent, 0,
	)
	if err != nil {
		return nil, nil, err
	}
	if tr.Mode == daemonctl.TransportHTTP && !tr.ReadOnly {
		if tr.Runtime != nil && tr.Runtime.NoSync {
			appCfg.NoSync = true
		}
		return daemonArchiveWriteBackend{
			appCfg: appCfg,
			tr:     tr,
		}, func() {}, nil
	}
	if tr.Mode != daemonctl.TransportHTTP && tr.DirectReadOnly {
		return nil, nil, errors.New(
			"local daemon owns the SQLite archive but is not " +
				"responding; refusing to write directly",
		)
	}
	if appCfg.RequireDaemon {
		if tr.Mode == daemonctl.TransportHTTP {
			return nil, nil, fmt.Errorf("daemon at %s is read-only: %w", tr.URL, db.ErrReadOnly)
		}
		return nil, nil, errNoWritableDaemon
	}

	database, writeLock, err := daemonctl.OpenWriteDB(ctx, appCfg)
	if err != nil {
		return nil, nil, err
	}
	backend := &localArchiveWriteBackend{
		appCfg:   appCfg,
		database: database,
	}
	return backend, func() {
		daemonctl.CloseWriteDB(database, writeLock)
	}, nil
}

// requireDaemonSourceSync refuses a daemon-backed watch before it watches
// receiving-host source roots. Archive-only mode is permanent, so retrying
// the daemon's rejection could never succeed.
func requireDaemonSourceSync(ctx context.Context, cfg config.Config) error {
	archiveOnly, err := db.ArchiveOnlyAt(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("reading archive mode: %w", err)
	}
	if archiveOnly {
		return db.ErrArchiveOnly
	}
	return nil
}

type daemonArchiveWriteBackend struct {
	appCfg     config.Config
	tr         daemonctl.Transport
	watchHooks *archivePushWatchHooks
}

// daemonPushHeartbeatInterval bounds how often the daemon-delegated push
// prints an elapsed-time line while waiting. A package var so tests can
// shrink it.
var daemonPushHeartbeatInterval = 30 * time.Second

// startDaemonPushHeartbeat announces that the push runs inside the daemon
// and then prints an elapsed-time line every interval until the returned
// stop func is called. The daemon streams per-session progress once its
// push loop starts, but the phases before it — the daemon-side local sync
// and the remote schema migration — produce no progress events, so without
// a heartbeat a long first push would look hung until the first session
// lands. The caller stops the heartbeat on the first streamed progress
// event; stop is idempotent-unsafe, so wrap it (see daemonPushProgress).
func startDaemonPushHeartbeat(label string) func() {
	return startDaemonPushHeartbeatTo(os.Stdout, label)
}

func startDaemonPushHeartbeatTo(w io.Writer, label string) func() {
	fmt.Fprintf(w, "Pushing to %s via the local daemon...\n", label)
	start := time.Now()
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(daemonPushHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				fmt.Fprintf(w,
					"still pushing to %s via the daemon (%s elapsed)\n",
					label, time.Since(start).Round(time.Second),
				)
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// daemonPushProgress pairs a running heartbeat with a streamed-progress
// renderer: the heartbeat covers the daemon-side phases that emit no
// progress events (local sync, schema migration), and the first streamed
// progress event silences it for good so heartbeat lines never interleave
// with the in-place progress line. A push that waits for another push prints
// one line saying so and keeps the heartbeat. The report that the archive
// was rebuilt also keeps it, since schema migration may follow without
// progress events. A push that waits for a local sync prints a line each time
// the daemon reports the wait. The returned finish func stops the heartbeat
// (if no event ever arrived) and clears the in-place line.
func daemonPushProgress(
	label string, render func(storage.PushProgress),
) (onProgress func(storage.PushProgress), finish func()) {
	stop := startDaemonPushHeartbeat(label)
	var once, waitOnce stdsync.Once
	stopHeartbeat := func() { once.Do(stop) }
	onProgress = func(p storage.PushProgress) {
		switch p.Phase {
		case storage.PushPhaseWaiting:
			waitOnce.Do(func() {
				fmt.Println("Waiting for another push on the daemon to finish...")
			})
			return
		case storage.PushPhaseRebuilt:
			return
		case storage.PushPhaseWaitingForSync:
			fmt.Print("\r\033[K")
			fmt.Println("Waiting for a local sync on the daemon to finish...")
			return
		}
		stopHeartbeat()
		render(p)
	}
	return onProgress, func() {
		stopHeartbeat()
		fmt.Print("\r\033[K")
	}
}

func (b daemonArchiveWriteBackend) ReplicaPush(
	ctx context.Context,
	backend storage.Replica,
	target storage.ConfiguredReplica,
	cfg ReplicaPushConfig,
	projects []string,
	excludeProjects []string,
) (storage.PushResult, error) {
	if cfg.Embed {
		return storage.PushResult{}, errEmbedNeedsLocalArchive
	}
	operation, err := query.ReplicaPushOperation(backend.Name())
	if err != nil {
		return storage.PushResult{}, err
	}
	renderProgress := newReplicaPushProgressPrinter()
	if cfg.Health != nil {
		baseRender := renderProgress
		renderProgress = func(p storage.PushProgress) {
			cfg.Health.progress(p)
			baseRender(p)
		}
	}
	onProgress, finish := daemonPushProgress(
		backend.DisplayName(), renderProgress,
	)
	defer finish()
	request := apiclient.DaemonPushRequest{
		Full:            cfg.Full,
		Projects:        projects,
		ExcludeProjects: excludeProjects,
		Replica: &apiclient.DaemonReplicaTarget{
			URL:           target.Target.URL,
			Schema:        new(target.Target.Schema),
			MachineName:   target.Target.MachineName,
			AllowInsecure: new(target.Target.AllowInsecure),
			PushVectors:   new(target.Target.PushVectors),
			PushBatchSize: new(int64(target.Target.PushBatchSize)),
		},
		SyncStateTarget:                new(target.SyncStateTarget()),
		MigrateLegacySyncState:         new(target.MigrateLegacySyncState()),
		NoVectors:                      new(cfg.NoVectors),
		ScopeVectorsToChangedSessions:  new(cfg.ScopeVectorsToChangedSessions),
		LastReconciledVectorGeneration: new(cfg.LastReconciledVectorGeneration),
	}
	if cfg.NoSourceSync {
		request.NoSourceSync = new(true)
	}
	return query.PostDaemonPush[storage.PushResult](
		ctx, b.tr, b.appCfg.AuthToken, operation, request, onProgress,
	)
}

func (b daemonArchiveWriteBackend) ReplicaPushWatch(
	ctx context.Context,
	backend storage.Replica,
	target storage.ConfiguredReplica,
	cfg ReplicaPushConfig,
	projects []string,
	exclude []string,
	debounce time.Duration,
	interval time.Duration,
) error {
	if cfg.Embed {
		return errEmbedNeedsLocalArchive
	}
	if err := requireDaemonSourceSync(ctx, b.appCfg); err != nil {
		return err
	}
	debounce, interval = watchTimings(debounce, interval)
	pushWriter := b.watchPushWriter()
	label := backend.Name() + " watch"
	vectors := newVectorReconcile()
	ready := false
	push := func(
		pctx context.Context, reason pushReason, full bool,
		batch *filewatch.WatchBatch,
	) error {
		cfg.Health.start()
		err := vectors.push(
			label, backend.DisplayName(), reason, full,
			func(opts storage.PushOptions) (storage.PushResult, error) {
				pushCfg := cfg
				pushCfg.Full = full
				pushCfg.NoSourceSync = ready && reason == reasonArchiveChange
				pushCfg.ScopeVectorsToChangedSessions = opts.ScopeVectorsToChangedSessions
				pushCfg.LastReconciledVectorGeneration = opts.LastReconciledVectorGeneration
				if b.watchHooks != nil && b.watchHooks.replicaPush != nil {
					return b.watchHooks.replicaPush(pctx, reason, pushCfg)
				}
				writer, cleanup, err := pushWriter(pctx)
				if err != nil {
					return storage.PushResult{}, storage.PushNotStartedError{Err: err}
				}
				defer cleanup()
				return writer.ReplicaPush(
					pctx, backend, target, pushCfg, projects, exclude,
				)
			},
		)
		cfg.Health.finish(err)
		if err == nil {
			ready = true
		}
		return err
	}
	return archivePushWatch{
		hooks:              b.watchHooks,
		appCfg:             b.appCfg,
		label:              label,
		debounce:           debounce,
		interval:           interval,
		full:               cfg.Full,
		push:               push,
		startNotifications: b.startArchiveNotifications,
		wake:               cfg.LifecycleWake,
	}.run(ctx)
}

// watchPushWriter returns the writer source for one daemon watch. The first
// push reuses the connection the watch started with when one was resolved at
// startup. Every later push, including retries after a deferred startup or a
// failed push, resolves the archive owner again, because the daemon may have
// restarted or upgraded on another address.
func (b daemonArchiveWriteBackend) watchPushWriter() func(
	context.Context,
) (archiveWriteBackend, func(), error) {
	var used atomic.Bool
	if b.tr.URL == "" {
		used.Store(true)
	}
	return func(ctx context.Context) (archiveWriteBackend, func(), error) {
		if used.CompareAndSwap(false, true) {
			return b, func() {}, nil
		}
		// Avoid sending HTTP probes to a live incompatible temporary daemon so
		// repeated watch retries do not reset its idle shutdown timer.
		if rt, compatErr := runtimestate.LiveIncompatibleTemporaryDaemon(ctx, b.appCfg.DataDir); compatErr != nil {
			return nil, nil, &daemonctl.LongLivedCompatibilityError{
				Cause:       compatErr,
				DaemonAhead: daemonctl.DaemonRuntimeAhead(rt),
			}
		}
		return resolveArchiveWriteBackend(ctx, b.appCfg, daemonctl.IntentLongLived)
	}
}

// watchTimings applies the default debounce and floor interval.
func watchTimings(debounce, interval time.Duration) (time.Duration, time.Duration) {
	if debounce <= 0 {
		debounce = defaultWatchDebounce
	}
	if interval <= 0 {
		interval = defaultWatchInterval
	}
	return debounce, interval
}

type localArchiveWriteBackend struct {
	appCfg        config.Config
	database      *archivedb.DB
	ensurePricing func(context.Context, *archivedb.DB) error
	watchHooks    *archivePushWatchHooks
}

func (b *localArchiveWriteBackend) ensureCurrentPricing(
	ctx context.Context,
) error {
	if b.ensurePricing != nil {
		return b.ensurePricing(ctx, b.database)
	}
	return pricingrefresh.EnsureCurrent(ctx, b.database)
}

func (b *localArchiveWriteBackend) newReplicaPusher(
	backend storage.Replica,
	connect func(context.Context) (storage.Pusher, error),
) *replicaPusher {
	return &replicaPusher{
		label:       backend.Name() + " watch",
		displayName: backend.DisplayName(),
		session: archivepush.ReplicaSession{
			Connect:       connect,
			EnsurePricing: b.ensureCurrentPricing,
		},
		vectors: newVectorReconcile(),
	}
}

func (b *localArchiveWriteBackend) ReplicaPush(
	ctx context.Context,
	backend storage.Replica,
	target storage.ConfiguredReplica,
	cfg ReplicaPushConfig,
	projects []string,
	excludeProjects []string,
) (storage.PushResult, error) {
	if err := b.database.RequireSourceSync(ctx); err != nil {
		return storage.PushResult{}, err
	}
	var embedder *replicaEmbedder
	if cfg.Embed {
		var err error
		if embedder, err = newReplicaEmbedder(b.appCfg, backend, target, b.database); err != nil {
			return storage.PushResult{}, err
		}
		embedder.buildOnPrepare = true
		embedder.out = os.Stdout
		defer vectors.CloseVectorPushSource(embedder)
		// Adopt the published recipe before the local sync, so a missing
		// or ambiguous recipe fails before any session work.
		if err := embedder.resolve(ctx); err != nil {
			return storage.PushResult{}, err
		}
	}
	var vectorSource storage.VectorPushSource
	if embedder != nil {
		vectorSource = embedder
	} else {
		vectorSource = replicaVectorPushSource(b.appCfg, target, cfg)
		defer vectors.CloseVectorPushSource(vectorSource)
	}
	session := archivepush.ReplicaSession{
		Connect: func(c context.Context) (storage.Pusher, error) {
			cli.ApplyClassifierConfig(b.appCfg)
			if err := configureFrictionSeatPatterns(b.appCfg, b.database); err != nil {
				return nil, err
			}
			return backend.NewPusher(
				c, target.Target, b.database,
				replicaPusherOptions(target, projects, excludeProjects, vectorSource),
			)
		},
		EnsurePricing: b.ensureCurrentPricing,
		OnStage:       printReplicaPushStage(backend.DisplayName()),
	}
	defer session.Close()
	// Connect before the local sync so an unreachable replica fails before
	// discovery and the file scan. The push reuses this connection.
	if err := session.Open(ctx); err != nil {
		return storage.PushResult{}, storage.PushNotStartedError{Err: err}
	}

	didResync, err := runLocalSyncAuthoritative(
		ctx, b.appCfg, b.database, cfg.Full,
	)
	if err != nil {
		return storage.PushResult{}, err
	}
	if storage.StoresFriction(backend) {
		backfillFrictionBeforePush(ctx, b.appCfg, b.database)
	}
	if err := ctx.Err(); err != nil {
		return storage.PushResult{}, err
	}
	printer := newReplicaPushProgressPrinter()
	result, err := session.Push(ctx, storage.PushOptions{
		Full:                           cfg.Full || didResync,
		RewriteUnchanged:               cfg.Full,
		ScopeVectorsToChangedSessions:  cfg.ScopeVectorsToChangedSessions,
		LastReconciledVectorGeneration: cfg.LastReconciledVectorGeneration,
	}, func(p storage.PushProgress) {
		cfg.Health.progress(p)
		printer(p)
	})
	fmt.Print("\r\033[K")
	return result, err
}

// printReplicaPushStage reports each replica push stage on stdout, with the
// time the connect and schema stages took.
func printReplicaPushStage(display string) func(archivepush.Stage) func() {
	return func(stage archivepush.Stage) func() {
		start := time.Now()
		elapsed := func() time.Duration {
			return time.Since(start).Round(time.Millisecond)
		}
		switch stage {
		case archivepush.StageConnect:
			fmt.Printf("Connecting to %s...\n", display)
			return func() {
				fmt.Printf("Connected to %s in %s\n", display, elapsed())
			}
		case archivepush.StageSchema:
			fmt.Printf("Preparing %s schema...\n", display)
			return func() {
				fmt.Printf("%s schema ready in %s\n", display, elapsed())
			}
		case archivepush.StagePush:
			fmt.Printf("Starting %s push...\n", display)
		}
		return nil
	}
}

func (b *localArchiveWriteBackend) ReplicaPushWatch(
	ctx context.Context,
	backend storage.Replica,
	target storage.ConfiguredReplica,
	cfg ReplicaPushConfig,
	projects []string,
	exclude []string,
	debounce time.Duration,
	interval time.Duration,
) error {
	debounce, interval = watchTimings(debounce, interval)
	var hosts []config.RemoteHost
	if backend.Name() == "pg" {
		if err := b.appCfg.ValidateAutomaticRemoteHosts(); err != nil {
			return err
		}
		for _, host := range b.appCfg.RemoteHosts {
			if host.Interval > 0 {
				hosts = append(hosts, host)
			}
		}
	}
	var embedder *replicaEmbedder
	var emitter syncpkg.Emitter
	if cfg.Embed {
		var err error
		if embedder, err = newReplicaEmbedder(b.appCfg, backend, target, b.database); err != nil {
			return err
		}
		embedder.resolveRetry = interval
		emitter = embedder
	}
	engine, err := b.startWatchEngine(ctx, emitter)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer engine.Close()

	name := backend.Name()
	var pusher *replicaPusher
	if b.watchHooks != nil && b.watchHooks.newReplicaPusher != nil {
		pusher = b.watchHooks.newReplicaPusher(engine)
		if embedder != nil {
			defer vectors.CloseVectorPushSource(embedder)
		}
	} else {
		// One vectors.db adapter for the watch loop's lifetime: connect runs on
		// every reconnect, and a fresh source per reconnect would leak the
		// previous one's memoized read-only handle (the pusher never closes
		// its source). The adapter is designed for reuse — it reopens lazily
		// after transient failures.
		var vectorSource storage.VectorPushSource
		if embedder != nil {
			vectorSource = embedder
		} else {
			vectorSource = replicaVectorPushSource(b.appCfg, target, cfg)
		}
		defer vectors.CloseVectorPushSource(vectorSource)
		pusher = b.newReplicaPusher(
			backend,
			func(c context.Context) (storage.Pusher, error) {
				cli.ApplyClassifierConfig(b.appCfg)
				if err := configureFrictionSeatPatterns(b.appCfg, b.database); err != nil {
					return nil, err
				}
				return backend.NewPusher(
					c, target.Target, b.database,
					replicaPusherOptions(target, projects, exclude, vectorSource),
				)
			},
		)
	}
	if storage.StoresFriction(backend) {
		pusher.session.FrictionReview = engine
	}
	pusher.vectors.fullPending = cfg.Full
	pusher.vectors.rewritePending = cfg.Full
	if cfg.Health != nil {
		pusher.onProgress = cfg.Health.progress
	}
	defer pusher.session.Close()

	fmt.Printf(
		"agentsview %s watch: pushing to %s as %q "+
			"(debounce %s, floor %s)\n",
		name, backend.DisplayName(), target.Target.MachineName, debounce, interval,
	)

	push := func(c context.Context, r pushReason, full bool) error {
		if embedder != nil && r != reasonShutdown {
			// The embedder's scheduler state belongs to the push loop, which
			// runs every push, so it starts the scheduler there.
			embedder.ensureScheduler(ctx)
		}
		cfg.Health.start()
		err := pusher.push(c, r, full)
		cfg.Health.finish(err)
		if err == nil && cfg.OnPushSuccess != nil {
			cfg.OnPushSuccess(c)
		}
		return err
	}
	watch := archivePushWatch{
		hooks:    b.watchHooks,
		appCfg:   b.appCfg,
		engine:   engine,
		database: b.database,
		label:    name + " watch",
		debounce: debounce,
		interval: interval,
		full:     cfg.Full,
		push:     ignoreWatchBatch(push),
		wake:     cfg.LifecycleWake,
	}
	if len(hosts) > 0 {
		fullPulls := new(remoteFullPulls)
		watch.startupSync = pgWatchStartupSync(b.appCfg, b.database, hosts, fullPulls)
		watch.startRemotes = func(ctx context.Context, loop *pushLoop) {
			emitter := syncpkg.NotifyTeeEmitter{Notify: loop.NotifyDirty}
			if embedder != nil {
				emitter.Primary = embedder
			}
			var workers stdsync.WaitGroup
			for _, host := range hosts {
				workers.Go(func() {
					attempt := scheduledRemoteAttempt(ctx, b.appCfg, b.database, engine, host, fullPulls)
					runRemoteHostSyncLoop(ctx, host.Host, host.Interval, notifyPartialRemote(attempt, emitter), emitter, nil, nil)
				})
			}
			workers.Wait()
		}
	}
	return watch.run(ctx)
}

// scheduledRemoteAttempt is one watcher pull of host: the HTTP cleanup registry
// first, then the host's fixed timeout, so waiting for other pulls is never
// charged. The pull is full while fullPulls still holds a request for host.
func scheduledRemoteAttempt(ctx context.Context, cfg config.Config, database *archivedb.DB, engine *syncpkg.Engine, host config.RemoteHost, fullPulls *remoteFullPulls) func() (bool, error) {
	return remoteHostSyncFunc(engine.WithRemoteSignals(ctx), cfg, database, engine, host, fullPulls.run(runBackgroundRemoteSync))
}

func notifyPartialRemote(attempt func() (bool, error), emitter syncpkg.Emitter) func() (bool, error) {
	return func() (bool, error) {
		changed, err := attempt()
		if changed && err != nil {
			emitter.Emit("sessions")
		}
		return changed, err
	}
}

// remoteFullPulls tracks push-watcher hosts that still owe a full pull after a
// rebuild until that full pull succeeds.
type remoteFullPulls struct {
	mu      stdsync.Mutex
	pending map[string]bool
}

func (p *remoteFullPulls) request(hosts []config.RemoteHost) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = make(map[string]bool, len(hosts))
	}
	for _, host := range hosts {
		p.pending[host.Host] = true
	}
}

func (p *remoteFullPulls) run(run remoteSyncRunner) remoteSyncRunner {
	return func(ctx context.Context, cfg config.Config, database *archivedb.DB, host config.RemoteHost, full bool) (remotesync.SyncStats, error) {
		p.mu.Lock()
		full = full || p.pending[host.Host]
		p.mu.Unlock()
		stats, err := run(ctx, cfg, database, host, full)
		if err == nil && full {
			p.mu.Lock()
			delete(p.pending, host.Host)
			p.mu.Unlock()
		}
		return stats, err
	}
}

// startWatchEngine prepares a watch that owns the archive and returns the sync
// engine that writes it.
func (b *localArchiveWriteBackend) startWatchEngine(
	ctx context.Context, emitter syncpkg.Emitter,
) (*syncpkg.Engine, error) {
	if err := b.database.RequireSourceSync(ctx); err != nil {
		return nil, err
	}
	if err := checkDeploymentSessionAccess(ctx, b.appCfg, os.Stderr); err != nil {
		return nil, err
	}
	for _, def := range parser.Registry {
		if !b.appCfg.IsUserConfigured(def.Type) {
			continue
		}
		warnMissingDirs(b.appCfg.ResolveDirs(def.Type), string(def.Type))
	}
	cleanResyncTemp(b.appCfg.DBPath)
	cfg := syncutil.EngineConfig(b.appCfg)
	cfg.Emitter = emitter
	return syncpkg.NewEngine(ctx, b.database, cfg), nil
}

// ignoreWatchBatch adapts a local owner's pusher to the watch loop. A local
// owner syncs each watcher batch before it queues a push, so the push needs
// only the archive.
func ignoreWatchBatch(
	push func(context.Context, pushReason, bool) error,
) func(context.Context, pushReason, bool, *filewatch.WatchBatch) error {
	return func(ctx context.Context, reason pushReason, full bool, _ *filewatch.WatchBatch) error {
		return push(ctx, reason, full)
	}
}

func runPGWatchStartupSync(
	ctx context.Context,
	engine *syncpkg.Engine,
	full bool,
) (bool, error) {
	didResync := false
	stats, err := engine.SyncThenRun(ctx, full, nil,
		func(forceFull bool) error {
			didResync = forceFull
			return nil
		})
	if err != nil {
		return false, err
	}
	if !stats.AuthoritativeDiscoveryComplete() {
		return didResync, errors.New("startup sync discovery incomplete")
	}
	if !stats.ProcessingComplete() {
		return didResync, errors.New("startup sync processing incomplete")
	}
	return didResync, nil
}

// replicaPusherOptions scopes one push session to the target's sync-state
// keys and the effective project filters.
func replicaPusherOptions(
	target storage.ConfiguredReplica,
	projects, excludeProjects []string,
	vectorSource storage.VectorPushSource,
) storage.PusherOptions {
	return storage.PusherOptions{
		Projects:               projects,
		ExcludeProjects:        excludeProjects,
		SyncStateTarget:        target.SyncStateTarget(),
		MigrateLegacySyncState: target.MigrateLegacySyncState(),
		VectorSource:           vectorSource,
	}
}
