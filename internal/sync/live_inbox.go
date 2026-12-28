package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
)

type (
	liveInboxKey struct{}
	liveDrainKey struct{}
	noHandoffKey struct{}
)

// signalLive wakes the pass holding the engine lock, if a callback bound one.
func (s *watchEventSink) signalLive() {
	if wake := s.liveWake.Load(); wake != nil {
		(*wake)()
	}
}

// liveDrain is one callback's view of the watcher's pending paths: errors from paths it ran on
// behalf of the watcher belong to that callback's result.
type liveDrain struct {
	sink *watchEventSink
	err  error
}

// bindLiveDrain connects the callback's engine lock to the watcher's pending
// paths. It returns nil when the callback has none.
func (e *Engine) bindLiveDrain(ctx context.Context) (context.Context, *liveDrain) {
	sink, _ := ctx.Value(liveInboxKey{}).(*watchEventSink)
	if sink == nil {
		return ctx, nil
	}
	wake := e.syncMu.signalLive
	sink.liveWake.Store(&wake)
	drain := &liveDrain{sink: sink}
	return context.WithValue(ctx, liveDrainKey{}, drain), drain
}

// drainLivePaths runs a flush's paths, or the pending independent paths the
// watcher released, inside the current pass, flat so they cannot hand off
// again. The caller holds the lock.
func (e *Engine) drainLivePaths(ctx context.Context, suspend func()) bool {
	drain, _ := ctx.Value(liveDrainKey{}).(*liveDrain)
	if drain == nil {
		return false
	}
	work := drain.sink.takeFlushLive()
	var batch WatchBatch
	if work != nil {
		batch = work.batch
	} else {
		var ok bool
		batch, ok = drain.sink.takeReleasedPaths()
		if !ok {
			return false
		}
	}
	suspend()
	claude.ResetClaudeSubagentIndex(ctx)
	parser.ResetReconciliationCache(ctx)
	ctx = context.WithValue(context.WithValue(ctx, noHandoffKey{}, true), passGateKey{}, (*passGate)(nil))
	ctx = context.WithValue(ctx, reconciliationBaselineContextKey{}, (*reconciliationBaselineTracker)(nil))
	ctx = context.WithValue(ctx, reconciliationMetricsContextKey{}, (*reconciliationRuntimeMetrics)(nil))
	_, changed, err := e.applyWatchBatchLocked(ctx, batch, nil, nil)
	if err != nil {
		if _, ok := callbackRetryBatch(err); !ok {
			err = &watchBatchApplyError{cause: err, retry: batch}
		}
		drain.err = composeWatchBatchErrors(drain.err, err)
	}
	if work != nil {
		work.done <- err
	}
	if changed {
		e.emit("sessions")
	}
	return true
}
