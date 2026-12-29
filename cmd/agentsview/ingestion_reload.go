package main

import (
	"context"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/cli/rawsynccmd"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

const ingestionWaitBudget = 2 * time.Second

// readFlushMinGap is the shortest time between syncs started for readers.
const readFlushMinGap = time.Second

// readLiveHold is how long an archive read keeps the watcher at its live
// interval, as an open web UI does. A burst of reads then finds changes
// synced in the background and skips the catch-up wait; only the first read
// after a quiet stretch waits.
const readLiveHold = 2 * time.Minute

// collectionPaused is the gap that keeps background polling from running.
const collectionPaused = time.Duration(math.MaxInt64)

var errIngestionStopped = errors.New("daemon ingestion is shutting down")

// daemonIngestion owns the daemon parts that follow the configured session
// providers: the sync engine's provider set, the file watcher, unwatched-root
// polling, and the live activity poller. Reload applies newly saved provider
// settings to all of them without restarting the daemon.
type daemonIngestion struct {
	ctx         context.Context
	engine      *agentsync.Engine
	database    *archivedb.DB
	idleTracker *server.IdleTracker
	// load rebuilds the configuration the same way daemon startup and the
	// sync workers do: defaults, config file, environment, then serve flags.
	load func() (config.Config, error)
	cfg  atomic.Pointer[config.Config]
	// syncInterval is shared by every watcher generation, so a shorter
	// interval requested by the server survives provider reloads. While
	// nothing holds it, the watcher syncs at the background interval.
	syncInterval filewatch.IntervalOverride
	// attached drains configured archive sources after an idle pause.
	attached *archivesource.Manager
	// rawSync uploads from the same session folders. Nil when it is off.
	rawSync *rawsynccmd.DaemonRawSync
	// scheduled runs the periodic reconciliation pass. A pause that skipped
	// one runs it when the pause ends.
	scheduled func(context.Context)

	// applyMu serializes applications of saved settings.
	applyMu sync.Mutex
	// mu guards the fields below.
	mu              sync.Mutex
	watchers        *ingestionWatchers
	watchersStarted bool
	pendingRetries  []filewatch.WatchBatch
	dispatchOpen    bool
	live            *liveActivity
	stopped         bool
	applying        sync.WaitGroup
	// refreshing maps a session to the end of its running selected-session
	// refresh, which readers during startup catch-up share.
	refreshing map[string]chan struct{}
	// paused holds watcher dispatch and polling after client inactivity. The
	// watcher stays attached and keeps collecting changed paths.
	paused bool
	// pending marks an archive that has not yet synced what a pause collected.
	pending bool
	// sourcesChangedAt is when a settings reload last changed the session
	// sources. A replacement watcher sees only later changes, so sessions
	// already under a newly added root wait for a full pass.
	sourcesChangedAt time.Time
	// missedScheduled records a periodic pass skipped during the pause.
	missedScheduled bool
	catchup         chan struct{}
	catchupDeadline time.Time
	// catchupBudget is how long readers wait on a catch-up they share.
	catchupBudget time.Duration
	lastCatchup   time.Time
	liveEnabled   bool
	// readHold is how long a read keeps the live interval held. The hold
	// lasts until readHoldUntil; readHoldTimer releases it after that.
	readHold        time.Duration
	readHoldUntil   time.Time
	readHoldTimer   *time.Timer
	readHoldRelease func()
	// startWatchersFn overrides startWatchers in tests to synchronize watcher
	// installation with concurrent startup or foreground syncs.
	startWatchersFn       func(config.Config) *ingestionWatchers
	catchupOnOpen         bool
	skipStartupCatchup    bool
	watcherCatchupPending bool
}

// ingestionWatchers is one generation of change detection for a fixed
// provider set.
type ingestionWatchers struct {
	stopWatcher   func()
	openDispatch  func()
	pauseDispatch func()
	queueRetry    func(filewatch.WatchBatch)
	flushPending  func(context.Context) error
	flushRetry    func(context.Context) error
	poller        *sharedUnwatchedPollCoordinator
}

func (w *ingestionWatchers) stop() {
	// Stop the watcher first so it cannot hand the poller new obligations.
	w.stopWatcher()
	w.poller.Stop()
}

func newDaemonIngestion(
	ctx context.Context,
	cfg config.Config,
	engine *agentsync.Engine,
	database *archivedb.DB,
	idleTracker *server.IdleTracker,
	load func() (config.Config, error),
) *daemonIngestion {
	d := newDaemonIngestionDeferred(ctx, cfg, engine, database, idleTracker, load)
	d.watchersStarted = true
	d.watchers = d.startWatchers(cfg)
	return d
}

// newDaemonIngestionDeferred constructs daemonIngestion without running the
// recursive filesystem watch walk before HTTP listen. Call StartWatchers after
// the HTTP server is ready.
func newDaemonIngestionDeferred(
	ctx context.Context,
	cfg config.Config,
	engine *agentsync.Engine,
	database *archivedb.DB,
	idleTracker *server.IdleTracker,
	load func() (config.Config, error),
) *daemonIngestion {
	d := &daemonIngestion{
		ctx:           ctx,
		engine:        engine,
		database:      database,
		idleTracker:   idleTracker,
		load:          load,
		readHold:      readLiveHold,
		catchupBudget: ingestionWaitBudget,
	}
	d.cfg.Store(&cfg)
	return d
}

// StartWatchers registers filesystem watchers and unwatched-root polling in the
// background so recursive directory walks never delay HTTP readiness.
func (d *daemonIngestion) StartWatchers() {
	d.mu.Lock()
	if d.stopped || d.watchersStarted {
		d.mu.Unlock()
		return
	}
	finish, ok := d.idleTracker.BeginWork()
	if !ok {
		d.mu.Unlock()
		return
	}
	d.watchersStarted = true
	d.watcherCatchupPending = !d.skipStartupCatchup
	d.mu.Unlock()
	d.applying.Go(func() {
		defer finish()
		d.applyMu.Lock()
		defer d.applyMu.Unlock()
		d.mu.Lock()
		if d.stopped || d.watchers != nil {
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		startFn := d.startWatchers
		if d.startWatchersFn != nil {
			startFn = d.startWatchersFn
		}
		watchers := startFn(d.Config())
		d.mu.Lock()
		if d.stopped || d.watchers != nil {
			d.mu.Unlock()
			watchers.stop()
			return
		}
		// Queue a catch-up full sync once watch registration finishes so files
		// written after a directory was scanned and before its watch attached
		// are not missed. Live changes can run immediately, but the full scan
		// must not race startup to reparse the archive.
		if !d.skipStartupCatchup {
			if d.dispatchOpen && d.engine.StartupAttemptFinished() {
				if watchers.queueRetry != nil {
					watchers.queueRetry(filewatch.WatchBatch{FullSync: true})
				}
			} else {
				d.catchupOnOpen = true
			}
		}
		d.installWatchersLocked(watchers, false)
		d.mu.Unlock()
	})
}

// SkipDeferredWatcherCatchup prevents the post-registration catch-up batch from
// overwriting an incomplete or aborted startup sync's status when dispatch opens.
func (d *daemonIngestion) SkipDeferredWatcherCatchup() {
	d.mu.Lock()
	d.skipStartupCatchup = true
	d.catchupOnOpen = false
	d.watcherCatchupPending = false
	d.mu.Unlock()
}

// SyncIntervalOverride returns the override that can shorten the minimum
// interval between watcher-triggered syncs.
func (d *daemonIngestion) SyncIntervalOverride() *filewatch.IntervalOverride {
	return &d.syncInterval
}

// Config returns the configuration whose provider set the daemon currently
// runs.
func (d *daemonIngestion) Config() config.Config {
	return *d.cfg.Load()
}

// OpenWatcherDispatch lets the current watcher, and every later replacement,
// deliver change batches. Startup calls it again after the first attempt
// to release the deferred full scan.
func (d *daemonIngestion) OpenWatcherDispatch() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dispatchOpen = true
	if d.catchupOnOpen && !d.skipStartupCatchup && d.watchers != nil && d.engine.StartupAttemptFinished() {
		d.catchupOnOpen = false
		if d.watchers.queueRetry != nil {
			d.watchers.queueRetry(filewatch.WatchBatch{FullSync: true})
		}
	}
	if !d.paused && d.watchers != nil {
		d.watchers.openDispatch()
	}
}

// QueueRestoredSession feeds the source file of a restored local session
// through the watcher, because a sync that ran while the session was in Trash
// can have counted the file's current state as seen. Sessions without a file of
// their own, such as rows of a shared database, are left to ordinary sync.
func (d *daemonIngestion) QueueRestoredSession(ctx context.Context, id string) {
	if host, _ := parser.StripHostPrefix(id); host != "" {
		return
	}
	def, ok := parser.AgentByPrefix(id)
	if !ok {
		return
	}
	path := d.database.GetSessionFilePath(ctx, id)
	if !filepath.IsAbs(path) || path != filepath.Clean(path) {
		return
	}
	for _, root := range d.engine.ReconciliationRootsForAgent(string(def.Type)) {
		if !filepath.IsAbs(root) || !pathWithinRoot(path, filepath.Clean(root)) {
			continue
		}
		// Discovery supports symlinked project directories, but do not follow
		// a symlinked session file or queue a missing source for deletion.
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() {
			d.QueueWatchRetry(filewatch.WatchBatch{Paths: []string{path}})
		}
		return
	}
}

// QueueWatchRetry hands a batch to the current watcher's retry queue.
func (d *daemonIngestion) QueueWatchRetry(batch filewatch.WatchBatch) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for {
		if d.stopped {
			return false
		}
		watchers := d.watchers
		if watchers == nil {
			d.pendingRetries = append(d.pendingRetries, batch)
			return false
		}
		if watchers.queueRetry == nil {
			return false
		}
		d.mu.Unlock()
		watchers.queueRetry(batch)
		d.mu.Lock()
		if d.stopped {
			return false
		}
		if d.watchers == watchers {
			return true
		}
	}
}

