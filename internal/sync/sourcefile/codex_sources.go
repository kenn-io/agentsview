package sourcefile

import (
	"context"
	"log"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// shouldSkipCodexFingerprint reports whether a Codex-format source can be
// skipped given its provider SourceFingerprint. A stored size or hash mismatch,
// a project needing reparse, or a stale data version forces a reparse.
// Modified times are not compared, but a zero stored one forces a reparse:
// ResetAllMtimes writes it. A Codex session is also reparsed when its stored
// title differs from the current session_index.jsonl title.
func (fp *Processor) shouldSkipCodexFingerprint(ctx context.Context,
	agent parser.AgentType,
	path string,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
) bool {
	fresh, _ := fp.codexFingerprintFreshness(ctx,
		agent, path, fingerprint, semantics,
	)
	return fresh
}

func (fp *Processor) codexFingerprintFreshness(ctx context.Context,
	agent parser.AgentType,
	path string,
	fingerprint parser.SourceFingerprint,
	semantics parser.ProviderSyncSemantics,
) (fresh, metadataVerified bool) {
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	storedSize, storedMtime, ok := fp.Writer.DB.GetFileInfoByAgentPath(ctx,
		lookupPath, string(agent),
	)
	if !ok || storedMtime == 0 || storedSize != fingerprint.Size {
		return false, false
	}
	if !fp.providerFingerprintHashMatchesDB(ctx,
		agent, lookupPath,
		fingerprint,
		semantics.FingerprintHashRequiredForFreshness,
	) {
		return false, false
	}
	if project, ok := fp.Writer.DB.GetProjectByAgentPath(ctx,
		lookupPath, string(agent),
	); ok &&
		fp.projectNeedsRepair(ctx, agent, lookupPath, project) {
		return false, false
	}
	if fp.Writer.DB.GetDataVersionByAgentPath(ctx, lookupPath, string(agent)) <
		db.CurrentDataVersion() {
		return false, false
	}
	if agent != parser.AgentCodex {
		return true, true
	}
	changed, verified := fp.CodexIndexSessionNameState(ctx, path)
	if !verified {
		return true, false
	}
	return !changed, true
}

// CodexIndexNeedsRefreshSince reports whether a Codex session whose transcript
// predates the cutoff still needs a refresh because its session_index.jsonl
// title changed at or after the cutoff. It compares the index title to the
// stored session_name directly rather than gating on indexMtime > storedMtime:
// the incremental write folds the index mtime into the stored file_mtime, so a
// title-only rename whose index mtime is <= that stored value would otherwise
// be filtered out and the stale title would never resolve.
func (fp *Processor) CodexIndexNeedsRefreshSince(ctx context.Context,
	path string, cutoffNs int64,
) bool {
	indexMtime := fp.Writer.CodexMetadata().EffectiveMtime(path, 0)
	if indexMtime == 0 || indexMtime < cutoffNs {
		return false
	}
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	if _, _, ok := fp.Writer.DB.GetFileInfoByPath(ctx, lookupPath); !ok {
		return false
	}
	return fp.codexIndexSessionNameChanged(ctx, path)
}

func (fp *Processor) codexIndexSessionNameChanged(
	ctx context.Context, path string,
) bool {
	changed, _ := fp.CodexIndexSessionNameState(ctx, path)
	return changed
}

// CodexIndexSessionNameState reports whether the effective title differs
// from the archived title and whether that comparison was conclusive.
func (fp *Processor) CodexIndexSessionNameState(
	ctx context.Context, path string,
) (changed, verified bool) {
	uuid := parser.CodexSessionUUIDFromFilename(filepath.Base(path))
	if uuid == "" {
		return false, false
	}
	currentName, ok, err := fp.Writer.CodexMetadata().ReadThreadName(path, uuid)
	if err != nil {
		return false, false
	}
	if !ok {
		// No index entry means no rename signal, not a rename to empty.
		// Modern Codex releases stopped writing session_index.jsonl; a
		// stored title compared against the absent index would force a
		// full re-parse of every titled session on every sync, and the
		// rewrite preserves the title, so the loop could never converge.
		return false, true
	}
	if fp.Writer.DB.ArchiveContent().UsageOnly() {
		// Usage-only archives store no titles, so a rename has nothing to
		// refresh and the empty stored title must not read as stale.
		return false, true
	}
	storedName, found, err := fp.Writer.DB.GetSessionName(
		ctx, fp.Writer.IDPrefix+"codex:"+uuid,
	)
	if err != nil || !found {
		return true, true
	}
	return codexSessionNameDiffers(storedName, currentName), true
}

// codexCachedIndexSessionNameState limits title-based cache invalidation to
// sources that already have stored session state. A cached parse failure has
// no title to refresh and its missing row counts as verified for cache-only
// retry suppression; no digest can be stamped without a stored row hash.
func (fp *Processor) codexCachedIndexSessionNameState(ctx context.Context,
	path string,
) (changed, verified bool) {
	lookupPath := path
	if fp.Writer.PathRewriter != nil {
		lookupPath = fp.Writer.PathRewriter(path)
	}
	if _, _, ok := fp.Writer.DB.GetFileInfoByPath(ctx, lookupPath); !ok {
		return false, true
	}
	return fp.CodexIndexSessionNameState(ctx, path)
}

// CodexIndexRenamedRawIDs lists the raw session ids of one index entry whose
// stored title differs from it: the thread itself and each stored revert page
// of the thread (codex:<thread>_<rollout>), which carry the thread's title.
func (fp *Processor) CodexIndexRenamedRawIDs(ctx context.Context,
	uuid, title string,
) []string {
	var rawIDs []string
	if fp.codexStoredNameDiffers(ctx, uuid, title) {
		rawIDs = append(rawIDs, uuid)
	}
	threadSessionID := fp.Writer.IDPrefix + "codex:" + uuid
	pageIDs, err := fp.Writer.DB.CodexRevertPageSessionIDs(ctx, threadSessionID)
	if err != nil {
		log.Printf("codex index rename: listing revert pages of %s: %v", threadSessionID, err)
		return rawIDs
	}
	for _, id := range pageIDs {
		raw := strings.TrimPrefix(id, fp.Writer.IDPrefix+"codex:")
		if parser.CodexThreadIDFromSessionKey(raw) != uuid {
			continue
		}
		if fp.codexStoredNameDiffersBySessionID(ctx, id, title, false) {
			rawIDs = append(rawIDs, raw)
		}
	}
	return rawIDs
}

// CodexSourceFileForUUID resolves a Codex session UUID to its on-disk
// transcript path under a single sessions root, preferring the live dated
// layout over a flat archived entry. It scopes a Codex provider to that one
// root so the provider's cross-root live-over-archived canonicalization does
// not collapse a per-root duplicate; classifyCodexIndexPath then applies its
// own DB-aware preference across the per-root candidates. Returns "" when the
// provider, source lookup, or path resolution fails.
func (fp *Processor) CodexSourceFileForUUID(
	ctx context.Context, root, uuid string,
) string {
	factory, ok := fp.Writer.Sources().ProviderFactories[parser.AgentCodex]
	if !ok || factory == nil {
		return ""
	}
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots:   []string{root},
		Machine: fp.Writer.Machine,
	})
	source, found, err := provider.FindSource(
		ctx,
		parser.FindSourceRequest{RawSessionID: uuid},
	)
	if err != nil || !found {
		return ""
	}
	return ProviderDiscoveredPath(source)
}

