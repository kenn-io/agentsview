// ABOUTME: Multi-session container provider for omnigent: one chat.db fanned
// ABOUTME: out into one session per conversation, with incremental sync.
package omnigent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

// omnigentChangeTracker remembers each container's schema plus bounded rowid
// high-water marks for the watcher path: newly inserted conversations and
// immutable items. Metadata-only edits with no new rows are deferred to the
// scheduled container pass, whose composite fingerprint gate observes every
// byte change. Cold and schema-changed containers retain a whole-container
// backstop.
type omnigentTrackedContainer struct {
	schema            omnigentSchema
	conversationRowID int64
	conversationTail  string
	itemRowID         int64
	itemTail          string
}

var omnigentChangePageSize = 128

// SetOmnigentChangePageSizeForTest lets tests page through changes with a few
// sessions. It must run before any test starts.
func SetOmnigentChangePageSizeForTest(size int) {
	if !testing.Testing() {
		panic("parser: SetOmnigentChangePageSizeForTest called outside a test")
	}
	omnigentChangePageSize = size
}

type omnigentChangeTracker struct {
	mu         sync.Mutex
	containers map[string]omnigentTrackedContainer
}

type omnigentSourceSet struct {
	sourceset.MultiSessionContainerSourceSet
	tracker *omnigentChangeTracker
}

func newOmnigentChangeTracker() *omnigentChangeTracker {
	return &omnigentChangeTracker{
		containers: make(map[string]omnigentTrackedContainer),
	}
}

// Omnigent stores every conversation in one shared SQLite database (chat.db).
// It is a multi-session container provider: discovery surfaces the database as
// one source whose parse fans out into one session per conversation, addressed
// by "<db>#<conversationID>" virtual paths. Watcher events fan out only the
// members changed since the tracker's last floor; scheduled and full passes
// treat the container as one candidate gated by its composite fingerprint.
func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	tracker := newOmnigentChangeTracker()
	return sourceset.NewSourceSetFactory(
		def,
		omnigentProviderCapabilities(),
		func(cfg parser.ProviderConfig) sourceset.SourceSet {
			return newOmnigentSourceSet(cfg, tracker)
		},
	)
}

// newOmnigentSourceSet fills the multi-session base config directly instead of
// going through NewMultiSessionContainerSourceSet: omnigent implements Parse
// and SourcesForChangedPath first-class below, so the option constructor's
// parse-hook validation does not apply.
func newOmnigentSourceSet(
	cfg parser.ProviderConfig, tracker *omnigentChangeTracker,
) omnigentSourceSet {
	return omnigentSourceSet{
		Agent: parser.AgentOmnigent,
		Roots: sourceset.CleanJSONLRoots(cfg.Roots),
		Cfg: sourceset.MultiSessionConfig{
			DiscoverContainers: omnigentDiscoverContainers,
			WatchRoots:         omnigentWatchRoots,
			ClassifyPath:       omnigentClassifyPath,
			FindMember:         omnigentFindMember,
			FingerprintContext: omnigentFingerprintSource,
			MemberPresent:      omnigentMemberPresent,
		},
		tracker: tracker,
	}
}

// SourcesForChangedPath resolves one filesystem event directly to the affected
// members via the change tracker, so a shared container fans out a bounded
// changed batch instead of reparsing every member per event.
func (s omnigentSourceSet) SourcesForChangedPath(
	ctx context.Context, req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, root := range s.Roots {
		matches, err := s.tracker.changedMembers(ctx, root, req)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			continue
		}
		sources := make([]parser.SourceRef, 0, len(matches))
		for _, match := range matches {
			sources = append(sources, s.SourceRef(root, match))
		}
		return sources, nil
	}
	return nil, nil
}