// FlushPending acknowledges fresh work from the current watcher generation.
//
// It ends an idle pause, because its caller needs the collected changes now:
// an attached-archive import flushes first so the archive it imports into is
// current. Ending the pause here, not before a manual sync starts, keeps the
// collected changes from competing with that sync for the sync lock.
func (d *daemonIngestion) FlushPending(ctx context.Context) error {
	d.mu.Lock()
	watchers, stopped := d.watchers, d.stopped
	if !stopped {
		d.endPauseLocked()
	}
	d.mu.Unlock()
	if stopped {
		return errIngestionStopped
	}
	if watchers == nil {
		return nil
	}
	return watchers.flushPending(ctx)
}

// StartLiveActivity starts polling live agent processes for the current
// provider set. Reloads restart it with the new set.
func (d *daemonIngestion) StartLiveActivity() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.liveEnabled = true
	if d.stopped || d.live != nil {
		return
	}
	d.live = startLiveActivityPoller(
		d.ctx, d.Config(), d.database, d.engine, d.idleTracker, d.collectionGap,
	)
}

// collectionGap is the shortest time a background poller may leave between
// passes. It follows the watcher's minimum interval: the background sync
// interval while nobody holds a live interval, the shorter of sync_interval
// and the held interval while someone does, and collectionPaused during an
// idle pause.
func (d *daemonIngestion) collectionGap() time.Duration {
	d.mu.Lock()
	paused := d.paused
	d.mu.Unlock()
	if paused {
		return collectionPaused
	}
	cfg := d.Config()
	gap := cfg.BackgroundSyncFloor()
	if held := d.syncInterval.Value(); held > 0 {
		gap = min(gap, held, cfg.SyncInterval)
	}
	return gap
}

