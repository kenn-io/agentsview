package alma

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// NewProviderFactory returns the provider for Alma. All threads share one
// database, so discovery yields that database and parsing fans it out into
// "<db>#<threadID>" and "<db>#<threadID>:subagent:<taskID>" members.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.NewSourceSetFactory(def, capabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return sourceSet{sourceset.NewMultiSessionContainerSourceSet(
				parser.AgentAlma,
				cfg.Roots,
				sourceset.WithContainerDiscovery(discoverContainers),
				sourceset.WithWatchRoots(watchRoots),
				sourceset.WithChangedPathClassifier(classifyPath),
				sourceset.WithMemberLookup(findMember),
				sourceset.WithContextFingerprint(fingerprintSource),
				sourceset.WithContextContainerParseEach(parseContainer),
				sourceset.WithContextMemberParse(parseMember),
				sourceset.WithMemberPresence(memberPresent),
				sourceset.WithBatchMemberPresence(membersPresent),
				sourceset.WithMemberChangeTokens(memberTokens, storedToken),
			)}
		})
}

type sourceSet struct {
	sourceset.MultiSessionContainerSourceSet
}

// Parse skips a database whose schema the parser does not support instead of
// failing on it, which keeps the sessions already archived from it.
func (s sourceSet) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	outcome, err := s.MultiSessionContainerSourceSet.Parse(ctx, req)
	if errors.Is(err, errUnsupportedSchema) {
		return sourceset.UnsupportedMultiSessionOutcome(), nil
	}
	return outcome, err
}

func discoverContainers(root string) []string {
	path := filepath.Join(root, DBName)
	if root == "" || !parser.IsRegularFile(path) {
		return nil
	}
	return []string{path}
}

func watchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
			Path:         root,
			IncludeGlobs: []string{DBName, DBName + "-*"},
			DebounceKey:  string(parser.AgentAlma) + ":db:" + root,
		})
	}
	return out
}

func classifyPath(
	root, path string, allowMissing bool,
) (sourceset.MultiSessionMatch, bool) {
	return sourceset.ClassifySQLiteContainerPath(
		root, path, DBName, allowMissing, true, parseVirtualPath,
	)
}

func parseVirtualPath(path string) (dbPath, id string, ok bool) {
	dbPath, id, ok = parser.ParseVirtualSourcePathForBase(path, DBName)
	if !ok {
		return "", "", false
	}
	if _, _, ok := parseMemberID(id); !ok {
		return "", "", false
	}
	return dbPath, id, true
}

// IsContainerSource reports whether source is the whole database rather than
// one of its members.
func IsContainerSource(source parser.SourceRef) bool {
	path := parser.ProviderSourcePath(source)
	if source.Provider != parser.AgentAlma || path == "" {
		return false
	}
	_, _, virtual := parseVirtualPath(path)
	return !virtual
}

func readDB(ctx context.Context, path string, read func(*sql.Tx) error) error {
	conn, err := openDB(ctx, path)
	if err != nil {
		return err
	}
	defer conn.Close()
	return withSnapshot(ctx, conn, read)
}

