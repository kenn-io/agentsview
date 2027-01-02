package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/storage"
)

// Sync pushes the SQLite archive into one ClickHouse mirror. Push is
// one-way: it never reads content back into SQLite.
type Sync struct {
	target          Target
	local           *archivedb.DB
	machine         string
	rawProjects     []string
	projects        []string
	excludeProjects []string
	// vectorSource, when non-nil, enables the vector push phase.
	vectorSource storage.VectorPushSource
	// sessionBatchSize is how many sessions share one set of insert blocks
	// and delete statements. Zero selects sessionPushBatchSize.
	sessionBatchSize int

	connMu sync.Mutex
	conn   *sql.DB
	// schemaDone memoizes EnsureSchema for this Sync.
	schemaDone bool
	// schemaKey names the mirror database in ensuredSchemas.
	schemaKey string

	// archiveID caches the local archive identity stamped on every pushed
	// session row and used to scope the mirror's push cursor.
	archiveID string

	// pricer prices the current push's session batches with the catalog
	// snapshot syncUsagePrices loaded.
	pricer *usagePricer

	// genAI is the parsed GenAI pricing row of the document the mirror held
	// at this Sync's last pricing sync. The pricer uses it instead of reading
	// the document back, and repeated pushes reuse it until the document
	// changes.
	genAI *genAIPricingCache

	// fullRunRecorded reports that the current push recorded its full push
	// run, so a later failure can resume it.
	fullRunRecorded bool

	// usageWritten reports that the current push wrote or deleted usage
	// snapshots, wrote or dropped price records, or wrote the pricing
	// digest: the inputs of the prepared usage stamp. A push that changed
	// none of them skips the prepared usage check; see
	// preparedUsageRebuildDue.
	usageWritten bool
	// pinsWritten reports that the current push inserted pinned_messages rows
	// during dependent writes so curation refresh reconciles even if those pins
	// are removed locally before the final curation pass.
	pinsWritten bool
	// evictedVectorSessions records per-generation session IDs whose
	// vector_push_state rows were deleted by deleteMirrorSessions during the
	// current push so pushVectors reports them in SessionsEvicted without
	// double-counting.
	evictedVectorSessions map[string]map[string]struct{}
	// runGuard tracks the active full_push_run metadata state observed or
	// recorded by the current push so overlapping pushes detect supersession
	// before mutating deletions, curation, or progress metadata.
	runGuard *fullPushRunGuard
	// cutoffGuard tracks the archive's startup last_push_cutoff metadata state
	// so overlapping incremental deletions detect when a newer push already
	// completed and advanced progress past a restored session.
	cutoffGuard *metadataMatchGuard
	// pushVersion is the version allocated at the start of the active push,
	// before selecting deletion candidates, so overlapping deletions cannot
	// outrank sessions restored after candidate selection.
	pushVersion uint64
	// preparedUsageSpacing is how long after the last prepared usage refresh
	// a push waits before it starts another for rows alone; see
	// chPreparedUsageRefreshSpacing. Tests that need a refresh on every push
	// set it to zero.
	preparedUsageSpacing time.Duration

	// unownedPruned records that this Sync already removed this machine's
	// mirror sessions without an archive id that the archive no longer
	// holds. Pushes always record their archive, so no new ones appear.
	unownedPruned bool

	// hooks is nil in production; tests inject failures at push boundaries.
	hooks *pushHooks
	// vectorBatchSessions overrides the vector flush session bound when
	// positive; tests lower it to cover several flushes in one push.
	vectorBatchSessions int
	// vectorFlushKeysBytes overrides the bound on a vector flush DELETE's
	// key parameters when positive; tests set it to split flushes over the
	// native protocol too.
	vectorFlushKeysBytes int

	closeOnce sync.Once
	closeErr  error
}

