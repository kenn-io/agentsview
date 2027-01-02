package sourcefile

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/codebuff"
	"go.kenn.io/agentsview/internal/parser/cowork"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// providerSourceMtime resolves a provider-sourced file's effective mtime through
// the owning provider's Fingerprint. The boolean reports whether the provider
// runtime produced a usable timestamp; a false result tells the caller to fall
// back to the legacy mtime path.
func (fp *Processor) ProviderFingerprint(ctx context.Context, provider parser.Provider, source parser.SourceRef) (parser.SourceFingerprint, error) {
	if reusable, ok := provider.(parser.StoredFingerprintProvider); ok {
		return reusable.FingerprintWithStored(ctx, source, func(path string) (string, bool) {
			if fp.Writer.PathRewriter != nil {
				path = fp.Writer.PathRewriter(path)
			}
			return fp.Writer.DB.GetFileHashByAgentPath(ctx, path, string(provider.Definition().Type))
		})
	}
	return provider.Fingerprint(ctx, source)
}

// ProviderDBBackedSourceFresh reports whether a DB-backed provider source is
// already stored at the current data version with an unchanged source mtime
// and, when required by the provider, an unchanged content hash. This is the
// change-detection half of the legacy *PendingSessionIDs helpers.
func (fp *Processor) ProviderDBBackedSourceFresh(ctx context.Context,
	agent parser.AgentType,
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
) bool {
	if fp.Writer.ForceParse || fp.ForceFullParse {
		return false
	}
	if fingerprint.MTimeNS == 0 {
		return false
	}
	lookupPath := ""
	for _, candidate := range []string{
		fingerprint.Key,
		source.FingerprintKey,
		source.DisplayPath,
		source.Key,
	} {
		if candidate != "" {
			lookupPath = candidate
			break
		}
	}
	if lookupPath == "" {
		return false
	}
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(lookupPath)
	}
	_, storedMtime, ok := fp.Writer.DB.GetFileInfoByAgentPath(ctx,
		lookupPath, string(agent),
	)
	if !ok {
		return false
	}
	statsMatch := storedMtime == fingerprint.MTimeNS
	if !statsMatch &&
		(fingerprint.Hash == "" || !providerFingerprintHashEstablishesFreshness(agent)) {
		return false
	}
	required := !statsMatch
	if factory, ok := fp.Writer.Sources().ProviderFactories[agent]; ok && factory != nil {
		required = required || factory.Capabilities().Sync.FingerprintHashRequiredForFreshness
	}
	if fingerprint.Hash != "" && (!statsMatch || required) &&
		!fp.providerFingerprintHashMatchesDB(ctx, agent, lookupPath, fingerprint, required) {
		return false
	}
	return fp.Writer.DB.GetDataVersionByAgentPath(ctx,
		lookupPath, string(agent),
	) >= db.CurrentDataVersion()
}

// ShouldSkipFile returns true when the file's size and mtime
// match what is already stored in the database (by session ID).
// This relies on mtime changing on any write, which holds for
// append-only session files under normal filesystem behavior.
// S3 callers pass an object fingerprint to guard same-size,
// same-timestamp rewrites on object stores with coarse mtimes.
func (fp *Processor) ShouldSkipFile(ctx context.Context,
	sessionID string, info os.FileInfo,
) bool {
	return fp.shouldSkipFileWithPrefix(ctx, fp.Writer.IDPrefix, sessionID, info)
}

