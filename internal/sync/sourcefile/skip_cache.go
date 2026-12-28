package sourcefile

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/trae"
	"go.kenn.io/agentsview/internal/parser/visualstudio"
	"go.kenn.io/agentsview/internal/parser/zcode"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func ProviderProcessCacheKey(
	file parser.DiscoveredFile,
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	providerSemantics parser.ProviderSyncSemantics,
) string {
	key := plannedSkipKey(source, fingerprint)
	if key == "" {
		key = file.Path
	}
	agent := file.Agent
	if agent == "" {
		agent = source.Provider
	}
	key = sessionwrite.ProviderAgentSkipCacheKey(key, agent)
	key = ProviderProcessCacheKeyWithHash(
		key, fingerprint, providerSemantics,
	)
	// A whole-container cache identity includes the parser data version: the
	// container has no stored row of its own. Session-scoped upgrades delete
	// the entries of containers with stale members during the upgrade.
	if providerPersistentSharedContainerSource(source) {
		key = appendCacheKeyParam(key, "data_version="+strconv.Itoa(db.AgentCacheDataVersion(agent)))
	}
	// Configuring ANTIGRAVITY_KEY enables in-process .pb decryption. Scope the
	// marker to the skip-cache key (never sessions.file_hash) so rowless
	// skipped .pb entries reparse after key setup while stored decrypted rows
	// stay intact if a later process runs without the key.
	if agent == parser.AgentAntigravityCLI &&
		strings.EqualFold(filepath.Ext(providerSkipLookupPath(file, source, fingerprint)), ".pb") &&
		antigravity.HasAntigravityKey() {
		key = appendCacheKeyParam(key, "antigravity_key=1")
	}
	return key
}

func appendCacheKeyParam(key, param string) string {
	if strings.Contains(key, "?") {
		return key + "&" + param
	}
	return key + "?" + param
}

// SplitProviderSkipCachePath separates the filesystem path from the provider
// qualifier carried by a skip-cache identity. Remote import translates only
// the path and reattaches the suffix after the path mapping succeeds.
func SplitProviderSkipCachePath(key string) (path, suffix string) {
	path, qualified, ok := strings.Cut(key, db.ProviderAgentSkipMarker)
	if !ok {
		return key, ""
	}
	return path, db.ProviderAgentSkipMarker + qualified
}

// legacyProviderSkipCacheKey removes the agent qualifier from a provider cache
// key while retaining any hash or data-version suffix. Successful processing
// clears this predecessor alongside the scoped key so upgrades do not retain
// dead path-only cache entries.
func legacyProviderSkipCacheKey(key string) string {
	base, qualified, ok := strings.Cut(key, db.ProviderAgentSkipMarker)
	if !ok {
		return ""
	}
	_, suffix, hasSuffix := strings.Cut(qualified, "?")
	if !hasSuffix {
		return base
	}
	return base + "?" + suffix
}

func ProviderProcessCacheKeyWithHash(
	key string,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
) string {
	if key == "" {
		return ""
	}
	if fingerprint.Hash == "" || !semantics.FingerprintHashInCacheKey {
		return key
	}
	return key + "?source_hash=" + fingerprint.Hash
}

// providerSkipCacheEntryFreshInDB reports whether a skip-cache hit is
// still consistent with the archive. rowHashVerified additionally reports
// that the current fingerprint's content hash was compared against a
// stored session row and matched -- the only cache outcome strong enough
// to stamp a provider_freshness digest, since the other fresh returns
// (hash-free semantics, whole-container identity, no stored row yet)
// never consult a row.
func (fp *Processor) providerSkipCacheEntryFreshInDB(ctx context.Context,
	file parser.DiscoveredFile,
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	providerSemantics parser.ProviderSyncSemantics,
) (fresh, rowHashVerified bool) {
	agent := file.Agent
	if agent == "" {
		agent = source.Provider
	}
	if fingerprint.Hash == "" ||
		!providerSemantics.FingerprintHashRequiredForFreshness {
		return true, false
	}
	if providerPersistentSharedContainerSource(source) {
		// A whole-container source (Omnigent chat.db, Cursor IDE state.vscdb)
		// has only virtual member rows in the archive, so its entry is fresh
		// without ever finding a row for the physical container path: the
		// cache identity already carries the container hash and parser data
		// version. This is distinct from
		// ProviderSyncSemantics.SkipCacheFreshWithoutStoredRow below, which
		// trusts an entry only while NO row exists yet and resumes stored-row
		// hash validation once the provider persists one.
		return true, false
	}
	lookupPath := providerSkipLookupPath(file, source, fingerprint)
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(lookupPath)
	}
	if providerSemantics.SkipCacheFreshWithoutStoredRow {
		storedIDs, err := fp.Writer.DB.ListSessionIDsByFilePath(ctx,
			lookupPath, string(agent),
		)
		if err == nil && len(storedIDs) == 0 {
			// A cached parse failure or intentionally ignored source has no
			// persisted row or hash to compare. Retry suppression is therefore
			// mtime/source-signal based until a row exists: a same-mtime rewrite
			// cannot be distinguished in this no-row state. Hash validation applies
			// once a session has actually been stored.
			return true, false
		}
	}
	matched := fp.providerFingerprintHashMatchesDB(ctx,
		agent, lookupPath, fingerprint,
		providerSemantics.FingerprintHashRequiredForFreshness,
	)
	return matched, matched
}

