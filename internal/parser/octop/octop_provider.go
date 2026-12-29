package octop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// NewProviderFactory exposes each thread in octop.db as "<db>#<thread_id>".
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewMultiSessionProviderFactory(
		def,
		providerCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.MultiSessionContainerSourceSet {
			return sourceset.NewMultiSessionContainerSourceSet(
				parser.AgentOctop,
				cfg.Roots,
				sourceset.WithContainerDiscovery(discoverContainers),
				sourceset.WithStreamingSourceDiscovery(discoverThreads),
				sourceset.WithWatchRoots(watchRoots),
				sourceset.WithChangedPathClassifier(classifyPath),
				sourceset.WithMemberLookup(findMember),
				sourceset.WithContextFingerprint(fingerprintSource),
				sourceset.WithContextContainerParseEach(parseContainerEach),
				sourceset.WithContextMemberParse(parseMember),
				sourceset.WithMemberPresence(memberPresent),
				sourceset.WithBatchMemberPresence(batchMemberPresent),
				sourceset.WithMemberChangeTokens(memberTokens, storedToken),
			)
		},
	)
}

func discoverContainers(root string) []string {
	path := filepath.Join(root, DBName)
	if root == "" || !parser.IsRegularFile(path) {
		return nil
	}
	return []string{path}
}

// discoverThreads yields every thread with its fingerprint, so scheduled
// reconciliation reads only the threads that changed.
func discoverThreads(
	ctx context.Context, root string, yield func(sourceset.MultiSessionMatch) error,
) error {
	for _, dbPath := range discoverContainers(root) {
		if err := discoverContainerThreads(ctx, dbPath, yield); err != nil {
			return err
		}
	}
	return nil
}

func discoverContainerThreads(
	ctx context.Context, dbPath string, yield func(sourceset.MultiSessionMatch) error,
) error {
	info, err := os.Stat(dbPath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", dbPath, err)
	}
	conn, err := openDB(dbPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	return forEachThread(ctx, conn, "", func(t thread) error {
		fingerprint := t.fingerprint(info)
		return yield(sourceset.MultiSessionMatch{
			Path:                 parser.VirtualSourcePath(dbPath, t.id),
			Container:            dbPath,
			MemberID:             t.id,
			DiscoveryFingerprint: &fingerprint,
		})
	})
}

func (t thread) fingerprint(dbInfo os.FileInfo) parser.SourceFingerprint {
	return parser.SourceFingerprint{
		Size:    dbInfo.Size(),
		MTimeNS: t.updatedAt().UnixNano(),
		Hash:    t.token(),
	}
}

func watchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
			Path:         root,
			IncludeGlobs: []string{DBName, DBName + "-*"},
			DebounceKey:  string(parser.AgentOctop) + ":db:" + root,
		})
	}
	return out
}

func classifyPath(root, path string, allowMissing bool) (sourceset.MultiSessionMatch, bool) {
	return sourceset.ClassifySQLiteContainerPath(
		root, path, DBName, allowMissing, true, parseVirtualPath,
	)
}

func parseVirtualPath(path string) (string, string, bool) {
	dbPath, threadID, ok := parser.ParseVirtualSourcePathForBase(path, DBName)
	if !ok || !parser.IsValidSessionID(threadID) {
		return "", "", false
	}
	return dbPath, threadID, true
}

// IsContainerSource reports whether source is a whole octop.db rather than one
// thread inside it.
func IsContainerSource(source parser.SourceRef) bool {
	if source.Provider != parser.AgentOctop {
		return false
	}
	path := parser.ProviderSourcePath(source)
	_, _, virtual := parseVirtualPath(path)
	return path != "" && !virtual
}

func findMember(
	ctx context.Context, root, threadID string,
) (sourceset.MultiSessionMatch, bool) {
	for _, dbPath := range discoverContainers(root) {
		if _, found, err := findThread(ctx, dbPath, threadID); err == nil && found {
			return sourceset.MultiSessionMatch{
				Path:      parser.VirtualSourcePath(dbPath, threadID),
				Container: dbPath,
				MemberID:  threadID,
			}, true
		}
	}
	return sourceset.MultiSessionMatch{}, false
}