// Active admits scheduled work while collection is not paused.
func (d *daemonIngestion) Active() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.stopped && !d.paused
}

func (d *daemonIngestion) Pending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pending
}

// setScheduled installs the periodic pass that a pause may owe.
func (d *daemonIngestion) setScheduled(run func(context.Context)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.scheduled = run
}

// AdmitScheduled reports whether the periodic pass may run now. A pass turned
// away by a pause is owed when the pause ends.
func (d *daemonIngestion) AdmitScheduled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return false
	}
	if d.paused {
		d.missedScheduled = true
		return false
	}
	return true
}

// Suspend pauses collection after client inactivity. The watcher stays
// attached and keeps the set of changed paths, so the next reader syncs those
// paths instead of rediscovering every source. Nothing syncs or polls until
// then. An in-flight catch-up keeps collection running.
func (d *daemonIngestion) Suspend() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped || d.paused || d.catchup != nil {
		return
	}
	d.paused, d.pending = true, true
	if d.watchers != nil {
		d.watchers.pauseDispatch()
	}
}

// EnsureFresh brings the archive up to date for a reader. It ends an idle
// pause, and while the background interval is holding changes back it syncs
// them first. Readers share one catch-up and its wait deadline. Each read
// also holds the live interval for readHold, so the watcher syncs later
// changes in the background and the reads that follow do not wait. Readers
// do not wait for catch-up while a blocking search index repair is pending.
func (d *daemonIngestion) EnsureFresh(ctx context.Context) bool {
	finish, ok := d.idleTracker.BeginWork()
	if !ok {
		return false
	}
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		finish()
		return false
	}
	done, started := d.catchup, false
	// The flush check comes before the hold, which would otherwise hide the
	// changes the background interval held back.
	if done == nil && (d.pending || d.readFlushDueLocked()) {
		done, started = d.registerCatchupLocked(), true
		d.applying.Go(func() {
			defer finish()
			_ = d.catchUp(d.ctx, false, false) // catchUp logs its own failure
			d.finishCatchup(done)
		})
	}
	d.extendReadHoldLocked()
	if done == nil {
		d.mu.Unlock()
		finish()
		return true
	}
	deadline := d.catchupDeadline
	d.mu.Unlock()
	if !started {
		finish()
	}
	if d.database.BlockingSearchRepairPending() {
		return false
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	select {
	case <-waitCtx.Done():
		return false
	case <-done:
		return !d.Pending()
	}
}