func ProcessFileUsesProvider(agent parser.AgentType) bool {
	switch agent {
	case parser.AgentForge, parser.AgentGoose, parser.AgentPiebald,
		parser.AgentWarp, parser.AgentZCode, parser.AgentCrush,
		parser.AgentFreebuffDesktop:
		return true
	default:
		return false
	}
}

func (fp *Processor) shouldSkipProviderSource(ctx context.Context,
	file parser.DiscoveredFile,
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
) bool {
	agent := file.Agent
	if agent == "" {
		agent = source.Provider
	}
	if !providerSourceSupportsPersistedFreshness(agent) {
		return false
	}
	if fp.ForceParseRequested(file) {
		return false
	}
	lookupPath := providerSkipLookupPath(file, source, fingerprint)
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(lookupPath)
	}
	storedSize, storedMtime, ok := fp.Writer.DB.GetFileInfoByAgentPath(ctx,
		lookupPath, string(agent),
	)
	if !ok {
		return false
	}
	if fingerprint.Size != 0 && storedSize != fingerprint.Size {
		return false
	}
	if storedMtime != fingerprint.MTimeNS {
		return false
	}
	if !fp.providerFingerprintHashMatchesDB(ctx,
		agent, lookupPath,
		fingerprint,
		semantics.FingerprintHashRequiredForFreshness,
	) {
		return false
	}
	return fp.Writer.DB.GetDataVersionByAgentPath(ctx,
		lookupPath, string(agent),
	) >= db.CurrentDataVersion()
}

func providerSourceSupportsPersistedFreshness(agent parser.AgentType) bool {
	switch agent {
	case parser.AgentForge, parser.AgentGoose, parser.AgentWarp, parser.AgentZCode,
		parser.AgentCrush:
		return true
	default:
		return false
	}
}

func providerSkipLookupPath(
	file parser.DiscoveredFile,
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
) string {
	for _, path := range []string{
		fingerprint.Key,
		source.FingerprintKey,
		source.DisplayPath,
		source.Key,
		file.Path,
	} {
		if path != "" {
			return path
		}
	}
	return file.Path
}