func fingerprintSource(
	ctx context.Context, src sourceset.MultiSessionSource,
) (parser.SourceFingerprint, error) {
	if src.DiscoveryFingerprint != nil {
		return *src.DiscoveryFingerprint, nil
	}
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return parser.SourceFingerprint{}, nil
		}
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	if src.MemberID == "" {
		return fingerprintContainer(ctx, src.Container, info)
	}
	t, found, err := findThread(ctx, src.Container, src.MemberID)
	if err != nil || !found {
		// An empty fingerprint beside a present database marks the archived
		// session's source as missing.
		return parser.SourceFingerprint{}, err
	}
	return t.fingerprint(info), nil
}

// fingerprintContainer reads SQLite's own write markers instead of hashing a
// database that also holds agent checkpoints and knowledge bases.
func fingerprintContainer(
	ctx context.Context, dbPath string, info os.FileInfo,
) (parser.SourceFingerprint, error) {
	mtime, err := parser.SqliteDBCompositeMtime(dbPath, parser.SqliteDBJournalSuffixes)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("stat %s: %w", dbPath, err)
	}
	fingerprint := parser.SourceFingerprint{Size: info.Size(), MTimeNS: mtime}
	state, ok := parser.StatSQLiteContainerState(dbPath)
	if !ok {
		fingerprint.Hash, err = sourceset.HashJSONLSourceFileContext(ctx, dbPath)
		return fingerprint, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return parser.SourceFingerprint{}, fmt.Errorf("encoding Octop database state: %w", err)
	}
	sum := sha256.Sum256(encoded)
	fingerprint.Hash = hex.EncodeToString(sum[:])
	return fingerprint, nil
}

// memberPresent reports a thread as present when the database cannot be read,
// so a transient failure never marks an archived session as deleted.
func memberPresent(ctx context.Context, src sourceset.MultiSessionSource) bool {
	if src.MemberID == "" || !parser.IsRegularFile(src.Container) {
		return parser.IsRegularFile(src.Container)
	}
	_, found, err := findThread(ctx, src.Container, src.MemberID)
	return found || err != nil
}

func batchMemberPresent(
	ctx context.Context, container sourceset.MultiSessionSource, members []sourceset.MultiSessionSource,
) map[string]bool {
	current := make(map[string]bool)
	conn, err := openDB(container.Container)
	if err == nil {
		defer conn.Close()
		err = forEachThread(ctx, conn, "", func(t thread) error {
			current[t.id] = true
			return nil
		})
	}
	present := make(map[string]bool, len(members))
	for _, member := range members {
		present[member.Path] = err != nil || current[member.MemberID]
	}
	return present
}

func memberTokens(
	ctx context.Context, src sourceset.MultiSessionSource,
	yield func(sourceset.MultiSessionMemberToken) error,
) error {
	conn, err := openDB(src.Container)
	if err != nil {
		return err
	}
	defer conn.Close()
	return forEachThread(ctx, conn, "", func(t thread) error {
		return yield(sourceset.MultiSessionMemberToken{
			Path:     parser.VirtualSourcePath(src.Container, t.id),
			MemberID: t.id,
			Token:    t.token(),
		})
	})
}

// storedToken reads the change token back from an archived session, whose file
// hash is the token itself.
func storedToken(fileHash string) (string, bool) { return fileHash, fileHash != "" }

func parseMember(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
) (*parser.ParseResult, error) {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := openDB(src.Container)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	t, found, err := loadThread(ctx, conn, src.MemberID)
	if err != nil || !found {
		return nil, err
	}
	return parseThread(ctx, conn, src.Container, info, t, req.Machine)
}

func parseContainerEach(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
	yield func(parser.ParseResult) error,
) error {
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := openDB(src.Container)
	if err != nil {
		return err
	}
	defer conn.Close()
	threads, err := listThreads(ctx, conn)
	if err != nil {
		return err
	}
	for _, t := range threads {
		result, err := parseThread(ctx, conn, src.Container, info, t, req.Machine)
		if err != nil {
			return err
		}
		if result == nil {
			continue
		}
		if err := yield(*result); err != nil {
			return err
		}
	}
	return nil
}

func providerCapabilities() parser.Capabilities {
	source := sourceset.MultiSessionContainerSourceCapabilities(
		parser.CapabilitySupported,
		parser.CapabilitySupported,
	)
	source.PersistentArchive = parser.CapabilitySupported
	source.StoredMemberFreshnessListing = parser.CapabilitySupported
	return parser.Capabilities{
		Source: source,
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
		},
	}
}
