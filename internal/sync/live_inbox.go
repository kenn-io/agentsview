package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

type (
	liveDrainKey struct{}
	noHandoffKey struct{}
)

// liveDrain is one callback's view of the watcher's pending paths: errors from paths it ran on
// behalf of the watcher belong to that callback's result.
type liveDrain struct {
	sink *filewatch.EventSink
	err  error
}

// bindLiveDrain connects the callback's engine lock to the watcher's pending
// paths. It returns nil when the callback has none.
func (e *Engine) bindLiveDrain(ctx context.Context) (context.Context, *liveDrain) {
	sink := filewatch.LiveInboxFrom(ctx)
	if sink == nil {
		return ctx, nil
	}
	sink.BindWake(e.syncMu.signalLive)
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
	work := drain.sink.TakeFlush()
	var batch filewatch.WatchBatch
	if work != nil {
		batch = work.Batch
	} else {
		var ok bool
		batch, ok = drain.sink.TakeReleasedPaths()
		if !ok {
			return false
		}
	}
	suspend()
	claude.ResetClaudeSubagentIndex(ctx)
	parser.ResetReconciliationCache(ctx)
	ctx = context.WithValue(context.WithValue(ctx, noHandoffKey{}, true), passGateKey{}, (*passGate)(nil))
	ctx = context.WithValue(ctx, reconciliationBaselineContextKey{}, (*reconciliationBaselineTracker)(nil))
	ctx = context.WithValue(ctx, sessionwrite.ReconciliationMetricsContextKey{}, (*sessionwrite.ReconciliationRuntimeMetrics)(nil))
	_, changed, err := e.applyWatchBatchLocked(ctx, batch, nil, nil)
	if err != nil {
		if _, ok := filewatch.RetryBatch(err); !ok {
			err = &filewatch.BatchError{Cause: err, Retry: batch}
		}
		drain.err = composeWatchBatchErrors(drain.err, err)
	}
	if work != nil {
		work.Done <- err
	}
	if changed {
		e.emit("sessions")
	}
	return true
}