// Parse parses one member source into one result, or fans a whole container
// out into every conversation while seeding the change tracker's floor. Member
// results keep the semantic per-conversation hash produced by the parser; the
// container's file hash is never stamped over it. A schema the parser
// deliberately does not support is a clean unsupported skip, not a failure.
func (s omnigentSourceSet) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return parser.ParseOutcome{}, err
	}
	src, ok := s.SourceFromRef(req.Source)
	if !ok {
		return parser.ParseOutcome{}, fmt.Errorf("%s source path unavailable", s.Agent)
	}
	if src.MemberID != "" {
		result, err := omnigentParseMember(ctx, src, req)
		if err != nil {
			if omnigentSchemaUnsupported(err) {
				return sourceset.UnsupportedMultiSessionOutcome(), nil
			}
			return parser.ParseOutcome{}, err
		}
		if result == nil {
			return s.SkipOutcome(src), nil
		}
		return parser.ParseOutcome{
			Results: []parser.ParseResultOutcome{{
				Result:      *result,
				DataVersion: parser.DataVersionCurrent,
			}},
			ResultSetComplete: true,
			ForceReplace:      true,
		}, nil
	}
	results, sourceErrors, err := s.tracker.parseContainer(ctx, src, req)
	if err != nil {
		if omnigentSchemaUnsupported(err) {
			return sourceset.UnsupportedMultiSessionOutcome(), nil
		}
		return parser.ParseOutcome{}, err
	}
	if len(results) == 0 && len(sourceErrors) == 0 {
		return s.SkipOutcome(src), nil
	}
	out := make([]parser.ParseResultOutcome, 0, len(results))
	for i := range results {
		out = append(out, parser.ParseResultOutcome{
			Result:      results[i],
			DataVersion: parser.DataVersionCurrent,
		})
	}
	return parser.ParseOutcome{
		Results:           out,
		SourceErrors:      sourceErrors,
		ResultSetComplete: len(sourceErrors) == 0,
		ForceReplace:      true,
	}, nil
}

func (s omnigentSourceSet) RestoreCachedSourceState(
	ctx context.Context, source parser.SourceRef,
) (bool, error) {
	src, ok := source.Opaque.(sourceset.MultiSessionSource)
	if !ok || src.MemberID != "" || src.Container == "" {
		return false, nil
	}
	return s.tracker.restoreCachedContainer(ctx, src.Container)
}

// RestoreOmnigentCachedSourceState rebuilds omnigent's bounded change tracker
// when the sync engine validates a persisted whole-container cache entry
// without parsing, so the first watcher event after restart is not treated as
// a cold whole-container discovery. It reports true when tracker state was
// restored; the caller must then refingerprint the source to catch a commit
// racing restoration. The engine calls this only for AgentOmnigent sources.
// Provider decorators (test wrappers) are reached through the structural
// fallback and forward here with the provider they wrap.
func RestoreOmnigentCachedSourceState(
	ctx context.Context, provider parser.Provider, source parser.SourceRef,
) (bool, error) {
	if sp, ok := provider.(*sourceset.SourceSetProvider); ok {
		set, ok := sp.Sources.(omnigentSourceSet)
		if !ok {
			return false, nil
		}
		return set.RestoreCachedSourceState(ctx, source)
	}
	if restorer, ok := provider.(interface {
		RestoreCachedSourceState(context.Context, parser.SourceRef) (bool, error)
	}); ok {
		return restorer.RestoreCachedSourceState(ctx, source)
	}
	return false, nil
}

// IsOmnigentContainerSource reports whether source addresses a whole omnigent
// chat.db container rather than one "<db>#<conversationID>" virtual member.
// The sync engine special-cases whole containers directly: they persist the
// archive when the physical database vanishes, and a complete container parse
// owns its member set.
func IsOmnigentContainerSource(source parser.SourceRef) bool {
	if source.Provider != parser.AgentOmnigent {
		return false
	}
	path := parser.ProviderSourcePath(source)
	if path == "" {
		return false
	}
	_, _, virtual := parseOmnigentVirtualPath(path)
	return !virtual
}

// OmnigentMemberSessionID returns the raw archived session identity addressed
// by a virtual omnigent member source. The sync engine uses it to look up
// already archived descendants whose cwd and branch inherit from a changed
// root; it applies any remote ID prefix before querying the archive.
func OmnigentMemberSessionID(source parser.SourceRef) (string, bool) {
	if source.Provider != parser.AgentOmnigent {
		return "", false
	}
	path := parser.ProviderSourcePath(source)
	if path == "" {
		return "", false
	}
	_, member, ok := parseOmnigentVirtualPath(path)
	if !ok {
		return "", false
	}
	return omnigentIDPrefix + member, true
}

