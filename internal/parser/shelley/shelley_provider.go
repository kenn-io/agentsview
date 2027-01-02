package shelley

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Shelley stores every conversation in one shared SQLite database
// (shelley.db). It is a multi-session container provider: discovery surfaces
// the database as a single source and Parse fans it out into one session per
// conversation, addressed by "<db>::<conversationID>" virtual paths. All
// behavior is wired into the shared multi-session-container base via options.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewMultiSessionProviderFactory(
		def,
		shelleyProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.MultiSessionContainerSourceSet {
			return sourceset.NewMultiSessionContainerSourceSet(
				parser.AgentShelley,
				cfg.Roots,
				sourceset.WithContainerDiscovery(shelleyDiscoverContainers),
				sourceset.WithStreamingSourceDiscovery(shelleyDiscoverEach),
				sourceset.WithWatchRoots(shelleyWatchRoots),
				sourceset.WithChangedPathClassifier(shelleyClassifyPath),
				sourceset.WithMemberLookup(shelleyFindMember),
				sourceset.WithContextFingerprint(shelleyFingerprintSource),
				sourceset.WithContextContainerParseEachOutcome(shelleyParseContainerEach),
				sourceset.WithContextMemberParse(shelleyParseMember),
				// Special case: confirm a stored conversation still exists for
				// RequireFreshSource lookups.
				sourceset.WithMemberPresence(shelleyMemberPresent),
			)
		},
	)
}

func shelleyDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.MultiSessionMatch) error,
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
		return yield(sourceset.MultiSessionMatch{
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

func shelleyWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{shelleyDBName, shelleyDBName + "-*"},
			DebounceKey:  string(parser.AgentShelley) + ":db:" + root,
		})
	}
	return out
}

// shelleyClassifyPath maps a stored or changed path to its database container
// and conversation. allowMissing relaxes the regular-file requirement so a
// database delete (or its WAL sibling) still classifies for changed-path
// tombstones, reproducing the legacy strict SourceRef / lenient
// sourceRefForChangedPath split. A bare "-shm" sibling event is rejected: the
// provider's own read connections rewrite that file, so honoring it would make
// every scan schedule the next.
func shelleyClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.MultiSessionMatch, bool) {
	return sourceset.ClassifySQLiteContainerPath(
		root, path, shelleyDBName, allowMissing, true, parseShelleyVirtualPath,
	)
}

// shelleyFindMember resolves a raw conversation ID to its virtual source path
// inside the shared database. The ID is validated only to reject path-like
// input; all conversations live in one DB.
func shelleyFindMember(ctx context.Context, root, rawID string) (sourceset.MultiSessionMatch, bool) {
	if root == "" || !parser.IsValidSessionID(rawID) {
		return sourceset.MultiSessionMatch{}, false
	}
	dbPath := shelleyDBPath(root)
	if dbPath == "" || !ShelleyConversationExists(ctx, dbPath, rawID) {
		return sourceset.MultiSessionMatch{}, false
	}
	return sourceset.MultiSessionMatch{
		Path:      ShelleyVirtualPath(dbPath, rawID),
		Container: dbPath,
		MemberID:  rawID,
	}, true
}

func shelleyFingerprintSource(ctx context.Context, src sourceset.MultiSessionSource) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	fingerprint := parser.SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: info.ModTime().UnixNano(),
	}
	if src.MemberID == "" {
		if compositeMtime, err := parser.SqliteDBCompositeMtime(
			src.Container, parser.SqliteDBJournalSuffixes,
		); err == nil {
			fingerprint.MTimeNS = compositeMtime
		}
		fingerprint.Hash, err = sourceset.HashJSONLSourceFileContext(ctx, src.Container)
		if err != nil {
			return parser.SourceFingerprint{}, err
		}
		return fingerprint, nil
	}

	conn, err := OpenShelleyDB(src.Container)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	defer conn.Close()
	meta, found, err := ShelleyConversationMetaByID(
		ctx, conn, src.Container, src.MemberID,
	)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if found {
		fingerprint.MTimeNS = meta.FileMtime
		fingerprint.Hash = meta.Fingerprint
		return fingerprint, nil
	}
	// If the database still exists but the conversation is gone, return an
	// empty fingerprint so sync can mark the archived session's source missing.
	return parser.SourceFingerprint{}, nil
}

func shelleyMemberPresent(ctx context.Context, src sourceset.MultiSessionSource) bool {
	if src.MemberID == "" {
		return parser.IsRegularFile(src.Container)
	}
	return ShelleyConversationExists(ctx, src.Container, src.MemberID)
}

func shelleyParseMember(ctx context.Context,
	src sourceset.MultiSessionSource, req parser.ParseRequest,
) (*parser.ParseResult, error) {
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	if !parser.IsValidSessionID(src.MemberID) {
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

func shelleyParseContainerEach(
	ctx context.Context,
	src sourceset.MultiSessionSource,
	req parser.ParseRequest,
	yield func(parser.ParseResult) error,
) (parser.ParseOutcome, error) {
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.ParseOutcome{}, nil
		}
		return parser.ParseOutcome{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := OpenShelleyDB(src.Container)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	defer conn.Close()
	metas, err := ListShelleyConversationMetas(ctx, conn, src.Container)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	var sourceErrors []parser.SourceError
	yielded := 0
	for _, meta := range metas {
		if err := ctx.Err(); err != nil {
			return parser.ParseOutcome{}, err
		}
		result, err := parseShelleyConversationFromDB(ctx,
			conn, src.Container, meta.RawID, req.Machine, dbInfo,
		)
		if err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				sourceErrors = append(sourceErrors, parser.SourceError{
					SourceKey:   meta.VirtualPath,
					DisplayPath: meta.VirtualPath,
					SessionID:   "shelley:" + meta.RawID,
					Err:         err,
				})
				continue
			}
			return parser.ParseOutcome{}, err
		}
		if result == nil {
			continue
		}
		if err := yield(*result); err != nil {
			return parser.ParseOutcome{}, err
		}
		yielded++
	}
	if yielded == 0 && len(sourceErrors) == 0 {
		return parser.ParseOutcome{}, nil
	}
	return parser.ParseOutcome{
		SourceErrors:      sourceErrors,
		ResultSetComplete: len(sourceErrors) == 0,
		ForceReplace:      true,
	}, nil
}

// shelleyDBPath resolves the shared shelley.db under root, returning "" when
// the root holds no Shelley database.
func shelleyDBPath(root string) string {
	if root == "" {
		return ""
	}
	path := filepath.Join(root, shelleyDBName)
	if !parser.IsRegularFile(path) {
		return ""
	}
	return path
}

// parseShelleyVirtualPath splits a Shelley virtual source path into its
// physical shelley.db path and raw conversation ID. The container basename
// must be shelley.db and the conversation ID must be non-empty.
func parseShelleyVirtualPath(path string) (string, string, bool) {
	return parser.ParseVirtualSourcePathForBase(path, shelleyDBName)
}

func shelleyProviderCapabilities() parser.Capabilities {
	source := sourceset.MultiSessionContainerSourceCapabilities(
		parser.CapabilitySupported,
		parser.CapabilitySupported,
	)
	source.PersistentArchive = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			UnchangedResults: parser.UnchangedResultMTimeAndHash,
		},
	}
}
