package rawsynccmd

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/agentsview/internal/server"
)

const (
	defaultDaemonRawSyncSetupInitialBackoff = 5 * time.Second
	defaultDaemonRawSyncSetupMaxBackoff     = 5 * time.Minute
)

// DaemonRawSync runs hosted raw capture and upload inside the writable daemon
// using the same runtime, watcher callback, and periodic loop as standalone
// `agentsview source raw watch`.
type DaemonRawSync struct {
	cfg         config.Config
	board       *rawwatch.StatusBoard
	idleTracker *server.IdleTracker

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	restart func()
	stopped bool
}

func NewDaemonRawSync(
	cfg config.Config,
	board *rawwatch.StatusBoard,
	idleTracker *server.IdleTracker,
) *DaemonRawSync {
	return &DaemonRawSync{
		cfg:         cfg,
		board:       board,
		idleTracker: idleTracker,
	}
}

// Start launches the raw-capture supervisor goroutine. Safe to call once.
func (d *DaemonRawSync) Start(ctx context.Context) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done == nil && !d.stopped {
		d.startLocked(ctx)
	}
}

func (d *DaemonRawSync) startLocked(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.cancel = cancel
	d.done = done
	d.restart = func() { d.startLocked(ctx) }
	go func() {
		defer close(done)
		d.run(runCtx)
	}()
}

// Reload captures from the session folders in next instead of the ones known at
// start. Connection settings keep their startup values until the daemon restarts.
func (d *DaemonRawSync) Reload(next config.Config) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	next.RawSync = d.cfg.RawSync
	running := d.done != nil && !d.stopped
	if running {
		d.cancel()
		<-d.done
	}
	d.cfg = next
	if running {
		d.board.SetState(rawwatch.StateStarting, "")
		d.board.ClearError()
		d.board.SetCaptureError("")
		d.restart()
	}
}

// Stop cancels daemon raw capture and waits for the background watcher,
// worker, and checkpoint store to shut down cleanly.
func (d *DaemonRawSync) Stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = true
	if d.done != nil {
		d.cancel()
		<-d.done
	}
}

func (d *DaemonRawSync) run(ctx context.Context) {
	rt, conn, err := d.openWithBackoff(ctx)
	if err != nil {
		return
	}
	defer func() {
		if err := rt.Close(); err != nil && ctx.Err() == nil {
			log.Printf("warning: daemon raw-sync checkpoint close failed%s", rawSyncErrorSuffix(err))
		}
	}()
	d.runActive(ctx, rt, conn)
}

func (d *DaemonRawSync) openWithBackoff(
	ctx context.Context,
) (*rawSyncRuntime, rawSyncConnection, error) {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = defaultDaemonRawSyncSetupInitialBackoff
	policy.MaxInterval = defaultDaemonRawSyncSetupMaxBackoff
	policy.Reset()

	var lastLogged string
	recordPermanent := func(prefix, reason string, err error) (*rawSyncRuntime, rawSyncConnection, error) {
		d.board.SetState(rawwatch.StateConfigError, reason)
		d.board.RecordError(reason)
		log.Printf("warning: %s: %s", prefix, reason)
		return nil, rawSyncConnection{}, err
	}
	recordRetryable := func(state rawwatch.UploadState, prefix, reason string) {
		d.board.SetState(state, reason)
		d.board.RecordError(reason)
		if reason != lastLogged {
			log.Printf("warning: %s: %s", prefix, reason)
			lastLogged = reason
		}
	}
	for {
		if ctx.Err() != nil {
			return nil, rawSyncConnection{}, ctx.Err()
		}
		if resolved, err := resolveRawSyncConnection(d.cfg, "", "", false); err != nil {
			reason := classifyDaemonRawSyncConfigError(err)
			if !errors.Is(err, config.ErrRawSyncCredentialFile) {
				return recordPermanent("daemon raw-sync disabled due to invalid configuration", reason, err)
			}
			recordRetryable(rawwatch.StateRetrying, "daemon raw-sync credential file invalid (retrying)", reason)
		} else {
			d.board.SetDeviceID(resolved.DeviceID)
			rt, openErr := openRawSyncRuntime(ctx, d.cfg, resolved, defaultRawSyncAuditLimit)
			if openErr == nil {
				return rt, resolved, nil
			}
			if ctx.Err() != nil {
				return nil, rawSyncConnection{}, ctx.Err()
			}
			switch {
			case errors.Is(openErr, rawcheckpoint.ErrDeviceMismatch),
				errors.Is(openErr, rawcheckpoint.ErrDestinationMismatch),
				errors.Is(openErr, rawcheckpoint.ErrDestinationUnknown):
				return recordPermanent("daemon raw-sync disabled due to checkpoint conflict", rawwatch.ClassifyError(openErr), openErr)
			case errors.Is(openErr, errNoRawCaptureProviders):
				return recordPermanent("daemon raw-sync disabled", errNoRawCaptureProviders.Error(), openErr)
			case errors.Is(openErr, rawcheckpoint.ErrStoreLocked):
				recordRetryable(rawwatch.StateError, "daemon raw-sync waiting for checkpoint lock", rawwatch.ClassifyError(openErr))
			default:
				reason := rawwatch.ClassifyError(openErr)
				if reason == "" {
					reason = "failed to open raw-sync checkpoint"
				}
				recordRetryable(rawwatch.StateError, "daemon raw-sync startup failed (retrying)", reason)
			}
		}

		wait := policy.NextBackOff()
		if wait == backoff.Stop {
			wait = defaultDaemonRawSyncSetupMaxBackoff
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, rawSyncConnection{}, ctx.Err()
		case <-timer.C:
		}
	}
}