// pushHooks exposes the push boundaries the consistency design depends on
// so tests can prove the recovery path without a real crash.
type pushHooks struct {
	// beforeBatchWrite runs at the start of pushSessionBatch before ownership
	// is rechecked and before any dependent rows are written.
	beforeBatchWrite func(batch []db.Session) error
	// beforeSessionRows runs after a batch's dependent rows are written and
	// its stale rows deleted, before the session rows (and fingerprints)
	// land.
	beforeSessionRows func(batch []db.Session) error
	// beforeSnapshotInsert runs immediately before usage snapshot and session
	// row insertion, after pre-publication ownership checks have passed.
	beforeSnapshotInsert func(batch []db.Session) error
	// afterSnapshotInsert runs after usage_session_snapshots insertion and
	// before sessions insertion.
	afterSnapshotInsert func(batch []db.Session) error
	// afterSessionInsert runs after sessions insertion and before post-write
	// ownership and message-count verification.
	afterSessionInsert func(batch []db.Session) error
	// beforePostPubMessageCount runs after post-publication mirror metadata is
	// read and before message counts are verified.
	beforePostPubMessageCount func(batch []db.Session) error
	// beforeDeleteMirrorSessions runs right before deleteMirrorSessions issues
	// its conditional DELETE mutations.
	beforeDeleteMirrorSessions func(ids []string) error
	// beforeDeleteSessionRows runs after deleteMirrorSessions removes dependent
	// rows and before it deletes sessions and usage_session_snapshots.
	beforeDeleteSessionRows func(ids []string) error
	// afterStartupMetaRead runs right after reading startup sync_metadata and
	// before verifying that full_push_run stayed stable during startup.
	afterStartupMetaRead func() error
	// beforeFullRunRecord runs immediately before a new full push publishes its
	// full_push_run marker.
	beforeFullRunRecord func() error
	// beforeCompletionMetadata runs after the final supersession check and
	// immediately before writing completion sync_metadata.
	beforeCompletionMetadata func() error
	// beforeRetainedCommitLinksInsert runs after replaceRetainedCommitLinks
	// checks supersession and immediately before inserting new rows.
	beforeRetainedCommitLinksInsert func() error
	// afterRetainedCommitLinksInsert runs after replaceRetainedCommitLinks
	// inserts new rows and before it deletes older rows.
	afterRetainedCommitLinksInsert func() error
	// beforeMetadataPublish runs before publishing project identity
	// observations or worktree mappings.
	beforeMetadataPublish func() error
	// beforeCuration runs after session publication and before curation refresh.
	beforeCuration func() error
	// beforeCurationInsert runs after refreshCurationIfChanged marks curation
	// incomplete and before replaceCuration inserts star/pin rows.
	beforeCurationInsert func() error
	// afterCurationInsert runs after replaceCuration inserts stars/pins and
	// before it removes older rows or updates curation metadata.
	afterCurationInsert func() error
	// beforeVectorFlush runs inside flushVectorBatch before inserting vector
	// documents or chunks.
	beforeVectorFlush func(sessionIDs []string) error
	// afterVectorInsert runs inside flushVectorBatch after inserting vector
	// documents and chunks and before deleting older rows.
	afterVectorInsert func(sessionIDs []string) error
	// beforeVectorState runs after a vector batch's documents and chunks are
	// written and its stale rows deleted, before its push state rows land.
	beforeVectorState func(sessionIDs []string) error
	// beforeVectorEvict runs right before evictVectorSessions executes its
	// deletion statements for a batch.
	beforeVectorEvict func(sessionIDs []string) error
	// beforeCursorUsagePosition runs after usage rows land, before their cursor.
	beforeCursorUsagePosition func() error
}

// SyncStatus summarizes a mirror from its own metadata.
type SyncStatus struct {
	Machine         string `json:"machine"`
	LastPushAt      string `json:"last_push_at"`
	LastPushMachine string `json:"last_push_machine"`
	Scope           string `json:"scope"`
	SchemaVersion   int    `json:"schema_version"`
	DataVersion     int    `json:"data_version"`
	Sessions        int    `json:"clickhouse_sessions"`
	Messages        int    `json:"clickhouse_messages"`
	// SchemaMissing reports that the mirror database or tables do not exist
	// yet; every count is zero.
	SchemaMissing bool `json:"schema_missing,omitempty"`
}

