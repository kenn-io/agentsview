package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/agentsview/internal/server"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

const (
	defaultDaemonRawSyncSetupInitialBackoff = 5 * time.Second
	defaultDaemonRawSyncSetupMaxBackoff     = 5 * time.Minute
)

type daemonRawSyncOptions struct {
	IdleTracker         *server.IdleTracker
	Debounce            time.Duration
	AuditInterval       time.Duration
	RetryInterval       time.Duration
	AuditLimit          int
	SetupInitialBackoff time.Duration
	SetupMaxBackoff     time.Duration
}

// daemonRawSync runs hosted raw capture and upload inside the writable daemon
// using the same runtime, watcher callback, and periodic loop as standalone
// `agentsview source raw watch`.
type daemonRawSync struct {
	cfg         config.Config
	board       *rawwatch.StatusBoard
	idleTracker *server.IdleTracker

	debounce            time.Duration
	auditInterval       time.Duration
	retryInterval       time.Duration
	auditLimit          int
	setupInitialBackoff time.Duration
	setupMaxBackoff     time.Duration

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func newDaemonRawSync(
	cfg config.Config,
	board *rawwatch.StatusBoard,
	opts daemonRawSyncOptions,
) *daemonRawSync {
	if opts.Debounce <= 0 {
		opts.Debounce = defaultRawSyncDebounce
	}
	if opts.AuditInterval <= 0 {
		opts.AuditInterval = defaultRawSyncAudit
	}
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = defaultRawSyncRetry
	}
	if opts.AuditLimit <= 0 {
		opts.AuditLimit = defaultRawSyncAuditLimit
	}
	if opts.SetupInitialBackoff <= 0 {
		opts.SetupInitialBackoff = defaultDaemonRawSyncSetupInitialBackoff
	}
	if opts.SetupMaxBackoff <= 0 {
		opts.SetupMaxBackoff = defaultDaemonRawSyncSetupMaxBackoff
	}
	return &daemonRawSync{
		cfg:                 cfg,
		board:               board,
		idleTracker:         opts.IdleTracker,
		debounce:            opts.Debounce,
		auditInterval:       opts.AuditInterval,
		retryInterval:       opts.RetryInterval,
		auditLimit:          opts.AuditLimit,
		setupInitialBackoff: opts.SetupInitialBackoff,
		setupMaxBackoff:     opts.SetupMaxBackoff,
	}
}

// Start launches the raw-capture supervisor goroutine. Safe to call once.
func (d *daemonRawSync) Start(ctx context.Context) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	d.started = true
	d.cancel = cancel
	d.done = done
	d.mu.Unlock()

	go func() {
		defer close(done)
		d.run(runCtx)
	}()
}

