// ABOUTME: Per-session freshness gate for OpenCode-family file-backed
// ABOUTME: storage sessions, skipping re-parse when the tree is unchanged.
package sync

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// File-backed OpenCode-format sessions fan one session JSON plus its
// message and part files into a single source whose parse re-reads the
// whole tree. They are deliberately excluded from the mtime-keyed skip
// cache (see shouldCacheSkip): the cache keys on a composite max-mtime,
// which cannot see a child rewritten within one filesystem mtime granule
// or with a restored timestamp. The consequence was that every full sync
// and unwatched-root poll re-read and re-parsed every storage session of
// an idle archive, and every watcher event on a streaming session
// re-parsed its entire history.
//
// Sessions retain content trust from fingerprint bytes after verification or
// writing. Trust ends on restart.

// openCodeStorageSessionPath returns the discovered file's path when it is
// a file-backed OpenCode-format storage session JSON under a storage-mode
// root of its agent, or "" otherwise (SQLite containers and virtual rows
// included). The root-mode walk mirrors shouldCacheSkip, which excludes
// these same paths from the mtime skip cache.
func (e *Engine) openCodeStorageSessionPath(file parser.DiscoveredFile) string {
	if !isOpenCodeFormatStorageAgent(file.Agent) {
		return ""
	}
	if filepath.Base(file.Path) == openCodeFormatDBName(file.Agent) {
		return ""
	}
	if isOpenCodeFormatSQLiteVirtualPath(file.Agent, file.Path) {
		return ""
	}
	for _, dir := range e.sources().agentDirs[file.Agent] {
		if dir == "" {
			continue
		}
		src := resolveOpenCodeFormatSource(file.Agent, dir)
		if src.Mode != parser.OpenCodeSourceStorage {
			continue
		}
		rel, ok := isUnder(dir, file.Path)
		if !ok {
			continue
		}
		rel = filepath.ToSlash(rel)
		sessionPrefix := "storage/" + filepath.Base(src.SessionRoot) + "/"
		if strings.HasPrefix(rel, sessionPrefix) {
			return file.Path
		}
		return ""
	}
	return ""
}

// storageTrustSnapshot records the epoch before a parse so a clear during
// that parse prevents its promotion from restoring trust.
type storageTrustSnapshot struct {
	epoch uint64
}

// storageTrustSnapshotFor records the epoch before capturing content.
func (e *Engine) storageTrustSnapshotFor() storageTrustSnapshot {
	e.storageTrustMu.Lock()
	defer e.storageTrustMu.Unlock()
	return storageTrustSnapshot{
		epoch: e.storageTrustEpoch,
	}
}

// openCodeStorageSessionGateState captures the trusted kind of state for
// the gate, along with the invalidation snapshot that any
// later promotion of this capture must present. It returns ok=false when
// the file is not a gateable storage session, this run force-parses, or
// the signature cannot be captured; such sessions never skip and never
// promote.
func (e *Engine) openCodeStorageSessionGateState(
	file parser.DiscoveredFile,
) (string, storageTrustSnapshot, bool) {
	if e.forceParseRequested(file) {
		return "", storageTrustSnapshot{}, false
	}
	sessionPath := e.openCodeStorageSessionPath(file)
	if sessionPath == "" {
		return "", storageTrustSnapshot{}, false
	}
	snap := e.storageTrustSnapshotFor()
	e.storageTrustMu.Lock()
	trusted := e.trustedStorageSessions[sessionPath]
	e.storageTrustMu.Unlock()
	if trusted == "" {
		return "", snap, true
	}
	state, ok := parser.ContentOpenCodeStorageSessionState(sessionPath)
	return state, snap, ok
}

// openCodeStorageSessionFresh reports whether the captured state matches
// the last verified one, in which case its parse inputs
// are unchanged and it skips before fingerprinting.
func (e *Engine) openCodeStorageSessionFresh(path, state string) bool {
	if state == "" {
		return false
	}
	e.storageTrustMu.Lock()
	defer e.storageTrustMu.Unlock()
	trusted, ok := e.trustedStorageSessions[path]
	return ok && trusted == state
}

// promoteOpenCodeStorageSession records content verified against the archive.
// The snapshot rejects promotion after a trust clear.
func (e *Engine) promoteOpenCodeStorageSession(
	path, state string, snap storageTrustSnapshot,
) {
	if path == "" || state == "" {
		return
	}
	e.storageTrustMu.Lock()
	defer e.storageTrustMu.Unlock()
	if snap.epoch != e.storageTrustEpoch {
		return
	}
	if e.trustedStorageSessions == nil {
		e.trustedStorageSessions = make(map[string]string)
	}
	e.trustedStorageSessions[path] = state
}

// stageOpenCodeStorageTrust decides what a finished parse means for the
// session's gate trust. A complete result set with no exclusions or
// deferred retries either re-verified the session (every result dropped as
// already stored — promote immediately) or produced content headed for the
// write batch (stage the state on the result; the write path promotes it
// once the batch is confirmed fully written). Anything else — retries,
// exclusions, policy-suppressed results — invalidates so the next pass
// re-verifies by content.
func (e *Engine) stageOpenCodeStorageTrust(
	res *processResult,
	path, state string,
	snap storageTrustSnapshot,
	parsedCount int,
	resultSetComplete bool,
) {
	clean := resultSetComplete &&
		parsedCount > 0 &&
		len(res.excludedSessionIDs) == 0 &&
		res.retrySessionIDs == nil
	if clean && len(res.results) == 0 {
		e.promoteOpenCodeStorageSession(path, state, snap)
		return
	}
	e.dropOpenCodeStorageTrust(path)
	if clean {
		res.storageTrustPath = path
		res.storageTrustState = state
		res.storageTrustSnap = snap
	}
}

// promoteOpenCodeStorageTrustAfterWrite promotes the staged trust of every
// session in a written batch, but only when the batch verifiably persisted
// all of it: any failed, cwd-vetoed, or otherwise unwritten session leaves
// the whole batch unpromoted (write failures are not attributable to
// individual sessions), so those sessions re-verify on the next pass.
func (e *Engine) promoteOpenCodeStorageTrustAfterWrite(
	batch []pendingWrite,
	writtenSessions, failedWrites, cwdFiltered int,
) {
	if failedWrites > 0 || cwdFiltered > 0 ||
		writtenSessions != len(batch) {
		return
	}
	for _, pw := range batch {
		e.promoteOpenCodeStorageSession(
			pw.storageTrustPath, pw.storageTrustState, pw.storageTrustSnap,
		)
	}
}

// dropOpenCodeStorageTrust removes the session's trusted signature while
// results are in flight or after an unclean parse.
func (e *Engine) dropOpenCodeStorageTrust(path string) {
	if path == "" {
		return
	}
	e.storageTrustMu.Lock()
	defer e.storageTrustMu.Unlock()
	delete(e.trustedStorageSessions, path)
}

// InvalidateEventDependentTrust clears freshness trust after a native watcher
// loses events and before it reconciles the affected root. The new epoch
// prevents earlier promotions from restoring trust.
func (e *Engine) InvalidateEventDependentTrust() {
	e.clearTrustedOpenCodeStorageSessions()
}

// clearTrustedOpenCodeStorageSessions drops every trusted session state
// and starts a new trust epoch, so promotions staged before the clear are
// discarded. Called by resync, which rebuilds the archive from scratch and
// must re-verify every session against it.
func (e *Engine) clearTrustedOpenCodeStorageSessions() {
	e.storageTrustMu.Lock()
	defer e.storageTrustMu.Unlock()
	e.trustedStorageSessions = nil
	e.storageTrustEpoch++
}