// New connects to target's mirror database and prepares a push. When the
// mirror database does not exist yet, New still verifies server reachability
// and leaves database creation to EnsureSchema.
func New(
	ctx context.Context, target Target, local *archivedb.DB, machine string,
	opts storage.PusherOptions,
) (*Sync, error) {
	if local == nil {
		return nil, errors.New("clickhouse sync requires a local archive")
	}
	schemaKey, err := schemaCacheKey(target)
	if err != nil {
		return nil, err
	}
	archiveID, err := local.GetArchiveID(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading local archive id: %w", err)
	}
	if archiveID == "" {
		return nil, errors.New("local archive has no archive id")
	}
	conn, err := Open(ctx, target)
	if err != nil {
		if !isUnknownDatabaseError(err) {
			return nil, err
		}
		// The server answered with UNKNOWN_DATABASE, proving reachability and
		// authentication; EnsureSchema creates the mirror database.
		ensuredSchemas.Delete(schemaKey)
		conn = nil
	}
	rawProjects := nonBlankProjectNames(opts.Projects)
	return &Sync{
		target:          target,
		local:           local,
		machine:         machine,
		rawProjects:     rawProjects,
		projects:        clickhouseProjectFilterNames(opts.Projects),
		excludeProjects: clickhouseProjectFilterNames(opts.ExcludeProjects),
		vectorSource:    opts.VectorSource,
		conn:            conn,
		archiveID:       archiveID,
		schemaKey:       schemaKey,

		preparedUsageSpacing: chPreparedUsageRefreshSpacing,
	}, nil
}

// nonBlankProjectNames drops empty or whitespace-only entries while preserving
// exact nonblank project labels verbatim.
func nonBlankProjectNames(names []string) []string {
	var out []string
	for _, name := range names {
		if strings.TrimSpace(name) != "" {
			out = append(out, name)
		}
	}
	return out
}

func clickhouseProjectFilterNames(names []string) []string {
	return projectdb.ProjectFilterNames(nonBlankProjectNames(names))
}

// EnsureSchema creates the mirror database and tables and opens the
// connection every later call uses, reusing the connection New opened when
// the mirror database already existed. When this process already ensured the
// mirror and its tables have not changed since, it skips DDL; see
// ensuredSchemas.
func (s *Sync) EnsureSchema(ctx context.Context) error {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.schemaDone && s.conn != nil {
		return nil
	}
	if _, ok := ensuredSchemas.Load(s.schemaKey); ok && s.conn == nil {
		// The database may be gone since; creating it needs the full path.
		if conn, err := Open(ctx, s.target); err == nil {
			s.conn = conn
		} else {
			ensuredSchemas.Delete(s.schemaKey)
		}
	}
	if s.conn != nil && schemaUnchangedSinceEnsured(ctx, s.conn, s.schemaKey) {
		s.schemaDone = true
		return nil
	}
	if s.conn != nil {
		if err := EnsureSchemaOn(ctx, s.conn); err != nil {
			if !isUnknownDatabaseError(err) {
				ensuredSchemas.Delete(s.schemaKey)
				return err
			}
			// The mirror database disappeared after connect; recreate it below.
			_ = s.conn.Close()
			s.conn = nil
			ensuredSchemas.Delete(s.schemaKey)
		}
	}
	if s.conn == nil {
		conn, err := ensureSchemaOpen(ctx, s.target)
		if err != nil {
			ensuredSchemas.Delete(s.schemaKey)
			return err
		}
		s.conn = conn
	}
	recorded, err := recordEnsuredSchema(ctx, s.conn, s.schemaKey)
	if err != nil {
		return err
	}
	// A pending snapshot rebuild leaves the schema unrecorded, and this Sync
	// checks again too, since a watcher reuses it for every push.
	s.schemaDone = recorded
	return nil
}

// forgetEnsuredSchema makes the next EnsureSchema on this Sync, or on any
// later Sync in this process, check the mirror's tables again. A watcher
// keeps one Sync across pushes, so the shared record alone would not reach
// it.
func (s *Sync) forgetEnsuredSchema() {
	ensuredSchemas.Delete(s.schemaKey)
	s.connMu.Lock()
	s.schemaDone = false
	s.connMu.Unlock()
}