// openDB opens the database and checks that the parser supports its schema.
func openDB(ctx context.Context, path string) (*sql.DB, error) {
	conn, err := parser.OpenSQLiteReadOnly(path, parser.LiveStoreBusyTimeoutMS)
	if err != nil {
		return nil, err
	}
	if err := withSnapshot(ctx, conn, func(tx *sql.Tx) error {
		return checkSchema(ctx, tx)
	}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func membersOf(ctx context.Context, dbPath, threadID string) ([]member, error) {
	var members []member
	err := readDB(ctx, dbPath, func(tx *sql.Tx) error {
		var err error
		members, err = listMembers(ctx, tx, threadID)
		return err
	})
	return members, err
}

func memberExists(ctx context.Context, dbPath, id string) (bool, error) {
	threadID, _, ok := parseMemberID(id)
	if !ok {
		return false, nil
	}
	members, err := membersOf(ctx, dbPath, threadID)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if m.id() == id {
			return true, nil
		}
	}
	return false, nil
}

func findMember(
	ctx context.Context, root, rawID string,
) (sourceset.MultiSessionMatch, bool) {
	dbPath := filepath.Join(root, DBName)
	if root == "" || !parser.IsRegularFile(dbPath) {
		return sourceset.MultiSessionMatch{}, false
	}
	if exists, err := memberExists(ctx, dbPath, rawID); err != nil || !exists {
		return sourceset.MultiSessionMatch{}, false
	}
	return sourceset.MultiSessionMatch{
		Path:      parser.VirtualSourcePath(dbPath, rawID),
		Container: dbPath,
		MemberID:  rawID,
	}, true
}

func memberPresent(ctx context.Context, src sourceset.MultiSessionSource) bool {
	if src.MemberID == "" {
		return parser.IsRegularFile(src.Container)
	}
	exists, err := memberExists(ctx, src.Container, src.MemberID)
	return err != nil || exists
}

// membersPresent reports every member as present when the database cannot be
// read, so a failed read never retires archived sessions.
func membersPresent(
	ctx context.Context,
	container sourceset.MultiSessionSource,
	stored []sourceset.MultiSessionSource,
) map[string]bool {
	members, err := membersOf(ctx, container.Container, "")
	current := make(map[string]bool, len(members))
	for _, m := range members {
		current[m.id()] = true
	}
	present := make(map[string]bool, len(stored))
	for _, src := range stored {
		present[src.Path] = err != nil || current[src.MemberID]
	}
	return present
}

func memberTokens(
	ctx context.Context,
	src sourceset.MultiSessionSource,
	yield func(sourceset.MultiSessionMemberToken) error,
) error {
	members, err := membersOf(ctx, src.Container, "")
	if err != nil {
		return err
	}
	for _, m := range members {
		if err := yield(sourceset.MultiSessionMemberToken{
			Path:     parser.VirtualSourcePath(src.Container, m.id()),
			MemberID: m.id(),
			Token:    m.Token,
		}); err != nil {
			return err
		}
	}
	return nil
}

func fingerprintSource(
	ctx context.Context, src sourceset.MultiSessionSource,
) (parser.SourceFingerprint, error) {
	info, err := os.Stat(src.Container)
	if os.IsNotExist(err) {
		return parser.SourceFingerprint{}, nil
	}
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if src.MemberID == "" {
		return fingerprintContainer(src.Container, info)
	}
	result, err := parseMember(ctx, src, parser.ParseRequest{})
	if err != nil || result == nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: result.Session.File.Mtime,
		Hash:    result.Session.File.Hash,
	}, nil
}

// fingerprintContainer reads only the database and WAL headers. The file holds
// all of Alma's state and changes constantly, so hashing it whole is too slow.
func fingerprintContainer(
	dbPath string, info os.FileInfo,
) (parser.SourceFingerprint, error) {
	mtime, err := parser.SqliteDBCompositeMtime(dbPath, parser.SqliteDBJournalSuffixes)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	state, ok := parser.StatSQLiteContainerState(dbPath)
	if !ok {
		return parser.SourceFingerprint{}, fmt.Errorf("reading Alma database headers of %s", dbPath)
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	return parser.SourceFingerprint{
		Size: info.Size(), MTimeNS: mtime, Hash: newDigest(string(encoded)).sum(),
	}, nil
}

// parseThreads parses one thread, or every thread when threadID is empty. Each
// thread is read in its own snapshot, so a long import never holds back Alma's
// WAL checkpoints.
func parseThreads(
	ctx context.Context, dbPath, threadID, machine string,
	yield func(parser.ParseResult) error,
) error {
	info, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	conn, err := openDB(ctx, dbPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	var threads []thread
	if err := withSnapshot(ctx, conn, func(tx *sql.Tx) error {
		threads, err = loadThreads(ctx, tx, threadID)
		return err
	}); err != nil {
		return err
	}
	for _, listed := range threads {
		var results []parser.ParseResult
		if err := withSnapshot(ctx, conn, func(tx *sql.Tx) error {
			current, err := loadThreads(ctx, tx, listed.ID)
			if err != nil || len(current) == 0 {
				return err
			}
			members, err := listMembers(ctx, tx, listed.ID)
			if err != nil || len(members) == 0 {
				return err
			}
			data, err := loadThread(ctx, tx, current[0])
			if err != nil {
				return err
			}
			results = buildSessions(ctx, dbPath, info, machine, data, members)
			return nil
		}); err != nil {
			return err
		}
		for _, result := range results {
			if err := yield(result); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseContainer(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
	yield func(parser.ParseResult) error,
) error {
	return parseThreads(ctx, src.Container, "", req.Machine, yield)
}

func parseMember(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
) (*parser.ParseResult, error) {
	threadID, taskID, ok := parseMemberID(src.MemberID)
	if !ok {
		return nil, nil
	}
	var found *parser.ParseResult
	err := parseThreads(ctx, src.Container, threadID, req.Machine,
		func(result parser.ParseResult) error {
			if result.Session.ID == sessionID(threadID, taskID) {
				found = &result
			}
			return nil
		})
	return found, err
}

func capabilities() parser.Capabilities {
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
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			Subagents:            parser.CapabilitySupported,
			Thinking:             parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			ToolResultEvents:     parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
		},
	}
}
