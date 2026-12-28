package sync

import (
	"context"
	"log"
	"maps"
	"strings"

	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// clearWatcherOverflowCaches invalidates every freshness shortcut whose
// correctness can depend on receiving a concrete changed path. The following
// forced discovery pass rebuilds these caches from parsed source state.
func (e *Engine) clearWatcherOverflowCaches(ctx context.Context) {
	e.writer.SkipMu.Lock()
	e.writer.SkipCache = make(map[string]int64)
	e.writer.SkipCacheDirty = true
	e.writer.SkipFingerprints = make(map[string]string)
	e.writer.SkipHashKeys = make(map[string]string)
	e.writer.SkipMu.Unlock()
	e.ResetFailureCache(ctx)
	if !e.files.Ephemeral {
		if err := e.writer.DB.ReplaceSkippedFiles(ctx, map[string]int64{}); err != nil {
			log.Printf("clearing skipped files after watcher overflow: %v", err)
		}
	}
	e.files.ClearTrustedOpenCodeStorageSessions()
	e.files.ClearTrustedSQLiteContainers()
	e.files.ClearVerifiedSources()
	e.writer.UnresolvedCodexForks.Clear()
	codex.EvictAllCodexSessionIndexes()
	// An in-place annotation rewrite leaves every title-store marker
	// unchanged, so a lost event would otherwise keep its old title until
	// the cache check expires.
	e.invalidateNativeTitleCache(nil)
}

// InjectSkipCache merges entries into the in-memory skip
// cache. Used by remote sync to pre-populate with
// translated paths.
func (e *Engine) InjectSkipCache(entries map[string]int64) {
	e.writer.SkipMu.Lock()
	defer e.writer.SkipMu.Unlock()
	if e.writer.SkipHashKeys == nil {
		e.writer.SkipHashKeys, _ = sessionwrite.NormalizeSourceHashSkipCache(
			e.writer.SkipCache, e.writer.SkipFingerprints,
		)
	}
	incoming := make(map[string]int64, len(entries))
	maps.Copy(incoming, entries)
	_, ambiguous := sessionwrite.NormalizeSourceHashSkipCache(incoming, nil)
	for base := range ambiguous {
		e.writer.RemoveSkipHashSiblingsLocked(base + sessionwrite.SourceHashSkipMarker)
	}
	for path, mtime := range incoming {
		e.writer.RemoveSkipHashSiblingsLocked(path)
		if old, exists := e.writer.SkipCache[path]; !exists || old != mtime {
			e.writer.SkipCacheDirty = true
		}
		e.writer.SkipCache[path] = mtime
		if base, _, hashed := strings.Cut(path, sessionwrite.SourceHashSkipMarker); hashed {
			e.writer.SkipHashKeys[base] = path
		}
	}
}

// SnapshotSkipCache returns a copy of the in-memory skip
// cache.
func (e *Engine) SnapshotSkipCache() map[string]int64 {
	e.writer.SkipMu.RLock()
	defer e.writer.SkipMu.RUnlock()
	out := make(map[string]int64, len(e.writer.SkipCache))
	maps.Copy(out, e.writer.SkipCache)
	return out
}

// SnapshotRetrySafeSkipCache returns cache state that can survive a failed
// replacement-database rebuild. Entries for sources that changed exclusion or
// source-missing state are omitted because those changes exist only in the
// replacement database that will be discarded.
func (e *Engine) SnapshotRetrySafeSkipCache() map[string]int64 {
	e.writer.SkipMu.RLock()
	defer e.writer.SkipMu.RUnlock()
	out := make(map[string]int64, len(e.writer.SkipCache))
	for key, mtime := range e.writer.SkipCache {
		path, _ := sourcefile.SplitProviderSkipCachePath(key)
		if _, unsafe := e.retryUnsafeSkipPaths[path]; unsafe {
			continue
		}
		out[key] = mtime
	}
	return out
}

func (e *Engine) markRetryUnsafeSkipSource(path string) {
	if path == "" {
		return
	}
	e.writer.SkipMu.Lock()
	if e.retryUnsafeSkipPaths == nil {
		e.retryUnsafeSkipPaths = make(map[string]struct{})
	}
	e.retryUnsafeSkipPaths[path] = struct{}{}
	e.writer.SkipMu.Unlock()
}

// ResetFailureCache forgets every cached source failure and makes that durable.
// A resync retries sources that failed under the previous parser; the daemon
// also calls this before the incremental catch-up after a worker rebuild is
// discarded, because that reset lived only in the worker process.
func (e *Engine) ResetFailureCache(ctx context.Context) {
	e.files.ClearPiebaldFailureMemo()
	e.files.Failures.Reset()
	e.files.FlushFailureCache(ctx)
}