// Close releases the mirror connection.
func (s *Sync) Close() error {
	s.closeOnce.Do(func() {
		s.connMu.Lock()
		defer s.connMu.Unlock()
		if s.conn != nil {
			s.closeErr = s.conn.Close()
			s.conn = nil
		}
	})
	return s.closeErr
}

// Push runs one push. full forces every in-scope session to be rewritten.
func (s *Sync) Push(
	ctx context.Context, full bool, onProgress func(storage.PushProgress),
) (storage.PushResult, error) {
	return s.PushWithOptions(ctx, storage.PushOptions{Full: full, RewriteUnchanged: full}, onProgress)
}

func (s *Sync) isFiltered() bool {
	return len(s.projects) > 0 || len(s.excludeProjects) > 0
}

func (s *Sync) scopeString() string {
	return projectdb.CanonicalPushScope(s.projects, s.excludeProjects)
}

// Status reads this archive's push state and the mirror's row counts.
func (s *Sync) Status(ctx context.Context) (SyncStatus, error) {
	return ReadStatus(ctx, s.target, s.machine, s.archiveID, s.projects, s.excludeProjects)
}

// ReadStatus reads a mirror's status without needing the local archive
// beyond its archive id. A missing database or schema reports
// SchemaMissing instead of failing.
func ReadStatus(
	ctx context.Context, target Target, machine, archiveID string,
	projects, exclude []string,
) (SyncStatus, error) {
	status := SyncStatus{Machine: machine}
	conn, err := Open(ctx, target)
	if err != nil {
		if isMissingTableError(err) {
			status.SchemaMissing = true
			return status, nil
		}
		return status, err
	}
	defer conn.Close()
	meta, err := readMetadata(ctx, conn,
		schemaVersionKey, sourceDataVersionKey,
		archiveMetadataKey(lastPushAtKeyBase, archiveID),
		archiveMetadataKey(lastPushMachineKeyBase, archiveID),
		archiveMetadataKey(pushScopeKeyBase, archiveID),
	)
	if err != nil {
		if isMissingTableError(err) {
			status.SchemaMissing = true
			return status, nil
		}
		return status, err
	}
	status.SchemaVersion, _ = strconv.Atoi(meta[schemaVersionKey])
	status.DataVersion, _ = strconv.Atoi(meta[sourceDataVersionKey])
	status.LastPushAt = meta[archiveMetadataKey(lastPushAtKeyBase, archiveID)]
	status.LastPushMachine = meta[archiveMetadataKey(lastPushMachineKeyBase, archiveID)]
	status.Scope = meta[archiveMetadataKey(pushScopeKeyBase, archiveID)]
	sessionSQL := `SELECT COUNT(*) FROM sessions`
	messageSQL := `SELECT COUNT(*) FROM messages`
	var sessionArgs, messageArgs []any
	if pred, args := statusProjectPredicate(
		clickhouseProjectFilterNames(projects), clickhouseProjectFilterNames(exclude),
	); pred != "" {
		sessionSQL += " WHERE " + pred
		messageSQL += " WHERE session_id IN (SELECT id FROM sessions WHERE " + pred + ")"
		sessionArgs = args
		messageArgs = args
	}
	if err := conn.QueryRowContext(ctx, sessionSQL, sessionArgs...).Scan(&status.Sessions); err != nil {
		return status, fmt.Errorf("counting clickhouse sessions: %w", err)
	}
	if err := conn.QueryRowContext(ctx, messageSQL, messageArgs...).Scan(&status.Messages); err != nil {
		return status, fmt.Errorf("counting clickhouse messages: %w", err)
	}
	return status, nil
}

func statusProjectPredicate(projects, exclude []string) (string, []any) {
	switch {
	case len(projects) > 0:
		ph, args := statusInPlaceholders(projects)
		return "project IN (" + ph + ")", args
	case len(exclude) > 0:
		ph, args := statusInPlaceholders(exclude)
		return "project NOT IN (" + ph + ")", args
	default:
		return "", nil
	}
}

func statusInPlaceholders(values []string) (string, []any) {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(values)), ","), args
}
