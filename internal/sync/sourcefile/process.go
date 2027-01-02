package sourcefile

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/kiro"
	"go.kenn.io/agentsview/internal/parser/omnigent"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/sync/failurecache"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// sessionParseError is a per-session parse failure inside a shared
// SQLite store (OpenCode, Zed, Kiro), where one file path fans out to
// many sessions and a single bad payload must not fail the whole db.
type sessionParseError struct {
	sessionID   string // raw parser-side ID, no engine prefix
	VirtualPath string // dbPath#rawID source path
	Err         error
}

// Result is what processing one source produced: parsed sessions or an append,
// the freshness it proved, and why it was skipped or failed.
type Result struct {
	FullParseReason string
	// sourceBytes is the byte estimate used for the retention lease and pending
	// write batch cap. Appends use bytes parsed; full parses and split reparses
	// use the source estimate. Skips use zero.
	SourceBytes                int64
	SqliteContainerResultPath  string
	Results                    []parser.ParseResult
	ExcludedSessionIDs         []string
	EmptyPlaceholderSessionIDs []string
	// preservedSessionIDs are higher-ranked members omitted by a shared source;
	// they remain present while lower-ranked source ownership is reconciled.
	preservedSessionIDs []string
	// SourceMissingMembers carries stored sessions whose virtual member
	// source no longer exists inside a still-present shared container
	// (e.g. a Windsurf conversation deleted from state.vscdb). They must
	// be marked source-missing, never routed through DeleteParserExcludedSessions.
	SourceMissingMembers  []sessionwrite.SourceMissingMember
	EmptySharedTranscript bool
	// SessionErrs carries per-session parse failures from the
	// shared-db fan-out loops. Normal sync logs and skips these;
	// parse-diff (ForceParse) surfaces them as DiffParseError report
	// entries so --fail-on-change cannot pass over a session the
	// current binary failed to parse.
	SessionErrs []sessionParseError
	Skip        bool
	// contentVerified marks a skip that proved the source bytes equal the
	// stored row, so the caller may record stat trust for them.
	contentVerified  bool
	Mtime            int64
	Err              error
	SourceCwdChanged bool
	Incremental      *sessionwrite.IncrementalUpdate
	// ProviderStatHash stages the per-component freshness digest that
	// applyProviderFilePathPolicies computed but did not yet write. The
	// collector persists it after the matching session row commits
	// successfully, so a downstream write failure (or a CWD-filter veto)
	// never marks an absent or stale session as fresh. nil when the
	// source is not a multi-file hasher agent or its parse produced no
	// kept results.
	ProviderStatHash *sessionwrite.PendingProviderStatHash
	CacheSkip        bool
	CacheFailure     bool
	CachedFailure    bool
	FailureCacheKey  string
	FailureIdentity  failurecache.Identity
	// ClaudeRowlessFreshnessKey is staged by a successful complete Claude
	// parse. The collector promotes it only when the parse leaves no admitted
	// session row and a CWD-rejected stale fork still needs filter-scoped
	// freshness, after source-missing reconciliation and CWD filtering succeed.
	ClaudeRowlessFreshnessKey string
	// CacheAfterWrite records a successful, complete rowless container parse
	// after its member writes commit. Unlike ordinary provider results, these
	// containers have no physical-path session row that can make the next full
	// sync fresh through the archive database.
	CacheAfterWrite bool
	// sourceFingerprint carries S3 object fingerprints into
	// skip-cache writes so same-mtime object rewrites do not stay
	// hidden behind a cached parse failure or non-interactive result.
	SourceFingerprint string
	// NoCacheSkip suppresses skip-cache recording even when cacheSkip is set
	// for the agent. Read/scan failures and incomplete append boundaries are
	// transient: a readability fix or completed record may retain the same file
	// mtime, so caching either result would silently skip later work instead of
	// retrying it.
	NoCacheSkip bool
	needsRetry  bool
	// forceReplace requests full message replacement on write,
	// even when the existing rows would otherwise be left in
	// place. Set when a fall-through to full parse is recovering
	// from stale stored rows, such as an atomic file replacement
	// or cross-sync streaming split. In those cases the parsed
	// messages can reuse existing ordinals, so the default
	// append-only writeMessages would silently drop the rewrite.
	ForceReplace bool
	// OrdinalDrift requires an atomic replacement so a failed recovery retries.
	OrdinalDrift bool
	CacheKey     string
	// RetrySessionIDs carries provider per-result data-version state.
	// Legacy parsers use needsRetry as a source-wide fallback.
	RetrySessionIDs map[string]bool
	DeferredCount   int
	// RetryCauses names each result held for retry and why, for logs and
	// the pass summary.
	RetryCauses []RetryCause
	// SuppressPresenceSweep marks a source result that must not authorize
	// presence or tombstone reconciliation, including clean unsupported skips.
	SuppressPresenceSweep bool
	// providerFailureCount carries non-fatal partial outcome failures through
	// valid partial writes. Reconciliation may persist the valid results, but
	// must not acknowledge the pass as complete.
	ProviderFailureCount int
	// providerWideFailureCount is the subset of provider failures that applies
	// to every result in the source. Per-result retry state stays in
	// RetrySessionIDs so one member cannot demote otherwise valid siblings.
	ProviderWideFailureCount int
	// CachedSkip distinguishes a direct mtime skip-cache hit from other skip
	// decisions such as DB freshness or container trust. Remote journal replay
	// uses only this signal for error-suppression telemetry.
	CachedSkip bool
	// StorageTrustPath/State/Snap carry an OpenCode-family storage
	// session's pre-parse stat signature and invalidation snapshot to
	// the write path, which promotes it once the session's batch is
	// confirmed fully written (see opencode_storage_gate.go). Empty for
	// everything else.
	StorageTrustPath    string
	StorageTrustState   string
	StorageTrustSnap    sessionwrite.StorageTrustSnapshot
	VerifiedCapture     sessionwrite.VerifiedSourceCapture
	VerifiedMtime       int64
	VerifiedStateOK     bool
	UnresolvedForkEpoch uint64
	// RetentionLease bounds the memory retained by this result's parsed data.
	// It is acquired at the parse seams (provider parse, incremental parse,
	// legacy/S3 parse) and only ever set on a result carrying parsed data; skip
	// results carry none. The worker loop copies it onto syncJob.RetentionLease.
	// Archive-scale collectors release it when transferring the result into
	// their separately bounded pending batch; other collectors hold it through
	// the database write. Every path releases it exactly once.
	RetentionLease *sessionwrite.ParseRetentionLease
	// SourceCwdResolution carries parser-owned source authority to the generic
	// write seam. It is deliberately independent of transcript fingerprints.
	SourceCwdResolution parser.SourceCwdResolution
	SourceCwdStored     string
	SourceCwdStoredOK   bool
	SourceCwdPath       string
	SourceCwdAgent      parser.AgentType
	// staged carries the scratch staging sink for a Codex full parse that
	// took the streaming path. The collector moves it onto the pending
	// write (and into pendingStaged for release after the batch commits);
	// every path that drops the result without writing must ReleaseStaged.
	Staged *sessionwrite.CodexStagingSink
	// stagedGCRelease restores the process GC percent after this result's
	// staged sink is released. nil when the result carries no sink.
	StagedGCRelease func()
}

// ReleaseStaged closes the result's staging sink, restores the GC percent
// window it opened, and clears the handles. It must be called exactly once
// on every Result that carries a sink and is not moving the sink
// onto a pending write.
func (r *Result) ReleaseStaged() {
	if r.Staged == nil && r.StagedGCRelease == nil {
		return
	}
	if r.Staged != nil {
		if err := r.Staged.Close(); err != nil {
			log.Printf("closing codex staging sink: %v", err)
		}
		r.Staged = nil
	}
	if r.StagedGCRelease != nil {
		r.StagedGCRelease()
		r.StagedGCRelease = nil
	}
}

// SavedHistory returns the stored row for id only when it holds messages or
// usage events. Placeholder rows, such as a Recall import or a session header
// written before its content, have nothing for a fallback parse to overwrite.
func SavedHistory(ctx context.Context, store archivedb.Store, id string) (*db.Session, error) {
	stored, err := store.GetSessionFull(ctx, id)
	if err != nil || stored == nil {
		return nil, err
	}
	msgs, err := store.GetMessages(ctx, id, 0, 1, true)
	if err != nil {
		return nil, err
	}
	if len(msgs) > 0 {
		return stored, nil
	}
	reader, ok := store.(interface {
		GetUsageEvents(context.Context, string) ([]db.UsageEvent, error)
	})
	if !ok {
		// Without a way to rule out saved usage, keep the row.
		return stored, nil
	}
	events, err := reader.GetUsageEvents(ctx, id)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return stored, nil
}

func (r *Result) NeedsRetryForSession(sessionID string) bool {
	if r.RetrySessionIDs != nil {
		return r.RetrySessionIDs[sessionID]
	}
	return r.needsRetry
}

func (r *Result) SuppressesPresenceSweepForRetry() bool {
	return r.RetrySessionIDs == nil && r.needsRetry
}

func (r *Result) SourceProofWithheld(hardFailure bool) bool {
	return hardFailure || r.CachedFailure || r.ProviderFailureCount > 0 || r.DeferredCount > 0 ||
		len(r.RetrySessionIDs) > 0 || r.needsRetry
}