// RefreshSessionDuringStartupCatchup refreshes a session until startup and the
// watcher registration catch-up complete. A request that gives up after its
// budget leaves the daemon's refresh running for the next read.
func (d *daemonIngestion) RefreshSessionDuringStartupCatchup(ctx context.Context, sessionID string) {
	d.mu.Lock()
	pending := !d.stopped && (!d.engine.StartupReconciled() || d.watcherCatchupPending)
	d.mu.Unlock()
	if !pending || d.database.NeedsResync() {
		return
	}
	upgrade, err := d.database.ScopedUpgradePending(ctx)
	if err != nil || upgrade {
		return
	}
	done := d.sessionRefresh(sessionID)
	if done == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, ingestionWaitBudget)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-done:
	}
}

// sessionRefresh returns the channel closed when the session's refresh ends,
// starting one on the daemon context unless one is already running.
func (d *daemonIngestion) sessionRefresh(sessionID string) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if done, ok := d.refreshing[sessionID]; ok {
		return done
	}
	finish, ok := d.idleTracker.BeginWork()
	if !ok || d.stopped {
		if ok {
			finish()
		}
		return nil
	}
	done := make(chan struct{})
	if d.refreshing == nil {
		d.refreshing = map[string]chan struct{}{}
	}
	d.refreshing[sessionID] = done
	d.applying.Go(func() {
		defer finish()
		_ = d.engine.RefreshSessionWithSubagentsContext(d.ctx, sessionID)
		d.mu.Lock()
		delete(d.refreshing, sessionID)
		d.mu.Unlock()
		close(done)
	})
	return done
}

// readFlushDueLocked reports whether a read should sync the changes the
// watcher holds. That applies once startup has opened dispatch and only while
// the background interval is what holds them: a live interval already syncs
// as often as a read would. Reads start a sync no more often than a live
// watcher does.
func (d *daemonIngestion) readFlushDueLocked() bool {
	if !d.dispatchOpen || d.syncInterval.Value() > 0 {
		return false
	}
	cfg := d.Config()
	if cfg.BackgroundSyncFloor() <= cfg.SyncInterval {
		return false
	}
	return time.Since(d.lastCatchup) >= max(cfg.SyncInterval, readFlushMinGap)
}

// extendReadHoldLocked holds the live interval until readHold from now.
func (d *daemonIngestion) extendReadHoldLocked() {
	d.readHoldUntil = time.Now().Add(d.readHold)
	if d.readHoldTimer != nil {
		return
	}
	d.readHoldRelease = d.syncInterval.Hold(filewatch.LiveInterval)
	d.readHoldTimer = time.AfterFunc(d.readHold, d.expireReadHold)
}