// CodexPinnedProviderSource builds a Codex-format provider SourceRef pinned to
// the exact path, bypassing the provider's live-over-archived canonicalization.
// It is used when the engine's DB-aware or mtime-aware logic has already chosen
// which on-disk copy of a duplicated UUID to parse, so ProcessProviderFile
// parses that copy instead of the provider's preferred dated layout. The agent
// selects the provider so a fork's path is pinned under the fork's own roots.
// Returns nil when that provider or the path's source shape is unavailable.
func (fp *Processor) CodexPinnedProviderSource(
	agent parser.AgentType, path string,
) *parser.SourceRef {
	factory, ok := fp.Writer.Sources().ProviderFactories[agent]
	if !ok || factory == nil {
		return nil
	}
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots:   fp.Writer.Sources().AgentDirs[agent],
		Machine: fp.Writer.Machine,
	})
	pinner, ok := provider.(interface {
		SourceRefForPath(string) (parser.SourceRef, bool)
	})
	if !ok {
		return nil
	}
	source, ok := pinner.SourceRefForPath(path)
	if !ok {
		return nil
	}
	return &source
}

// codexStoredNameDiffers reports whether the stored session_name for a Codex
// session differs from the given index title. Unknown sessions return false:
// a brand-new session is synced through its own transcript event, not the
// index, so the index path only refreshes renames of already-synced sessions.
func (fp *Processor) codexStoredNameDiffers(
	ctx context.Context, uuid, indexTitle string,
) bool {
	return fp.codexStoredNameDiffersBySessionID(
		ctx, fp.Writer.IDPrefix+"codex:"+uuid, indexTitle, false,
	)
}

func (fp *Processor) codexStoredNameDiffersBySessionID(
	ctx context.Context,
	sessionID, indexTitle string,
	missingDiffers bool,
) bool {
	if fp.Writer.DB.ArchiveContent().UsageOnly() {
		return false
	}
	storedName, found, err := fp.Writer.DB.GetSessionName(ctx, sessionID)
	if err != nil || !found {
		return missingDiffers
	}
	return codexSessionNameDiffers(storedName, indexTitle)
}

func codexSessionNameDiffers(storedName, indexTitle string) bool {
	return strings.TrimSpace(indexTitle) != strings.TrimSpace(storedName)
}