// Stop cancels daemon raw capture and waits for the background watcher,
// worker, and checkpoint store to shut down cleanly.
func (d *daemonRawSync) Stop() {
	if d == nil {
		return
	}
	d.mu.Lock()
	cancel, done := d.cancel, d.done
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (d *daemonRawSync) withWork(fn func()) bool {
	if d.idleTracker == nil {
		fn()
		return true
	}
	done, ok := d.idleTracker.BeginWork()
	if !ok {
		return false
	}
	defer done()
	fn()
	return true
}

func (d *daemonRawSync) run(ctx context.Context) {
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

func (d *daemonRawSync) openWithBackoff(
	ctx context.Context,
) (*rawSyncRuntime, rawSyncConnection, error) {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = d.setupInitialBackoff
	policy.MaxInterval = d.setupMaxBackoff
	policy.Reset()

	var lastLogged string
	for {
		if ctx.Err() != nil {
			return nil, rawSyncConnection{}, ctx.Err()
		}

		resolved, err := resolveRawSyncConnection(d.cfg, "", "", false)
		if err != nil {
			reason := classifyDaemonRawSyncConfigError(err)
			if !errors.Is(err, config.ErrRawSyncCredentialFile) {
				d.board.SetState(rawwatch.StateConfigError, reason)
				d.board.RecordError(reason)
				log.Printf("warning: daemon raw-sync disabled due to invalid configuration: %s", reason)
				return nil, rawSyncConnection{}, err
			}
			d.board.SetState(rawwatch.StateRetrying, reason)
			d.board.RecordError(reason)
			if reason != lastLogged {
				log.Printf("warning: daemon raw-sync credential file invalid: %s (retrying)", reason)
				lastLogged = reason
			}
		} else {
			d.board.SetDeviceID(resolved.DeviceID)
			rt, openErr := openRawSyncRuntime(ctx, d.cfg, resolved, d.auditLimit)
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
				reason := rawwatch.ClassifyError(openErr)
				d.board.SetState(rawwatch.StateConfigError, reason)
				d.board.RecordError(reason)
				log.Printf("warning: daemon raw-sync disabled due to checkpoint conflict: %s", reason)
				return nil, rawSyncConnection{}, openErr
			case errors.Is(openErr, rawcheckpoint.ErrStoreLocked):
				reason := rawwatch.ClassifyError(openErr)
				d.board.SetState(rawwatch.StateError, reason)
				d.board.RecordError(reason)
				if reason != lastLogged {
					log.Printf("warning: daemon raw-sync waiting for checkpoint lock: %s", reason)
					lastLogged = reason
				}
			case errors.Is(openErr, errNoRawCaptureProviders):
				reason := errNoRawCaptureProviders.Error()
				d.board.SetState(rawwatch.StateConfigError, reason)
				d.board.RecordError(reason)
				log.Printf("warning: daemon raw-sync disabled: %s", reason)
				return nil, rawSyncConnection{}, openErr
			default:
				reason := rawwatch.ClassifyError(openErr)
				if reason == "" {
					reason = "failed to open raw-sync checkpoint"
				}
				d.board.SetState(rawwatch.StateError, reason)
				d.board.RecordError(reason)
				if reason != lastLogged {
					log.Printf("warning: daemon raw-sync startup failed: %s (retrying)", reason)
					lastLogged = reason
				}
			}
		}

		wait := policy.NextBackOff()
		if wait == backoff.Stop {
			wait = d.setupMaxBackoff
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

type daemonRawSyncLoopWorker struct {
	runAudit func(context.Context) error
	runDrain func(context.Context) error
}

func (w daemonRawSyncLoopWorker) AuditAll(ctx context.Context) error {
	return w.runAudit(ctx)
}

func (w daemonRawSyncLoopWorker) Drain(ctx context.Context) error {
	return w.runDrain(ctx)
}

func (d *daemonRawSync) runActive(
	ctx context.Context,
	rt *rawSyncRuntime,
	conn rawSyncConnection,
) {
	d.board.SetDeviceID(conn.DeviceID)
	d.board.SetState(rawwatch.StateRunning, "")
	d.board.ClearError()

	var statusMu sync.Mutex
	var lastAccepted *time.Time
	var captureErr string
	failedAuditProviders := make(map[parser.AgentType]struct{})
	incompleteProviders := make(map[parser.AgentType]string)
	var uploadErr string
	var boardErr string
	if cs, err := rt.store.ClientSummary(ctx); err == nil {
		d.board.UpdateCheckpoint(cs)
		lastAccepted = cs.LastAcceptedAt
	}

	runStep := func(
		op string,
		fn func(context.Context) (rawwatch.WorkReport, error),
	) error {
		var stepErr error
		ran := d.withWork(func() {
			statusMu.Lock()
			defer statusMu.Unlock()

			if ctx.Err() != nil {
				stepErr = ctx.Err()
				return
			}
			var report rawwatch.WorkReport
			report, stepErr = fn(ctx)
			if ctx.Err() != nil {
				stepErr = ctx.Err()
				return
			}

			isDrain := op == "upload retry"
			for _, provider := range report.CompletedProviders {
				delete(failedAuditProviders, provider)
				delete(incompleteProviders, provider)
			}
			for provider, reason := range report.IncompleteProviders {
				if reason == "" {
					delete(incompleteProviders, provider)
				} else {
					incompleteProviders[provider] = reason
				}
			}
			if len(failedAuditProviders) == 0 && len(report.CompletedProviders) > 0 {
				captureErr = ""
			}
			var stepReason string
			if stepErr != nil {
				stepReason = rawwatch.ClassifyError(stepErr)
				if stepReason == "" {
					stepReason = op + " failed"
				}
				isCaptureFailure := !isDrain &&
					(report.FailedProvider != "" || errors.Is(stepErr, rawwatch.ErrFullSyncIncomplete))
				if isCaptureFailure {
					captureErr = stepReason
					if report.FailedProvider != "" {
						failedAuditProviders[report.FailedProvider] = struct{}{}
					} else {
						for _, provider := range rt.providers {
							if provider.Capabilities().RawCapture.Support == parser.CapabilitySupported {
								failedAuditProviders[provider.Definition().Type] = struct{}{}
							}
						}
						for _, provider := range report.CompletedProviders {
							delete(failedAuditProviders, provider)
						}
					}
				} else {
					uploadErr = stepReason
				}
			}
			if cs, err := rt.store.ClientSummary(ctx); err == nil {
				d.board.UpdateCheckpoint(cs)
				if stepErr == nil {
					retryablePending := max(cs.PendingGenerations-cs.PermanentFailures, 0)
					acceptedAdvanced := cs.LastAcceptedAt != nil &&
						(lastAccepted == nil || cs.LastAcceptedAt.After(*lastAccepted))
					if retryablePending == 0 || acceptedAdvanced {
						uploadErr = ""
					}
				}
				if cs.LastAcceptedAt != nil {
					lastAccepted = cs.LastAcceptedAt
				}
			}
			effectiveErr := stepReason
			if effectiveErr == "" {
				switch {
				case uploadErr != "":
					effectiveErr = uploadErr
				case captureErr != "":
					effectiveErr = captureErr
				default:
					effectiveErr = firstIncompleteWarning(incompleteProviders)
				}
			}
			switch {
			case effectiveErr == "":
				if boardErr != "" {
					d.board.ClearError()
					boardErr = ""
				}
			case stepErr != nil || effectiveErr != boardErr:
				d.board.RecordError(effectiveErr)
				boardErr = effectiveErr
			}
		})
		if !ran {
			return ctx.Err()
		}
		return stepErr
	}

	var refreshRoots func() error
	watcher, err := syncpkg.NewWatcherWithCallback(
		d.debounce,
		d.debounce,
		rawSyncWatchCallback(func(_ context.Context, batch syncpkg.WatchBatch) error {
			return runStep("watch batch", func(workCtx context.Context) (rawwatch.WorkReport, error) {
				return rt.worker.HandleBatchReport(workCtx, batch)
			})
		}),
		d.cfg.WatchExcludePatterns,
		syncpkg.WatcherOptions{},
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

	if err := runStep("initial audit", rt.worker.AuditAllReport); err != nil && ctx.Err() == nil {
		log.Printf("warning: initial daemon raw-sync audit failed%s; periodic repair remains active", rawSyncErrorSuffix(err))
	}
	if ctx.Err() != nil {
		return
	}
	if watcher != nil {
		watcher.OpenDispatch()
	}

	loopWorker := daemonRawSyncLoopWorker{
		runAudit: func(context.Context) error {
			return runStep("audit", rt.worker.AuditAllReport)
		},
		runDrain: func(context.Context) error {
			return runStep("upload retry", func(workCtx context.Context) (rawwatch.WorkReport, error) {
				return rawwatch.WorkReport{}, rt.worker.Drain(workCtx)
			})
		},
	}
	_ = runRawSyncLoop(ctx, loopWorker, d.auditInterval, d.retryInterval, refreshRoots)
}

func firstIncompleteWarning(warnings map[parser.AgentType]string) string {
	var selected parser.AgentType
	var reason string
	for provider, msg := range warnings {
		if msg == "" {
			continue
		}
		if reason == "" || provider < selected {
			selected = provider
			reason = msg
		}
	}
	return reason
}
