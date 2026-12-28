package sourcefile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"

	"go.kenn.io/agentsview/internal/filestat"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// ForceParseRequested centralizes the parse modes that require complete source
// processing and preserve every parsed result. The separate cache predicate
// lets remote replay suppress sources whose post-invalidation attempt is
// already durable.
func (fp *Processor) ForceParseRequested(file parser.DiscoveredFile) bool {
	return fp.Writer.ForceParse || fp.ForceFullParse || file.ForceParse ||
		file.ForceFullParse
}

func (fp *Processor) ForceParseBypassesCache(file parser.DiscoveredFile) bool {
	return fp.Writer.ForceParse || file.ForceParse ||
		(fp.ForceFullParse && !fp.ForceFullParseAllowsCache)
}

func (fp *Processor) newPendingProviderStatHash(
	ctx context.Context,
	agent parser.AgentType,
	physicalPath, targetKey string,
	digest uint64,
) *sessionwrite.PendingProviderStatHash {
	h := &sessionwrite.PendingProviderStatHash{
		Agent:        agent,
		PhysicalPath: physicalPath,
		TargetKey:    targetKey,
		Digest:       digest,
	}
	if agent == parser.AgentClaude {
		if metaPath, ok := claude.ClaudeSubagentMetaPath(physicalPath); ok {
			if fp.Writer.PathRewriter != nil {
				h.MetaTargetKey = fp.Writer.PathRewriter(metaPath)
				h.MetaDigest = claude.ClaudeSubagentMetaContentHash(ctx, physicalPath)
			} else {
				h.MetaTargetKey = metaPath
				h.MetaDigest = claude.ClaudeSubagentMetaStatHash(ctx, physicalPath)
			}
		}
	}
	return h
}

func (fp *Processor) capturePendingProviderStatHash(
	ctx context.Context,
	agent parser.AgentType, physicalPath string,
) *sessionwrite.PendingProviderStatHash {
	if physicalPath == "" {
		return nil
	}
	hasher, ok := fp.Writer.Sources().ProviderStatHashers[agent]
	if !ok {
		return nil
	}
	targetKey := physicalPath
	if fp.Writer.PathRewriter != nil {
		targetKey = fp.Writer.PathRewriter(physicalPath)
	}
	if targetKey == "" {
		return nil
	}
	if fp.providerStatDigestEligible(agent) {
		var digest uint64
		if agent == parser.AgentClaude {
			digest = claude.ClaudeMultiFileStatHash(ctx, physicalPath)
		} else {
			digest = hasher.ComputeMultiFileStatHash(physicalPath)
		}
		return fp.newPendingProviderStatHash(
			ctx, agent, physicalPath, targetKey, digest,
		)
	}
	// Whole-archive remote imports keep temp-file stat digests disabled for
	// transcripts, but Claude subagent companion titles still track a
	// content-based digest under the stable rewritten key.
	if agent == parser.AgentClaude {
		if h := fp.newPendingProviderStatHash(ctx, agent, physicalPath, targetKey, 0); h.MetaDigest != 0 {
			return h
		}
	}
	return nil
}

func (r *Result) SkipCacheKey(path string) string {
	if r.CacheKey != "" {
		return r.CacheKey
	}
	return path
}

