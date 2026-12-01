package sync

import (
	"context"
	"os"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// sourceCollisionID returns the raw session id to store s under. A stored
// session keeps its id unless its file is gone and an unclaimed replacement
// has at least as many messages. Other files with the same id are stored under
// parser.AltSessionID unless the provider recognizes a move. File-based
// providers mark alternate IDs as continuations. A provider whose ids the app
// assigns rather than derives from a path (Freebuff Desktop) never reuses an
// id once its stored source is gone, because the newcomer may be unrelated.
// A session the write step will filter out (admitted false) keeps any id its
// file already holds but never claims or mints one.
// The second result requests message replacement when an existing id moves
// to another path; an append would keep stale messages at existing ordinals.
func (e *Engine) sourceCollisionID(
	ctx context.Context,
	provider parser.Provider,
	lookupPath string,
	s *parser.ParsedSession,
	admitted bool,
	idPrefix string,
) (string, bool, error) {
	if !collisionPolicyApplies(provider) {
		return s.ID, false, nil
	}
	fullID := applyIDPrefixToID(idPrefix, s.ID)
	records, err := e.sessionPathRecords(ctx, fullID)
	if err != nil {
		return "", false, err
	}
	var stored, deleted string
	var hasStored, deletedAnyFile bool
	var owner db.SessionPathRecord
	for _, r := range records {
		switch {
		case r.ID != fullID:
		case r.Excluded:
			deleted, deletedAnyFile = r.FilePath, r.FilePath == ""
		default:
			stored, hasStored = r.FilePath, true
			owner = r
		}
	}
	// A permanently deleted id stays with the file it was deleted for; a
	// deletion recorded without its file covers every file with the id.
	if deletedAnyFile || e.storedSourceLivesAt(ctx, provider, deleted, lookupPath) {
		return s.ID, false, nil
	}
	if e.storedSourceLivesAt(ctx, provider, stored, lookupPath) {
		return s.ID, stored != lookupPath, nil
	}
	altID, moved := e.existingAltID(ctx, provider, records, fullID, s.ID, lookupPath, idPrefix)
	if altID == "" && !admitted {
		return s.ID, false, nil
	}
	if altID == "" {
		available := !hasStored
		if hasStored && !owner.Trashed && stored != "" &&
			s.MessageCount >= owner.MessageCount {
			available = e.storedSourceGone(ctx, provider, stored)
			// This provider's ids are assigned by the app, not derived from
			// a path, so another store may hold an unrelated thread with
			// the same id. A vanished owner is not evidence that the
			// newcomer continues it; keep the archived identity and give
			// the newcomer its own.
			if available && s.Agent == parser.AgentFreebuffDesktop {
				available = false
			}
		}
		if available && deleted == "" && e.claimSessionID(ctx, provider, fullID, lookupPath) {
			return s.ID, hasStored, nil
		}
		altID = parser.AltSessionID(s.ID, lookupPath)
	}
	// Freebuff stores can contain independent threads with the same id.
	if s.Agent != parser.AgentFreebuffDesktop {
		s.ParentSessionID = s.ID
		s.RelationshipType = parser.RelContinuation
	}
	s.ID = altID
	return altID, moved, nil
}

// storedSourceGone requires absence on disk and at the provider. Remote paths
// must resolve inside a complete mirror; absence from a partial import is not
// evidence that the remote file is gone.
func (e *Engine) storedSourceGone(ctx context.Context, provider parser.Provider, stored string) bool {
	if isS3SourcePath(stored) {
		return false
	}
	if e.pathRewriter != nil {
		if !e.completeSourceMirror || e.storedPathResolver == nil {
			return false
		}
		resolved, ok := e.storedPathResolver(stored)
		if !ok {
			return false
		}
		stored = resolved
	}
	// FindSource may decline a path outside the configured roots. Check the
	// file itself so an unscanned or unreadable source keeps its identity.
	if _, err := os.Stat(stored); !os.IsNotExist(err) {
		return false
	}
	_, live := e.providerSourcePath(ctx, provider, stored)
	return !live
}

// collisionPolicyApplies reports whether the provider declares that two of
// its files can carry the same session id. Every other provider keeps its own
// rules, including planned moves between its files.
func collisionPolicyApplies(provider parser.Provider) bool {
	return provider.Capabilities().Source.SharedSessionIDs == parser.CapabilitySupported
}

// collisionPolicyAgents lists shared-id providers with roots participating in
// this rebuild, including contributors whose roots are absent locally.
func (e *Engine) collisionPolicyAgents(contributors []RebuildContributor) []string {
	var agents []string
	add := func(agent parser.AgentType, factory parser.ProviderFactory) {
		if factory != nil && factory.Capabilities().Source.SharedSessionIDs == parser.CapabilitySupported &&
			!slices.Contains(agents, string(agent)) {
			agents = append(agents, string(agent))
		}
	}
	sources := e.sources()
	for agent, roots := range sources.agentDirs {
		if len(roots) > 0 {
			add(agent, sources.providerFactories[agent])
		}
	}
	for _, contributor := range contributors {
		cfg := contributor.Config
		factories := cfg.ProviderFactories
		if factories == nil {
			factories = parser.ProviderFactories()
		}
		for _, factory := range factories {
			agent := factory.Definition().Type
			if len(cfg.AgentDirs[agent]) > 0 && !slices.Contains(cfg.DisabledAgents, agent) {
				add(agent, factory)
			}
		}
	}
	return agents
}

// sessionPathRecords returns the stored and deleted records for fullID and
// its derived ids. During a rebuild it adds the original archive's records
// for ids the new archive has not written yet.
func (e *Engine) sessionPathRecords(ctx context.Context, fullID string) ([]db.SessionPathRecord, error) {
	records, err := e.db.ListSessionPathRecords(ctx, fullID)
	if err != nil {
		return nil, err
	}
	if index := e.archiveRebuildIndex; index != nil {
		seen := make(map[string]bool, len(records))
		for _, r := range records {
			seen[r.ID] = true
		}
		for _, r := range index.pathRecords[fullID] {
			if !seen[r.ID] {
				records = append(records, r)
			}
		}
	}
	return records, nil
}

// existingAltID returns the derived id already held by this file, stored or
// deleted, including one the provider has since moved to lookupPath, so its
// curation and any deletion carry over. The second result reports a changed
// source path. It returns "" when no derived id belongs to this file.
func (e *Engine) existingAltID(
	ctx context.Context, provider parser.Provider, records []db.SessionPathRecord,
	fullID, rawID, lookupPath, idPrefix string,
) (string, bool) {
	minted := applyIDPrefixToID(idPrefix, parser.AltSessionID(rawID, lookupPath))
	for _, r := range records {
		if r.ID != fullID && (r.ID == minted || e.storedSourceLivesAt(ctx, provider, r.FilePath, lookupPath)) {
			return rawID + r.ID[len(fullID):], r.FilePath != "" && r.FilePath != lookupPath
		}
	}
	return "", false
}

// claimSessionID records path as the owner of an id no stored session holds,
// for this pass. It fails when another file claimed the id earlier in the pass.
func (e *Engine) claimSessionID(
	ctx context.Context, provider parser.Provider, fullID, path string,
) bool {
	e.sourceClaimsMu.Lock()
	defer e.sourceClaimsMu.Unlock()
	if claimed := e.sourceClaims[fullID]; claimed != "" &&
		!e.storedSourceLivesAt(ctx, provider, claimed, path) {
		return false
	}
	if e.sourceClaims == nil {
		e.sourceClaims = make(map[string]string)
	}
	e.sourceClaims[fullID] = path
	return true
}

// resetSourceClaims forgets the previous pass's claims; their rows are written.
func (e *Engine) resetSourceClaims() {
	e.sourceClaimsMu.Lock()
	e.sourceClaims = nil
	e.sourceClaimsMu.Unlock()
}

// storedSourceLivesAt reports whether a stored source path is the file at
// path, or the provider has moved that source there.
func (e *Engine) storedSourceLivesAt(
	ctx context.Context, provider parser.Provider, stored, path string,
) bool {
	if stored == "" || stored == path {
		return stored != "" && stored == path
	}
	if isS3SourcePath(stored) || isS3SourcePath(path) {
		if provider.Definition().Type == parser.AgentCursor {
			roots := parser.CursorS3SourceRoots(e.sources().agentDirs[parser.AgentCursor])
			for _, root := range roots {
				key := parser.CursorS3SourceKey([]string{root}, stored)
				incomingKey := parser.CursorS3SourceKey([]string{root}, path)
				if key != "" || incomingKey != "" {
					return key != "" && key == incomingKey
				}
			}
		}
		return false
	}
	if e.pathRewriter != nil {
		if !e.completeSourceMirror || e.storedPathResolver == nil {
			return false
		}
		resolved, ok := e.storedPathResolver(stored)
		if !ok {
			return false
		}
		stored = resolved
	}
	at, live := e.providerSourcePath(ctx, provider, stored)
	if live && e.pathRewriter != nil {
		at = e.pathRewriter(at)
	}
	return live && at == path
}

// providerSourcePath asks the provider where it serves a stored source path
// now. live is false only when the provider proves the source gone. The
// session id is left out on purpose: a lookup by id can find another file
// with the same id and report a move that did not happen.
func (e *Engine) providerSourcePath(
	ctx context.Context, provider parser.Provider, stored string,
) (path string, live bool) {
	source, found, err := provider.FindSource(ctx, parser.FindSourceRequest{
		StoredFilePath: stored, RequireFreshSource: true,
	})
	if err != nil {
		return stored, true
	}
	return providerDiscoveredPath(source), found
}