func omnigentProviderCapabilities() parser.Capabilities {
	source := sourceset.MultiSessionContainerSourceCapabilities(
		parser.CapabilitySupported,
		parser.CapabilityUnsupported,
	)
	source.PersistentArchive = parser.CapabilitySupported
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
			AggregateUsageEvents: parser.CapabilitySupported,
		},
		Sync: parser.ProviderSyncSemantics{
			FingerprintHashInCacheKey:           true,
			FingerprintHashRequiredForFreshness: true,
			UnchangedResults:                    parser.UnchangedResultMTimeAndHash,
		},
	}
}

func omnigentDiscoverContainers(root string) []string {
	if dbPath := omnigentDBPath(root); dbPath != "" {
		return []string{dbPath}
	}
	return nil
}

func omnigentWatchRoots(roots []string) []parser.WatchRoot {
	out := make([]parser.WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, parser.WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{omnigentDBName, omnigentDBName + "-*"},
			DebounceKey:  string(parser.AgentOmnigent) + ":db:" + root,
		})
	}
	return out
}

// omnigentClassifyPath maps a stored or changed path to its database container
// and conversation. allowMissing relaxes the regular-file requirement so a
// database delete (or its WAL/SHM sibling) still classifies for tombstones.
// Unlike Zed and Shelley, Omnigent rejects a bare "-shm" sibling event: the
// provider's own read connections update that file's mtime, so treating it as
// a source change would make every scan trigger the next one.
func omnigentClassifyPath(
	root, path string, allowMissing bool,
) (sourceset.MultiSessionMatch, bool) {
	return sourceset.ClassifySQLiteContainerPath(
		root, path, omnigentDBName, allowMissing, true, parseOmnigentVirtualPath,
	)
}

func omnigentFindMember(ctx context.Context, root, rawID string) (sourceset.MultiSessionMatch, bool) {
	if root == "" {
		return sourceset.MultiSessionMatch{}, false
	}
	dbPath := omnigentDBPath(root)
	if dbPath == "" || !omnigentConversationExists(ctx, dbPath, rawID) {
		return sourceset.MultiSessionMatch{}, false
	}
	return sourceset.MultiSessionMatch{
		Path:      parser.VirtualSourcePath(dbPath, rawID),
		Container: dbPath,
		MemberID:  rawID,
	}, true
}

func omnigentFingerprintSource(ctx context.Context, src sourceset.MultiSessionSource) (parser.SourceFingerprint, error) {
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

	conn, err := openOmnigentDB(src.Container)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	defer conn.Close()
	schema, err := detectOmnigentSchema(ctx, conn)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	// A member ID that no longer parses under the detected schema identifies
	// a retired legacy member (pre-schema-change identity), not a failure.
	member, err := omnigentMemberForSchema(src.MemberID)
	if err != nil {
		return parser.SourceFingerprint{}, nil
	}
	meta, ok, err := loadOmnigentConversationMeta(ctx, conn, schema, member)
	if err != nil {
		return parser.SourceFingerprint{}, err
	}
	if ok {
		fingerprint.MTimeNS = meta.updatedAt * int64(1_000_000_000)
		fingerprint.Hash = meta.fingerprint()
		return fingerprint, nil
	}
	// Conversation row is gone but the DB file remains: return a keyed-empty
	// fingerprint without error so the engine proceeds to Parse, which
	// force-replaces the deleted session out of the archive.
	return parser.SourceFingerprint{}, nil
}

func loadOmnigentConversationMeta(ctx context.Context,
	conn *sql.DB, schema omnigentSchema, member omnigentMemberID,
) (omnigentMeta, bool, error) {
	query := omnigentConversationAggregateQuery(
		schema, "conversations", "WHERE c.workspace_id = ? AND c.id = ?",
	)
	args := []any{member.workspaceID, omnigentIDArg(schema, member.rawID)}
	var meta omnigentMeta
	err := conn.QueryRowContext(ctx, query, args...).Scan(
		&meta.rowID, &meta.workspaceID, &meta.rawID, &meta.updatedAt,
		&meta.itemCount, &meta.maxPosition,
	)
	if err == sql.ErrNoRows {
		return omnigentMeta{}, false, nil
	}
	if err != nil {
		return omnigentMeta{}, false, fmt.Errorf("loading omnigent conversation meta: %w", err)
	}
	return meta, true, nil
}