// applyProviderFilePathPolicies reproduces the DB-aware, file-path-scoped
// session bookkeeping that a provider cannot do on its own (it has no database
// handle). It runs only for single-session-per-file providers whose canonical
// ID can change while the source path is unchanged (e.g. Vibe, whose ID flips
// between the meta.json session_id and the directory-name fallback as meta.json
// appears or is removed). Multi-session sources are skipped, where several
// distinct sessions legitimately share one path; for stable-ID providers it is
// a no-op because the stored ID always matches the freshly parsed one.
// Codebuff uses applyCodebuffClassificationPolicies instead.
//
// Two policies are applied per result, keyed by the (path-rewritten) file_path:
//
//  1. Resurrection guard: if the user removed the session occupying this path —
//     a trashed row at the same path, or an alternate identity for the path
//     (the provider's excluded fallback ID, or a stale stored ID) that is now
//     trashed or permanently excluded — the freshly parsed row must not be
//     written under its new ID. The result is dropped and its ID is excluded.
//  2. Stale-row cleanup: any other live stored ID at the same path that the
//     current parse no longer emits is added to the exclusion list so the
//     superseded row is deleted.
func (fp *Processor) applyProviderFilePathPolicies(
	ctx context.Context,
	provider parser.Provider,
	agent parser.AgentType,
	filePath string,
	res *Result,
	idPrefix string,
) {
	// Captured identities share paths; the archive policy validates each ID.
	if fp.Writer.ArchiveSessionPolicy != nil {
		return
	}
	if len(res.Results) == 0 {
		return
	}
	if provider.Capabilities().Source.MultiSessionSource == parser.CapabilitySupported {
		if agent == parser.AgentCodebuff {
			fp.applyCodebuffClassificationPolicies(ctx, filePath, res)
			fp.stageProviderStatHash(ctx, agent, filePath, res)
		}
		return
	}

	excluded := make(map[string]struct{}, len(res.ExcludedSessionIDs))
	for _, id := range sessionwrite.ApplyIDPrefixToIDs(idPrefix, res.ExcludedSessionIDs) {
		excluded[id] = struct{}{}
	}
	// Source-missing ownership takes precedence over parser-exclusion cleanup
	// for Cline: a stored session whose member file vanished from a present
	// session directory must be tombstoned by the complete-result ownership
	// arm, never hard-deleted as a stale-row sibling.
	sourceMissing := make(map[string]struct{})
	if agent == parser.AgentCline {
		for _, member := range res.SourceMissingMembers {
			if id := sessionwrite.ApplyIDPrefixToID(idPrefix, member.SessionID); id != "" {
				sourceMissing[id] = struct{}{}
			}
		}
	}
	addExclusion := func(id string) {
		if id == "" {
			return
		}
		if _, ok := excluded[id]; ok {
			return
		}
		if _, ok := sourceMissing[id]; ok {
			return
		}
		excluded[id] = struct{}{}
		res.ExcludedSessionIDs = append(res.ExcludedSessionIDs, id)
	}

	kept := res.Results[:0]
	for _, result := range res.Results {
		path := result.Session.File.Path
		if path == "" {
			kept = append(kept, result)
			continue
		}
		lookupPath := path
		if fp.Writer.PathRewriter != nil {
			lookupPath = fp.Writer.PathRewriter(path)
		}
		originalID := result.Session.ID
		admitted := fp.Writer.CwdFilter.Allows(sourceCwdForFilter(result.Session.Cwd, SourceCwdDecision{
			Resolution: res.SourceCwdResolution,
			StoredCwd:  res.SourceCwdStored,
			StoredOK:   res.SourceCwdStoredOK,
		}))
		currentID, moved, err := fp.sourceCollisionID(ctx, provider, lookupPath, &result.Session, admitted, idPrefix)
		if err != nil {
			// Ownership is unknown, so skip the source this pass and retry it.
			res.Err = err
			res.NoCacheSkip = true
			res.Results = kept[:0]
			return
		}
		res.ForceReplace = res.ForceReplace || moved
		if currentID != originalID && res.RetrySessionIDs[originalID] {
			res.RetrySessionIDs[currentID] = true
		}
		currentPrefixedID := sessionwrite.ApplyIDPrefixToID(idPrefix, currentID)

		agentsToQuery := []string{string(agent)}
		var existingIDs []string
		primaryErr := make(map[string]error, len(agentsToQuery))
		for _, agentStr := range agentsToQuery {
			ids, err := fp.Writer.DB.ListSessionIDsByFilePath(ctx, lookupPath, agentStr)
			if err != nil {
				primaryErr[agentStr] = err
				continue
			}
			existingIDs = append(existingIDs, ids...)
		}
		// One-shot retry: any agent that errored on the first call gets
		// one more chance. Successful retries absorb their IDs into
		// existingIDs and clear the per-agent error so a transient
		// primary-agent failure does not propagate as a full-failure.
		if len(primaryErr) > 0 {
			for agentStr := range primaryErr {
				ids, retryErr := fp.Writer.DB.ListSessionIDsByFilePath(ctx, lookupPath, agentStr)
				if retryErr != nil {
					continue
				}
				existingIDs = append(existingIDs, ids...)
				delete(primaryErr, agentStr)
			}
		}
		// Bail when any agent's identity lookup remains unsuccessful
		// after retry. Continuing with partial lifecycle information
		// can recreate a trashed identity or leave a stale identity
		// active for the same file.
		if len(primaryErr) > 0 {
			var failedAgents []string
			var failedErrs []error
			for _, agentStr := range agentsToQuery {
				if err, ok := primaryErr[agentStr]; ok {
					failedAgents = append(failedAgents, agentStr)
					failedErrs = append(failedErrs, err)
				}
			}
			sort.Strings(failedAgents)
			res.Err = fmt.Errorf(
				"list session IDs by file path %q for agents %v: %w",
				lookupPath, failedAgents, errors.Join(failedErrs...),
			)
			res.NoCacheSkip = true
			kept = kept[:0]
			res.Results = kept
			// Per-event work must drop the digest write too: an error
			// path must not stamp a row that suppresses real drift on the
			// next warm sync.
			return
		}

		// Resurrection guard. The path's identity is removed when a trashed row
		// shares it, or when any alternate identity for the path (the
		// provider's excluded fallback IDs or a stale stored ID) is trashed or
		// permanently excluded. In that case the new row must not be written.
		suppress := false
		for _, agentStr := range agentsToQuery {
			if fp.Writer.DB.HasTrashedSessionByFilePath(ctx, lookupPath, agentStr) {
				suppress = true
				break
			}
		}
		if !suppress {
			for id := range excluded {
				if id == currentID || id == currentPrefixedID {
					continue
				}
				if fp.Writer.DB.IsSessionExcluded(ctx, id) || fp.Writer.DB.IsSessionTrashed(ctx, id) {
					suppress = true
					break
				}
			}
		}
		if !suppress {
			for _, id := range existingIDs {
				if id == currentID || id == currentPrefixedID {
					continue
				}
				if fp.Writer.DB.IsSessionExcluded(ctx, id) || fp.Writer.DB.IsSessionTrashed(ctx, id) {
					suppress = true
					break
				}
			}
		}
		if suppress {
			// Keep a trashed current ID trashed rather than converting it to a
			// parser deletion; the upsert's trash guard already hides it.
			if (currentPrefixedID == "" || !fp.Writer.DB.IsSessionTrashed(ctx, currentPrefixedID)) &&
				!fp.Writer.DB.IsSessionTrashed(ctx, currentID) {
				addExclusion(currentID)
			}
			continue
		}

		// Stale-row cleanup for live siblings the current parse supersedes.
		for _, id := range existingIDs {
			if id == currentID || id == currentPrefixedID {
				continue
			}
			addExclusion(id)
		}
		kept = append(kept, result)
	}
	res.Results = kept
	fp.stageProviderStatHash(ctx, agent, filePath, res)
}