// providerSourceUnchangedInDB reports whether a provider source's persisted
// file metadata already matches its current fingerprint, so a reparse would be
// a no-op. It compares the DB-stored file_size/file_mtime for the source's
// path against the fingerprint and requires a current data_version, mirroring
// shouldSkipByPath for the provider-authoritative runtime. For providers whose
// fingerprint stat is a shared container's (see
// providerFingerprintHashEstablishesFreshness), a matching stored content hash
// establishes freshness even when the stat moved. A source with no stored row,
// an empty key, or a non-fingerprint identity (no size, e.g. a tombstone)
// never matches and therefore reparses.
func (fp *Processor) providerSourceUnchangedInDB(
	ctx context.Context,
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
	preParseStatHash *sessionwrite.PendingProviderStatHash,
) bool {
	if fingerprint.MTimeNS == 0 && fingerprint.Size == 0 {
		return false
	}
	lookupPath := ProviderDiscoveredPath(source)
	if lookupPath == "" {
		return false
	}
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(lookupPath)
	}
	agent := source.Provider
	storedSize, storedMtime, ok := fp.Writer.DB.GetFileInfoByAgentPath(ctx,
		lookupPath, string(agent),
	)
	if !ok {
		return false
	}
	statsMatch := storedSize == fingerprint.Size && storedMtime == fingerprint.MTimeNS
	if !statsMatch && (fingerprint.Hash == "" ||
		(!providerFingerprintHashEstablishesFreshness(agent) && !parser.HasOpenCodeStorageFingerprint(fingerprint.Hash))) {
		return false
	}
	var storedHash string
	if fingerprint.Hash != "" && (!statsMatch || semantics.FingerprintHashRequiredForFreshness) {
		storedHash, _ = fp.Writer.DB.GetFileHashByAgentPath(ctx, lookupPath, string(agent))
	}
	if !ProviderFingerprintMatchesStored(agent, fingerprint, storedSize, storedMtime, storedHash, semantics.FingerprintHashRequiredForFreshness) {
		return false
	}
	project, _ := fp.Writer.DB.GetProjectByAgentPath(ctx, lookupPath, string(agent))
	stored := sourcedb.VirtualContainerMemberFreshness{
		Project:     project,
		DataVersion: fp.Writer.DB.GetDataVersionByAgentPath(ctx, lookupPath, string(agent)),
	}
	fresh := ProviderSourceMetadataFresh(stored)
	if fresh && agent == parser.AgentClaude && fp.claudeSubagentMetaTitleChanged(ctx, ProviderDiscoveredPath(source)) {
		fresh = false
	}
	if fresh {
		fp.stampProviderStatHashForConfirmedSource(ctx, preParseStatHash)
	}
	return fresh
}

// claudeSubagentMetaTitleChanged reports whether a Claude subagent transcript's
// sibling .meta.json sidecar (or any continuation sibling's sidecar) requires
// a full reparse. Local sources compare per-file stat digests stored in
// provider_freshness; path-rewritten remote imports compare content-based
// digests under the stable rewritten key so fresh temp-file stats never cause
// redundant reparses while edits and deletions refresh stored titles. When no
// digest is stored yet, it falls back to checking whether any companion
// description exists for an unnamed stored session.
func (fp *Processor) claudeSubagentMetaTitleChanged(
	ctx context.Context, path string,
) bool {
	metaPath, ok := claude.ClaudeSubagentMetaPath(path)
	if !ok {
		return false
	}
	if _, err := claude.ClaudeSubagentMetaPaths(ctx, path); err != nil {
		return true
	}
	if fp.Writer.DB.ArchiveContent().UsageOnly() {
		return false
	}
	lookupMetaPath := metaPath
	var currentDigest uint64
	if fp.Writer.PathRewriter != nil {
		lookupMetaPath = fp.Writer.PathRewriter(metaPath)
		currentDigest = claude.ClaudeSubagentMetaContentHash(ctx, path)
	} else if fp.providerStatDigestEligible(parser.AgentClaude) {
		currentDigest = claude.ClaudeSubagentMetaStatHash(ctx, path)
	}
	if currentDigest != 0 && lookupMetaPath != "" {
		storedDigest, hasStored := SourceFreshnessSnapshotFrom(ctx).StatHash(
			string(parser.AgentClaude), lookupMetaPath,
		)
		var hashErr error
		if !hasStored {
			storedDigest, hasStored, hashErr = fp.Writer.DB.GetProviderStatHash(
				ctx, parser.AgentClaude, lookupMetaPath,
			)
		}
		if hashErr == nil && hasStored {
			return storedDigest != currentDigest
		}
		// Pre-existing remote Claude subagents imported before companion
		// tracking have no stored companion digest; force one authoritative
		// parse so edits or removals before upgrade are not stamped over.
		if fp.Writer.PathRewriter != nil {
			return true
		}
	}
	descs := claude.ClaudeSubagentMetaDescriptions(ctx, path)
	if !slices.ContainsFunc(descs, func(d string) bool { return d != "" }) {
		return false
	}
	id := fp.Writer.IDPrefix + strings.TrimSuffix(filepath.Base(path), ".jsonl")
	storedName, found, err := fp.Writer.DB.GetSessionName(ctx, id)
	if err != nil || !found {
		return true
	}
	return storedName == ""
}

func ProviderSourceMetadataFresh(stored sourcedb.VirtualContainerMemberFreshness) bool {
	return stored.DataVersion >= db.CurrentDataVersion() &&
		!parser.NeedsProjectReparse(stored.Project)
}

func ProviderFingerprintMatchesStored(agent parser.AgentType, fingerprint parser.SourceFingerprint, size, mtime int64, hash string, required bool) bool {
	if size != fingerprint.Size || mtime != fingerprint.MTimeNS {
		return fingerprint.Hash != "" &&
			(providerFingerprintHashEstablishesFreshness(agent) || parser.HasOpenCodeStorageFingerprint(fingerprint.Hash)) &&
			hash == fingerprint.Hash
	}
	return fingerprint.Hash == "" || !required || hash == fingerprint.Hash
}