func (t *omnigentChangeTracker) changedMembers(
	ctx context.Context, root string, req parser.ChangedPathRequest,
) ([]sourceset.MultiSessionMatch, error) {
	match, ok := omnigentClassifyPath(root, req.Path, true)
	if !ok {
		return nil, nil
	}
	if match.MemberID != "" || !parser.IsRegularFile(match.Container) {
		return []sourceset.MultiSessionMatch{match}, nil
	}
	conn, err := openOmnigentDB(match.Container)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	schema, err := detectOmnigentSchema(ctx, conn)
	if err != nil {
		if omnigentSchemaUnsupported(err) {
			return []sourceset.MultiSessionMatch{match}, nil
		}
		return nil, err
	}
	return t.matchesSince(ctx, conn, schema, match)
}

func (t *omnigentChangeTracker) matchesSince(
	ctx context.Context, conn *sql.DB, schema omnigentSchema,
	match sourceset.MultiSessionMatch,
) ([]sourceset.MultiSessionMatch, error) {
	t.mu.Lock()
	tracked, warm := t.containers[match.Container]
	t.mu.Unlock()
	if !warm || tracked.schema != schema {
		// A cold or schema-changed container parses whole: the complete
		// result set reconciles archived membership and seeds the floor.
		return []sourceset.MultiSessionMatch{match}, nil
	}
	return t.splitSchemaMatchesSince(ctx, conn, schema, match, tracked)
}

// splitSchemaMatchesSince fans out the members changed since the tracked rowid
// high-water marks: newly inserted conversations plus the conversations owning
// newly inserted items. Metadata-only edits insert no rows and are invisible
// here; they are deferred to the scheduled container pass, whose composite
// fingerprint observes every byte change.
func (t *omnigentChangeTracker) splitSchemaMatchesSince(
	ctx context.Context, conn *sql.DB, schema omnigentSchema,
	match sourceset.MultiSessionMatch, tracked omnigentTrackedContainer,
) ([]sourceset.MultiSessionMatch, error) {
	conversationIDExprs := omnigentConversationIDExprs(schema)
	conversationCursor, conversationTail, reconcile, err := normalizeOmnigentRowIDCursor(
		ctx, conn, tracked.conversationRowID, tracked.conversationTail,
		func(rowID int64) (string, bool, error) {
			return omnigentRowIdentityAt(
				ctx, conn, omnigentConversationsTable, conversationIDExprs, rowID,
			)
		},
		func() (int64, string, error) {
			return omnigentLatestRowIdentity(
				ctx, conn, omnigentConversationsTable, conversationIDExprs,
			)
		},
	)
	if err != nil {
		return nil, err
	}
	if reconcile {
		return []sourceset.MultiSessionMatch{match}, nil
	}
	newConversations, conversationRowID, conversationTail, err := listOmnigentNewConversationMetas(
		ctx, conn, schema, conversationCursor, conversationTail,
	)
	if err != nil {
		return nil, err
	}
	itemIDExprs := omnigentItemIDExprs(schema)
	itemCursor, itemTail, reconcile, err := normalizeOmnigentRowIDCursor(
		ctx, conn, tracked.itemRowID, tracked.itemTail,
		func(rowID int64) (string, bool, error) {
			return omnigentRowIdentityAt(
				ctx, conn, omnigentItemsTable, itemIDExprs, rowID,
			)
		},
		func() (int64, string, error) {
			return omnigentLatestRowIdentity(ctx, conn, omnigentItemsTable, itemIDExprs)
		},
	)
	if err != nil {
		return nil, err
	}
	if reconcile {
		return []sourceset.MultiSessionMatch{match}, nil
	}
	members, itemRowID, itemTail, err := listOmnigentNewItemMembers(
		ctx, conn, schema, itemCursor, itemTail,
	)
	if err != nil {
		return nil, err
	}
	changed := newConversations
	seen := make(map[string]struct{}, len(changed)+len(members))
	for _, meta := range changed {
		seen[meta.member().key()] = struct{}{}
	}
	for _, member := range members {
		key := member.key()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		meta, present, loadErr := loadOmnigentConversationMeta(ctx,
			conn, schema, member,
		)
		if loadErr != nil {
			return nil, loadErr
		}
		if present {
			changed = append(changed, meta)
		}
	}

	t.mu.Lock()
	if current, ok := t.containers[match.Container]; ok &&
		current.schema == schema {
		current.conversationRowID = conversationRowID
		current.conversationTail = conversationTail
		current.itemRowID = itemRowID
		current.itemTail = itemTail
		t.containers[match.Container] = current
	}
	t.mu.Unlock()
	return omnigentMatches(match.Container, schema, changed), nil
}