// expireReadHold releases the read hold once no read has extended it for
// readHold. A read that extended it re-arms the timer for the remainder.
func (d *daemonIngestion) expireReadHold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.readHoldTimer == nil {
		return
	}
	if left := time.Until(d.readHoldUntil); left > 0 {
		d.readHoldTimer.Reset(left)
		return
	}
	d.releaseReadHoldLocked()
}

func (d *daemonIngestion) releaseReadHoldLocked() {
	if d.readHoldTimer == nil {
		return
	}
	d.readHoldTimer.Stop()
	d.readHoldRelease()
	d.readHoldTimer, d.readHoldRelease = nil, nil
}

// endPauseLocked reopens watcher delivery after an idle pause. Delivery stays
// closed until startup has opened it.
func (d *daemonIngestion) endPauseLocked() {
	d.paused = false
	if d.dispatchOpen && d.watchers != nil {
		d.watchers.openDispatch()
	}
}

func (d *daemonIngestion) finishCatchup(done chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.catchup = nil
	close(done)
}

func (d *daemonIngestion) registerCatchupLocked() chan struct{} {
	d.catchup, d.catchupDeadline = make(chan struct{}), time.Now().Add(d.catchupBudget)
	return d.catchup
}

// RecordFullSync counts a completed discovery pass toward the read interval.
// An idle pause or a catch-up already in progress still takes precedence.
func (d *daemonIngestion) RecordFullSync() {
	d.mu.Lock()
	d.lastCatchup = time.Now()
	d.mu.Unlock()
}

func (d *daemonIngestion) foregroundSync(runner server.LocalSyncRunner) server.LocalSyncRunner {
	if d == nil {
		return runner
	}
	return func(ctx context.Context, progress func(agentsync.Progress)) (agentsync.SyncStats, error) {
		d.mu.Lock()
		if !d.pending || d.stopped {
			d.mu.Unlock()
			stats, err := runner(ctx, progress)
			if err == nil && stats.ProcessingComplete() {
				d.RecordFullSync()
			}
			return stats, err
		}
		if d.catchup == nil {
			done := d.registerCatchupLocked()
			defer d.finishCatchup(done)
		}
		// The pause holds until the runner's full pass finishes. A pass
		// that imports attached archives ends it through FlushPending.
		d.mu.Unlock()
		stats, err := runner(ctx, progress)
		if err == nil {
			// The full pass covered every source, including the ones the
			// periodic pass and attached sources own. The watcher's set still
			// carries what a full pass leaves alone, such as a source deleted
			// during the pause.
			_ = d.catchUp(ctx, true, false) // catchUp logs its own failure
		}
		return stats, err
	}
}

// catchUp syncs the changes the watcher collected and ends an idle pause. It
// does not rediscover the archive: the watcher stayed attached, so its set is
// complete, and a set too large to keep was already promoted to a full sync.
// Sources no watcher covers are caught up by the polls and the periodic pass
// that the pause held back, unless a full pass just ran.
//
// retryNow serves a caller that asked for a sync now. It also syncs watcher
// work that failed and waits for its retry, and it leaves attached archives to
// the caller's manual drain, which skips their retry delay. Readers leave both
// to their backoff.
func (d *daemonIngestion) catchUp(ctx context.Context, fullPassRan, retryNow bool) error {
	d.mu.Lock()
	// pending outlives paused when a foreground sync ended the pause and then
	// failed, so it is what says a wake still owes its catch-up.
	watchers, live, owed, open := d.watchers, d.live, d.pending, d.dispatchOpen
	missedScheduled, scheduled := d.missedScheduled, d.scheduled
	d.missedScheduled = false
	d.endPauseLocked()
	d.mu.Unlock()

	var err error
	switch {
	case open && retryNow && watchers != nil:
		err = watchers.flushRetry(ctx)
	case open && watchers != nil:
		err = watchers.flushPending(ctx)
	case owed && !d.engine.StartupReconciled():
		// The startup pass has not run, so no watcher batch may be delivered
		// yet. This reader is the first to need the archive: run that pass.
		if stats := syncAllReleasingStartupMaintenance(agentsync.WithStartupReconciliation(ctx), d.engine, nil); !stats.ProcessingComplete() {
			log.Printf("idle catch-up incomplete: %d failed, aborted=%v", stats.Failed, stats.Aborted)
		}
	}
	// Some agents keep their session file open, and not every platform
	// reports growth of an open file. The live-activity poll finds it.
	if open && live != nil && !fullPassRan {
		live.pollNow(ctx)
	}
	if owed && !fullPassRan {
		if watchers != nil {
			watchers.poller.requestPoll()
		}
		switch {
		case missedScheduled && scheduled != nil:
			scheduled(ctx)
		case err == nil && d.attached != nil && !retryNow:
			_, err = d.attached.DrainScheduled(ctx)
		}
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("archive catch-up incomplete: %v", err)
	}

	d.mu.Lock()
	d.pending = false
	d.lastCatchup = time.Now()
	// A reload may have installed a new watcher generation meanwhile.
	if d.dispatchOpen && !d.paused && d.watchers != nil {
		d.watchers.openDispatch()
	}
	d.mu.Unlock()
	return err
}