func (fp *Processor) ShouldCacheSkip(
	file parser.DiscoveredFile,
) bool {
	if file.Agent == parser.AgentKiro {
		if filepath.Base(file.Path) == KiroSQLiteDBName {
			return false
		}
		if _, _, ok := ParseKiroSQLiteVirtualPath(file.Path); ok {
			return false
		}
	}
	if file.Agent == parser.AgentZed {
		if filepath.Base(file.Path) == "threads.db" {
			return false
		}
		if _, _, ok := parser.ParseVirtualSourcePathForBase(file.Path, "threads.db"); ok {
			return false
		}
	}
	if file.Agent == parser.AgentZCode {
		if filepath.Base(file.Path) == zcode.ZCodeDBName {
			return false
		}
		if _, _, ok := parser.ParseVirtualSourcePathForBase(file.Path, zcode.ZCodeDBName); ok {
			return false
		}
	}
	if file.Agent == parser.AgentGoose {
		if filepath.Base(file.Path) == parser.GooseDBName {
			return false
		}
		if _, _, ok := parser.ParseVirtualSourcePathForBase(
			file.Path, parser.GooseDBName,
		); ok {
			return false
		}
	}
	if file.Agent == parser.AgentShelley {
		if filepath.Base(file.Path) == ShelleyDBFile {
			return false
		}
		if _, _, ok := parser.ParseVirtualSourcePathForBase(file.Path, ShelleyDBFile); ok {
			return false
		}
	}
	if file.Agent == parser.AgentTrae {
		if filepath.Base(file.Path) == "state.vscdb" {
			return false
		}
		if _, _, ok := trae.SplitTraeVirtualPath(file.Path); ok {
			return false
		}
	}
	if file.Agent == parser.AgentVSCopilot {
		// Visual Studio Copilot conversations are skipped by a composite
		// fingerprint spanning every sibling trace file (see
		// processVisualStudioCopilot). The generic skip cache keys on the
		// representative file's mtime alone, so a cached entry would bypass that
		// composite check and miss a sibling-only change or removal.
		if parser.IsVisualStudioCopilotTraceFile(file.Path) {
			return false
		}
		if _, _, ok := visualstudio.SplitVisualStudioCopilotVirtualPath(file.Path); ok {
			return false
		}
	}
	if file.Agent == parser.AgentAider {
		// Aider fans one physical history file out into per-run virtual
		// sessions. A mtime-only skip can hide same-mtime content changes,
		// missing run rows, or stale per-run data versions before the
		// provider fingerprint and dropUnchangedSharedSQLiteResults hash
		// checks run, so all Aider freshness stays on that provider-aware path.
		return false
	}
	if !sessionwrite.IsOpenCodeFormatStorageAgent(file.Agent) {
		return true
	}
	if filepath.Base(file.Path) == OpenCodeFormatDBName(file.Agent) {
		return false
	}
	if IsOpenCodeFormatSQLiteVirtualPath(file.Agent, file.Path) {
		return false
	}
	for _, dir := range fp.Writer.Sources().AgentDirs[file.Agent] {
		if dir == "" {
			continue
		}
		src := ResolveOpenCodeFormatSource(file.Agent, dir)
		if src.Mode != parser.OpenCodeSourceStorage {
			continue
		}
		if rel, ok := IsUnder(dir, file.Path); ok {
			rel = filepath.ToSlash(rel)
			sessionPrefix := "storage/" +
				filepath.Base(src.SessionRoot) + "/"
			return !strings.HasPrefix(rel, sessionPrefix)
		}
	}
	return true
}

// RestoreLongerCopies removes the noted sessions from a finished rebuild when
// the archive still has the longer copy, so that the orphan copy carries that
// one over. It compares the result, because a rebuild can miss the longer file
// for many reasons: it is gone, damaged, filtered, or no longer configured. The
// orphan copy leaves out the excluded IDs, so those keep the rebuilt session.
func (fp *Processor) RestoreLongerCopies(ctx context.Context, rebuilt, archive *archivedb.DB, excluded []string) error {
	var shorter []string
	var err error
	fp.Writer.LongerArchived.Range(func(id, _ any) bool {
		if slices.Contains(excluded, id.(string)) {
			return true
		}
		var kept, stored *db.Session
		if kept, err = rebuilt.GetSessionFull(ctx, id.(string)); err != nil {
			return false
		}
		if stored, err = archive.GetSessionFull(ctx, id.(string)); err != nil {
			return false
		}
		if kept == nil || kept.DeletedAt != nil || stored == nil || stored.DeletedAt != nil || stored.FilePath == nil {
			return true
		}
		kept.KeepLongerCopy()
		if kept.YieldsTo(*stored.FilePath, stored.MessageCount, stored.DataVersion) {
			shorter = append(shorter, id.(string))
		}
		return true
	})
	if err != nil {
		return err
	}
	_, err = rebuilt.DeleteParserExcludedSessions(ctx, shorter)
	return err
}

// longerCopyKept reports whether file lost to a longer copy before and has not
// changed since. A rebuild has to compare its copies again.
func (fp *Processor) longerCopyKept(file parser.DiscoveredFile) bool {
	if !sessionwrite.AppendOnlyTranscripts(file.Agent) || fp.Writer.ArchiveStore != nil || fp.ForceParseBypassesCache(file) {
		return false
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return false
	}
	fp.Writer.SkipMu.RLock()
	mtime, cached := fp.Writer.SkipCache[sessionwrite.LongerCopySkipKey(file.Path, file.Agent, info.Size())]
	fp.Writer.SkipMu.RUnlock()
	return cached && info.ModTime().UnixNano() == mtime
}

// ClearSkip removes a skip-cache entry when a file produces a valid session.
// Its work count has the same cardinality-regression role as CacheSkip's.
func (fp *Processor) ClearSkip(ctx context.Context, path string) int {
	work, err := fp.ClearSkipPersistent(ctx, path)
	if err != nil {
		log.Printf("clearing persisted skip cache for %s: %v", path, err)
	}
	return work
}