func normalizeOmnigentRowIDCursor(
	ctx context.Context,
	conn *sql.DB,
	trackedRowID int64,
	trackedIdentity string,
	identityAt func(int64) (string, bool, error),
	latest func() (int64, string, error),
) (int64, string, bool, error) {
	latestRowID, latestIdentity, err := latest()
	if err != nil {
		return 0, "", false, err
	}
	if trackedRowID == 0 {
		return 0, "", false, nil
	}
	if latestRowID < trackedRowID {
		// Tail deletion, VACUUM, and table rebuilds can lower implicit rowids.
		// No bounded cursor can distinguish pure deletion from a
		// delete-many/insert-fewer rewrite that reused several lower rowids.
		// Request one authoritative container rebuild rather than silently
		// adopting an incomplete boundary.
		return 0, "", true, nil
	}
	var currentIdentity string
	var present bool
	if latestRowID == trackedRowID {
		currentIdentity, present = latestIdentity, true
	} else {
		currentIdentity, present, err = identityAt(trackedRowID)
		if err != nil {
			return 0, "", false, err
		}
	}
	if !present || currentIdentity != trackedIdentity {
		// SQLite may reuse a deleted maximum rowid. Replay that one boundary
		// row plus any following inserts; this stays proportional to the changed
		// tail rather than rescanning the table.
		return max(trackedRowID-1, 0), "", false, nil
	}
	return trackedRowID, trackedIdentity, false, nil
}

// omnigentConversationsTable and omnigentItemsTable name the two tables the
// bounded change tracker reads row identities from.
const (
	omnigentConversationsTable = "conversations"
	omnigentItemsTable         = "conversation_items"
)

// omnigentConversationIDExprs and omnigentItemIDExprs give
// omnigentRowIdentityAt/omnigentLatestRowIdentity the schema-resolved id
// column list for each table: one column (id) for conversations, two
// (conversation_id, id) for conversation_items.
func omnigentConversationIDExprs(schema omnigentSchema) []string {
	return []string{omnigentIDExpr(schema, "id")}
}

func omnigentItemIDExprs(schema omnigentSchema) []string {
	return []string{
		omnigentIDExpr(schema, "conversation_id"),
		omnigentIDExpr(schema, "id"),
	}
}

// omnigentRowIdentityAt resolves the bounded change-tracker identity string
// ("workspaceID:id[:itemID]") for one row addressed by its SQLite rowid, in
// either conversations or conversation_items. It reports false when the row
// no longer exists (deleted, or not yet reused by a later insert).
func omnigentRowIdentityAt(
	ctx context.Context, conn *sql.DB, table string, idExprs []string, rowID int64,
) (string, bool, error) {
	if rowID == 0 {
		return "", false, nil
	}
	query := `SELECT workspace_id, ` + strings.Join(idExprs, ", ") +
		` FROM ` + table + ` WHERE rowid = ?`
	var workspaceID int64
	ids := make([]string, len(idExprs))
	dest := append([]any{&workspaceID}, omnigentStringDests(ids)...)
	err := conn.QueryRowContext(ctx, query, rowID).Scan(dest...)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf(
			"reading omnigent %s row identity: %w", table, err,
		)
	}
	return omnigentRowIdentityKey(workspaceID, ids), true, nil
}