func (fp *Processor) providerFingerprintHashMatchesDB(ctx context.Context,
	agent parser.AgentType,
	lookupPath string,
	fingerprint parser.SourceFingerprint,
	required bool,
) bool {
	if fingerprint.Hash == "" || !required {
		return true
	}
	storedHash, ok := fp.Writer.DB.GetFileHashByAgentPath(ctx,
		lookupPath, string(agent),
	)
	return ok && ProviderFingerprintMatchesStored(agent, fingerprint, fingerprint.Size, fingerprint.MTimeNS, storedHash, required)
}

// providerFingerprintHashEstablishesFreshness reports whether a matching
// stored fingerprint hash alone proves a source unchanged when its stored
// size/mtime no longer match. Hermes state members inherit their shared
// container's stat (state.db size and mtime), so any single-member change
// invalidates every member's stat identity; the per-member hash covers the
// member's full parse input (session row, messages, selected transcript), so
// a matching stored hash bounds re-parse and rewrite work to the changed
// members instead of the whole archive. Octop threads inherit octop.db's size
// the same way, and their hash is the thread's change token. Antigravity CLI
// sessions add the size and mtime of the root's shared history and workspace
// cache, and their hash covers the session's own files plus its part of the
// shared ones. Providers whose fingerprint stat is per-source stay stat-gated: a
// stat mismatch there means real change.
func providerFingerprintHashEstablishesFreshness(agent parser.AgentType) bool {
	return agent == parser.AgentHermes ||
		agent == parser.AgentAugureDesktop ||
		agent == parser.AgentFreebuffDesktop ||
		agent == parser.AgentOctop ||
		agent == parser.AgentAntigravityCLI
}

// shouldSkipByPath checks file size and mtime against what is
// stored in the database by file_path. Used for codex/gemini
// files where the session ID requires parsing.
func (fp *Processor) shouldSkipByPath(ctx context.Context,
	path string, info os.FileInfo,
) bool {
	if fp.Writer.ForceParse || fp.ForceFullParse {
		return false
	}
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	storedSize, storedMtime, ok := fp.Writer.DB.GetFileInfoByPath(ctx, lookupPath)
	if !ok {
		return false
	}
	if storedSize != info.Size() ||
		storedMtime != info.ModTime().UnixNano() {
		return false
	}
	if fp.Writer.DB.GetDataVersionByPath(ctx, lookupPath) <
		db.CurrentDataVersion() {
		return false
	}
	return true
}

// fakeSnapshotInfo wraps a pre-computed size and mtime
// (nanoseconds) as os.FileInfo so that shouldSkipByPath can
// be reused for OpenHands snapshot-based skip detection.
type fakeSnapshotInfo struct {
	fName  string
	fSize  int64
	fMtime int64
}

func (f fakeSnapshotInfo) Name() string { return f.fName }

func (f fakeSnapshotInfo) Size() int64 { return f.fSize }

func (f fakeSnapshotInfo) Mode() os.FileMode { return 0 }

func (f fakeSnapshotInfo) ModTime() time.Time {
	return time.Unix(0, f.fMtime)
}

func (f fakeSnapshotInfo) IsDir() bool { return false }

func (f fakeSnapshotInfo) Sys() any { return nil }