func (fp *Processor) ClearSkipInMemory(path string) int {
	base, _, _ := strings.Cut(path, sessionwrite.SourceHashSkipMarker)
	fp.Failures.Clear(base)
	if _, suffix := SplitProviderSkipCachePath(base); suffix == "" {
		for agent := range fp.Writer.Sources().ProviderFactories {
			fp.Failures.Clear(sessionwrite.ProviderAgentSkipCacheKey(base, agent))
		}
	}
	fp.Writer.SkipMu.Lock()
	defer fp.Writer.SkipMu.Unlock()
	failurePath, _ := SplitProviderSkipCachePath(base)
	delete(fp.PiebaldFailureMemo, failurePath)
	before := len(fp.Writer.SkipCache)
	work := fp.Writer.RemoveSkipHashSiblingsLocked(path)
	delete(fp.Writer.SkipCache, path)
	delete(fp.Writer.SkipFingerprints, path)
	legacyPath := legacyProviderSkipCacheKey(path)
	if legacyPath != "" {
		work += fp.Writer.RemoveSkipHashSiblingsLocked(legacyPath)
		delete(fp.Writer.SkipCache, legacyPath)
		delete(fp.Writer.SkipFingerprints, legacyPath)
	}
	fp.Writer.SkipCacheDirty = fp.Writer.SkipCacheDirty || len(fp.Writer.SkipCache) != before
	return work
}

func (fp *Processor) ClearSkipPersistent(ctx context.Context, path string) (int, error) {
	work := fp.ClearSkipInMemory(path)
	legacyPath := legacyProviderSkipCacheKey(path)
	if fp.Ephemeral {
		return work, nil
	}
	base, _, _ := strings.Cut(path, sessionwrite.SourceHashSkipMarker)
	err := fp.Writer.DB.DeleteSkippedFileAndPrefix(ctx,
		base, base+sessionwrite.SourceHashSkipMarker,
	)
	if legacyPath != "" {
		legacyBase, _, _ := strings.Cut(legacyPath, sessionwrite.SourceHashSkipMarker)
		err = errors.Join(err, fp.Writer.DB.DeleteSkippedFileAndPrefix(ctx,
			legacyBase, legacyBase+sessionwrite.SourceHashSkipMarker,
		))
	}
	return work, err
}

// PersistSkipCache writes the in-memory skip cache to the
// database so skipped files survive process restarts.
// Returns the number of entries persisted.
func (fp *Processor) PersistSkipCache(ctx context.Context) int {
	return fp.PersistSkipCacheInto(ctx, fp.Writer.DB)
}

// FlushFailureCache makes recorded source failures durable. Passes that end
// incomplete call it directly: a failed pass is exactly when new failures were
// recorded, and it must not promote that pass's ordinary skip entries.
func (fp *Processor) FlushFailureCache(ctx context.Context) {
	fp.FlushFailureCacheInto(ctx, fp.Writer.DB)
}

func (fp *Processor) FlushFailureCacheInto(ctx context.Context, target *archivedb.DB) {
	// An unwritable target is not an error: the cache stays in memory and the
	// next flush to a writable archive carries it.
	if fp.Ephemeral || target.ReadOnly() || target.WriterClosed() {
		return
	}
	if err := fp.Failures.Flush(ctx, target.DB); err != nil {
		log.Printf("%v", err)
	}
}

// PersistSkipCacheInto writes the current skip cache into target. A resync build
// persists into the replacement database (not the active one) so the post-swap
// engine reloads warm skip state.
func (fp *Processor) PersistSkipCacheInto(ctx context.Context, target *archivedb.DB) int {
	if fp.Ephemeral {
		return 0
	}
	fp.FlushFailureCacheInto(ctx, target)
	fp.Writer.SkipMu.Lock()
	if target == fp.Writer.DB && !fp.Writer.SkipCacheDirty {
		count := len(fp.Writer.SkipCache)
		fp.Writer.SkipMu.Unlock()
		return count
	}
	snapshot := make(map[string]int64, len(fp.Writer.SkipCache))
	maps.Copy(snapshot, fp.Writer.SkipCache)
	if target == fp.Writer.DB {
		fp.Writer.SkipCacheDirty = false
	}
	fp.Writer.SkipMu.Unlock()

	if err := target.ReplaceSkippedFiles(ctx, snapshot); err != nil {
		fp.Writer.SkipMu.Lock()
		fp.Writer.SkipCacheDirty = true
		fp.Writer.SkipMu.Unlock()
		log.Printf("persisting skip cache: %v", err)
	}
	return len(snapshot)
}