// stageProviderStatHash stages the per-component provider_freshness digest for
// a source whose parse kept at least one result.
func (fp *Processor) stageProviderStatHash(
	ctx context.Context, agent parser.AgentType, filePath string, res *Result,
) {
	if len(res.Results) > 0 && filePath != "" {
		// Per-event work gates the digest stage by what actually got kept
		// (an empty kept must not stamp a row that would suppress real
		// drift on the next warm sync). The digest itself is the pre-parse
		// snapshot ProcessProviderFile captured before fingerprinting or
		// parsing (preParseStatHash), so it cannot describe a file state
		// the parse never read; the fallback below recomputes from the
		// physical on-disk chat path only for paths that bypassed
		// ProcessProviderFile's capture. The cache key uses the
		// PathRewriter's "host:/remote/path" form so remote-synced
		// sources keep hashing a real local file but read back under
		// the canonical logical key.
		//
		// The digest is persisted only after the matching source's
		// sessions-table write commits successfully. The per-row persist
		// gate in flushPending and the single-session writeSessionFull
		// loop is what guarantees provider_freshness only sees digests
		// whose matching session row actually committed; a CWD-filter
		// veto, a failed upsert, or a parser-skipped session all bypass
		// the persist call and keep the side-table clean.
		// Fallback staging for results that bypassed ProcessProviderFile's
		// pre-parse capture (res.ProviderStatHash == nil), applying the
		// same digest-eligibility rule so a path-rewritten import of a
		// content-authority provider never re-stages what the pre-parse
		// site deliberately withheld.
		if res.ProviderStatHash == nil {
			res.ProviderStatHash = fp.capturePendingProviderStatHash(ctx, agent, filePath)
		}
		// Test observability: this counter lets tests distinguish a
		// regression that drops just the staging block from one that
		// drops the entire freshness gate. See StagedProviderStatHashes
		// on Engine and the per-row suppress test in
		// codebuff_integration_test.go.
		if res.ProviderStatHash != nil && res.ProviderStatHash.Digest != 0 {
			fp.StagedProviderStatHashes.Add(1)
		}
	}
}