// providerSingleSessionFresh reports whether a single-session JSONL
// provider's source (Claude) maps to a stored session that is already
// up to date: the source size and mtime match what is stored, every active row
// for the source is at the current parser data version, and the main row's
// project does not need reparse. It reproduces the legacy Claude process arm's
// ShouldSkipFile gate so an unchanged session is skipped instead of re-parsed
// every full sync. Providers without incremental append, multi-session sources,
// or sources that are not a single physical file are never considered fresh
// here and always fall through to the full parse.
func (fp *Processor) providerSingleSessionFresh(
	ctx context.Context,
	provider parser.Provider,
	source parser.SourceRef,
	file parser.DiscoveredFile,
) (mtime int64, fresh bool, forceReplace bool, contentVerified bool) {
	// Match the legacy ShouldSkipFile gate, which keyed off the
	// engine-wide ForceParse (parse-diff) flag only. A per-file
	// ForceParse (set by SyncSingleSession to bypass the error skip
	// cache) must not defeat the DB-freshness skip: an unchanged session
	// is still skipped so a single-session resync does not, for example,
	// reapply a worktree project mapping to a file that has not changed.
	if fp.Writer.ForceParse || fp.ForceFullParse || file.ForceFullParse {
		return 0, false, false, false
	}
	// Claude is the single-physical-file provider that takes the
	// append-only incremental path. Its source stem is the session ID,
	// so DB freshness can be checked by that ID even though a DAG fork
	// can later split the file into several sessions.
	if provider.Definition().Type != parser.AgentClaude {
		return 0, false, false, false
	}
	if provider.Capabilities().Source.IncrementalAppend !=
		parser.CapabilitySupported {
		return 0, false, false, false
	}
	path := ProviderDiscoveredPath(source)
	if path == "" {
		return 0, false, false, false
	}
	sessionID := ClaudeSessionIDFromPath(path)
	if sessionID == "" {
		return 0, false, false, false
	}
	if fp.claudeSubagentMetaTitleChanged(ctx, path) {
		return 0, false, true, false
	}
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	fullID := sessionwrite.ApplyIDPrefixToID(fp.Writer.IDPrefix, sessionID)
	// statPath is the on-disk file the stat came from: lookupPath when it
	// resolves (local sync, where lookupPath == path), otherwise the physical
	// source path (remote sync rewrites path to a non-local logical key). The
	// content guard below hashes statPath, so it must be the openable file.
	statPath := lookupPath
	info, err := os.Stat(lookupPath)
	if err != nil {
		statPath = path
		info, err = os.Stat(path)
		if err != nil {
			return 0, false, false, false
		}
	}
	// A source-missing primary must read as unavailable here: it cannot
	// vouch for the source (ShouldSkipFile ignores it), so only the rowless
	// marker can prove an unchanged source that no longer admits a primary.
	primaryPath := fp.Writer.DB.GetSessionFilePathNotSourceMissing(ctx, fullID)
	if primaryPath == "" {
		fresh, contentVerified := fp.claudeSourceFreshWithoutPrimary(
			ctx, lookupPath, statPath, info, "",
		)
		if !fresh {
			return 0, false, false, false
		}
		if fp.providerIncrementalIdentityChanged(ctx, lookupPath, info) {
			return 0, false, true, false
		}
		return info.ModTime().UnixNano(), true, false, contentVerified
	}
	if primaryPath != lookupPath {
		// A directory rename can preserve size, mtime, inode, and content.
		// Freshness by session ID alone would keep the vanished source path
		// forever instead of parsing the discovered destination and updating
		// source ownership.
		return 0, false, false, false
	}
	if !fp.ShouldSkipFile(ctx, sessionID, info) {
		return 0, false, false, false
	}
	// Claude transcripts can fan out into several active DAG sessions. The
	// filename stem identifies only the main row, so its current version cannot
	// hide a stale restored fork that shares the same source path. Forks the CWD
	// filter intentionally preserves are the exception: the filter-scoped
	// cleanup guard below re-evaluates them on every pass.
	_, sourceDataVersion, _, _, sourceFound := fp.Writer.DB.GetSourceRepairStateByAgentPath(ctx,
		lookupPath, string(parser.AgentClaude),
	)
	if !sourceFound ||
		(sourceDataVersion < db.CurrentDataVersion() &&
			!fp.claudeSourceStaleRowsArePreservedForks(
				ctx, lookupPath, true,
			)) {
		return 0, false, false, false
	}
	if fp.providerIncrementalIdentityChanged(ctx, lookupPath, info) {
		return 0, false, true, false
	}
	contentChanged, contentVerified := fp.providerIncrementalContentChanged(ctx,
		fullID, statPath, info,
	)
	if contentChanged {
		return 0, false, true, contentVerified
	}
	if sourceDataVersion < db.CurrentDataVersion() &&
		fp.claudeSourceNeedsStaleForkReconciliation(ctx, lookupPath) {
		// A baseline-free upgrade parse can refresh the primary row before it
		// has authority to tombstone an omitted legacy fork. Keep parsing this
		// exact source until a later baseline-backed pass finishes cleanup.
		return 0, false, false, false
	}
	sess, _ := fp.Writer.DB.GetSession(ctx, fullID)
	return info.ModTime().UnixNano(), sess != nil &&
		sess.Project != "" &&
		!parser.NeedsProjectReparse(sess.Project), false, contentVerified
}

func (fp *Processor) providerIncrementalIdentityChanged(ctx context.Context,
	lookupPath string,
	info os.FileInfo,
) bool {
	if fp.Writer.PathRewriter != nil {
		// Remote imports rewrite per-run temp paths to stable source paths;
		// the temp inode is expected to change between identical downloads.
		return false
	}
	curInode, curDevice := filestat.Identity(lookupPath, info)
	return fp.Writer.DB.FileIdentityChanged(ctx, lookupPath, curInode, curDevice)
}

