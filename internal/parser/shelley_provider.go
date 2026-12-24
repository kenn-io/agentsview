package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Shelley stores every conversation in one shared SQLite database
// (shelley.db). It is a multi-session container provider: discovery surfaces
// the database as a single source and Parse fans it out into one session per
// conversation, addressed by "<db>::<conversationID>" virtual paths. All
// behavior is wired into the shared multi-session-container base via options.
func newShelleyProviderFactory(def AgentDef) ProviderFactory {
	return NewMultiSessionProviderFactory(
		def,
		shelleyProviderCapabilities(),
		func(cfg ProviderConfig) multiSessionContainerSourceSet {
			return NewMultiSessionContainerSourceSet(
				AgentShelley,
				cfg.Roots,
				WithContainerDiscovery(shelleyDiscoverContainers),
				WithStreamingSourceDiscovery(shelleyDiscoverEach),
				WithWatchRoots(shelleyWatchRoots),
				WithChangedPathClassifier(shelleyClassifyPath),
				WithMemberLookup(shelleyFindMember),
				WithContextFingerprint(shelleyFingerprintSource),
				WithContainerParseOutcome(shelleyParseContainer),
				WithContextMemberParse(shelleyParseMember),
				// Special case: confirm a stored conversation still exists for
				// RequireFreshSource lookups.
				WithMemberPresence(shelleyMemberPresent),
			)
		},
	)
}

func shelleyDiscoverEach(
	ctx context.Context, root string, yield func(multiSessionMatch) error,
) error {
	dbPath := shelleyDBPath(root)
	if dbPath == "" {
		return nil
	}
	conn, err := OpenShelleyDB(dbPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	return ForEachShelleyConversationMeta(ctx, conn, dbPath, func(meta ShelleyConversationMeta) error {
		return yield(multiSessionMatch{
			Path: meta.VirtualPath, Container: dbPath, MemberID: meta.RawID,
		})
	})
}

func shelleyDiscoverContainers(root string) []string {
	if dbPath := shelleyDBPath(root); dbPath != "" {
		return []string{dbPath}
	}
	return nil
}

func shelleyWatchRoots(roots []string) []WatchRoot {
	out := make([]WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{shelleyDBName, shelleyDBName + "-*"},
			DebounceKey:  string(AgentShelley) + ":db:" + root,
		})
	}
	return out
}

// shelleyClassifyPath maps a stored or changed path to its database container
// and conversation. allowMissing relaxes the regular-file requirement so a
// database delete (or its WAL sibling) still classifies for changed-path
// tombstones, reproducing the legacy strict sourceRef / lenient
// sourceRefForChangedPath split. A bare "-shm" sibling event is rejected: the
// provider's own read connections rewrite that file, so honoring it would make
// every scan schedule the next.
func shelleyClassifyPath(
	root, path string, allowMissing bool,
) (multiSessionMatch, bool) {
	return classifySQLiteContainerPath(
		root, path, shelleyDBName, allowMissing, true, parseShelleyVirtualPath,
	)
}

// shelleyFindMember resolves a raw conversation ID to its virtual source path
// inside the shared database. The ID is validated only to reject path-like
// input; all conversations live in one DB.
func shelleyFindMember(ctx context.Context, root, rawID string) (multiSessionMatch, bool) {
	if root == "" || !IsValidSessionID(rawID) {
		return multiSessionMatch{}, false
	}
	dbPath := shelleyDBPath(root)
	if dbPath == "" || !ShelleyConversationExists(ctx, dbPath, rawID) {
		return multiSessionMatch{}, false
	}
	return multiSessionMatch{
		Path:      ShelleyVirtualPath(dbPath, rawID),
		Container: dbPath,
		MemberID:  rawID,
	}, true
}