// FlushChanges brings the archive up to date for a caller that asked for a
// sync now, without rediscovering it. It syncs what the watchers collected,
// including work waiting for a retry. Attached archives are the caller's to
// drain, as after a full pass. It reports false, having synced nothing,
// when the watchers cannot vouch for the archive: before dispatch opens or
// catch-up is queued, after ingestion stops, or after a settings change
// that no full pass has covered yet. The caller then runs a full pass. Roots no
// watcher covers keep their poller's schedule.
func (d *daemonIngestion) FlushChanges(ctx context.Context) (bool, error) {
	finish, ok := d.idleTracker.BeginWork()
	if !ok {
		return false, nil
	}
	defer finish()
	d.mu.Lock()
	ready, changed := !d.stopped && d.dispatchOpen && d.watchers != nil && !d.catchupOnOpen, d.sourcesChangedAt
	d.mu.Unlock()
	if !ready || !d.fullPassCovers(ctx, changed) {
		return false, nil
	}
	return true, d.catchUp(ctx, false, true)
}

// fullPassCovers reports whether a full pass that started after changedAt
// has completed. A pass that failed or still runs leaves new roots unread.
func (d *daemonIngestion) fullPassCovers(ctx context.Context, changedAt time.Time) bool {
	if changedAt.IsZero() {
		return true
	}
	started := d.engine.LastSyncStartedAt(ctx)
	return started.After(changedAt) &&
		!d.engine.LastSyncFinishedAt(ctx).Before(started)
}