// providerIncrementalContentChanged reports whether a single-session JSONL
// source whose size, mtime, and file identity already match the stored row
// nonetheless holds different bytes than were last parsed. It is the last
// guard against a same-size, same-mtime, same-inode in-place rewrite: two
// fast writes landing in one filesystem mtime granule (or a coarse-mtime
// filesystem) leave every stat signal identical, so only the content hash
// distinguishes a genuine rewrite from an unchanged file.
//
// hashPath is the physical file the stat came from -- the local path for
// local sources, the materialized download for remote (path-rewritten)
// sources. The stored file_hash is computed over those same materialized
// bytes on both the full-parse (hashJSONLSourceFile) and incremental
// (ComputeFileHashPrefix) paths, so the on-disk prefix hash is directly
// comparable regardless of the logical key the row is stored under. That is
// also why this is the correct freshness signal for remote sync: every
// re-download gets a fresh inode, so the inode net is disabled to avoid a
// false-positive re-parse, but identical content still hashes equal here while
// a genuine rewrite does not. ShouldSkipFile has already confirmed the stored
// file_size equals the current size, so the prefix hash covers the stored byte
// range. Rows without a stored hash (legacy or non-fingerprinted) report an
// unverified match. Gate-eligible local sources then fall through to the
// fingerprint path once, while sources that cannot use the local-stat gate
// preserve the legacy size/mtime/identity freshness behavior.
func (fp *Processor) providerIncrementalContentChanged(ctx context.Context,
	fullID, hashPath string,
	info os.FileInfo,
) (changed, verified bool) {
	storedHash, ok := fp.Writer.DB.GetSessionFileHash(ctx, fullID)
	if !ok || storedHash == "" {
		return false, false
	}
	curHash, err := fp.contentCheckHash(hashPath, info.Size())
	if err != nil {
		return false, false
	}
	return curHash != storedHash, true
}

// providerStatFreshnessMtime derives the cache mtime key from the same
// rule the provider's cold-write fingerprint uses. Codebuff/Freebuff
// delegate to parser.CodebuffCompanionMtime, which is the single
// source of truth for the max(chat, run-state, chat-meta) derivation;
// Codex folds session_index.jsonl exactly as its fingerprint stamps
// file_mtime (parser.CodexEffectiveMtime), so a cold→warm cycle does
// not drift; other MultiFileStatHasher agents fall through to
// chat-only since they have no sibling companions to fold in.
func (fp *Processor) providerStatFreshnessMtime(
	agent parser.AgentType,
	lookupPath string,
	chatInfo os.FileInfo,
) int64 {
	switch agent {
	case parser.AgentCodebuff, parser.AgentFreebuff:
		return codebuff.CodebuffCompanionMtime(lookupPath, chatInfo)
	case parser.AgentCline:
		_, mtime := ClineEffectiveStat(lookupPath, chatInfo)
		return mtime
	case parser.AgentCodex:
		return fp.Writer.CodexMetadata().EffectiveMtime(
			lookupPath, chatInfo.ModTime().UnixNano(),
		)
	default:
		return chatInfo.ModTime().UnixNano()
	}
}

// providerStatDigestEligible reports whether this engine may stage,
// stamp, or consult a provider_freshness stat digest for the agent. The
// content-hashing JSONL providers (Claude, Codex family, Evener) are
// ineligible under a PathRewriter: a remote import materializes a fresh
// physical file whose mtime is copied from the remote and whose ctime is
// the import clock, so a same-stat different-content re-download can
// collide with a stored digest inside one coarse filesystem timestamp
// tick and skip a real rewrite. Their remote freshness stays
// content-hash arbitrated, matching the PathRewriter carve-outs in
// providerIncrementalIdentityChanged. Codebuff stays eligible
// everywhere: its remote flow deliberately stamps the per-component
// composite under the logical key (see
// TestSyncCodebuffProviderStatHashRemoteStoresUnderLogicalKey).
func (fp *Processor) providerStatDigestEligible(agent parser.AgentType) bool {
	if fp.Writer.PathRewriter == nil {
		return true
	}
	return agent != parser.AgentClaude && agent != parser.AgentEvener && agent != parser.AgentMusePersonal && !sessionwrite.IsCodexFormatAgent(agent)
}

