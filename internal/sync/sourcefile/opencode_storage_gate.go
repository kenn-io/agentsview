// ABOUTME: Per-session freshness gate for OpenCode-family file-backed
// ABOUTME: storage sessions, skipping re-parse when the tree is unchanged.
package sourcefile

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// File-backed OpenCode-format sessions fan one session JSON plus its
// message and part files into a single source whose parse re-reads the
// whole tree. They are deliberately excluded from the mtime-keyed skip
// cache (see ShouldCacheSkip): the cache keys on a composite max-mtime,
// which cannot see a child rewritten within one filesystem mtime granule
// or with a restored timestamp. The consequence was that every full sync
// and unwatched-root poll re-read and re-parsed every storage session of
// an idle archive, and every watcher event on a streaming session
// re-parsed its entire history.
//
// The gate restores a cheap answer for the unchanged case using
// parser.StatOpenCodeStorageSessionState, a per-file (name, size, mtimeNS)
// signature over exactly the files the parse would read. A session is
// skipped before fingerprinting only when its current signature equals one
// captured before a parse whose outcome the archive then absorbed: either
// every parsed result was dropped as already stored, or the results were
// confirmed fully written by the batch write path. The remaining blind
// spot — an in-place child rewrite preserving both size and mtime — is
// covered on the watcher path by invalidating trust for a session whenever
// a changed-path event resolves to it, so an event-signaled change always
// re-verifies by content. Trust is in-memory only: a restart re-verifies
// every session once, mirroring the shared-SQLite container gate. On unwatched
// roots, same-size rewrites with restored mtime wait for resync.