// omnigentLatestRowIdentity resolves the SQLite rowid and identity of the
// most recently inserted row in either conversations or conversation_items.
func omnigentLatestRowIdentity(
	ctx context.Context, conn *sql.DB, table string, idExprs []string,
) (int64, string, error) {
	query := `SELECT rowid, workspace_id, ` + strings.Join(idExprs, ", ") +
		` FROM ` + table + ` ORDER BY rowid DESC LIMIT 1`
	row := conn.QueryRowContext(ctx, query)
	var rowID int64
	var workspaceID int64
	ids := make([]string, len(idExprs))
	dest := append([]any{&rowID, &workspaceID}, omnigentStringDests(ids)...)
	err := row.Scan(dest...)
	if err == sql.ErrNoRows {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("reading latest omnigent %s row: %w", table, err)
	}
	return rowID, omnigentRowIdentityKey(workspaceID, ids), nil
}

// omnigentStringDests returns a pointer to each element of ids, in order, for
// use as variadic sql.Row/sql.Rows Scan destinations.
func omnigentStringDests(ids []string) []any {
	dest := make([]any, len(ids))
	for i := range ids {
		dest[i] = &ids[i]
	}
	return dest
}

// omnigentRowIdentityKey joins a workspace ID with one or more id columns
// into the tracker's colon-separated identity string.
func omnigentRowIdentityKey(workspaceID int64, ids []string) string {
	parts := make([]string, 0, len(ids)+1)
	parts = append(parts, strconv.FormatInt(workspaceID, 10))
	parts = append(parts, ids...)
	return strings.Join(parts, ":")
}

func listOmnigentNewConversationMetas(
	ctx context.Context, conn *sql.DB, schema omnigentSchema,
	afterRowID int64, afterIdentity string,
) ([]omnigentMeta, int64, string, error) {
	var out []omnigentMeta
	cursor := afterRowID
	tailIdentity := afterIdentity
	for {
		page, err := queryOmnigentConversationMetas(
			ctx, conn, omnigentNewConversationQuery(schema),
			cursor, omnigentChangePageSize,
		)
		if err != nil {
			return nil, afterRowID, afterIdentity, err
		}
		out = append(out, page...)
		if len(page) == 0 {
			return out, cursor, tailIdentity, nil
		}
		cursor = page[len(page)-1].rowID
		tailIdentity = page[len(page)-1].member().key()
		if len(page) < omnigentChangePageSize {
			return out, cursor, tailIdentity, nil
		}
	}
}

// omnigentNewConversationQuery paginates newly inserted conversation rows by
// rowid into a MATERIALIZED CTE before joining conversation_items for the
// aggregate rollup: without the hint, SQLite's planner can flatten the CTE
// into the join and fall back to scanning the whole item table for each
// page. TestOmnigentIncrementalQueriesAvoidFullTableScans guards against
// that with EXPLAIN QUERY PLAN, restricted to SQLite's long-stable
// "SCAN <table>" vocabulary rather than index names or the version-sensitive
// "AUTOMATIC" marker. TestOmnigentChangedPathParsingIsBounded and
// TestOmnigentIncrementalRowQueriesReturnOnlyRowsPastCursor separately
// exercise this query at growing archive cardinality and guard its output
// correctness.
func omnigentNewConversationQuery(schema omnigentSchema) string {
	prefix := `
		WITH selected AS MATERIALIZED (
			SELECT rowid, workspace_id, id, updated_at
			  FROM conversations
			 WHERE rowid > ?
			 ORDER BY rowid
			 LIMIT ?
		)`
	// The shared builder applies COALESCE(c.updated_at, 0) in the outer
	// SELECT rather than inside the CTE; algebraically equivalent since the
	// CTE's updated_at is scanned straight through either way.
	return prefix + omnigentConversationAggregateQuery(schema, "selected", "") + `
		 ORDER BY c.rowid`
}