// ProviderFreshDigestSourceCurrentInDB reports whether the active stored
// sessions for a digest-matched source are still current. User-trashed rows
// are resolved until restoration invalidates the digest and marks the row
// stale, so they do not participate in the repair check. A
// matching provider_freshness digest proves only that the file stat is
// unchanged; these checks are what allow the digest short-circuit to skip
// safely, mirroring the tail guards of providerSourceUnchangedInDB. Every
// lookup is scoped to the provider's own stored-agent labels: Codex and
// TraeX can index the same rollout path, and a path-only lookup would let
// this agent's skip borrow the other agent's newer row and hide a repair
// (e.g. a stale generated project) on its own row.
func (fp *Processor) ProviderFreshDigestSourceCurrentInDB(ctx context.Context,
	agent parser.AgentType, lookupPath string,
) bool {
	rowFound := false
	snap := SourceFreshnessSnapshotFrom(ctx)
	storageSnap, _ := ctx.Value(StorageGateSnapshotKey{}).(*db.SourceFreshnessSnapshot)
	for _, owned := range parser.ProviderStoredAgents(agent) {
		project, dataVersion, active, ok := snap.State(string(owned), lookupPath)
		if !ok {
			project, dataVersion, active, ok = storageSnap.State(string(owned), lookupPath)
		}
		if !ok || !active {
			if _, _, ok := fp.Writer.DB.GetFileInfoByAgentPath(ctx,
				lookupPath, string(owned),
			); !ok {
				continue
			}
			project, dataVersion, _, _, active = fp.Writer.DB.GetSourceRepairStateByAgentPath(ctx,
				lookupPath, string(owned),
			)
		}
		rowFound = true
		if !active {
			continue
		}
		if fp.projectNeedsRepair(ctx, owned, lookupPath, project) {
			return false
		}
		if dataVersion < db.CurrentDataVersion() {
			return false
		}
	}
	return rowFound
}

// StatDigestCurrent checks the last confirmed source digest without reading
// the force-parse settings of a concurrent sync.
func (fp *Processor) StatDigestCurrent(ctx context.Context, agent parser.AgentType, path string) bool {
	hash := fp.capturePendingProviderStatHash(ctx, agent, path)
	if hash == nil || hash.Digest == 0 {
		return false
	}
	stored, ok, err := fp.Writer.DB.GetProviderStatHash(ctx, agent, hash.TargetKey)
	return err == nil && ok && stored == hash.Digest
}