// ReloadProviders validates saved settings now and applies the latest settings
// in the background, so a save does not wait for a sync.
func (d *daemonIngestion) ReloadProviders(context.Context) (config.Config, error) {
	cfg, err := d.load()
	if err != nil {
		return config.Config{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return config.Config{}, errIngestionStopped
	}
	d.applying.Go(d.applySaved)
	return cfg, nil
}

// Stop waits for in-flight reloads, then stops watchers, polling, and live
// activity polling.
func (d *daemonIngestion) Stop() {
	d.mu.Lock()
	d.stopped = true
	d.releaseReadHoldLocked()
	d.mu.Unlock()
	d.applying.Wait()
	d.mu.Lock()
	watchers, live := d.watchers, d.live
	d.live = nil
	d.mu.Unlock()
	if live != nil {
		live.stop()
	}
	if watchers != nil {
		watchers.stop()
	}
}

// applySaved switches the engine, watchers, and polling to the saved
// configuration.
func (d *daemonIngestion) applySaved() {
	d.applyMu.Lock()
	defer d.applyMu.Unlock()
	if d.ctx.Err() != nil {
		return
	}
	next, err := d.load()
	if err != nil {
		log.Printf("reload session provider settings: %v", err)
		return
	}
	ctx := d.ctx
	prev := d.Config()
	next.NoTrailerScan = prev.NoTrailerScan
	sourcesChanged := !reflect.DeepEqual(engineSourceConfig(prev), engineSourceConfig(next))
	intervalsChanged := prev.SyncInterval != next.SyncInterval || prev.BackgroundSyncInterval != next.BackgroundSyncInterval
	if !sourcesChanged && !intervalsChanged {
		d.cfg.Store(&next)
		return
	}
	// Register the replacement watcher before the engine switches, so once
	// the engine reports a new root, every later change under it is seen.
	// Registration can take tens of milliseconds, and a session written in
	// that gap would otherwise wait for the next full sync. The watcher only
	// collects until dispatch opens below, so its first batch is still
	// handled by the new provider set. It also starts before the old watcher
	// stops, so no change falls between them; a change seen by both is
	// synced twice, which is harmless.
	d.mu.Lock()
	active := !d.stopped
	d.mu.Unlock()
	var watchers *ingestionWatchers
	if active {
		watchers = d.startWatchers(next)
	}
	if sourcesChanged {
		d.mu.Lock()
		old := d.watchers
		flushOld := old != nil && d.dispatchOpen && !d.paused
		d.mu.Unlock()
		if flushOld {
			if err := old.flushRetry(ctx); err != nil {
				log.Printf("syncing changes held before provider settings changed: %v", err)
			}
		}
		d.engine.ReconfigureSources(engineSourceConfig(next))
	}
	d.cfg.Store(&next)
	d.mu.Lock()
	if sourcesChanged {
		d.sourcesChangedAt = time.Now()
	}
	old, oldLive := d.watchers, d.live
	flushOld := false
	if watchers != nil && !d.stopped {
		// Stopping the old watcher discards the changes it still holds. An
		// open watcher syncs them first. Otherwise the replacement owes a
		// full pass when dispatch opens.
		flushOld = d.dispatchOpen && !d.paused
		if len(addedSourceRoots(prev, next)) > 0 {
			// Full batches probe available roots at dispatch, including missing
			// provider subtrees and overlapping configured directories.
			if watchers.queueRetry != nil {
				watchers.queueRetry(filewatch.WatchBatch{FullSync: true})
			}
		}
		if !flushOld {
			if watchers.queueRetry != nil {
				watchers.queueRetry(filewatch.WatchBatch{FullSync: true})
			}
		}
		d.installWatchersLocked(watchers, oldLive != nil)
		watchers = nil
	} else {
		old, oldLive = nil, nil
	}
	d.mu.Unlock()
	if watchers != nil {
		watchers.stop()
	}
	if old != nil {
		if flushOld {
			if err := old.flushRetry(ctx); err != nil && d.ctx.Err() == nil {
				d.QueueWatchRetry(filewatch.WatchBatch{FullSync: true})
				log.Printf("syncing changes held before provider settings changed: %v", err)
			}
		}
		d.applying.Go(func() {
			old.stop()
			if oldLive != nil {
				oldLive.stop()
			}
		})
	}

	if sourcesChanged {
		// Last, because it waits for a running capture to stop.
		d.rawSync.Reload(next)
	}

	log.Printf("applied session provider settings: disabled=%v",
		next.DisabledAgents)
}

// addedSourceRoots lists the roots of enabled providers that next scans and
// prev did not, including every root of a provider that was disabled.
func addedSourceRoots(prev, next config.Config) []string {
	var added []string
	for agent, dirs := range next.AgentDirs {
		if slices.Contains(next.DisabledAgents, agent) {
			continue
		}
		for _, dir := range dirs {
			if !strings.HasPrefix(strings.ToLower(dir), "s3://") && (slices.Contains(prev.DisabledAgents, agent) || !slices.Contains(prev.AgentDirs[agent], dir)) {
				added = append(added, dir)
			}
		}
	}
	return added
}

// installWatchersLocked makes watchers current. Dispatch opens only once
// startup has opened it, so a replacement never delivers batches early.
func (d *daemonIngestion) installWatchersLocked(watchers *ingestionWatchers, live bool) {
	d.watchers = watchers
	if len(d.pendingRetries) > 0 && watchers.queueRetry != nil {
		for _, batch := range d.pendingRetries {
			watchers.queueRetry(batch)
		}
		d.pendingRetries = nil
	}
	if d.dispatchOpen && !d.paused {
		watchers.openDispatch()
	}
	if live {
		d.live = startLiveActivityPoller(
			d.ctx, d.Config(), d.database, d.engine, d.idleTracker, d.collectionGap,
		)
	}
}

func (d *daemonIngestion) startWatchers(cfg config.Config) *ingestionWatchers {
	poller := newUnwatchedPollCoordinator(d.ctx, d.engine, d.idleTracker, d.collectionGap)
	watcher := startFileWatcher(
		cfg, cfg.BackgroundSyncFloor(), d.engine, d.syncWatchBatch,
		filewatch.WatcherOptions{
			MinIntervalOverride: &d.syncInterval,
			// A client that is watching gets sync_interval from the settings
			// this generation was built with. A sync_interval of zero means
			// no minimum, which a positive pace of 1 ms stands in for.
			LiveInterval: max(cfg.SyncInterval, time.Millisecond),
			OnCoverageDegraded: func(degradedRoots []string) error {
				scopes := make([]pollingScope, 0, len(degradedRoots))
				for _, r := range degradedRoots {
					scopes = append(scopes, pollingScope{Root: r})
				}
				return poller.AddObligation(pollingObligation{
					Key: "watcher-fallback", Scopes: scopes,
				})
			},
			OnPollingRequired: func(obligation filewatch.PollingObligation) error {
				return poller.AddObligation(syncObligationToPoller(obligation))
			},
			OnPollingReleased: poller.RemoveObligation,
		},
	)
	return &ingestionWatchers{
		stopWatcher:   watcher.stop,
		openDispatch:  watcher.openDispatch,
		pauseDispatch: watcher.pauseDispatch,
		queueRetry:    watcher.queueRetry,
		flushPending:  watcher.flushPending,
		flushRetry:    watcher.flushRetry,
		poller:        poller,
	}
}

func (d *daemonIngestion) syncWatchBatch(
	ctx context.Context, batch filewatch.WatchBatch,
) error {
	d.mu.Lock()
	completesStartupCatchup := batch.StartupCatchup ||
		batch.FullSync && d.watcherCatchupPending && d.watchers != nil && !d.catchupOnOpen
	if completesStartupCatchup {
		batch.StartupCatchup = true
	}
	d.mu.Unlock()
	// A read can touch SQLite shared memory. Don't make a full sync yield to its own reads.
	if !completesStartupCatchup && watchBatchIsAffirmativelyNonData(ctx, d.Config(), batch) {
		return nil
	}
	done, ok := d.idleTracker.BeginWork()
	if !ok {
		return context.Canceled
	}
	defer done()
	// The serve ctx reaches watcher-driven syncs so SIGTERM can interrupt
	// database reconciliation before Stop waits for it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(d.ctx, cancel)()
	err := syncWatchBatch(ctx, d.engine, batch, func() watchRecoveryScope {
		return probeWatchRecoveryScope(d.Config())
	})
	if err != nil && batch.StartupCatchup {
		err = startupCatchupRetry(err)
	}
	if err == nil && completesStartupCatchup {
		d.mu.Lock()
		d.watcherCatchupPending = false
		d.mu.Unlock()
	}
	return err
}

type startupCatchupRetryError struct {
	cause error
	retry filewatch.WatchBatch
}

func (e startupCatchupRetryError) Error() string { return e.cause.Error() }

func (e startupCatchupRetryError) Unwrap() error { return e.cause }

func (e startupCatchupRetryError) WatchRetryBatch() filewatch.WatchBatch {
	retry := e.retry
	retry.Paths = append([]string(nil), retry.Paths...)
	retry.ReconcileRoots = append([]string(nil), retry.ReconcileRoots...)
	return retry
}

func (e startupCatchupRetryError) ReconciliationRetryDeferOnly() bool {
	deferOnly, ok := errors.AsType[interface {
		error
		ReconciliationRetryDeferOnly() bool
	}](e.cause)
	return ok && deferOnly.ReconciliationRetryDeferOnly()
}

func startupCatchupRetry(err error) error {
	retryErr, ok := errors.AsType[filewatch.WatchRetryError](err)
	if !ok {
		return err
	}
	retry := retryErr.WatchRetryBatch()
	retry.StartupCatchup = true
	return startupCatchupRetryError{cause: err, retry: retry}
}

func engineSourceConfig(cfg config.Config) sessionwrite.SourceConfig {
	return sessionwrite.SourceConfig{
		AgentDirs:        cfg.AgentDirs,
		SourceMachines:   cfg.SourceMachines,
		SourceIdentities: cfg.SourceIdentities,
		ProviderMetadata: cfg.ProviderMetadata,
		DisabledAgents:   cfg.DisabledAgents,
	}
}