func listOmnigentNewItemMembers(
	ctx context.Context, conn *sql.DB, schema omnigentSchema,
	afterRowID int64, afterIdentity string,
) ([]omnigentMemberID, int64, string, error) {
	query := omnigentNewItemQuery(schema)
	cursor := afterRowID
	tailIdentity := afterIdentity
	var members []omnigentMemberID
	for {
		pageSize, err := func() (int, error) {
			rows, err := conn.QueryContext(
				ctx, query, cursor, omnigentChangePageSize,
			)
			if err != nil {
				return 0,
					fmt.Errorf("listing new omnigent items: %w", err)
			}
			defer rows.Close()
			pageSize := 0
			for rows.Next() {
				var rowID int64
				var member omnigentMemberID
				var itemID string
				if err := rows.Scan(
					&rowID, &member.workspaceID, &member.rawID, &itemID,
				); err != nil {
					_ = rows.Close()
					return 0,
						fmt.Errorf("scanning new omnigent item: %w", err)
				}
				cursor = rowID
				tailIdentity = member.key() + ":" + itemID
				members = append(members, member)
				pageSize++
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return 0, err
			}
			if err := rows.Close(); err != nil {
				return 0, err
			}
			return pageSize, nil
		}()
		if err != nil {
			return nil, afterRowID, afterIdentity, err
		}
		if pageSize < omnigentChangePageSize {
			return members, cursor, tailIdentity, nil
		}
	}
}

func omnigentNewItemQuery(schema omnigentSchema) string {
	idExpr := omnigentIDExpr(schema, "conversation_id")
	itemExpr := omnigentIDExpr(schema, "id")
	return `
		SELECT rowid, workspace_id, ` + idExpr + `, ` + itemExpr + `
		  FROM conversation_items
		 WHERE rowid > ?
		 ORDER BY rowid
		 LIMIT ?`
}

func queryOmnigentConversationMetas(
	ctx context.Context, conn *sql.DB, query string, args ...any,
) ([]omnigentMeta, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing changed omnigent conversations: %w", err)
	}
	defer rows.Close()
	var metas []omnigentMeta
	for rows.Next() {
		var meta omnigentMeta
		if err := rows.Scan(&meta.rowID, &meta.workspaceID, &meta.rawID, &meta.updatedAt,
			&meta.itemCount, &meta.maxPosition); err != nil {
			return nil, fmt.Errorf("scanning changed omnigent conversation: %w", err)
		}
		metas = append(metas, meta)
	}
	return metas, rows.Err()
}

func omnigentMatches(
	container string, schema omnigentSchema, metas []omnigentMeta,
) []sourceset.MultiSessionMatch {
	matches := make([]sourceset.MultiSessionMatch, 0, len(metas))
	seen := make(map[string]struct{}, len(metas))
	for _, meta := range metas {
		key := meta.member().key()
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		matches = append(matches, sourceset.MultiSessionMatch{
			Path: parser.VirtualSourcePath(container, key), Container: container, MemberID: key,
		})
	}
	return matches
}

func (t *omnigentChangeTracker) restoreCachedContainer(
	ctx context.Context, container string,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	t.mu.Lock()
	_, warm := t.containers[container]
	t.mu.Unlock()
	if warm {
		return false, nil
	}
	conn, err := openOmnigentDB(container)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	schema, err := detectOmnigentSchema(ctx, conn)
	if err != nil {
		if omnigentSchemaUnsupported(err) {
			// Unsupported parse outcomes are intentionally skip-cached. A
			// restart may validate that cache entry with a cold tracker; the
			// known unsupported state still proves the cached skip, but cannot
			// seed supported-schema change cursors.
			return false, nil
		}
		return false, err
	}
	conversationRowID, conversationTail, err := omnigentLatestRowIdentity(
		ctx, conn, omnigentConversationsTable, omnigentConversationIDExprs(schema),
	)
	if err != nil {
		return false, err
	}
	itemRowID, itemTail, err := omnigentLatestRowIdentity(
		ctx, conn, omnigentItemsTable, omnigentItemIDExprs(schema),
	)
	if err != nil {
		return false, err
	}
	t.mu.Lock()
	t.containers[container] = omnigentTrackedContainer{
		schema:            schema,
		conversationRowID: conversationRowID,
		conversationTail:  conversationTail,
		itemRowID:         itemRowID,
		itemTail:          itemTail,
	}
	t.mu.Unlock()
	return true, nil
}

