package sourcefile

import (
	"context"
	"os"

	"go.kenn.io/agentsview/internal/db/sourcedb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// sourceCollisionID returns the raw session id to store s under. A stored
// session keeps its id unless its file is gone and an unclaimed replacement
// has at least as many messages. Other files with the same id are stored under
// parser.AltSessionID as continuations, unless the provider recognizes a move.
// A session the write step will filter out (admitted false) keeps any id its
// file already holds but never claims or mints one.
// The second result requests message replacement when an existing id moves
// to another path; an append would keep stale messages at existing ordinals.
func (fp *Processor) sourceCollisionID(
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
	fullID := sessionwrite.ApplyIDPrefixToID(idPrefix, s.ID)
	records, err := fp.sessionPathRecords(ctx, fullID)
	if err != nil {
		return "", false, err
	}
	var stored, deleted string
	var hasStored, deletedAnyFile bool
	var owner sourcedb.SessionPathRecord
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
	if deletedAnyFile || fp.storedSourceLivesAt(ctx, provider, deleted, lookupPath) {
		return s.ID, false, nil
	}
	if fp.storedSourceLivesAt(ctx, provider, stored, lookupPath) {
		return s.ID, stored != lookupPath, nil
	}
	altID, moved := fp.existingAltID(ctx, provider, records, fullID, s.ID, lookupPath, idPrefix)
	if altID == "" && !admitted {
		return s.ID, false, nil
	}
	if altID == "" {
		available := !hasStored
		if hasStored && !owner.Trashed && stored != "" &&
			s.MessageCount >= owner.MessageCount {
			available = fp.storedSourceGone(ctx, provider, stored)
		}
		if available && deleted == "" && fp.claimSessionID(ctx, provider, fullID, lookupPath) {
			return s.ID, hasStored, nil
		}
		altID = parser.AltSessionID(s.ID, lookupPath)
	}
	s.ParentSessionID = s.ID
	s.RelationshipType = parser.RelContinuation
	s.ID = altID
	return altID, moved, nil
}

// storedSourceGone requires absence on disk and at the provider. Remote paths
// must resolve inside a complete mirror; absence from a partial import is not
// evidence that the remote file is gone.
func (fp *Processor) storedSourceGone(ctx context.Context, provider parser.Provider, stored string) bool {
	if sessionwrite.IsS3SourcePath(stored) {
		return false
	}
	if fp.Writer.PathRewriter != nil {
		if !fp.CompleteSourceMirror || fp.StoredPathResolver == nil {
			return false
		}
		resolved, ok := fp.StoredPathResolver(stored)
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
	_, live := fp.providerSourcePath(ctx, provider, stored)
	return !live
}

// collisionPolicyApplies reports whether the provider declares that two of
// its files can carry the same session id. Every other provider keeps its own
// rules, including planned moves between its files.
func collisionPolicyApplies(provider parser.Provider) bool {
	return provider.Capabilities().Source.SharedSessionIDs == parser.CapabilitySupported
}

// sessionPathRecords returns the stored and deleted records for fullID and
// its derived ids. During a rebuild it adds the original archive's records
// for ids the new archive has not written yet.
func (fp *Processor) sessionPathRecords(ctx context.Context, fullID string) ([]sourcedb.SessionPathRecord, error) {
	records, err := fp.Writer.DB.ListSessionPathRecords(ctx, fullID)
	if err != nil {
		return nil, err
	}
	if index := fp.Writer.ArchiveRebuildIndex; index != nil {
		seen := make(map[string]bool, len(records))
		for _, r := range records {
			seen[r.ID] = true
		}
		for _, r := range index.PathRecords[fullID] {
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
func (fp *Processor) existingAltID(
	ctx context.Context, provider parser.Provider, records []sourcedb.SessionPathRecord,
	fullID, rawID, lookupPath, idPrefix string,
) (string, bool) {
	minted := sessionwrite.ApplyIDPrefixToID(idPrefix, parser.AltSessionID(rawID, lookupPath))
	for _, r := range records {
		if r.ID != fullID && (r.ID == minted || fp.storedSourceLivesAt(ctx, provider, r.FilePath, lookupPath)) {
			return rawID + r.ID[len(fullID):], r.FilePath != "" && r.FilePath != lookupPath
		}
	}
	return "", false
}

// claimSessionID records path as the owner of an id no stored session holds,
// for this pass. It fails when another file claimed the id earlier in the pass.
func (fp *Processor) claimSessionID(
	ctx context.Context, provider parser.Provider, fullID, path string,
) bool {
	fp.SourceClaimsMu.Lock()
	defer fp.SourceClaimsMu.Unlock()
	if claimed := fp.SourceClaims[fullID]; claimed != "" &&
		!fp.storedSourceLivesAt(ctx, provider, claimed, path) {
		return false
	}
	if fp.SourceClaims == nil {
		fp.SourceClaims = make(map[string]string)
	}
	fp.SourceClaims[fullID] = path
	return true
}

// ResetSourceClaims forgets the previous pass's claims; their rows are written.
func (fp *Processor) ResetSourceClaims() {
	fp.SourceClaimsMu.Lock()
	fp.SourceClaims = nil
	fp.SourceClaimsMu.Unlock()
}

// storedSourceLivesAt reports whether a stored source path is the file at
// path, or the provider has moved that source there.
func (fp *Processor) storedSourceLivesAt(
	ctx context.Context, provider parser.Provider, stored, path string,
) bool {
	if stored == "" || stored == path {
		return stored != "" && stored == path
	}
	if sessionwrite.IsS3SourcePath(stored) || sessionwrite.IsS3SourcePath(path) {
		if provider.Definition().Type == parser.AgentCursor {
			roots := cursor.CursorS3SourceRoots(fp.Writer.Sources().AgentDirs[parser.AgentCursor])
			for _, root := range roots {
				key := cursor.CursorS3SourceKey([]string{root}, stored)
				incomingKey := cursor.CursorS3SourceKey([]string{root}, path)
				if key != "" || incomingKey != "" {
					return key != "" && key == incomingKey
				}
			}
		}
		return false
	}
	if fp.Writer.PathRewriter != nil {
		if !fp.CompleteSourceMirror || fp.StoredPathResolver == nil {
			return false
		}
		resolved, ok := fp.StoredPathResolver(stored)
		if !ok {
			return false
		}
		stored = resolved
	}
	at, live := fp.providerSourcePath(ctx, provider, stored)
	if live && fp.Writer.PathRewriter != nil {
		at = fp.Writer.PathRewriter(at)
	}
	return live && at == path
}

// providerSourcePath asks the provider where it serves a stored source path
// now. live is false only when the provider proves the source gone. The
// session id is left out on purpose: a lookup by id can find another file
// with the same id and report a move that did not happen.
func (fp *Processor) providerSourcePath(
	ctx context.Context, provider parser.Provider, stored string,
) (path string, live bool) {
	source, found, err := provider.FindSource(ctx, parser.FindSourceRequest{
		StoredFilePath: stored, RequireFreshSource: true,
	})
	if err != nil {
		return stored, true
	}
	return ProviderDiscoveredPath(source), found
}