func shelleyFingerprintSource(ctx context.Context, src multiSessionSource) (SourceFingerprint, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{}, nil
		}
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	fingerprint := SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}
	if src.MemberID == "" {
		if compositeMtime, err := sqliteDBCompositeMtime(
			src.Container, sqliteDBJournalSuffixes,
		); err == nil {
			fingerprint.MTimeNS = compositeMtime
		}
		fingerprint.Hash, err = hashJSONLSourceFileContext(ctx, src.Container)
		if err != nil {
			return SourceFingerprint{}, err
		}
		return fingerprint, nil
	}

	conn, err := OpenShelleyDB(src.Container)
	if err != nil {
		return SourceFingerprint{}, err
	}
	defer conn.Close()
	meta, found, err := ShelleyConversationMetaByID(
		ctx, conn, src.Container, src.MemberID,
	)
	if err != nil {
		return SourceFingerprint{}, err
	}
	if found {
		fingerprint.MTimeNS = meta.FileMtime
		fingerprint.Hash = meta.Fingerprint
		return fingerprint, nil
	}
	// The conversation row is gone but the database file is still present.
	// Return a keyed-empty fingerprint without error (matching the db-backed
	// and Kiro tombstone behavior) so the engine proceeds to Parse rather than
	// aborting on the fingerprint. Parse then force-replaces the deleted
	// conversation out of the archive; erroring here would strand the stale
	// session because the engine fingerprints before parsing.
	return SourceFingerprint{}, nil
}

func shelleyMemberPresent(ctx context.Context, src multiSessionSource) bool {
	if src.MemberID == "" {
		return IsRegularFile(src.Container)
	}
	return ShelleyConversationExists(ctx, src.Container, src.MemberID)
}

func shelleyParseMember(ctx context.Context,
	src multiSessionSource, req ParseRequest,
) (*ParseResult, error) {
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	if !IsValidSessionID(src.MemberID) {
		return nil, fmt.Errorf("invalid Shelley session ID: %s", src.MemberID)
	}
	conn, err := OpenShelleyDB(src.Container)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return parseShelleyConversationFromDB(ctx,
		conn, src.Container, src.MemberID, req.Machine, dbInfo,
	)
}

func shelleyParseContainer(ctx context.Context,
	src multiSessionSource, req ParseRequest,
) (ParseOutcome, error) {
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return ParseOutcome{ResultSetComplete: true, SkipReason: SkipNoSession}, nil
		}
		return ParseOutcome{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := OpenShelleyDB(src.Container)
	if err != nil {
		return ParseOutcome{}, err
	}
	defer conn.Close()
	// Discovery joins messages for fingerprints, omitting conversations
	// with no messages. Reconcile against the conversation rows themselves.
	rows, err := conn.QueryContext(ctx, "SELECT conversation_id FROM conversations ORDER BY conversation_id")
	if err != nil {
		return ParseOutcome{}, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return ParseOutcome{}, err
		}
		if IsValidSessionID(id) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return ParseOutcome{}, err
	}
	outcome := ParseOutcome{ResultSetComplete: true, ForceReplace: true}
	for _, id := range ids {
		result, err := parseShelleyConversationFromDB(ctx, conn, src.Container, id, req.Machine, dbInfo)
		if err != nil {
			return ParseOutcome{}, err
		}
		if result == nil {
			outcome.PreservedSessionIDs = append(outcome.PreservedSessionIDs, shelleyIDPrefix+id)
			continue
		}
		outcome.Results = append(outcome.Results, ParseResultOutcome{Result: *result, DataVersion: DataVersionCurrent})
	}
	if len(outcome.Results) == 0 {
		outcome.SkipReason = SkipNoSession
	}
	return outcome, nil
}

// shelleyDBPath resolves the shared shelley.db under root, returning "" when
// the root holds no Shelley database.
func shelleyDBPath(root string) string {
	if root == "" {
		return ""
	}
	path := filepath.Join(root, shelleyDBName)
	if !IsRegularFile(path) {
		return ""
	}
	return path
}

// parseShelleyVirtualPath splits a Shelley virtual source path into its
// physical shelley.db path and raw conversation ID. The container basename
// must be shelley.db and the conversation ID must be non-empty.
func parseShelleyVirtualPath(path string) (string, string, bool) {
	return ParseVirtualSourcePathForBase(path, shelleyDBName)
}

func shelleyProviderCapabilities() Capabilities {
	source := multiSessionContainerSourceCapabilities(
		CapabilitySupported,
		CapabilitySupported,
	)
	source.PersistentArchive = CapabilitySupported
	return Capabilities{
		Source: source,
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Relationships:        CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			Model:                CapabilitySupported,
		},
		Sync: ProviderSyncSemantics{
			UnchangedResults: UnchangedResultMTimeAndHash,
		},
	}
}