func (fp *Processor) providerSourceFreshBeforeFingerprint(
	ctx context.Context,
	source parser.SourceRef,
	file parser.DiscoveredFile,
	preParseStatHash *sessionwrite.PendingProviderStatHash,
) (int64, bool) {
	if fp.ForceParseRequested(file) {
		return 0, false
	}
	path := ProviderDiscoveredPath(source)
	if path == "" {
		return 0, false
	}
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	info, err := os.Stat(lookupPath)
	if err != nil {
		info, err = os.Stat(path)
		if err != nil {
			return 0, false
		}
	}
	// Per-component digest pre-check for multi-file providers
	// (Codebuff/Freebuff). When the provider implements
	// MultiFileStatHasher and the side-table holds a digest that
	// matches the current stat snapshot, the source is fresh and we
	// short-circuit provider.Fingerprint. The hash is computed from
	// the physical on-disk chat path while the cache lookup uses the
	// PathRewriter's logical key, mirroring the write path; without
	// that split a remote-synced source whose stored file_path is
	// "host:/remote/path" would hash zero-stat tuples for every
	// companion and miss real content drift on the materialized
	// download. A stored digest that does not match the current
	// stat snapshot forces provider.Fingerprint instead of falling
	// through to the size/mtime composite below, because that
	// composite can miss same-size sibling rewrites whose mtime
	// stays below the existing max (or offsetting size deltas that
	// cancel out in sum-of-sizes). The side-table is populated
	// only after an outcome the engine can trust: a successful
	// write's flushPending, a single-session writeSessionFull
	// commit, or a confirmed-unchanged skip in ProcessProviderFile
	// (stampProviderStatHashForConfirmedSource at the Claude
	// content-verified skip, the hash-validated cache skip, the
	// Codex-family DB-fingerprint skip, and
	// providerSourceUnchangedInDB — each runs only after the
	// current source content was verified against an existing
	// current session row). Nothing here ever persists
	// the digest before fingerprinting, parsing, or session
	// writing succeeds — a transient failure must not leave a
	// matching digest that suppresses every later retry.
	if preParseStatHash != nil {
		// Zero is the hasher's unverified sentinel. Do not consult the
		// side-table: even a corrupt or legacy zero row must not turn an
		// unavailable change-time into trusted freshness.
		if preParseStatHash.Digest == 0 {
			return 0, false
		}
		stored, hasStored := SourceFreshnessSnapshotFrom(ctx).StatHash(string(file.Agent), lookupPath)
		var hashErr error
		if !hasStored {
			stored, hasStored, hashErr = fp.Writer.DB.GetProviderStatHash(ctx, file.Agent, lookupPath)
		}
		switch {
		case hashErr != nil:
			// A read error must be handled before !hasStored: the DB
			// layer reports failures as (0, false, err), so a naive
			// !hasStored-first ordering would swallow the error into
			// the cold-start arm and could persist a digest that never
			// should have been written. On read error force a real
			// re-verification rather than falling through to the lossy
			// size/mtime composite: a persistent read error that
			// started this turn should not silently skip a stale
			// source indefinitely.
			log.Printf(
				"provider_freshness read for %s/%s: %v",
				file.Agent, lookupPath, hashErr)
			return 0, false
		case !hasStored:
			// Cold-start (no side-table row yet) or post-tombstone
			// (provider_freshness was cleared): force a real
			// fingerprint so a content-unchanged source still flows
			// through provider.Fingerprint → engine skip → no write →
			// no flushPending → no RecordProviderStatHash => the
			// side-table row would never get re-populated on its own
			// and !hasStored would persist forever. Closing that loop
			// must NOT use a synchronous pre-parse digest write (the
			// old cold-stamp): a transient failure after the stamp
			// would leave a matching digest that suppresses every
			// later retry. Instead the loop is closed at the
			// confirmed-unchanged skips in ProcessProviderFile
			// (Claude content-verified, hash-validated cache,
			// Codex-family DB-fingerprint, providerSourceUnchangedInDB),
			// each of which runs only after the current source content
			// was verified against an existing current session row —
			// the only pre-write moments the digest may safely be
			// persisted.
			// A genuinely new or changed source flows through a
			// successful write whose flushPending (or writeSessionFull)
			// persists the digest; CWD-filtered sources stay absent
			// because their session write never commits
			// (TestSyncCodebuffCwdFilteredSourceDoesNotPersistStatHash).
			// The fingerprint call still runs so size/mtime/data-
			// version freshness checks proceed normally; the digest
			// just lives somewhere gated by a confirmed outcome.
			return 0, false
		case stored == preParseStatHash.Digest:
			// Cold writes stamp fingerprint.MTimeNS as the max of
			// chat + sibling companions (see codebuffFingerprintSource);
			// the skip cache key/decision must align with that stamp
			// so a cold→warm cycle does not drift. Only Codebuff/Freebuff
			// have sibling companions today; other agents implementing
			// MultiFileStatHasher fall through to chat-only via the
			// helper.
			//
			// A matching digest proves only that the file stat is
			// unchanged; it cannot prove the stored session is still
			// current. Without row-existence, data-version, and
			// project-reparse checks an unchanged Codebuff source would
			// bypass parser migrations and project repairs indefinitely,
			// because this short-circuit never reaches fingerprinting or
			// parsing. Defer to the fingerprint path whenever the stored
			// row is missing, stale, or needs project reclassification.
			if !fp.ProviderFreshDigestSourceCurrentInDB(ctx,
				file.Agent, lookupPath,
			) {
				return 0, false
			}
			return fp.providerStatFreshnessMtime(file.Agent, lookupPath, info), true
		default:
			// Stored digest disagrees with current component stats.
			// Forcing provider.Fingerprint instead of falling through
			// to the size/mtime composite is the point of the per
			// component digest: a same-size companion rewrite whose
			// mtime stays below the existing max, an offsetting pair
			// of size changes that cancel out in sum-of-sizes, or a
			// missing companion that another leg replaces must not
			// short-circuit on the legacy composite.
			return 0, false
		}
	}
	switch file.Agent {
	case parser.AgentCowork:
		mtime := cowork.CoworkSessionMtime(path, info.ModTime().UnixNano())
		effectiveInfo := fakeSnapshotInfo{
			fSize:  info.Size(),
			fMtime: mtime,
		}
		if fp.shouldSkipByPath(ctx, path, effectiveInfo) {
			return mtime, true
		}
	// Gemini is deliberately absent here. Its fingerprint hash folds in the
	// session's resolved project name, so a pre-fingerprint skip keyed only on
	// the session file's size and mtime would skip a session whose project
	// metadata changed while the transcript did not, leaving a stale project
	// on scheduled syncs. Gemini relies on the post-fingerprint DB hash check
	// instead (providerFingerprintHashRequiredForFreshness), which catches a
	// resolved-project change even when size and mtime are unchanged.
	case parser.AgentRooCode:
		// RooCode's fingerprint is composite (history_item.json plus
		// ui_messages.json) and content-hashes both files. The
		// stat-only composite below matches the stored Size/Mtime the
		// fingerprint stamps, so unchanged tasks skip without reading
		// transcript bytes, and a sibling-only transcript append
		// still changes the composite and falls through to the full
		// fingerprint.
		size, mtime := RoocodeEffectiveStat(path, info)
		effectiveInfo := fakeSnapshotInfo{
			fSize:  size,
			fMtime: mtime,
		}
		if fp.shouldSkipByPath(ctx, path, effectiveInfo) {
			return mtime, true
		}
	case parser.AgentCline:
		size, mtime := ClineEffectiveStat(path, info)
		effectiveInfo := fakeSnapshotInfo{
			fSize:  size,
			fMtime: mtime,
		}
		if fp.shouldSkipByPath(ctx, path, effectiveInfo) {
			return mtime, true
		}
	case parser.AgentKiloLegacy:
		// Kilo Legacy's fingerprint is composite (task_metadata.json
		// plus ui_messages.json and api_conversation_history.json).
		// The stat-only composite below matches the stored Size/Mtime
		// the fingerprint stamps, so unchanged tasks skip without
		// reading transcript bytes, and a sibling-only transcript
		// append still changes the composite and falls through to the
		// full fingerprint.
		size, mtime := KiloLegacyEffectiveStat(path, info)
		effectiveInfo := fakeSnapshotInfo{
			fSize:  size,
			fMtime: mtime,
		}
		if fp.shouldSkipByPath(ctx, path, effectiveInfo) {
			return mtime, true
		}
	case parser.AgentCodebuff:
		// Codebuff's fingerprint is composite (chat-messages.json
		// plus run-state.json and chat-meta.json). The stat-only
		// composite below matches the stored Size/Mtime the fingerprint
		// stamps, so unchanged sessions skip without reading transcript
		// bytes, and a sibling-only change still changes the composite
		// and falls through to the full fingerprint.
		//
		// Note: whenever a MultiFileStatHasher is registered for this
		// agent — always, in the production configuration — the digest
		// block above returns before this switch: its !hasStored arm
		// forces provider.Fingerprint on cold start, and the loop then
		// closes through providerSourceUnchangedInDB →
		// stampProviderStatHashForConfirmedSource (or a successful
		// write's flushPending). This arm is therefore reachable only
		// for a provider that declares Source.MultiFileStatHash=
		// Supported while its constructed instance fails the
		// MultiFileStatHasher assertion in buildProviderStatHashers.
		// It is kept as a defensive fallback for that
		// hasher-failed-to-register case, not as a production path.
		dir := filepath.Dir(path)
		size := info.Size()
		mtime := info.ModTime().UnixNano()
		for _, name := range []string{"run-state.json", "chat-meta.json"} {
			companion := filepath.Join(dir, name)
			if ci, err := os.Stat(companion); err == nil {
				size += ci.Size()
				if ts := ci.ModTime().UnixNano(); ts > mtime {
					mtime = ts
				}
			}
		}
		effectiveInfo := fakeSnapshotInfo{
			fSize:  size,
			fMtime: mtime,
		}
		if fp.shouldSkipByPath(ctx, path, effectiveInfo) {
			return mtime, true
		}
	default:
		// Other providers require fingerprinting before a freshness decision.
	}
	return 0, false
}