// skipSuppressesPresenceSweep reports whether a provider skip leaves the
// source's stored sessions unproven rather than absent. An unsupported layout
// or an oversized transcript still holds the sessions the archive kept from
// earlier passes, so neither may let reconciliation or parse-diff treat those
// sessions as gone.
func skipSuppressesPresenceSweep(reason parser.SkipReason) bool {
	return reason == parser.SkipUnsupportedSource || reason == parser.SkipOversized
}

func ProviderOutcomeAllowsCleanSkipCache(outcome parser.ParseOutcome) bool {
	if !outcome.ResultSetComplete {
		return false
	}
	if len(outcome.SourceErrors) > 0 {
		return false
	}
	for _, result := range outcome.Results {
		if result.DataVersion == parser.DataVersionNeedsRetry {
			return false
		}
	}
	return true
}

// stampProviderStatHashForConfirmedSource persists the pre-parse
// per-component stat digest for a source whose current content was just
// verified against an existing current session row: the Claude
// content-verified single-session skip, the hash-validated cache skip,
// the Codex-family DB-fingerprint skip, and providerSourceUnchangedInDB.
// These are the only pre-write moments a digest may safely be written: a
// transient failure between an eager stamp and the fingerprint/parse/write
// that follows would leave a matching digest that permanently suppresses
// every later retry. The digest is the
// pre-parse snapshot captured in ProcessProviderFile, so it describes
// exactly the file state the fingerprint verified, and the DB key uses the
// PathRewriter's logical key, mirroring the write path. Providers without
// a MultiFileStatHasher carry no digest and are skipped here; their
// freshness is owned by the engine's existing stat and skip-cache paths.
func (fp *Processor) stampProviderStatHashForConfirmedSource(
	ctx context.Context,
	statHash *sessionwrite.PendingProviderStatHash,
) {
	if statHash == nil || (statHash.Digest == 0 && statHash.MetaDigest == 0) {
		return
	}
	if !fp.Writer.ProviderStatHashMetadataVerified(*statHash) {
		return
	}
	fp.Writer.UpsertProviderStatHashPair(ctx, *statHash)
}

// stampProviderFileIdentity fills a missing source inode/device on parsed
// results for an incremental-append provider. A provider may have captured an
// authoritative identity from the same descriptor it parsed, so a later path
// stat must not overwrite that snapshot after an atomic replacement. The
// legacy Claude process arm relies on this fallback because Claude does not
// supply descriptor identity itself. Providers whose source is not a single
// physical file, or that do not support incremental append, are left untouched.
func (fp *Processor) stampProviderFileIdentity(
	provider parser.Provider,
	source parser.SourceRef,
	results []parser.ParseResult,
) {
	if provider.Capabilities().Source.IncrementalAppend !=
		parser.CapabilitySupported {
		return
	}
	path := ProviderDiscoveredPath(source)
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	inode, device := filestat.Identity(path, info)
	for i := range results {
		if results[i].Session.File.Inode != 0 ||
			results[i].Session.File.Device != 0 {
			continue
		}
		results[i].Session.File.Inode = inode
		results[i].Session.File.Device = device
	}
}

func applyProviderFingerprintFileInfo(
	agent parser.AgentType,
	fingerprint parser.SourceFingerprint,
	results []parser.ParseResultOutcome,
) {
	if agent != parser.AgentDevin && agent != parser.AgentHermes &&
		agent != parser.AgentAugureDesktop && agent != parser.AgentFx {
		return
	}
	for i := range results {
		if fingerprint.Size != 0 {
			results[i].Result.Session.File.Size = fingerprint.Size
		}
		if fingerprint.MTimeNS != 0 {
			results[i].Result.Session.File.Mtime = fingerprint.MTimeNS
		}
		if fingerprint.Hash != "" {
			results[i].Result.Session.File.Hash = fingerprint.Hash
		}
	}
}
