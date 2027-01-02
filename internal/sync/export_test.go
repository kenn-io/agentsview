package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// CodexExecMigrationKey exposes the pg_sync_state key used to
// gate the one-time codex_exec skip cache migration so tests
// can reset it between engine instantiations.
const CodexExecMigrationKey = codexExecMigrationKey

// FileChangeTime lets external integration tests observe the native timestamp.
var FileChangeTime = filestat.ChangeTime

// SessionIDs extracts session IDs for external integration tests.
var SessionIDs = sessionIDs

// SetParseAdmissionObserver installs the result-admission cardinality probe.
func SetParseAdmissionObserver(e *Engine, fn func(yielded, retained int)) {
	e.files.ParseAdmissionObserver = fn
}

// SetWorkerCount fixes the number of parse workers.
func SetWorkerCount(e *Engine, n int) { e.writer.WorkerCountOverride = n }

// SetChangedPathListedHook installs the post-listing changed-path test seam.
func SetChangedPathListedHook(e *Engine, fn func(path string)) {
	e.changedPathListedHook = fn
}

// SetParseRetentionCapacity sets the admission budget before sync starts.
func SetParseRetentionCapacity(e *Engine, n int64) {
	e.writer.ParseRetentionBudget = sessionwrite.NewParseRetentionBudget(n)
}

// HoldParseRetention holds a parse admission lease for integration tests.
func HoldParseRetention(ctx context.Context, e *Engine, n int64) (func(), error) {
	lease, err := e.writer.RetentionBudget().Acquire(ctx, n)
	if err != nil {
		return nil, err
	}
	return lease.Release, nil
}

// ParseRetentionPressure reports a waiting admission.
func ParseRetentionPressure(e *Engine) <-chan struct{} {
	return e.writer.RetentionBudget().PressureSignal()
}

// SetTestActiveDatabase simulates the temporary replacement used during a rebuild.
func SetTestActiveDatabase(e *Engine, replacement *archivedb.DB) { e.writer.DB = replacement }

// EngineWriter returns the archive writer, so a test can change its settings
// between syncs.
func EngineWriter(e *Engine) *sessionwrite.Writer { return e.writer }

// EngineProcessor returns the source processor, so a test can process one
// source without a sync.
func EngineProcessor(e *Engine) *sourcefile.Processor { return &e.files }

// SetPendingBatchLimit lets integration tests interrupt an import after a commit.
func SetPendingBatchLimit(e *Engine, n int) { e.pendingBatchOverride = n }