// shouldSkipProviderSourceByDB reports whether a provider-dispatched source is
// already stored at the parsed fingerprint and can be skipped without a reparse.
// It is the engine-side replacement for the DB-aware skip the legacy
// single-session JSONL processors performed, since a provider has no database
// handle. It is scoped to Codex: Codex's effective mtime folds in the shared
// session_index.jsonl sidecar, so a size-and-effective-mtime match plus a
// per-session title check preserves the legacy "skip when only the global index
// advanced but this session's name did not" semantics. Other providers keep
// their existing in-memory skip-cache behavior unchanged. TraeX shares the
// transcript size/hash/mtime gate but never reaches the Codex-only index-title
// branch. Every lookup is agent-scoped so overlapping roots or a root
// reassigned between Codex and TraeX cannot borrow freshness.
func (fp *Processor) shouldSkipProviderSourceByDB(ctx context.Context,
	file parser.DiscoveredFile,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
) bool {
	fresh, _ := fp.providerSourceFreshnessByDB(ctx, file, fingerprint, semantics)
	return fresh
}

// providerSourceFreshnessByDB returns the Codex-family DB freshness decision
// and whether all metadata needed to persist local stat trust was verified.
// A transient Codex title-index failure may still skip unchanged transcript
// content, but it cannot promote in-memory trust or stamp a stat digest.
func (fp *Processor) providerSourceFreshnessByDB(ctx context.Context,
	file parser.DiscoveredFile,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
) (fresh, metadataVerified bool) {
	if !sessionwrite.IsCodexFormatAgent(file.Agent) {
		return false, false
	}
	return fp.codexFingerprintFreshness(ctx,
		file.Agent, file.Path, fingerprint, semantics,
	)
}

type (
	SourceFreshnessSnapshotKey struct{}
	StorageGateSnapshotKey     struct{}
)

func SourceFreshnessSnapshotFrom(ctx context.Context) *db.SourceFreshnessSnapshot {
	snap, _ := ctx.Value(SourceFreshnessSnapshotKey{}).(*db.SourceFreshnessSnapshot)
	return snap
}