type daemonRawSyncWorker struct {
	d            *DaemonRawSync
	rt           *rawSyncRuntime
	stepMu       sync.Mutex
	lastAccepted *time.Time
}

func (w *daemonRawSyncWorker) runStep(
	ctx context.Context,
	op string,
	fn func(context.Context) error,
) error {
	done, ok := w.d.idleTracker.BeginWork()
	if !ok {
		return ctx.Err()
	}
	defer done()

	w.stepMu.Lock()
	defer w.stepMu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err := fn(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	captureWarn := w.rt.worker.CaptureWarning()
	w.d.board.SetCaptureError(captureWarn)
	if err != nil && (rawwatch.IsUploadError(err) || captureWarn == "") {
		reason := rawwatch.ClassifyError(err)
		if reason == "" {
			reason = op + " failed"
		}
		w.d.board.RecordError(reason)
	}
	if cs, sumErr := w.rt.store.ClientSummary(ctx); sumErr == nil {
		w.d.board.UpdateCheckpoint(cs)
		if err == nil {
			retryablePending := max(cs.PendingGenerations-cs.PermanentFailures, 0)
			acceptedAdvanced := cs.LastAcceptedAt != nil &&
				(w.lastAccepted == nil || cs.LastAcceptedAt.After(*w.lastAccepted))
			if retryablePending == 0 || acceptedAdvanced {
				w.d.board.ClearError()
			}
		}
		if cs.LastAcceptedAt != nil {
			w.lastAccepted = cs.LastAcceptedAt
		}
	} else if err == nil {
		w.d.board.ClearError()
	}
	return err
}

func (w *daemonRawSyncWorker) AuditAll(ctx context.Context) error {
	return w.runStep(ctx, "audit", w.rt.worker.AuditAll)
}

func (w *daemonRawSyncWorker) Drain(ctx context.Context) error {
	return w.runStep(ctx, "upload retry", w.rt.worker.Drain)
}

func (d *DaemonRawSync) runActive(
	ctx context.Context,
	rt *rawSyncRuntime,
	conn rawSyncConnection,
) {
	d.board.SetDeviceID(conn.DeviceID)
	d.board.SetState(rawwatch.StateRunning, "")
	d.board.ClearError()
	d.board.SetCaptureError("")
	var initialAccepted *time.Time
	if cs, err := rt.store.ClientSummary(ctx); err == nil {
		d.board.UpdateCheckpoint(cs)
		initialAccepted = cs.LastAcceptedAt
	}

	worker := &daemonRawSyncWorker{d: d, rt: rt, lastAccepted: initialAccepted}
	var refreshRoots func() error
	watcher, err := filewatch.NewWatcherWithCallback(
		defaultRawSyncDebounce,
		defaultRawSyncDebounce,
		rawSyncWatchCallback(func(_ context.Context, batch filewatch.WatchBatch) error {
			return worker.runStep(ctx, "watch batch", func(workCtx context.Context) error {
				return rt.worker.HandleBatch(workCtx, batch)
			})
		}),
		d.cfg.WatchExcludePatterns,
		filewatch.WatcherOptions{},
	)
	if err != nil {
		log.Printf("warning: daemon raw-sync watcher unavailable%s; periodic audit remains active", rawSyncErrorSuffix(err))
	} else {
		pendingRoots, uncovered := registerRawSyncRoots(watcher, rt.roots)
		if uncovered != 0 {
			log.Printf("warning: daemon raw-sync watcher has %d uncovered roots; registration retry and periodic audit remain active", uncovered)
		}
		if err := watcher.StartCollecting(); err != nil {
			watcher.Stop()
			watcher = nil
			log.Printf("warning: daemon raw-sync watcher unavailable%s; periodic audit remains active", rawSyncErrorSuffix(err))
		} else {
			defer watcher.Stop()
			refreshRoots = func() error {
				var refreshErr error
				pendingRoots, refreshErr = refreshRawSyncRoots(watcher, pendingRoots)
				return refreshErr
			}
		}
	}

	if err := worker.runStep(ctx, "initial audit", rt.worker.AuditAll); err != nil && ctx.Err() == nil {
		log.Printf("warning: initial daemon raw-sync audit failed%s; periodic repair remains active", rawSyncErrorSuffix(err))
	}
	if ctx.Err() != nil {
		return
	}
	if watcher != nil {
		watcher.OpenDispatch()
	}

	_ = runRawSyncLoop(ctx, worker, defaultRawSyncAudit, defaultRawSyncRetry, refreshRoots)
}
