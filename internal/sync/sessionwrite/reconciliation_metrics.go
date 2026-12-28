package sessionwrite

import (
	"context"
	"net/url"
	"strings"
	gosync "sync"

	_ "github.com/mattn/go-sqlite3"
)

type ReconciliationMetricsContextKey struct{}

// ReconciliationRuntimeMetrics counts the work of one reconciliation pass.
type ReconciliationRuntimeMetrics struct {
	mu                       gosync.Mutex
	maxProvider              int
	maxRehydrated            int
	workerResults            int
	maxWorkerResults         int
	maxPendingWrites         int
	globalLinkPasses         int
	providerRetainedBytes    int64
	maxProviderRetainedBytes int64
	sharedContainerScans     int
	openCodeSQLiteParses     int
	codexReplacementBuilds   int
}

func ReconciliationRuntimeMetricsFor(ctx context.Context) *ReconciliationRuntimeMetrics {
	metrics, _ := ctx.Value(ReconciliationMetricsContextKey{}).(*ReconciliationRuntimeMetrics)
	return metrics
}

func (metrics *ReconciliationRuntimeMetrics) ProviderBuffered(buffered int) {
	metrics.mu.Lock()
	metrics.maxProvider = max(metrics.maxProvider, buffered)
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) Rehydrated(count int) {
	metrics.mu.Lock()
	metrics.maxRehydrated = max(metrics.maxRehydrated, count)
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) WorkerQueued(delta int) {
	metrics.mu.Lock()
	metrics.workerResults += delta
	metrics.maxWorkerResults = max(metrics.maxWorkerResults, metrics.workerResults)
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) PendingWrites(count int) {
	metrics.mu.Lock()
	metrics.maxPendingWrites = max(metrics.maxPendingWrites, count)
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) globalLinkPass() {
	metrics.mu.Lock()
	metrics.globalLinkPasses++
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) ProviderRetained(delta int64) {
	metrics.mu.Lock()
	metrics.providerRetainedBytes += delta
	metrics.maxProviderRetainedBytes = max(
		metrics.maxProviderRetainedBytes,
		metrics.providerRetainedBytes,
	)
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) SharedContainerScan() {
	metrics.mu.Lock()
	metrics.sharedContainerScans++
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) OpenCodeSQLiteParse() {
	metrics.mu.Lock()
	metrics.openCodeSQLiteParses++
	metrics.mu.Unlock()
}

// CodexReplacementIndexBuild counts one per-pass Codex replacement index
// build. Unlike the other recorders it tolerates a nil receiver because it
// is reached from tombstone passes that run outside streamed reconciliation,
// where no runtime metrics are in the context.
func (metrics *ReconciliationRuntimeMetrics) CodexReplacementIndexBuild() {
	if metrics == nil {
		return
	}
	metrics.mu.Lock()
	metrics.codexReplacementBuilds++
	metrics.mu.Unlock()
}

func (metrics *ReconciliationRuntimeMetrics) Snapshot(
	spool ReconciliationMetrics,
) ReconciliationMetrics {
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	spool.MaxProviderBuffered = metrics.maxProvider
	spool.MaxRehydratedSources = metrics.maxRehydrated
	spool.MaxWorkerResults = metrics.maxWorkerResults
	spool.MaxPendingWrites = metrics.maxPendingWrites
	spool.GlobalLinkPasses = metrics.globalLinkPasses
	spool.MaxProviderRetainedBytes = metrics.maxProviderRetainedBytes
	spool.SharedContainerScans = metrics.sharedContainerScans
	spool.OpenCodeSQLiteParses = metrics.openCodeSQLiteParses
	spool.CodexReplacementIndexBuilds = metrics.codexReplacementBuilds
	return spool
}

// ReconciliationMetrics reports the largest bounded batches retained while a
// watcher-forced reconciliation was running.
type ReconciliationMetrics struct {
	MaxSpoolPageRows             int
	MaxNonAuthoritativeScopeRows int
	MaxProviderBuffered          int
	MaxRehydratedSources         int
	MaxWorkerResults             int
	MaxPendingWrites             int
	ExcludedRemoteRoots          int
	GlobalLinkPasses             int
	MaxProviderRetainedBytes     int64
	SharedContainerScans         int
	OpenCodeSQLiteParses         int
	// CodexReplacementIndexBuilds counts uuid-to-path replacement index
	// builds during missing-path tombstoning. A streamed pass answers
	// replacement lookups from its discovery spool, so this stays zero;
	// only a spool-less pass builds the fallback index, at most once
	// regardless of how many Codex sources vanished.
	CodexReplacementIndexBuilds int
}

// SqliteScratchDSN reuses compiled SQL across a parse or reconciliation pass.
func SqliteScratchDSN(path string) string {
	var uri string
	switch {
	case windowsDrivePath(path):
		slashPath := "/" + strings.ReplaceAll(path, `\`, "/")
		uri = "file:" + (&url.URL{Path: slashPath}).EscapedPath()
	case strings.HasPrefix(path, `\\`):
		// SQLite rejects non-local file URI authorities unless built with
		// SQLITE_ALLOW_URI_AUTHORITY. The ordinary Windows filename preserves
		// UNC semantics without requiring that optional compile-time feature.
		uri = path
	default:
		uri = "file:" + (&url.URL{Path: path}).EscapedPath()
	}
	return uri + "?_stmt_cache_size=64"
}

func windowsDrivePath(path string) bool {
	if len(path) < 3 || path[1] != ':' || (path[2] != '\\' && path[2] != '/') {
		return false
	}
	return path[0] >= 'A' && path[0] <= 'Z' || path[0] >= 'a' && path[0] <= 'z'
}
