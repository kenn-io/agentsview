package zed

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// Zed stores every thread in one shared SQLite database
// (threads/threads.db). It is a multi-session container provider: discovery
// surfaces the database as a single source and Parse fans it out into one
// session per thread, addressed by "<db>::<threadID>" virtual paths. All
// behavior is wired into the shared multi-session-container base via options.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewMultiSessionProviderFactory(
		def,
		zedProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.MultiSessionContainerSourceSet {
			return sourceset.NewMultiSessionContainerSourceSet(
				parser.AgentZed,
				cfg.Roots,
				sourceset.WithContainerDiscovery(zedDiscoverContainers),
				sourceset.WithStreamingSourceDiscovery(zedDiscoverEach),
				sourceset.WithWatchRoots(zedWatchRoots),
				sourceset.WithChangedPathClassifier(zedClassifyPath),
				sourceset.WithMemberLookup(zedFindMember),
				sourceset.WithContextFingerprint(zedFingerprintSource),
				sourceset.WithContextContainerParseEachOutcome(zedParseContainerEach),
				sourceset.WithContextMemberParse(zedParseMember),
				sourceset.WithMemberPresence(zedMemberPresent),
			)
		},
	)
}

func zedDiscoverEach(
	ctx context.Context, root string, yield func(sourceset.MultiSessionMatch) error,
) error {
	containers := zedDiscoverContainers(root)
	if len(containers) == 0 {
		return nil
	}
	dbPath := containers[0]
	conn, err := OpenZedDB(dbPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	shape, err := inspectZedSchema(ctx, conn)
	if err != nil {
		return wrapZedListingError(err)
	}
	return forEachZedThreadMeta(ctx, conn, dbPath, shape, func(meta ZedThreadMeta) error {
		return yield(sourceset.MultiSessionMatch{
			Path: meta.VirtualPath, Container: dbPath, MemberID: meta.RawID,
		})
	})
}

func zedDiscoverContainers(root string) []string {
	if root == "" {
		return nil
	}
	path := filepath.Join(root, zedThreadsDBRelPath)
	if !parser.IsRegularFile(path) {
		return nil
	}
	return []string{path}
}

func zedWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		threadsDir := filepath.Join(root, "threads")
		out = append(out, parser.WatchRoot{
			Path:         threadsDir,
			Recursive:    false,
			IncludeGlobs: []string{"threads.db", "threads.db-*"},
			DebounceKey:  string(parser.AgentZed) + ":threads:" + threadsDir,
		})
	}
	return out
}

// zedClassifyPath maps a stored or changed path to its database container and
// thread, reproducing the legacy strict SourceRef / lenient
// sourceRefForChangedPath split: allowMissing relaxes the regular-file check so
// a database delete (or its WAL sibling) still classifies for tombstones. A
// bare "-shm" sibling event is rejected: the provider's own read connections
// rewrite that file, so honoring it would make every scan schedule the next.
func zedClassifyPath(root, path string, allowMissing bool) (sourceset.MultiSessionMatch, bool) {
	return sourceset.ClassifySQLiteContainerPath(
		root, path, zedThreadsDBRelPath, allowMissing, true, parseZedVirtualPath,
	)
}

func zedFindMember(ctx context.Context, root, rawID string) (sourceset.MultiSessionMatch, bool) {
	if root == "" || !parser.IsValidSessionID(rawID) {
		return sourceset.MultiSessionMatch{}, false
	}
	path := filepath.Join(root, zedThreadsDBRelPath)
	if !ZedSQLiteSessionExists(ctx, path, rawID) {
		return sourceset.MultiSessionMatch{}, false
	}
	return sourceset.MultiSessionMatch{
		Path:      ZedSQLiteVirtualPath(path, rawID),
		Container: path,
		MemberID:  rawID,
	}, true
}