// OpenCodeStorageSessionPath returns the discovered file's path when it is
// a file-backed OpenCode-format storage session JSON under a storage-mode
// root of its agent, or "" otherwise (SQLite containers and virtual rows
// included). The root-mode walk mirrors ShouldCacheSkip, which excludes
// these same paths from the mtime skip cache.
func (fp *Processor) OpenCodeStorageSessionPath(file parser.DiscoveredFile) string {
	if !sessionwrite.IsOpenCodeFormatStorageAgent(file.Agent) {
		return ""
	}
	if filepath.Base(file.Path) == OpenCodeFormatDBName(file.Agent) {
		return ""
	}
	if IsOpenCodeFormatSQLiteVirtualPath(file.Agent, file.Path) {
		return ""
	}
	for _, dir := range fp.Writer.Sources().AgentDirs[file.Agent] {
		if dir == "" {
			continue
		}
		src := ResolveOpenCodeFormatSource(file.Agent, dir)
		if src.Mode != parser.OpenCodeSourceStorage {
			continue
		}
		rel, ok := IsUnder(dir, file.Path)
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

// storageTrustSnapshotFor records the session's current invalidation
// coordinates. It must be taken before the stat signature is captured:
// an invalidation arriving after the snapshot then reliably blocks the
// promotion, even when the change it signals is invisible to the stat
// signature (a same-size, same-mtime child rewrite).
func (fp *Processor) storageTrustSnapshotFor(path string) sessionwrite.StorageTrustSnapshot {
	fp.StorageTrustMu.Lock()
	defer fp.StorageTrustMu.Unlock()
	return sessionwrite.StorageTrustSnapshot{
		Epoch: fp.storageTrustEpoch,
		Gen:   fp.storageTrustGens[path],
	}
}

// openCodeStorageSessionGateState captures the session's current stat
// signature for the gate, along with the invalidation snapshot that any
// later promotion of this capture must present. It returns ok=false when
// the file is not a gateable storage session, this run force-parses, or
// the signature cannot be captured; such sessions never skip and never
// promote.
func (fp *Processor) openCodeStorageSessionGateState(
	file parser.DiscoveredFile,
) (string, sessionwrite.StorageTrustSnapshot, bool) {
	if fp.ForceParseRequested(file) {
		return "", sessionwrite.StorageTrustSnapshot{}, false
	}
	sessionPath := fp.OpenCodeStorageSessionPath(file)
	if sessionPath == "" {
		return "", sessionwrite.StorageTrustSnapshot{}, false
	}
	snap := fp.storageTrustSnapshotFor(sessionPath)
	state, ok := opencode.StatOpenCodeStorageSessionState(sessionPath)
	if !ok {
		return "", sessionwrite.StorageTrustSnapshot{}, false
	}
	return state, snap, true
}

// openCodeStorageSessionFresh reports whether the session's captured stat
// signature matches the last verified one, in which case its parse inputs
// are unchanged and it skips before fingerprinting.
func (fp *Processor) openCodeStorageSessionFresh(path, state string) bool {
	if state == "" {
		return false
	}
	fp.StorageTrustMu.Lock()
	defer fp.StorageTrustMu.Unlock()
	trusted, ok := fp.TrustedStorageSessions[path]
	return ok && trusted == state
}

// promoteOpenCodeStorageSession records the stat signature only for
// sessions whose fingerprint IDs cover the directories the signature walks.
func (fp *Processor) promoteOpenCodeStorageSession(
	path, state, hash string, snap sessionwrite.StorageTrustSnapshot,
) {
	if path == "" || !opencode.OpenCodeStorageFingerprintMatchesNames(path, hash) {
		return
	}
	fp.trustOpenCodeStorageSession(path, state, snap)
}

// trustOpenCodeStorageSession records a stat signature that was captured
// before a parse whose outcome the archive has since absorbed (results
// dropped as already stored, or confirmed written). The
// capture-before-parse ordering makes overlapping writes safe: a write
// landing between capture and parse leaves the parsed content newer than
// the signature, so the next capture mismatches and re-verifies. The
// snapshot check covers the writes that ordering cannot: an invalidation
// landing between capture and promotion (a watcher event classified while
// a full sync was mid-pass) bumps the session's generation, so the stale
// promotion is dropped and the next pass re-verifies by content.
func (fp *Processor) trustOpenCodeStorageSession(
	path, state string, snap sessionwrite.StorageTrustSnapshot,
) {
	if path == "" || state == "" {
		return
	}
	fp.StorageTrustMu.Lock()
	defer fp.StorageTrustMu.Unlock()
	if snap.Epoch != fp.storageTrustEpoch || snap.Gen != fp.storageTrustGens[path] {
		return
	}
	if fp.TrustedStorageSessions == nil {
		fp.TrustedStorageSessions = make(map[string]string)
	}
	fp.TrustedStorageSessions[path] = state
}

// stageOpenCodeStorageTrust decides what a finished parse means for the
// session's gate trust. A complete result set with no exclusions or
// deferred retries either re-verified the session (every result dropped as
// already stored — promote immediately) or produced content headed for the
// write batch (stage the state on the result; the write path promotes it
// once the batch is confirmed fully written). Anything else — retries,
// exclusions, policy-suppressed results — invalidates so the next pass
// re-verifies by content.
func (fp *Processor) stageOpenCodeStorageTrust(
	res *Result,
	path, state, hash string,
	snap sessionwrite.StorageTrustSnapshot,
	parsedCount int,
	resultSetComplete bool,
) {
	clean := resultSetComplete &&
		parsedCount > 0 &&
		len(res.ExcludedSessionIDs) == 0 &&
		res.RetrySessionIDs == nil
	if clean && len(res.Results) == 0 {
		fp.promoteOpenCodeStorageSession(path, state, hash, snap)
		return
	}
	fp.dropOpenCodeStorageTrust(path)
	if clean && opencode.OpenCodeStorageFingerprintMatchesNames(path, hash) {
		res.StorageTrustPath = path
		res.StorageTrustState = state
		res.StorageTrustSnap = snap
	}
}

// PromoteOpenCodeStorageTrustAfterWrite promotes the staged trust of every
// session in a written batch, but only when the batch verifiably persisted
// all of it: any failed, cwd-vetoed, or otherwise unwritten session leaves
// the whole batch unpromoted (write failures are not attributable to
// individual sessions), so those sessions re-verify on the next pass.
func (fp *Processor) PromoteOpenCodeStorageTrustAfterWrite(
	batch []sessionwrite.PendingWrite,
	writtenSessions, failedWrites, cwdFiltered int,
) {
	if failedWrites > 0 || cwdFiltered > 0 ||
		writtenSessions != len(batch) {
		return
	}
	for _, pw := range batch {
		fp.trustOpenCodeStorageSession(
			pw.StorageTrustPath, pw.StorageTrustState, pw.StorageTrustSnap,
		)
	}
}

// dropOpenCodeStorageTrust removes the session's trusted signature without
// bumping its invalidation generation. Used by the pass that owns the
// session's staged promotion (results in flight to the write batch, or an
// unclean parse), so the drop does not veto that same pass's promotion.
func (fp *Processor) dropOpenCodeStorageTrust(path string) {
	if path == "" {
		return
	}
	fp.StorageTrustMu.Lock()
	defer fp.StorageTrustMu.Unlock()
	delete(fp.TrustedStorageSessions, path)
}

// InvalidateOpenCodeStorageSession drops trust for one session and bumps
// its invalidation generation. Called when a watcher changed-path event
// resolves to the session: the event says something changed even if the
// stat signature cannot see it, so the next pass must re-verify by
// content. The generation bump extends that guarantee across a
// concurrently running pass — a promotion captured before the event
// presents a stale snapshot and is discarded, so it cannot restore the
// trust this invalidation revoked.
func (fp *Processor) InvalidateOpenCodeStorageSession(path string) {
	if path == "" {
		return
	}
	fp.StorageTrustMu.Lock()
	defer fp.StorageTrustMu.Unlock()
	delete(fp.TrustedStorageSessions, path)
	if fp.storageTrustGens == nil {
		fp.storageTrustGens = make(map[string]uint64)
	}
	fp.storageTrustGens[path]++
}

// ClearTrustedOpenCodeStorageSessions drops every trusted session state
// and starts a new trust epoch, so promotions staged before the clear are
// discarded. Called by resync, which rebuilds the archive from scratch and
// must re-verify every session against it.
func (fp *Processor) ClearTrustedOpenCodeStorageSessions() {
	fp.StorageTrustMu.Lock()
	defer fp.StorageTrustMu.Unlock()
	fp.TrustedStorageSessions = nil
	fp.storageTrustGens = nil
	fp.storageTrustEpoch++
}