// Process reads one discovered source unless its stored state proves that it is
// unchanged.
func (fp *Processor) Process(
	ctx context.Context,
	file parser.DiscoveredFile,
) Result {
	if fp.SourceSyncErr != nil {
		return Result{Err: fp.SourceSyncErr}
	}
	if !fp.ForceParseRequested(file) && fp.Writer.ArchiveStore == nil {
		changed, err := fp.Writer.DB.SettleUnaffectedSource(ctx, file.Agent, fp.Writer.EffectiveSourcePath(file.Path))
		if err != nil {
			log.Printf("checking parser upgrade for %s: %v", file.Path, err)
		} else if changed {
			ctx = context.WithValue(ctx, SourceFreshnessSnapshotKey{}, (*db.SourceFreshnessSnapshot)(nil))
			ctx = context.WithValue(ctx, StorageGateSnapshotKey{}, (*db.SourceFreshnessSnapshot)(nil))
		}
	}
	if res, ok := fp.ProcessProviderFile(ctx, file); ok {
		return res
	}

	// Every registered agent is provider-authoritative, so ProcessProviderFile
	// owns all local-file processing. The only sources that fall through are
	// s3:// objects for providers that declare S3Discovery, which bypass the
	// provider (its source sets read local files) and use the dedicated S3
	// sync path. Anything else is an unrecognized agent type.
	if !strings.HasPrefix(file.Path, "s3://") {
		return Result{
			Err: fmt.Errorf("unknown agent type: %s", file.Agent),
		}
	}

	s3Provider, ok := s3ProviderFor(file.Agent)
	if !ok {
		return Result{
			Err: fmt.Errorf("unsupported s3 agent type: %s", file.Agent),
		}
	}

	if file.SourceMtime == 0 {
		obj, err := statS3SourceObjectWithProvider(file, s3Provider)
		if err != nil {
			return Result{
				Err: fmt.Errorf("stat %s: %w", file.Path, err),
			}
		}
		file.SourceSize = obj.Size
		file.SourceMtime = obj.LastModified.UnixNano()
		file.SourceFingerprint = obj.Fingerprint
	}
	info, err := S3SourceFileInfo(file)
	if err != nil {
		return Result{
			Err: fmt.Errorf("stat %s: %w", file.Path, err),
		}
	}

	// Capture mtime once from the initial stat so all downstream cache
	// operations use a consistent value.
	mtime := info.ModTime().UnixNano()
	cacheSkip := fp.ShouldCacheSkip(file)
	sourceFingerprint := s3SourceFingerprint(file)

	// Skip files cached from a previous sync whose mtime and source
	// fingerprint are unchanged.
	if cacheSkip && !fp.ForceParseBypassesCache(file) {
		if fp.shouldUseCachedSkip(file, mtime, sourceFingerprint) {
			indexChanged, indexErr := fp.s3CodexCachedSkipIndexChanged(ctx, file)
			if indexErr != nil {
				return Result{Err: indexErr, NoCacheSkip: true}
			}
			if indexChanged ||
				fp.pathNeedsCachedSkipBypass(ctx, file.Agent, file.Path) {
				fp.ClearSkip(ctx, file.Path)
			} else {
				return Result{
					Skip:              true,
					Mtime:             mtime,
					CacheSkip:         true,
					CachedSkip:        true,
					SourceFingerprint: sourceFingerprint,
				}
			}
		}
	}

	res := fp.ProcessS3Session(ctx, file, info, s3Provider)
	res.CacheSkip = cacheSkip
	res.Mtime = mtime
	res.SourceFingerprint = sourceFingerprint
	return res
}

func (fp *Processor) shouldUseCachedSkip(
	file parser.DiscoveredFile, mtime int64, sourceFingerprint string,
) bool {
	fp.Writer.SkipMu.RLock()
	cachedMtime, cached := fp.Writer.SkipCache[file.Path]
	cachedFingerprint := ""
	if fp.Writer.SkipFingerprints != nil {
		cachedFingerprint = fp.Writer.SkipFingerprints[file.Path]
	}
	fp.Writer.SkipMu.RUnlock()
	if !cached || cachedMtime != mtime {
		return false
	}
	if sessionwrite.IsS3SourcePath(file.Path) && sourceFingerprint != "" {
		return cachedFingerprint == sourceFingerprint
	}
	return true
}

func (fp *Processor) pathNeedsProjectReparse(ctx context.Context,
	agent parser.AgentType,
	path string,
) bool {
	if fp == nil || fp.Writer.DB == nil {
		return false
	}
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	project, ok := fp.Writer.DB.GetProjectByAgentPath(ctx, lookupPath, string(agent))
	return ok && fp.projectNeedsRepair(ctx, agent, lookupPath, project)
}

// An encoded-looking name can also be the actual directory name. Codex
// derives the project from session_meta. If the current resolver returns
// the same name, rereading that header cannot repair it. An appended
// session_meta independently forces a full parse.
func (fp *Processor) projectNeedsRepair(ctx context.Context, agent parser.AgentType, lookupPath, project string) bool {
	if !parser.NeedsProjectReparse(project) {
		return false
	}
	if agent != parser.AgentCodex {
		return true
	}
	cwd, branch, ok := fp.Writer.DB.ProjectInputsByAgentPath(ctx, lookupPath, string(agent))
	return !ok || cwd == "" || parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, branch) != project
}

func (fp *Processor) pathNeedsCachedSkipBypass(ctx context.Context,
	agent parser.AgentType,
	path string,
) bool {
	return fp.pathNeedsProjectReparse(ctx, agent, path) ||
		fp.pathNeedsDataVersionReparse(ctx, agent, path)
}

func (fp *Processor) pathNeedsDataVersionReparse(ctx context.Context,
	agent parser.AgentType,
	path string,
) bool {
	if fp == nil || fp.Writer.DB == nil {
		return false
	}
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	if _, _, ok := fp.Writer.DB.GetFileInfoByAgentPath(ctx,
		lookupPath, string(agent),
	); !ok {
		return false
	}
	return fp.Writer.DB.GetDataVersionByAgentPath(ctx,
		lookupPath, string(agent),
	) < db.CurrentDataVersion()
}

// StaleDataVersionIdentitySet loads every source identity that
// pathNeedsDataVersionReparse would report in one scan, so the mtime-cutoff
// filter does not issue two point queries per discovered file. A load failure
// degrades to no cutoff bypass, matching the per-path form's row-missing
// result.
func (fp *Processor) StaleDataVersionIdentitySet(ctx context.Context) map[sourceCwdPathKey]struct{} {
	if fp == nil || fp.Writer.DB == nil {
		return nil
	}
	identities, err := fp.Writer.DB.StaleDataVersionAgentPaths(ctx, db.CurrentDataVersion())
	if err != nil {
		log.Printf("list stale data-version sources: %v", err)
		return nil
	}
	set := make(map[sourceCwdPathKey]struct{}, len(identities))
	for _, identity := range identities {
		set[sourceCwdPathKey{
			path: identity.FilePath, agent: identity.Agent,
		}] = struct{}{}
	}
	return set
}

// StaleSourceReparseAdmitted predicts whether the cwd filter would admit a
// reparse of a stale, cwd-participating source. A vetoed reparse cannot
// rewrite the row, so bypassing the cutoff for it would recur every pass
// without ever resolving the staleness; the row stays stale instead, and the
// bypass re-arms as soon as the filter or the source resolution admits the
// source. Filter admission for participating sources depends only on the
// source resolution and stored Cwd, so the prediction is exact; when the
// resolution disagrees with the stored Cwd the ForceParse branch has already
// bypassed the cutoff before this gate runs.
func (fp *Processor) StaleSourceReparseAdmitted(
	participating bool, decision SourceCwdDecision,
) bool {
	if fp.Writer.CwdFilter.Empty() || !participating {
		return true
	}
	return fp.Writer.CwdFilter.Allows(sourceCwdForFilter("", decision))
}

func (fp *Processor) PathInStaleIdentitySet(
	set map[sourceCwdPathKey]struct{},
	agent parser.AgentType,
	path string,
) bool {
	if len(set) == 0 {
		return false
	}
	if fp.Writer.PathRewriter != nil {
		path = fp.Writer.PathRewriter(path)
	}
	_, stale := set[sourceCwdPathKey{path: path, agent: string(agent)}]
	return stale
}

// SourceFailureCacheIdentity uses the provider's pre-parse fingerprint. Virtual
// SQLite sources also include container state: repairing a schema need not
// change a session's own timestamp. For Antigravity CLI, only the hash
// filters unrelated conversations out of the shared history and workspace cache.
func (fp *Processor) SourceFailureCacheIdentity(
	file parser.DiscoveredFile, fingerprint parser.SourceFingerprint,
) (failurecache.Identity, bool) {
	id := failurecache.Identity{
		MTimeNS: fingerprint.MTimeNS, Size: fingerprint.Size, Fingerprint: fingerprint.Hash,
	}
	if file.Path == "" || file.Agent == "" || strings.HasPrefix(file.Path, "s3://") {
		return id, false
	}
	if physical, _, virtual := parser.ParseVirtualSourcePath(file.Path); virtual {
		state, ok := parser.StatSQLiteContainerState(physical)
		if !ok {
			return id, false
		}
		id.Fingerprint += fmt.Sprint(state)
		return id, true
	}
	if !fp.ShouldCacheSkip(file) && fingerprint.Hash == "" {
		return id, false
	}
	factory := fp.Writer.Sources().ProviderFactories[file.Agent]
	if factory == nil {
		return id, false
	}
	if file.Agent == parser.AgentAntigravityCLI && fingerprint.Hash != "" {
		return failurecache.Identity{Fingerprint: fingerprint.Hash}, true
	}
	source := factory.Capabilities().Source
	composite := source.CompositeFingerprint == parser.CapabilitySupported ||
		source.MultiFileStatHash == parser.CapabilitySupported
	return id, !composite || fingerprint.Hash != "" || sessionwrite.IsCodexFormatAgent(file.Agent)
}

func (fp *Processor) SourcePathMissing(file parser.DiscoveredFile) bool {
	if file.Path == "" || strings.HasPrefix(file.Path, "s3://") {
		return false
	}
	if _, _, virtual := parser.ParseVirtualSourcePath(file.Path); virtual {
		return false
	}
	_, err := fp.LstatSource(file.Path)
	return os.IsNotExist(err)
}