func zedFingerprintSource(ctx context.Context, src sourceset.MultiSessionSource) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	mtime := info.ModTime().UnixNano()
	if src.MemberID != "" {
		sessionMtime, err := ZedSQLiteSourceMtimeContext(ctx, src.Path)
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return parser.SourceFingerprint{}, err
		case errors.Is(err, sql.ErrNoRows):
			// The thread row is gone but threads.db is still present. Return a
			// keyed-empty fingerprint without error (matching the Shelley and
			// Kiro tombstone behavior) so the engine reaches Parse and
			// force-replaces the deleted thread out of the archive. Falling back
			// to the physical DB size/mtime/hash here would let the engine's
			// pre-parse freshness check skip Parse whenever stored metadata
			// happened to match, stranding the stale thread.
			return parser.SourceFingerprint{}, nil
		case err == nil:
			mtime = sessionMtime
		default:
			return parser.SourceFingerprint{}, err
		}
	} else if compositeMtime, err := parser.SqliteDBCompositeMtime(
		src.Container, parser.SqliteDBJournalSuffixes,
	); err == nil {
		mtime = compositeMtime
	}
	// Zed has no cheap per-thread content digest; legacy sync stored the
	// physical DB hash on virtual thread rows while per-thread updated_at
	// remained the mtime freshness signal.
	hash, err := sourceset.HashJSONLSourceFileContext(ctx, src.Container)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: mtime,
		Hash:    hash,
	}, nil
}

func zedMemberPresent(ctx context.Context, src sourceset.MultiSessionSource) bool {
	if src.MemberID == "" {
		return parser.IsRegularFile(src.Container)
	}
	return ZedSQLiteSessionExists(ctx, src.Container, src.MemberID)
}

func zedParseMember(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
) (*parser.ParseResult, error) {
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	if !parser.IsValidSessionID(src.MemberID) {
		return nil, fmt.Errorf("invalid Zed session ID: %s", src.MemberID)
	}
	conn, err := OpenZedDB(src.Container)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	shape, err := inspectZedSchema(ctx, conn)
	if err != nil {
		return nil, wrapZedLoadingError(src.MemberID, err)
	}
	return parseZedThreadFromDBWithSchema(
		ctx, conn, src.Container, src.MemberID, req.Machine, dbInfo, shape,
	)
}

func zedParseContainerEach(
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
	conn, err := OpenZedDB(src.Container)
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	defer conn.Close()
	shape, err := inspectZedSchema(ctx, conn)
	if err != nil {
		return parser.ParseOutcome{}, wrapZedListingError(err)
	}
	var metas []ZedThreadMeta
	err = forEachZedThreadMeta(ctx, conn, src.Container, shape, func(meta ZedThreadMeta) error {
		metas = append(metas, meta)
		return nil
	})
	if err != nil {
		return parser.ParseOutcome{}, err
	}
	// Zed has no per-thread content digest; stamp the physical DB hash on every
	// fanned-out thread row, mirroring the legacy fan-out. Computed here rather
	// than via the base's hash stamping because the value is the DB's own hash,
	// not the request fingerprint.
	dbHash, _ := sourceset.HashJSONLSourceFileContext(ctx, src.Container)
	var sourceErrors []parser.SourceError
	yielded := 0
	for _, meta := range metas {
		if err := ctx.Err(); err != nil {
			return parser.ParseOutcome{}, err
		}
		result, err := parseZedThreadFromDBWithSchema(
			ctx, conn, src.Container, meta.RawID, req.Machine, dbInfo, shape,
		)
		if err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				sourceErrors = append(sourceErrors, parser.SourceError{
					SourceKey:   meta.VirtualPath,
					DisplayPath: meta.VirtualPath,
					SessionID:   "zed:" + meta.RawID,
					Err:         err,
				})
				continue
			}
			return parser.ParseOutcome{}, err
		}
		if result == nil {
			continue
		}
		if dbHash != "" {
			result.Session.File.Hash = dbHash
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

// parseZedVirtualPath splits a Zed virtual source path into its physical
// threads.db path and raw thread ID. The container basename must be threads.db
// and the thread ID must pass IsValidSessionID so path-like input is rejected.
func parseZedVirtualPath(path string) (string, string, bool) {
	dbPath, sessionID, ok := parser.ParseVirtualSourcePathForBase(path, "threads.db")
	if !ok || !parser.IsValidSessionID(sessionID) {
		return "", "", false
	}
	return dbPath, sessionID, true
}

func zedProviderCapabilities() parser.Capabilities {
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
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			UnchangedResults: parser.UnchangedResultMTime,
		},
	}
}