func (t *omnigentChangeTracker) parseContainer(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
) ([]parser.ParseResult, []parser.SourceError, error) {
	results, sourceErrors, schema, metas, itemRowID, itemTail, err := omnigentParseContainerData(
		ctx, src, req,
	)
	if err != nil {
		return nil, nil, err
	}
	if len(sourceErrors) == 0 && parser.IsRegularFile(src.Container) {
		var conversationRowID int64
		var conversationTail string
		for _, meta := range metas {
			if meta.rowID > conversationRowID {
				conversationRowID = meta.rowID
				conversationTail = meta.member().key()
			}
		}
		t.mu.Lock()
		t.containers[src.Container] = omnigentTrackedContainer{
			schema:            schema,
			conversationRowID: conversationRowID,
			conversationTail:  conversationTail,
			itemRowID:         itemRowID,
			itemTail:          itemTail,
		}
		t.mu.Unlock()
	}
	return results, sourceErrors, nil
}

func omnigentMemberPresent(ctx context.Context, src sourceset.MultiSessionSource) bool {
	if src.MemberID == "" {
		return parser.IsRegularFile(src.Container)
	}
	return omnigentConversationExists(ctx, src.Container, src.MemberID)
}

func omnigentParseMember(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
) (*parser.ParseResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := openOmnigentDB(src.Container)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	schema, err := detectOmnigentSchema(ctx, conn)
	if err != nil {
		return nil, err
	}
	// A member ID that no longer parses under the detected schema is a retired
	// legacy identity; a nil result retires its archived session.
	member, err := omnigentMemberForSchema(src.MemberID)
	if err != nil {
		return nil, nil
	}
	return parseOmnigentConversationFromDB(
		ctx, conn, schema, src.Container, member, req.Machine, dbInfo,
	)
}

func omnigentParseContainerData(
	ctx context.Context, src sourceset.MultiSessionSource, req parser.ParseRequest,
) ([]parser.ParseResult, []parser.SourceError, omnigentSchema, []omnigentMeta, int64, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, omnigentSchema{}, nil, 0, "", err
	}
	dbInfo, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, omnigentSchema{}, nil, 0, "", nil
		}
		return nil, nil, omnigentSchema{}, nil, 0, "",
			fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := openOmnigentDB(src.Container)
	if err != nil {
		return nil, nil, omnigentSchema{}, nil, 0, "", err
	}
	defer conn.Close()

	schema, err := detectOmnigentSchema(ctx, conn)
	if err != nil {
		return nil, nil, omnigentSchema{}, nil, 0, "", err
	}
	metas, err := listOmnigentConversationMetas(ctx, conn, schema)
	if err != nil {
		return nil, nil, omnigentSchema{}, nil, 0, "", err
	}
	itemRowID, itemTail, err := omnigentLatestRowIdentity(
		ctx, conn, omnigentItemsTable, omnigentItemIDExprs(schema),
	)
	if err != nil {
		return nil, nil, omnigentSchema{}, nil, 0, "", err
	}
	results := make([]parser.ParseResult, 0, len(metas))
	var sourceErrors []parser.SourceError
	for i := range metas {
		if err := ctx.Err(); err != nil {
			return nil, nil, omnigentSchema{}, nil, 0, "", err
		}
		member := metas[i].member()
		result, err := parseOmnigentConversationFromDB(
			ctx, conn, schema, src.Container, member,
			req.Machine, dbInfo,
		)
		if err != nil {
			if errors.Is(err, jsonutil.ErrInvalidStrictString) {
				key := member.key()
				virtualPath := parser.VirtualSourcePath(src.Container, key)
				sourceErrors = append(sourceErrors, parser.SourceError{
					SourceKey:   virtualPath,
					DisplayPath: virtualPath,
					SessionID:   omnigentIDPrefix + key,
					Err:         err,
				})
				continue
			}
			return nil, nil, omnigentSchema{}, nil, 0, "", err
		}
		if result == nil {
			continue
		}
		results = append(results, *result)
	}
	return results, sourceErrors, schema, metas, itemRowID, itemTail, nil
}

func omnigentSchemaUnsupported(err error) bool {
	_, hasUnsupported := errors.AsType[OmnigentUnsupportedSchemaError](err)
	return hasUnsupported
}

func parseOmnigentVirtualPath(path string) (string, string, bool) {
	container, member, ok := parser.ParseVirtualSourcePathForBase(path, omnigentDBName)
	if !ok || strings.ContainsAny(member, `/\`) {
		return "", "", false
	}
	return container, member, true
}