func SourceParseFailureCacheable(err error, paths ...string) bool {
	if err == nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) ||
		errors.Is(err, os.ErrPermission) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	// Classify structured causes before inspecting wrappers, which can include
	// companion paths as well as the primary source path.
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*json.SemanticError](err); ok {
		return true
	}
	message := err.Error()
	// Parser wrappers include source paths. Directory names must not classify
	// an otherwise transient error as malformed (or vice versa).
	for _, path := range paths {
		if path != "" {
			message = strings.ReplaceAll(message, path, "")
		}
	}
	lower := strings.ToLower(message)
	for _, marker := range []string{
		"permission", "access is denied", "temporary", "temporarily",
		"timed out", "timeout", "database is locked", "database is busy",
		"resource temporarily unavailable", "try again", "read ", "reading ",
		"scan ", "scanning ", "open ", "stat ", "i/o", "input/output",
		"unexpected eof", "truncated", "incomplete",
	} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	for _, marker := range []string{
		"malformed", "invalid", "syntax", "unexpected token",
		"no such column", "no such table",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func markSourceFailure(
	file parser.DiscoveredFile, result Result, id failurecache.Identity, cacheable bool,
) Result {
	if cacheable && result.Err != nil && !errors.Is(result.Err, context.Canceled) &&
		!errors.Is(result.Err, context.DeadlineExceeded) {
		result.CacheFailure = true
		result.FailureCacheKey = sessionwrite.ProviderAgentSkipCacheKey(file.Path, file.Agent)
		result.FailureIdentity = id
	}
	return result
}

func (fp *Processor) CachedSourceFailure(
	ctx context.Context, file parser.DiscoveredFile, id failurecache.Identity,
) (Result, bool) {
	key := sessionwrite.ProviderAgentSkipCacheKey(file.Path, file.Agent)
	if !fp.Failures.Check(key, id) {
		return Result{}, false
	}
	if fp.ForceParseBypassesCache(file) || fp.pathNeedsProjectReparse(ctx, file.Agent, file.Path) {
		fp.Failures.Clear(key)
		return Result{}, false
	}
	return Result{
		Skip: true, CachedFailure: true, SuppressPresenceSweep: true,
	}, true
}

// ProcessProviderFile reads one source through its provider.
func (fp *Processor) ProcessProviderFile(
	ctx context.Context,
	file parser.DiscoveredFile,
) (result Result, used bool) {
	var cwdDecision SourceCwdDecision
	var cwdPath string
	var cwdAgent parser.AgentType
	var sqliteContainerResultPath string
	defer func() {
		result.SqliteContainerResultPath = sqliteContainerResultPath
		if cwdDecision.Resolution.State == parser.SourceCwdUnspecified {
			return
		}
		result.SourceCwdResolution = cwdDecision.Resolution
		result.SourceCwdStored = cwdDecision.StoredCwd
		result.SourceCwdStoredOK = cwdDecision.StoredOK
		result.SourceCwdPath = cwdPath
		result.SourceCwdAgent = cwdAgent
	}()
	mode := fp.ProviderMigrationModes[file.Agent]
	usesProvider := ProcessFileUsesProvider(file.Agent)
	if mode != parser.ProviderMigrationProviderAuthoritative && !usesProvider {
		return Result{}, false
	}
	// S3 sources are not provider-owned: the provider source sets read local
	// files, so s3:// paths use the dedicated S3 sync path (ProcessS3Session),
	// which handles object fetch, fingerprinting, and per-agent skip logic.
	if strings.HasPrefix(file.Path, "s3://") {
		return Result{}, false
	}
	failureKey := sessionwrite.ProviderAgentSkipCacheKey(file.Path, file.Agent)
	if id, exists := fp.Failures.Lookup(failureKey); exists {
		if fp.ForceParseBypassesCache(file) {
			if file.Agent == parser.AgentPiebald && !fp.Writer.ForceParse {
				// Keep retry intent even if source lookup fails before the Piebald
				// memo is consulted; the invalidated durable entry must stay gone.
				fp.setPiebaldRetry(file.Path, piebaldFailureIdentity{})
			}
			fp.Failures.Clear(failureKey)
		} else if id.Missing {
			if fp.SourcePathMissing(file) {
				if cached, ok := fp.CachedSourceFailure(ctx, file, id); ok {
					return cached, true
				}
			} else {
				fp.Failures.Clear(failureKey)
			}
		}
	}
	if file.ProviderSource != nil && !file.ProviderProcess && !usesProvider {
		return Result{}, false
	}
	if fp.longerCopyKept(file) {
		return Result{Skip: true, NoCacheSkip: true}, true
	}
	fp.discardStaleSQLiteProviderSource(&file)
	if file.ProviderSource != nil {
		sqliteContainerResultPath = ProviderDiscoveredPath(*file.ProviderSource)
	}

	// OpenCode-family shared-SQLite gate: when the whole container
	// provably has not changed since the last fully verified pass, none
	// of its sessions can have changed, so skip before paying for the
	// per-session fingerprint (a DB open per source) and parse.
	if fp.sqliteContainerSourceFresh(ctx, file) {
		return Result{Skip: true}, true
	}

	// OpenCode-family file-backed storage gate: when the session's
	// per-file stat signature matches the last verified pass, its parse
	// inputs are unchanged, so skip before re-reading the whole message
	// and part tree (see opencode_storage_gate.go). The captured state
	// also feeds the post-parse promotion below. Check archive repair state
	// on each pass: project and data-version changes need no file change.
	storageState, storageSnap, storageStateOK := fp.openCodeStorageSessionGateState(file)
	if storageStateOK &&
		fp.openCodeStorageSessionFresh(file.Path, storageState) &&
		fp.ProviderFreshDigestSourceCurrentInDB(ctx, file.Agent, fp.Writer.EffectiveSourcePath(file.Path)) {
		return Result{Skip: true}, true
	}

	factory, ok := fp.Writer.Sources().ProviderFactories[file.Agent]
	if !ok {
		return Result{
			Err: fmt.Errorf("provider not found for agent type: %s", file.Agent),
		}, true
	}
	machine := fp.MachineForFile(file)
	providerConfig := parser.ProviderConfig{
		Roots:                 fp.Writer.Sources().AgentDirs[file.Agent],
		Machine:               fp.Writer.Machine,
		StableSourceSnapshots: fp.StableSourceSnapshots,
		SourceMachines:        fp.Writer.Sources().SourceMachines[file.Agent],
		PathRewriter:          fp.Writer.PathRewriter,
	}
	provider := factory.NewProvider(providerConfig)

	// Re-apply the pass-failure check at the moment carried metadata is
	// about to be trusted: another worker can fail the container after this
	// file's capture recheck above, and the locked read keeps that mark
	// from racing the fingerprint skip. A write landing after both checks
	// is caught by finalization revalidation, which blocks promotion and
	// clears verification so the next pass reconciles it.
	fp.discardFailedSQLiteProviderSource(&file)
	source, found, err := fp.ProviderSourceForDiscoveredFile(ctx, provider, file)
	if err != nil {
		return markSourceFailure(
			file, Result{Err: err}, failurecache.Identity{Missing: true}, fp.SourcePathMissing(file),
		), true
	}
	if !found {
		// A forced parse on a deleted shared SQLite database (Zed, ZCode, Shelley)
		// resolves to no source because the physical file is gone. Mirror the
		// legacy deleted-source handling: complete the source as an empty
		// force-replace so the engine retires every session that lived in the
		// removed database instead of failing the sync.
		if (file.ForceParse || file.ForceFullParse) &&
			ProviderDeletedPhysicalSQLiteSource(file.Agent, file.Path) {
			return Result{ForceReplace: true}, true
		}
		return markSourceFailure(file, Result{
			Err: fmt.Errorf(
				"%s provider source not found for %s",
				file.Agent,
				file.Path,
			),
		}, failurecache.Identity{Missing: true}, fp.SourcePathMissing(file)), true
	}
	if source.ConfiguredRoot != "" {
		if sourceMachine, ok := fp.configuredMachineForPath(
			file.Agent, source.ConfiguredRoot,
		); ok {
			machine = sourceMachine
		}
	} else if file.Machine == "" {
		machine = fp.MachineForProviderSource(file.Agent, source, file.Path)
	}
	file.Machine = machine
	providerSemantics := provider.Capabilities().Sync

	// SyncSingleSession resolves a single session by ID and carries the
	// caller-preferred project (typically the DB-preserved value, so a
	// user override is not reverted) on file.Project without an explicit
	// ProviderSource. Provider FindSource re-derives ProjectHint from the
	// path, so honor the caller's project as the hint in that case. Full
	// discovery and changed-path classification always supply
	// file.ProviderSource, whose ProjectHint stays authoritative.
	if file.ProviderSource == nil && file.Project != "" {
		source.ProjectHint = file.Project
	}
	file.ProviderSource = &source
	sqliteContainerResultPath = ProviderDiscoveredPath(source)
	cwdDecision = fp.SourceCwdDecision(ctx, source)
	cwdPath = fp.sourceCwdLookupPath(source)
	cwdAgent = source.Provider
	if cwdAgent == "" {
		cwdAgent = file.Agent
	}
	explicitForce := fp.ForceParseBypassesCache(file) || file.ForceFullParse
	forceSourceCwdParse := cwdDecision.ForceParse
	var piebaldFailure PiebaldFailureLookup
	if file.Agent == parser.AgentPiebald {
		var found bool
		piebaldFailure, found = fp.PreparePiebaldFailure(ctx, source, explicitForce || forceSourceCwdParse)
		if found {
			if piebaldFailure.Err != nil {
				return Result{
					Skip: true, CachedFailure: true, SuppressPresenceSweep: true,
				}, true
			}
			if piebaldFailure.Retry {
				file.ForceParse = true
				forceSourceCwdParse = true
			}
		}
	}

	// Codex checkpoint decision: an invalid proof requires an authoritative
	// replacement. A missing checkpoint is merely absent optimization state:
	// unchanged upgraded archives keep the existing stat/content freshness
	// gates and earn a checkpoint lazily on their next real source change.
	var fingerprint parser.SourceFingerprint
	var codexCheckpoint *db.ParserCheckpoint
	var codexSeed []byte
	var codexFullHash string
	var codexHashState []byte
	codexForceFullParse := false
	codexProvenUnchanged := false
	codexAuditDeepVerify := fp.CheckpointAudit.Load() &&
		sessionwrite.IsCodexFormatAgent(file.Agent)
	var codexUnchangedMtime int64
	unresolvedForkEpoch := fp.Writer.UnresolvedCodexForks.CurrentEpoch()
	verifiedCapture, verifiedMtime, verifiedFresh, verifiedStateOK := fp.verifiedProviderSourceState(ctx, provider, source, file)
	if sessionwrite.IsCodexFormatAgent(file.Agent) && !explicitForce && !forceSourceCwdParse &&
		!codexAuditDeepVerify && verifiedStateOK {
		if skipRes, ok := fp.unresolvedCodexForkSkip(
			ctx, provider, file, verifiedCapture, verifiedMtime,
		); ok {
			return skipRes, true
		}
	}
	if !forceSourceCwdParse && !codexForceFullParse &&
		!codexProvenUnchanged && !codexAuditDeepVerify &&
		verifiedStateOK && verifiedFresh {
		if fp.verifiedProviderSourceFreshInDB(ctx,
			verifiedCapture.Key.Agent, source,
			verifiedCapture.Signature.Size, verifiedMtime,
		) {
			return Result{
				Skip:  true,
				Mtime: verifiedMtime,
			}, true
		}
		fp.InvalidateVerifiedSource(
			verifiedCapture.Key.Agent, verifiedCapture.Key.Path,
		)
		// The stat snapshot was fresh, but the persisted projection was not.
		// Treat the source as unverified for the remaining gates in this call:
		// if the row disappeared, the Codex cold-parse path can derive its
		// fingerprint from the parse instead of paying for a redundant read.
		verifiedFresh = false
	}

	// Capture the per-component stat digest from the same pre-parse
	// snapshot that gates freshness, BEFORE fingerprinting or parsing
	// reads the source. The in-memory verified-source gate runs first so
	// a warm engine does not pay for a second stat snapshot it will never
	// consult. Persisting a digest computed after the parse would race a
	// concurrent companion rewrite: the stored digest would describe the
	// new file state while the session row holds the old parse payload,
	// so every later warm sync would short-circuit on the new digest and
	// the stale row would never be refreshed. This single snapshot feeds
	// the warm-match comparison in providerSourceFreshBeforeFingerprint,
	// the confirmed-unchanged-skip stamp, and the write-path staging, so
	// all three always agree.
	//
	// providerStatDigestEligible withholds the capture for
	// content-authority providers under a PathRewriter: materialized
	// remote stats cannot prove a re-download unchanged, so their remote
	// freshness stays content-hash arbitrated.
	preParseStatHash := fp.capturePendingProviderStatHash(
		ctx, file.Agent, ProviderDiscoveredPath(source),
	)

	// Persisted stat-digest skip. This runs before the single-session
	// content guard below on purpose: a matching digest (size, mtime,
	// ctime, and inode per component) plus a current stored row
	// proves the source unchanged without opening it, so a fresh process
	// (daemon restart or one-shot CLI sync) skips on stats alone instead of
	// re-hashing the full transcript through
	// providerIncrementalContentChanged. A same-size same-mtime in-place
	// rewrite bumps a ctime, and an atomic replacement changes the inode
	// even when a coarse clock gives it the original's timestamps;
	// either breaks the digest and falls through to the content-verified
	// gates.
	if !forceSourceCwdParse && !codexForceFullParse &&
		!codexProvenUnchanged && !codexAuditDeepVerify {
		if freshMTime, fresh := fp.providerSourceFreshBeforeFingerprint(
			ctx, source, file, preParseStatHash,
		); fresh {
			if verifiedStateOK {
				fp.promoteVerifiedSource(verifiedCapture)
			}
			return Result{
				Skip:  true,
				Mtime: freshMTime,
			}, true
		}
	}

	// Consult the heavier checkpoint tables only after the free in-memory and
	// persisted stat-digest gates have declined. This preserves current-main
	// warm-sweep behavior while still proving appends before any full content
	// fingerprint read. Audit mode deliberately bypasses this optimization and
	// takes the authoritative full-parse path below.
	if sessionwrite.IsCodexFormatAgent(file.Agent) && !codexAuditDeepVerify {
		cpResult, cpErr := fp.CodexCheckpointFingerprint(ctx, source, file)
		if cpErr != nil {
			log.Printf("codex checkpoint %s: %v", file.Path, cpErr)
		} else {
			switch cpResult.Decision {
			case CodexCheckpointUnchanged:
				codexProvenUnchanged = true
				codexUnchangedMtime = cpResult.Fingerprint.MTimeNS
			case CodexCheckpointAppend:
				fingerprint = cpResult.Fingerprint
				codexCheckpoint = cpResult.checkpoint
				codexSeed = cpResult.seed
				codexFullHash = cpResult.Fingerprint.Hash
				codexHashState = cpResult.hashState
			case codexCheckpointMissing, CodexCheckpointFallback:
			case codexCheckpointInvalid:
				codexForceFullParse = true
			}
		}
	}

	// DB-freshness skip for single-session JSONL providers (Claude):
	// when the stored session's size, mtime, and data version already
	// match the source and its project does not need reparse, skip the
	// parse entirely. This reproduces the legacy process arm's
	// ShouldSkipFile gate so an unchanged session is not re-parsed on
	// every full sync. A content-verified skip confirmed the current
	// bytes against the stored row hash, so it backfills the stat digest
	// for rows that predate the side-table (or whose digest an index or
	// companion touch invalidated); without the stamp those rows would
	// re-hash on every fresh process forever, since a skip never writes.
	sourceForceReplace := false
	if !forceSourceCwdParse && !codexForceFullParse &&
		!codexProvenUnchanged && !codexAuditDeepVerify {
		if mtime, fresh, forceReplace, contentVerified := fp.providerSingleSessionFresh(
			ctx, provider, source, file,
		); fresh {
			if !verifiedStateOK || contentVerified {
				if verifiedStateOK {
					fp.promoteVerifiedSource(verifiedCapture)
				}
				if contentVerified {
					fp.stampProviderStatHashForConfirmedSource(
						ctx, preParseStatHash,
					)
				}
				return Result{
					Skip:  true,
					Mtime: mtime,
				}, true
			}
			// A gate-eligible local source without a comparable stored hash
			// takes the fingerprint path once to earn verified-source trust.
		} else if forceReplace {
			sourceForceReplace = true
		}
	}

	// Skip the child lookup when the stored session watermark covers the
	// live session timestamp. A complete digest check catches child edits
	// and project moves that leave that timestamp unchanged.
	if !forceSourceCwdParse && !codexForceFullParse &&
		!codexProvenUnchanged && !codexAuditDeepVerify {
		if freshMtime, fresh := fp.watermarkOnlySQLiteSourceFresh(ctx,
			source, file,
		); fresh {
			return Result{
				Skip:  true,
				Mtime: freshMtime,
			}, true
		}
	}

	// The checkpoint proved the committed transcript and the current stat
	// snapshot agree. Persist that same snapshot so archives created before
	// provider freshness digests do not re-enter the content-hash path after
	// every restart; this also refreshes a digest after an unrelated
	// session-index touch.
	if codexProvenUnchanged {
		if verifiedStateOK {
			fp.promoteVerifiedSource(verifiedCapture)
		}
		fp.stampProviderStatHashForConfirmedSource(ctx, preParseStatHash)
		return Result{
			Skip:        true,
			Mtime:       codexUnchangedMtime,
			NoCacheSkip: true,
		}, true
	}

	// Claude keeps its existing freshness gates and uses only proven appends.
	// As for Codex, bytes before the tail anchor are trusted as append-only.
	if file.Agent == parser.AgentClaude && !sourceForceReplace && !forceSourceCwdParse {
		if cpResult, err := fp.CodexCheckpointFingerprint(ctx, source, file); err == nil && cpResult.Decision == CodexCheckpointAppend {
			fingerprint = cpResult.Fingerprint
			codexCheckpoint = cpResult.checkpoint
			codexFullHash = cpResult.Fingerprint.Hash
			codexHashState = cpResult.hashState
		}
	}
	// A forced, transcript-only mirror append verifies the entire stored
	// prefix and hashes the added bytes in tryIncrementalJSONL. Defer the
	// provider's second full read until we actually need a replacement.
	// Keep any cached failure eligible for normal fingerprint validation.
	verifyClaudeAppend := false
	if file.Agent == parser.AgentClaude && file.VerifyAppend && fp.canTryIncremental(file, nil) &&
		!forceSourceCwdParse && !sourceForceReplace && codexCheckpoint == nil {
		fp.Writer.SkipMu.RLock()
		_, cached := fp.Writer.SkipHashKeys[sessionwrite.ProviderAgentSkipCacheKey(file.Path, file.Agent)]
		fp.Writer.SkipMu.RUnlock()
		if info, statErr := os.Stat(file.Path); !cached && statErr == nil {
			fingerprint = parser.SourceFingerprint{
				Key:  codexCheckpointFingerprintKey(source, file.Path),
				Size: info.Size(), MTimeNS: info.ModTime().UnixNano(),
			}
			verifyClaudeAppend = true
		}
	}
	// codexFingerprintFromParse marks a never-synced Codex-format source
	// whose fingerprint is derived from the parser's single-pass hash
	// state instead of a separate full-file fingerprint read.
	codexFingerprintFromParse := false
	if codexCheckpoint == nil {
		var err error
		if sessionwrite.IsCodexFormatAgent(file.Agent) &&
			!verifiedFresh &&
			!fp.ForceParseRequested(file) &&
			!codexAuditDeepVerify {
			// A never-synced Codex-format source has no stored hash to
			// compare: skip the standalone fingerprint read and derive
			// the hash from the parser's single-pass capture after the
			// parse, so the cold full sync reads the source once instead
			// of twice. Only the identity fields are needed up front;
			// every skip gate above this point requires a stored row or
			// cache entry, which a new source does not have. A persisted
			// skip-cache entry for the same base path (e.g. a parse-error
			// entry keyed by the real source hash) keeps the fingerprint
			// read so its cache key still matches.
			lookupPath := file.Path
			if fp.Writer.PathRewriter != nil {
				lookupPath = fp.Writer.PathRewriter(file.Path)
			}
			_, hasHash := fp.Writer.DB.GetFileHashByAgentPath(ctx,
				lookupPath, string(file.Agent),
			)
			fp.Writer.SkipMu.RLock()
			skipBase := sessionwrite.ProviderAgentSkipCacheKey(file.Path, file.Agent)
			_, hasSkipEntry := fp.Writer.SkipHashKeys[skipBase]
			fp.Writer.SkipMu.RUnlock()
			// A cold parse failure has no captured content hash. Its entry forces
			// a full fingerprint on the retry before it can become a cache hit.
			_, hasFailure := fp.Failures.Lookup(failureKey)
			if !hasHash && !hasSkipEntry && !hasFailure {
				if info, statErr := os.Stat(file.Path); statErr == nil {
					inode, device := filestat.Identity(file.Path, info)
					mtime := info.ModTime().UnixNano()
					if file.Agent == parser.AgentCodex {
						mtime = codex.CodexEffectiveMtime(
							file.Path, mtime,
						)
					}
					fingerprint = parser.SourceFingerprint{
						Key: codexCheckpointFingerprintKey(
							source, file.Path,
						),
						Size:    info.Size(),
						MTimeNS: mtime,
						Inode:   uint64(inode),
						Device:  uint64(device),
					}
					codexFingerprintFromParse = true
				}
			}
		}
		if !codexFingerprintFromParse && !verifyClaudeAppend {
			var meter parser.ContentReadMeter
			fingerprint, err = fp.ProviderFingerprint(
				parser.WithContentReadMeter(ctx, &meter), provider, source,
			)
			if meter.Reads() > 0 {
				fp.countContentCheck(meter.Bytes())
			}
		}
		if err != nil {
			if (file.ForceParse || file.ForceFullParse) &&
				ProviderDeletedPhysicalSQLiteSource(file.Agent, file.Path) &&
				errors.Is(err, os.ErrNotExist) {
				excludedSessionIDs, ownershipErr := fp.providerSourceSessionIDsForForceReplace(
					ctx, provider, source,
				)
				if ownershipErr != nil {
					return Result{
						Err:         ownershipErr,
						NoCacheSkip: true,
					}, true
				}
				return Result{
					ExcludedSessionIDs: excludedSessionIDs,
					ForceReplace:       true,
				}, true
			}
			return markSourceFailure(file, Result{Err: err},
				failurecache.Identity{Missing: true}, errors.Is(err, os.ErrNotExist) && fp.SourcePathMissing(file)), true
		}
	}
	cacheKey := ProviderProcessCacheKey(
		file, source, fingerprint, providerSemantics,
	)
	cacheSkip := !verifyClaudeAppend && fp.ShouldCacheSkip(file)
	if cacheSkip && !forceSourceCwdParse &&
		!fp.ForceParseBypassesCache(file) &&
		!codexForceFullParse && !codexAuditDeepVerify {
		fp.Writer.SkipMu.RLock()
		cachedMtime, cached := fp.Writer.SkipCache[cacheKey]
		fp.Writer.SkipMu.RUnlock()
		if cached && cachedMtime == fingerprint.MTimeNS {
			// A cached skip must not hide a session whose stored row needs
			// self-healing (e.g. a parser data-version bump or generated
			// roborev CI worktree project): clear the entry and fall through
			// to a full reparse, mirroring the legacy process arm.
			cacheFresh, cacheRowHashVerified := fp.providerSkipCacheEntryFreshInDB(ctx,
				file,
				source,
				fingerprint,
				providerSemantics,
			)
			indexChanged, indexVerified := false, true
			switch file.Agent {
			case parser.AgentCodex:
				indexChanged, indexVerified = fp.codexCachedIndexSessionNameState(ctx, file.Path)
			case parser.AgentClaude:
				indexChanged = fp.claudeSubagentMetaTitleChanged(ctx, file.Path)
			default:
			}
			if !cacheFresh {
				fp.ClearSkip(ctx, cacheKey)
			} else if fp.pathNeedsCachedSkipBypass(ctx, file.Agent, file.Path) {
				fp.ClearSkip(ctx, cacheKey)
			} else if indexChanged {
				// The transcript fingerprint can remain byte-for-byte identical
				// while session_index.jsonl changes this session's title. Do not
				// let a pre-existing transcript skip entry hide that metadata
				// refresh; non-Codex providers avoid the index lookup entirely.
				fp.ClearSkip(ctx, cacheKey)
			} else {
				cacheStillFresh := true
				if file.Agent == parser.AgentOmnigent {
					restored, err := omnigent.RestoreOmnigentCachedSourceState(
						ctx, provider, source,
					)
					if err != nil {
						return Result{
							Err: fmt.Errorf(
								"restore cached %s source state: %w",
								file.Agent, err,
							),
						}, true
					}
					if restored {
						currentFingerprint, err := fp.ProviderFingerprint(
							ctx, provider, source,
						)
						if err != nil {
							return Result{Err: err}, true
						}
						if currentFingerprint != fingerprint {
							fp.ClearSkip(ctx, cacheKey)
							fingerprint = currentFingerprint
							cacheKey = ProviderProcessCacheKey(
								file,
								source,
								fingerprint,
								providerSemantics,
							)
							cacheStillFresh = false
						}
					}
				}
				if cacheStillFresh {
					if verifiedStateOK && indexVerified &&
						fp.shouldSkipProviderSourceByDB(ctx,
							file, fingerprint, providerSemantics,
						) {
						fp.promoteVerifiedSource(verifiedCapture)
					}
					// The fingerprint just content-hashed the current
					// source and matched the stored row, so this skip may
					// backfill or refresh the stat digest for rows that
					// predate the side-table or whose digest a shared
					// index touch invalidated.
					if cacheRowHashVerified && indexVerified {
						fp.stampProviderStatHashForConfirmedSource(
							ctx, preParseStatHash,
						)
					}
					return Result{
						Skip:       true,
						Mtime:      fingerprint.MTimeNS,
						CacheSkip:  true,
						CachedSkip: true,
						CacheKey:   cacheKey,
					}, true
				}
				// A commit raced cache validation and tracker restoration.
				// Fall through to parse the now-current container.
			}
		}
	}
	if cacheSkip && !forceSourceCwdParse && fp.shouldSkipProviderSource(ctx,
		file, source, fingerprint, providerSemantics,
	) {
		return Result{
			Skip:      true,
			Mtime:     fingerprint.MTimeNS,
			CacheSkip: true,
			CacheKey:  cacheKey,
		}, true
	}

	// Append-only incremental parse for already-synced JSONL files.
	// When the incremental path declines but signals forceReplace,
	// carry the flag onto the full parse so the write path replaces
	// stored messages instead of appending on top of stale rows.
	var incRes Result
	var incOK bool
	if codexForceFullParse {
		incRes = Result{ForceReplace: true, FullParseReason: "invalid checkpoint"}
	} else if codexAuditDeepVerify {
		// The audit content-hashes the full source below and repairs only
		// on mismatch; never tail-apply against a prefix it cannot prove.
		incRes = Result{FullParseReason: "checkpoint audit"}
	} else if !forceSourceCwdParse {
		incRes, incOK = fp.TryProviderIncrementalAppend(
			ctx, provider, source, file, fingerprint,
			codexSeed, codexFullHash, codexHashState, codexCheckpoint,
		)
	}
	if incOK {
		if incRes.contentVerified {
			if verifiedStateOK {
				fp.promoteVerifiedSource(verifiedCapture)
			}
			fp.stampProviderStatHashForConfirmedSource(ctx, preParseStatHash)
		}
		incRes.Mtime = fingerprint.MTimeNS
		incRes.CacheSkip = cacheSkip
		incRes.CacheKey = cacheKey
		if incRes.Incremental != nil &&
			incRes.Incremental.FileSize == fingerprint.Size {
			incRes.Incremental.ProviderStatHash = preParseStatHash
		}
		return incRes, true
	}
	// A Claude checkpoint proves only the append path. A full parse needs
	// an authoritative fingerprint, including bytes before the tail anchor.
	if file.Agent == parser.AgentClaude && (codexCheckpoint != nil || verifyClaudeAppend) {
		cacheSkip = fp.ShouldCacheSkip(file)
		var meter parser.ContentReadMeter
		fingerprint, err = fp.ProviderFingerprint(parser.WithContentReadMeter(ctx, &meter), provider, source)
		if err != nil {
			return Result{Err: err}, true
		}
		fp.countContentCheck(meter.Bytes())
		cacheKey = ProviderProcessCacheKey(file, source, fingerprint, providerSemantics)
	}
	// An explicit full pass must replace the stored message stream after
	// bypassing incremental append. Otherwise a complete parse can still be
	// written with append semantics and leave stale earlier rows untouched.
	//
	// file.ForceFullParse means "this file was just fetched and must be
	// looked at" (e.g. a routine remote-mirror import marking a
	// freshly-synced state.db), not "every session this file fans out to
	// must be rewritten." For Hermes/Augure Desktop, one state.db expands
	// into many per-session members (MemberFreshnessOverridesFileForce);
	// folding the file-level flag into every member's
	// incForceReplace would force-rewrite every session in the archive on
	// every routine import, defeating this provider's whole per-session
	// freshness model. Only a member-level force (sourceForceReplace,
	// incRes.forceReplace, or the engine-wide e.ForceFullParse) bypasses
	// the member's own unchanged-skip below. A standalone source, such as
	// a Hermes transcript, is the fetched file itself and keeps
	// file.ForceFullParse's existing effect, so an in-place remote edit
	// still replaces its stored messages.
	fileForceFullParse := file.ForceFullParse &&
		(!providerSemantics.MemberFreshnessOverridesFileForce || !ProviderVirtualSourceContainerExists(file.Path))
	incForceReplace := sourceForceReplace || incRes.ForceReplace ||
		fp.ForceFullParse || fileForceFullParse

	// DB-stored fingerprint skip. The provider has no database handle, so the
	// engine reproduces the legacy DB-aware skip that single-session JSONL
	// providers relied on: an unchanged source whose stored size and effective
	// mtime already match is not reparsed, even when the in-memory skip cache
	// was cleared (e.g. by SyncSingleSession) or never populated (a fresh
	// engine). For Codex this also folds in the session_index.jsonl sidecar:
	// a shared index mtime bump that did not change this session's title must
	// not trigger a reparse.
	// A rejected checkpoint forbids resuming from its cursor, but does not
	// invalidate a matching full-source hash. In particular, device numbers
	// can change across boots without changing the transcript.
	// A fingerprint awaiting its parse-derived hash cannot prove freshness.
	if !forceSourceCwdParse && !fp.ForceParseRequested(file) &&
		(!incForceReplace || codexForceFullParse && fingerprint.Hash != "") {
		dbFresh, metadataVerified := fp.providerSourceFreshnessByDB(ctx,
			file, fingerprint, providerSemantics,
		)
		if dbFresh && verifiedStateOK && metadataVerified {
			fp.promoteVerifiedSource(verifiedCapture)
		}
		// The Codex-family fingerprint content-hashed the rollout and
		// shouldSkipCodexFingerprint verified it against the stored row
		// (hash, project, data version, index title), so this skip may
		// backfill or refresh the stat digest: rows that predate the
		// side-table, and rollouts whose digest a shared index touch
		// invalidated without changing their own title, would otherwise
		// re-hash on every fresh process forever.
		if dbFresh {
			if metadataVerified {
				fp.stampProviderStatHashForConfirmedSource(
					ctx, preParseStatHash,
				)
			}
			return Result{
				Skip:        true,
				Mtime:       fingerprint.MTimeNS,
				CacheSkip:   cacheSkip,
				CacheKey:    cacheKey,
				NoCacheSkip: true,
			}, true
		}
	}

	// DB-stored-file-info skip: a session whose persisted file_size/file_mtime
	// already match the source fingerprint (and whose data_version is current)
	// is unchanged and need not be reparsed. This reproduces the legacy
	// shouldSkipByPath behavior the per-agent process methods provided before the
	// migration, so a repeat full/periodic sync of an untouched
	// provider-authoritative session (OpenHands, Cursor, Hermes, Vibe, ...)
	// skips instead of rewriting. It only skips on an exact size+mtime match, so
	// a provider whose fingerprint mtime differs from the stored value simply
	// reparses, matching the prior behavior. Claude and Cowork have their own
	// earlier freshness checks; this is the generic fallback for the rest.
	//
	// This member's own check below (providerSourceUnchangedInDB) is a
	// content-hash freshness decision that already rejects a genuinely
	// changed member; ForceParseRequested's file.ForceFullParse term exists
	// for providers where one DiscoveredFile is one physical file, so
	// "reparse this file" and "reparse this member" are the same thing. For
	// Hermes/Augure Desktop's per-session fan-out
	// (MemberFreshnessOverridesFileForce), they are not: a routine
	// remote-mirror import marks the shared state.db ForceFullParse
	// because the mirror layer can't
	// incrementally diff it, and that flag reaches every member it fans out
	// to. Excluding it here (fileForceFullParse), specifically for this
	// skip, keeps that import from rewriting every unchanged session on
	// every routine sync.
	memberForceParseRequested := fp.Writer.ForceParse || fp.ForceFullParse || file.ForceParse ||
		fileForceFullParse
	// Codex-format sources were decided above: a size and mtime match must
	// not override a title change found there.
	if !forceSourceCwdParse && !incForceReplace && !memberForceParseRequested &&
		!sessionwrite.IsCodexFormatAgent(file.Agent) &&
		(fp.providerDBBackedWorkerSourceFresh(ctx, file.Agent, source, fingerprint) || fp.providerSourceUnchangedInDB(
			ctx, source, fingerprint, providerSemantics, preParseStatHash,
		)) {
		if storageStateOK {
			fp.promoteOpenCodeStorageSession(file.Path, storageState, fingerprint.Hash, storageSnap)
		}
		return Result{
			Skip:      true,
			Mtime:     fingerprint.MTimeNS,
			CacheSkip: cacheSkip,
			CacheKey:  cacheKey,
		}, true
	}

	failureIdentity, failureIdentityOK := fp.SourceFailureCacheIdentity(file, fingerprint)
	if failureIdentityOK {
		cacheFile := file
		forceFailureRefresh := forceSourceCwdParse
		if piebaldFailure.Retry && !explicitForce && !cwdDecision.ForceParse {
			// Internal retry intent bypasses archive freshness, but an unchanged
			// durable failure still skips. Explicit refreshes bypass both.
			cacheFile.ForceParse = false
			forceFailureRefresh = false
		}
		if forceFailureRefresh || codexForceFullParse || codexAuditDeepVerify {
			fp.Failures.Clear(failureKey)
		} else if cached, ok := fp.CachedSourceFailure(ctx, cacheFile, failureIdentity); ok {
			return cached, true
		}
	}

	// Unchanged sources cannot replace the preferred copy, so resolve its
	// rank only after the freshness gates have declined.
	if lowerRanked, err := fp.providerSourceLowerRanked(
		ctx, provider, file.Agent, source,
	); err != nil {
		return Result{
			Err: fmt.Errorf("rank %s source %s: %w", file.Agent, ProviderDiscoveredPath(source), err),
		}, true
	} else if lowerRanked {
		return Result{
			Skip: true, SuppressPresenceSweep: true,
		}, true
	}

	// Provider parse seam: every gate above returns a lease-free skip. From
	// here the provider parses the source, so acquire the retention lease that
	// bounds the parsed payload and attach it to every result carrying that
	// data. A result still classified as a skip below releases it immediately.
	sourceBytes := fp.ParseRetentionSourceBytes(file)
	if sizer, ok := provider.(parser.ParseSourceSizer); ok {
		sizedBytes, sizeErr := sizer.ParseSourceSize(ctx, source)
		if sizeErr == nil {
			sourceBytes = sizedBytes
		} else if !errors.Is(sizeErr, parser.ErrUseDefaultParseSourceSize) {
			return Result{Err: sizeErr}, true
		}
	}
	unknownSourceSize := sourceBytes < 0
	sourceBytes = max(sourceBytes, 0) // Unknown sizes reserve the whole retention budget.
	lease, err := fp.Writer.RetentionBudget().Acquire(
		ctx, sourceBytes,
	)
	if err != nil {
		return Result{Err: err}, true
	}
	if runtimeMetrics := sessionwrite.ReconciliationRuntimeMetricsFor(ctx); runtimeMetrics != nil {
		if _, _, ok := SqliteContainerSourceForFile(file); ok {
			runtimeMetrics.OpenCodeSQLiteParse()
		}
	}
	// Large Codex full parses stream through the scratch staging sink: the
	// in-memory model keeps placeholders instead of tool-result content, so
	// peak memory stays bounded by messages + one scratch batch rather than
	// the transcript size. Forks with archived calls also stage: a shortened
	// source does not bound their retained result payloads. Report-only
	// parse-diff disables staging through e.ForceParse; ordinary forced full
	// syncs retain the bounded-memory path.
	var stagedSink *sessionwrite.CodexStagingSink
	var stagedGCRelease func()
	stageCodex := unknownSourceSize || sourceBytes > fp.StagedCodexMin
	if file.Agent == parser.AgentCodex && !stageCodex && !fp.Writer.ForceParse {
		reader := fp.Writer.HistoryDB()
		stageCodex, err = reader.HasCodexForkToolHistory(ctx, string(file.Agent), fp.Writer.EffectiveSourcePath(ProviderDiscoveredPath(source)))
		if err != nil {
			lease.Release()
			return Result{Err: err}, true
		}
	}
	if file.Agent == parser.AgentCodex &&
		stageCodex &&
		!fp.Writer.ForceParse {
		stagedSink, err = sessionwrite.NewCodexStagingSink(ctx,
			fp.StagedCodexDir, fp.Writer.BlockedResultCategories, sourceBytes,
		)
		if err != nil {
			lease.Release()
			return Result{
				Err:         fmt.Errorf("codex staging sink: %w", err),
				Mtime:       fingerprint.MTimeNS,
				CacheSkip:   cacheSkip,
				CacheKey:    cacheKey,
				NoCacheSkip: true,
			}, true
		}
		stagedSink.ToolResultImages = fp.Writer.ToolResultImages
		stagedSink.Database = fp.Writer.DB
		stagedSink.IDPrefix = fp.Writer.IDPrefix
		stagedSink.DisableSignals = fp.Writer.DisableSignalRecompute
		stagedSink.AfterStageEvent = fp.codexStagedEventHook
		stagedGCRelease = sessionwrite.BeginStagedColdSync()
	}
	admission := &providerResultAdmission{
		processor: fp, ctx: ctx, def: provider.Definition(), file: file,
		source: source, fingerprint: fingerprint,
		policy:          providerSemantics.UnchangedResults,
		codexIdentities: sessionwrite.IsCodexFormatAgent(file.Agent) && stagedSink == nil,
	}
	conversation := file.Agent == parser.AgentAntigravityCLI || file.Agent == parser.AgentAntigravity
	if !fp.Writer.ForceParse && (file.Agent == parser.AgentClaude || sessionwrite.IsCodexFormatAgent(file.Agent) || conversation) {
		reason := incRes.FullParseReason
		if reason == "" {
			switch {
			case fp.ForceFullParse:
				reason = "forced full sync"
			case file.ForceFullParse:
				reason = "source refresh"
			case forceSourceCwdParse:
				reason = "cwd filter changed"
			case sourceForceReplace:
				reason = "subagent title changed"
			case conversation:
				stored, found := fp.Writer.DB.GetFileHashByAgentPath(ctx, fp.Writer.EffectiveSourcePath(file.Path), string(file.Agent))
				switch {
				case !found:
					reason = "new conversation"
				case stored != fingerprint.Hash:
					reason = "conversation source changed"
				default:
					reason = "conversation metadata refresh"
				}
			}
		}
		if fp.Writer.ArchiveRebuildIndex != nil && reason == "no single stored session for source" {
			reason = "archive rebuild"
		}
		if reason != "" {
			logPath := file.Path
			if fp.Writer.PathRewriter != nil {
				logPath = "remote source"
			}
			log.Printf("full parse %s %s: %s", file.Agent, logPath, reason)
		}
	}

	var outcome parser.ParseOutcome
	if stagedSink != nil {
		if fp.ForceParseRequested(file) {
			codex.EvictCodexSessionIndexForSession(
				ProviderDiscoveredPath(source),
			)
		}
		outcome, err = sessionwrite.StagedCodexParseOutcome(
			ctx, provider, machine, source, stagedSink,
		)
		if err == nil {
			outcome, err = admission.admitAll(outcome)
		}
	} else {
		outcome, err = sourceset.ParseEach(ctx, provider, parser.ParseRequest{
			Source:             source,
			Fingerprint:        fingerprint,
			Machine:            machine,
			ForceParse:         fp.ForceParseRequested(file),
			StoredPathResolver: fp.StoredPathResolver,
		}, admission.admit)
	}
	if err != nil && admission.validationErr == nil {
		if stagedSink != nil {
			stagedSink.Close()
		}
		if stagedGCRelease != nil {
			stagedGCRelease()
		}
		if file.Agent == parser.AgentPiebald && !explicitForce {
			fp.RememberPiebaldParseFailure(ctx, source, piebaldFailure, err)
		}
		if !fp.Writer.ForceParse {
			cwdChanged, reconcileErr := fp.reconcileSourceCwdByPath(ctx,
				source, cwdDecision,
			)
			if reconcileErr != nil {
				err = errors.Join(err, reconcileErr)
			}
			return markSourceFailure(file, Result{
				Err:              err,
				SourceCwdChanged: cwdChanged,
				Mtime:            fingerprint.MTimeNS,
				CacheSkip:        cacheSkip,
				CacheKey:         cacheKey,
				NoCacheSkip:      true,
				RetentionLease:   lease,
			}, failureIdentity, failureIdentityOK && SourceParseFailureCacheable(err, file.Path)), true
		}
		return markSourceFailure(file, Result{
			Err:            err,
			Mtime:          fingerprint.MTimeNS,
			CacheSkip:      cacheSkip,
			CacheKey:       cacheKey,
			NoCacheSkip:    true,
			RetentionLease: lease,
		}, failureIdentity, failureIdentityOK && SourceParseFailureCacheable(err, file.Path)), true
	}
	if file.Agent == parser.AgentPiebald && !fp.Writer.ForceParse {
		fp.ClearPiebaldFailure(source)
	}
	validationErr := admission.validationErr
	if validationErr == nil {
		validationErr = validateProviderOutcome(provider.Definition(), source, fingerprint, outcome)
	}
	if validationErr != nil {
		if stagedSink != nil {
			stagedSink.Close()
		}
		if stagedGCRelease != nil {
			stagedGCRelease()
		}
		return markSourceFailure(file, Result{
			Err:            validationErr,
			Mtime:          fingerprint.MTimeNS,
			CacheSkip:      cacheSkip,
			CacheKey:       cacheKey,
			NoCacheSkip:    true,
			RetentionLease: lease,
		}, failureIdentity, failureIdentityOK), true
	}
	if codexFingerprintFromParse && fingerprint.Hash == "" {
		// A completed parse captures the full source hash even when its pending
		// calls cannot fit a persisted checkpoint.
		if admission.firstHash != "" {
			fingerprint.Hash = admission.firstHash
		}
		if fingerprint.Hash != "" {
			cacheKey = ProviderProcessCacheKey(file, source, fingerprint, providerSemantics)
		}
	}
	cleanCache := ProviderOutcomeAllowsCleanSkipCache(outcome) && len(admission.retries) == 0
	providerWideFailureCount := len(outcome.SourceErrors)
	if !outcome.ResultSetComplete {
		providerWideFailureCount++
	}
	providerFailureCount := providerWideFailureCount
	if outcome.SkipReason != parser.SkipNone {
		if outcome.SkipReason == parser.SkipUnsupportedSource {
			fp.Writer.Anomalies.RecordUnsupportedSourceLayout(string(file.Agent), file.Path)
		}
		excludedSessionIDs := append([]string(nil), outcome.ExcludedSessionIDs...)
		emptyPlaceholderSessionIDs := append([]string(nil), outcome.EmptyPlaceholderSessionIDs...)
		preservedSessionIDs := providerPreservedSessionIDs(provider, source)
		var missingMembers []sessionwrite.SourceMissingMember
		emptySharedTranscript := false
		if file.Agent == parser.AgentKiro &&
			kiro.KiroSQLiteSourcePresent(source) &&
			outcome.ResultSetComplete && len(outcome.SourceErrors) == 0 {
			// Only a present SQLite container owns a complete membership set.
			// Current and legacy JSONL sources can legitimately parse to no
			// accepted records during a partial rewrite and must preserve archive rows.
			missingMembers, err = fp.providerSourceMissingSessionOwnershipsForCompleteResultWithPreserved(
				ctx, provider, source, preservedSessionIDs, nil,
			)
			if err != nil {
				return Result{
					Err:            err,
					Mtime:          fingerprint.MTimeNS,
					CacheSkip:      cacheSkip,
					CacheKey:       cacheKey,
					NoCacheSkip:    true,
					RetentionLease: lease,
				}, true
			}
		} else if outcome.ForceReplace && outcome.ResultSetComplete {
			owned, ownershipErr := fp.providerSourceSessionOwnershipsForForceReplace(
				ctx, provider, source,
			)
			if ownershipErr != nil {
				return Result{
					Err:            ownershipErr,
					Mtime:          fingerprint.MTimeNS,
					CacheSkip:      cacheSkip,
					CacheKey:       cacheKey,
					NoCacheSkip:    true,
					RetentionLease: lease,
				}, true
			}
			omnigentContainerExists := omnigent.IsOmnigentContainerSource(source) &&
				parser.IsRegularFile(ProviderDiscoveredPath(source))
			sharedTranscript := file.Agent == parser.AgentAider || file.Agent == parser.AgentVSCopilot
			sharedContainerExists := (sharedTranscript || file.Agent == parser.AgentTrae ||
				file.Agent == parser.AgentCursorIDE ||
				file.Agent == parser.AgentOctop ||
				file.Agent == parser.AgentShelley ||
				file.Agent == parser.AgentZed) &&
				parser.IsRegularFile(ProviderDiscoveredPath(source))
			emptySharedTranscript = sharedTranscript && sharedContainerExists
			sourceFileMissing := false
			if statPath := ValidatedProviderSourceStatPath(file.Path); statPath != "" {
				_, statErr := fp.LstatSource(statPath)
				sourceFileMissing = os.IsNotExist(statErr)
			}
			if fp.Writer.PathRewriter != nil ||
				(ProviderVirtualSourceContainerExists(file.Path) ||
					omnigentContainerExists || sharedContainerExists ||
					sourceFileMissing) {
				// The provider re-resolved this exact virtual member against a
				// still-present shared container, or authoritatively parsed an
				// empty shared container, or the backing
				// source itself is gone. Carry the stored ownership to the
				// recoverable source-missing seam instead of treating absence
				// as a parser exclusion.
				missingMembers = owned
			} else {
				for _, member := range owned {
					excludedSessionIDs = append(excludedSessionIDs, member.SessionID)
				}
			}
		}
		skipRes := Result{
			// A complete Kiro source can report no current rows while still
			// owning stored members that need source-missing reconciliation.
			Skip:                       !outcome.ForceReplace && len(missingMembers) == 0 && len(emptyPlaceholderSessionIDs) == 0,
			ExcludedSessionIDs:         excludedSessionIDs,
			EmptyPlaceholderSessionIDs: emptyPlaceholderSessionIDs,
			preservedSessionIDs:        preservedSessionIDs,
			SourceMissingMembers:       missingMembers,
			EmptySharedTranscript:      emptySharedTranscript,
			SourceBytes:                sourceBytes,
			Mtime:                      fingerprint.MTimeNS,
			CacheSkip:                  cacheSkip,
			CacheKey:                   cacheKey,
			NoCacheSkip:                !cleanCache,
			ForceReplace:               outcome.ForceReplace,
			SuppressPresenceSweep: skipSuppressesPresenceSweep(outcome.SkipReason) ||
				!outcome.ResultSetComplete,
			ProviderFailureCount:     providerFailureCount,
			ProviderWideFailureCount: providerWideFailureCount,
		}
		if file.Agent == parser.AgentClaude && cleanCache &&
			!fp.ForceParseRequested(file) {
			skipRes.ClaudeRowlessFreshnessKey = fp.ClaudeRowlessFreshnessCacheKey(file.Path, fingerprint.Hash)
		}
		// A SkipReason outcome without a force-replace carries no parsed data,
		// so it stays a lease-free skip; a force-replace is parse-bearing.
		if skipRes.Skip {
			lease.Release()
		} else {
			skipRes.RetentionLease = lease
		}
		return skipRes, true
	}
	// Only Session.ID and Session.File.Path are populated for ownership checks.
	parsedResults := admission.emitted
	parsedCount := len(parsedResults)
	excludedSessionIDs := append([]string(nil), outcome.ExcludedSessionIDs...)
	preservedSessionIDs := providerPreservedSessionIDs(provider, source)
	var missingMembers []sessionwrite.SourceMissingMember
	// Parse-diff intentionally reports a removed Trae member through its
	// presence sweep. It never filters unchanged results or writes tombstones,
	// so ownership reconciliation is needed only by real sync engines.
	if (file.Agent == parser.AgentKiro ||
		file.Agent == parser.AgentCline ||
		(file.Agent == parser.AgentOmnigent && outcome.ForceReplace) ||
		(file.Agent == parser.AgentCursorIDE && outcome.ForceReplace) ||
		(file.Agent == parser.AgentOctop && outcome.ForceReplace) ||
		(file.Agent == parser.AgentTrae && !fp.Writer.ForceParse)) &&
		outcome.ResultSetComplete && len(outcome.SourceErrors) == 0 {
		missingMembers, err = fp.providerSourceMissingSessionOwnershipsForCompleteResultWithPreserved(
			ctx, provider, source, preservedSessionIDs, parsedResults,
		)
		if err != nil {
			return Result{
				Err:            err,
				Mtime:          fingerprint.MTimeNS,
				CacheSkip:      cacheSkip,
				CacheKey:       cacheKey,
				NoCacheSkip:    true,
				RetentionLease: lease,
			}, true
		}
	} else if ((file.Agent == parser.AgentIcodemate ||
		file.Agent == parser.AgentCodebuff) && outcome.ForceReplace ||
		file.Agent == parser.AgentDevin ||
		file.Agent == parser.AgentMiMoCode) &&
		outcome.ResultSetComplete && len(outcome.SourceErrors) == 0 {
		if file.Agent == parser.AgentCodebuff {
			missingMembers, err = fp.codebuffSourceMissingMembers(
				ctx, file.Path, outcome.ExcludedSessionIDs, parsedResults,
			)
		} else {
			missingMembers, err = fp.CompleteMultiSessionSourceMissingMembers(
				ctx, file.Agent, file.Path,
				outcome.ExcludedSessionIDs, parsedResults,
			)
		}
		if err != nil {
			return Result{
				Err:            err,
				Mtime:          fingerprint.MTimeNS,
				CacheSkip:      cacheSkip,
				CacheKey:       cacheKey,
				NoCacheSkip:    true,
				RetentionLease: lease,
			}, true
		}
	} else if file.Agent == parser.AgentClaude &&
		outcome.ResultSetComplete && len(outcome.SourceErrors) == 0 {
		missingMembers, err = fp.claudeSourceMissingSessionOwnershipsForCompleteResult(
			ctx, file.Path, outcome.ExcludedSessionIDs, parsedResults,
		)
		if err != nil {
			return Result{
				Err:            err,
				Mtime:          fingerprint.MTimeNS,
				CacheSkip:      cacheSkip,
				CacheKey:       cacheKey,
				NoCacheSkip:    true,
				RetentionLease: lease,
			}, true
		}
	}
	filteredResults, truncationVerifyFailed := admission.kept, admission.truncationVerifyFailed
	if stagedSink != nil && len(filteredResults) == 0 {
		// Every result was dropped as unchanged; nothing will publish the
		// staged rows, so release the scratch sink now.
		stagedSink.Close()
		stagedSink = nil
		stagedGCRelease()
		stagedGCRelease = nil
	}
	// Aider changed prompt boundaries in data version 246.
	aiderUpgrade := false
	if file.Agent == parser.AgentAider {
		for _, r := range parsedResults {
			id := sessionwrite.ApplyIDPrefixToID(fp.Writer.IDPrefix, r.Session.ID)
			if version := fp.Writer.DB.GetSessionDataVersion(ctx, id); version > 0 && version < 246 {
				aiderUpgrade = true
				break
			}
		}
	}
	res := Result{
		Results:              filteredResults,
		ExcludedSessionIDs:   excludedSessionIDs,
		preservedSessionIDs:  preservedSessionIDs,
		SourceMissingMembers: missingMembers,
		SourceBytes:          sourceBytes,
		Mtime:                fingerprint.MTimeNS,
		CacheSkip:            cacheSkip,
		CacheKey:             cacheKey,
		NoCacheSkip:          !cleanCache || truncationVerifyFailed,
		ForceReplace:         outcome.ForceReplace || incForceReplace,
		// Splitting a previously flat Copilot transcript can move a pinned
		// message out of the parent. Use the existing pin-loss recovery path.
		OrdinalDrift: incRes.OrdinalDrift || aiderUpgrade || file.Agent == parser.AgentVSCodeCopilot || file.Agent == parser.AgentPositron ||
			(file.Agent == parser.AgentCopilot && len(parsedResults) > 1),
		SuppressPresenceSweep: skipSuppressesPresenceSweep(outcome.SkipReason) ||
			!outcome.ResultSetComplete,
		ProviderFailureCount:     providerFailureCount,
		ProviderWideFailureCount: providerWideFailureCount,
		RetentionLease:           lease,
		ProviderStatHash:         preParseStatHash,
		Staged:                   stagedSink,
		StagedGCRelease:          stagedGCRelease,
		SourceCwdResolution:      cwdDecision.Resolution,
		SourceCwdStored:          cwdDecision.StoredCwd,
		SourceCwdStoredOK:        cwdDecision.StoredOK,
		VerifiedCapture:          verifiedCapture,
		VerifiedMtime:            verifiedMtime,
		VerifiedStateOK:          verifiedStateOK,
		UnresolvedForkEpoch:      unresolvedForkEpoch,
	}
	if (file.Agent == parser.AgentOmnigent ||
		file.Agent == parser.AgentCursorIDE ||
		file.Agent == parser.AgentOctop) && cacheSkip && cleanCache &&
		!fp.ForceParseRequested(file) &&
		outcome.ResultSetComplete && len(outcome.SourceErrors) == 0 &&
		fingerprint.Hash != "" {
		// A whole-container parse may only be skip-cached after its member
		// writes commit (cache-after-write); virtual member parses keep the
		// immediate cache path. A truncation-verification failure must not
		// be promoted either: caching that pass as clean would freeze the
		// refused result behind a cached skip instead of retrying it.
		res.CacheAfterWrite = providerPersistentSharedContainerSource(source) &&
			!truncationVerifyFailed
	}
	// Incremental-append providers (Claude and Codex) need the stored file
	// identity so a later sync can detect an atomic file replacement
	// (new inode/device) and fall back to a full parse instead of
	// appending on top of stale state. Match the legacy process arm,
	// which stamped inode/device from the source file stat.
	fp.stampProviderFileIdentity(provider, source, res.Results)
	res.RetryCauses = admission.retries
	for _, retry := range admission.retries {
		id := retry.SessionID
		if res.RetrySessionIDs == nil {
			res.RetrySessionIDs = make(map[string]bool)
		}
		res.RetrySessionIDs[id] = true
		if sessionwrite.IsCodexFormatAgent(file.Agent) {
			res.DeferredCount++
		} else {
			res.ProviderFailureCount++
		}
	}
	if fp.ForceParseRequested(file) {
		for _, sourceErr := range outcome.SourceErrors {
			res.SessionErrs = append(res.SessionErrs, sessionParseError{
				sessionID:   sourceErr.SessionID,
				VirtualPath: sourceErr.SourceKey,
				Err:         sourceErr.Err,
			})
		}
	}
	fp.applyProviderFilePathPolicies(ctx, provider, file.Agent, file.Path, &res, fp.Writer.IDPrefix)
	if file.Agent == parser.AgentClaude && cleanCache &&
		!fp.ForceParseRequested(file) {
		res.ClaudeRowlessFreshnessKey = fp.ClaudeRowlessFreshnessCacheKey(file.Path, fingerprint.Hash)
	}
	if storageStateOK {
		fp.stageOpenCodeStorageTrust(
			&res, file.Path, storageState, fingerprint.Hash, storageSnap,
			parsedCount, outcome.ResultSetComplete,
		)
	}
	return res, true
}

// DB-backed sources use their provider's mtime and hash freshness contract;
// their fingerprints need not carry the size stored in the session row.
func (fp *Processor) providerDBBackedWorkerSourceFresh(ctx context.Context, agent parser.AgentType, source parser.SourceRef, fingerprint parser.SourceFingerprint) bool {
	switch agent {
	case parser.AgentWarp, parser.AgentForge, parser.AgentPiebald, parser.AgentZCode, parser.AgentGoose, parser.AgentCrush,
		parser.AgentFreebuffDesktop, parser.AgentAlma:
		return fp.ProviderDBBackedSourceFresh(ctx, agent, source, fingerprint)
	default:
		return false
	}
}

// dropUnchangedSharedSQLiteResults reproduces the legacy per-session skip the
// folded processZed/processShelley loops and the aiderFileUnchanged check
// performed. Zed, Shelley, and Trae keep every session in one shared SQLite
// database, and Aider fans every run out of one shared history file, so the
// provider re-parses every session on any change to that shared source.
// Without a per-session filter the engine would rewrite and recount unchanged
// sessions. This drops results whose stored file_mtime and, when available, the
// fingerprint stored in file_hash already match, using the path rewriter so
// remote stored paths resolve. Force-parse runs (parse-diff, single-session
// resync) keep every result so they always re-emit.
func (fp *Processor) dropUnchangedSharedSQLiteResults(ctx context.Context,
	file parser.DiscoveredFile,
	results []parser.ParseResult,
	policy parser.UnchangedResultPolicy,
) []parser.ParseResult {
	if fp.ForceParseRequested(file) || len(results) == 0 {
		return results
	}
	if policy == parser.UnchangedResultNone {
		return results
	}
	compareHash := policy == parser.UnchangedResultMTimeAndHash

	kept := results[:0]
	for _, r := range results {
		path := r.Session.File.Path
		if path == "" {
			kept = append(kept, r)
			continue
		}
		lookupPath := path
		if fp.Writer.PathRewriter != nil {
			lookupPath = fp.Writer.PathRewriter(path)
		}
		_, storedMtime, ok := fp.Writer.DB.GetFileInfoByPath(ctx, lookupPath)
		if !ok || storedMtime != r.Session.File.Mtime {
			kept = append(kept, r)
			continue
		}
		if compareHash {
			storedHash, _ := fp.Writer.DB.GetFileHashByPath(ctx, lookupPath)
			if storedHash != r.Session.File.Hash {
				kept = append(kept, r)
				continue
			}
		}
		if fp.Writer.DB.GetDataVersionByPath(ctx, lookupPath) < db.CurrentDataVersion() {
			kept = append(kept, r)
			continue
		}
		// Unchanged: drop so the write batch neither rewrites nor recounts it.
	}
	return kept
}

// dropShrinkingTruncatedCursorIDEResults keeps a Cursor IDE composer whose
// parse saw headers referencing missing bubble rows (a partial cursorDiskKV
// wipe, flagged IsTruncated by the parser) from force-replacing an archived
// session that has messages the truncated transcript no longer carries.
// Every message's source_uuid is its bubble UUID, so the guard admits a
// truncated result only when it still contains every archived bubble: a
// message count alone would admit a wipe of an earlier bubble masked by
// newly added turns. First-time discovery and a gapped conversation that
// keeps growing still write, so a wiped database continues to surface its
// remaining content. The emitted result still counts as present for
// ownership reconciliation, so a preserved session stays active rather than
// being marked source-missing.
// Forced parses bypass archive verification. Empty truncated results are still
// filtered during sync; read-only parse-diff receives them for comparison.
// The returned verifyFailed reports that an archive read failed during
// verification: the caller must not skip-cache the pass as clean, so the
// dropped result is re-attempted instead of frozen behind a cached skip.
func (fp *Processor) dropShrinkingTruncatedCursorIDEResults(
	ctx context.Context,
	file parser.DiscoveredFile,
	results []parser.ParseResult,
) (kept []parser.ParseResult, verifyFailed bool) {
	if file.Agent != parser.AgentCursorIDE || len(results) == 0 || fp.Writer.ForceParse {
		return results, false
	}
	kept = results[:0]
	for _, r := range results {
		if r.Session.IsTruncated && len(r.Messages) == 0 {
			continue
		}
		kept = append(kept, r)
	}
	results = kept
	if len(results) == 0 || fp.ForceParseRequested(file) {
		return results, false
	}
	type messageSourceUUIDReader interface {
		ListMessageSourceUUIDs(context.Context, string) ([]string, error)
	}
	reader := messageSourceUUIDReader(fp.Writer.DB)
	if fp.Writer.ArchiveStore != nil {
		// A rebuild writes into a fresh database while the original archive
		// remains readable as ArchiveStore. Verifying against the empty
		// rebuild target would admit every truncated transcript, and once
		// written there the orphan copy would never rescue the fuller
		// original. A refused write instead leaves the session out of the
		// rebuild, and the orphan copy carries the archived full transcript
		// across.
		archived, ok := fp.Writer.ArchiveStore.(messageSourceUUIDReader)
		if !ok {
			kept = results[:0]
			for _, r := range results {
				if r.Session.IsTruncated {
					verifyFailed = true
					continue
				}
				kept = append(kept, r)
			}
			return kept, verifyFailed
		}
		reader = archived
	}
	kept = results[:0]
	for _, r := range results {
		if !r.Session.IsTruncated {
			kept = append(kept, r)
			continue
		}
		id := sessionwrite.ApplyIDPrefixToID(fp.Writer.IDPrefix, r.Session.ID)
		archived, err := reader.ListMessageSourceUUIDs(ctx, id)
		if err != nil {
			// The archive cannot be verified; refusing the overwrite is the
			// recoverable direction.
			verifyFailed = true
			continue
		}
		incoming := make(map[string]struct{}, len(r.Messages))
		for _, msg := range r.Messages {
			if msg.SourceUUID != "" {
				incoming[msg.SourceUUID] = struct{}{}
			}
		}
		containsArchive := true
		for _, uuid := range archived {
			if _, ok := incoming[uuid]; !ok {
				containsArchive = false
				break
			}
		}
		if !containsArchive {
			continue
		}
		kept = append(kept, r)
	}
	return kept, verifyFailed
}

// ParseRetentionSourceBytes estimates the bytes one discovered source
// contributes to a parse. A shared SQLite container fans into one virtual
// source per session row and every member stats back to the same container
// file, so the raw size would charge each member for rows only its siblings
// hold. Members partition the container, so the container size divided by the
// sessions this pass discovered in it sums back to the container across the
// whole membership. An unknown or partial count returns a larger share and
// therefore admits fewer parses, never more.
func (fp *Processor) ParseRetentionSourceBytes(file parser.DiscoveredFile) int64 {
	if file.SourceSize > 0 {
		return file.SourceSize
	}
	path := file.Path
	if file.ProviderSource != nil {
		if providerPath := ProviderDiscoveredPath(*file.ProviderSource); providerPath != "" {
			path = providerPath
		}
	}
	info, err := os.Stat(ValidatedProviderSourceStatPath(path))
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	// Membership follows the same resolved path as the stat: a virtual member
	// promoted to its storage JSON shadow stats the shadow, so dividing that
	// size by the container's membership would undercharge the parse.
	resolved := parser.DiscoveredFile{Agent: file.Agent, Path: path}
	if members := fp.SqliteContainerDiscoveredMembers(resolved); members > 1 {
		// Sole-member containers keep the raw size so a zero-byte container
		// still reports zero, which RetainedBytes reads as an unknown source.
		// Above one member the share floors at a byte instead, because a
		// non-positive estimate would charge the whole budget: the fault this
		// fixes.
		return max(info.Size()/int64(members), 1)
	}
	return info.Size()
}
