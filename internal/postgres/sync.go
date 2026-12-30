package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5/pgconn"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/storage"
)

type syncStateStore = storage.SyncStateStore

// handoffSyncState writes push state to the local archive and rides out a
// worker handoff. The daemon closes its archive writer while a sync worker
// runs, and a daemon push runs outside the sync lock, so a handoff can start
// during a push. A write that hits a closed writer waits for it to reopen and
// tries again.
type handoffSyncState struct{ local *archivedb.DB }

func (h handoffSyncState) GetSyncState(ctx context.Context, key string) (string, error) {
	return h.local.GetSyncState(ctx, key)
}

func (h handoffSyncState) SetSyncState(ctx context.Context, key, value string) error {
	_, err := db.RetryAcrossHandoff(ctx, h.local.DB, func() (struct{}, error) {
		return struct{}{}, h.local.SetSyncState(ctx, key, value)
	})
	return err
}

func (h handoffSyncState) GetOrCreateSyncState(
	ctx context.Context, key, defaultValue string,
) (string, error) {
	return db.RetryAcrossHandoff(ctx, h.local.DB, func() (string, error) {
		return h.local.GetOrCreateSyncState(ctx, key, defaultValue)
	})
}

// databaseSyncStateWriter writes several sync-state values in one archive
// transaction, and only while the archive's database ID is still databaseID.
type databaseSyncStateWriter interface {
	SetSyncStatesForDatabase(ctx context.Context, databaseID string, values map[string]string) error
}

func (h handoffSyncState) SetSyncStatesForDatabase(
	ctx context.Context, databaseID string, values map[string]string,
) error {
	_, err := db.RetryAcrossHandoff(ctx, h.local.DB, func() (struct{}, error) {
		return struct{}{}, h.local.SetSyncStatesForDatabase(ctx, databaseID, values)
	})
	return err
}

// syncStateBatch collects sync-state writes so a caller can commit them
// together. It is write-only.
type syncStateBatch struct{ values map[string]string }

func newSyncStateBatch() *syncStateBatch {
	return &syncStateBatch{values: make(map[string]string)}
}

var errSyncStateBatchWriteOnly = errors.New("sync state batch is write-only")

func (b *syncStateBatch) GetSyncState(context.Context, string) (string, error) {
	return "", errSyncStateBatchWriteOnly
}

func (b *syncStateBatch) SetSyncState(_ context.Context, key, value string) error {
	b.values[key] = value
	return nil
}

func (b *syncStateBatch) GetOrCreateSyncState(context.Context, string, string) (string, error) {
	return "", errSyncStateBatchWriteOnly
}

type scopedSyncStateStore struct {
	base          syncStateStore
	scope         string
	migrateLegacy bool
	migrateOnce   sync.Once
	migrateErr    error
}

func newScopedSyncStateStore(
	base syncStateStore,
	scope string,
	migrateLegacy bool,
) *scopedSyncStateStore {
	return &scopedSyncStateStore{
		base:          base,
		scope:         scope,
		migrateLegacy: migrateLegacy,
	}
}

func (s *scopedSyncStateStore) scopedKey(key string) string {
	if s.scope == "" {
		return key
	}
	return key + ":" + s.scope
}

func (s *scopedSyncStateStore) ensureMigration(ctx context.Context) error {
	if s.scope == "" || !s.migrateLegacy {
		return nil
	}
	s.migrateOnce.Do(func() {
		for _, key := range []string{
			"last_push_at",
			lastPushBoundaryStateKey,
			lastPushTargetFingerprintKey,
		} {
			scopedKey := s.scopedKey(key)
			scopedValue, err := s.base.GetSyncState(ctx, scopedKey)
			if err != nil {
				s.migrateErr = fmt.Errorf(
					"reading %s during PG sync-state migration: %w",
					scopedKey, err,
				)
				return
			}
			legacyValue, err := s.base.GetSyncState(ctx, key)
			if err != nil {
				s.migrateErr = fmt.Errorf(
					"reading legacy %s during PG sync-state migration: %w",
					key, err,
				)
				return
			}
			if legacyValue == "" {
				continue
			}
			if scopedValue == "" {
				if err := s.base.SetSyncState(ctx,
					scopedKey, legacyValue,
				); err != nil {
					s.migrateErr = fmt.Errorf(
						"writing %s during PG sync-state migration: %w",
						scopedKey, err,
					)
					return
				}
			}
			if err := s.base.SetSyncState(ctx, key, ""); err != nil {
				s.migrateErr = fmt.Errorf(
					"clearing legacy %s during PG sync-state migration: %w",
					key, err,
				)
				return
			}
		}
	})
	return s.migrateErr
}

func (s *scopedSyncStateStore) GetSyncState(ctx context.Context, key string) (string, error) {
	if err := s.ensureMigration(ctx); err != nil {
		return "", err
	}
	return s.base.GetSyncState(ctx, s.scopedKey(key))
}

func (s *scopedSyncStateStore) SetSyncState(ctx context.Context,
	key, value string,
) error {
	if err := s.ensureMigration(ctx); err != nil {
		return err
	}
	return s.base.SetSyncState(ctx, s.scopedKey(key), value)
}

func (s *scopedSyncStateStore) SetSyncStatesForDatabase(
	ctx context.Context, databaseID string, values map[string]string,
) error {
	if err := s.ensureMigration(ctx); err != nil {
		return err
	}
	writer, ok := s.base.(databaseSyncStateWriter)
	if !ok {
		return fmt.Errorf("sync state store %T cannot write in one transaction", s.base)
	}
	scoped := make(map[string]string, len(values))
	for key, value := range values {
		scoped[s.scopedKey(key)] = value
	}
	return writer.SetSyncStatesForDatabase(ctx, databaseID, scoped)
}

func (s *scopedSyncStateStore) GetOrCreateSyncState(ctx context.Context,
	key, defaultValue string,
) (string, error) {
	if err := s.ensureMigration(ctx); err != nil {
		return "", err
	}
	return s.base.GetOrCreateSyncState(ctx,
		s.scopedKey(key), defaultValue,
	)
}

// isUndefinedTable returns true when the error indicates the
// queried relation does not exist (PG SQLSTATE 42P01). We match
// only the SQLSTATE code to avoid false positives from other
// "does not exist" errors (missing columns, functions, etc.).
func isUndefinedTable(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "42P01"
}

// isTransactionConflict reports a deadlock (40P01) or serialization failure
// (40001). The database rolled the failed statement back, so running it again
// later is safe.
func isTransactionConflict(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && (pgErr.Code == "40P01" || pgErr.Code == "40001")
}

// isUndefinedColumn returns true when a query references a column
// that does not exist (PG SQLSTATE 42703).
func isUndefinedColumn(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "42703"
}

// isInsufficientPrivilege returns true when the role lacks a required
// privilege (PG SQLSTATE 42501) — e.g. a restricted push role that cannot
// create vector tables in a schema provisioned by a privileged role.
func isInsufficientPrivilege(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "42501"
}

// Sync manages push-only sync from local SQLite to a remote
// PostgreSQL database.
type Sync struct {
	pg                     *sql.DB
	local                  *archivedb.DB
	syncState              syncStateStore
	aliasBackfillState     syncStateStore
	machine                string
	schema                 string
	targetFingerprint      string
	syncStateTarget        string
	migrateLegacySyncState bool

	// archiveID caches this local archive's stable identifier, populated at
	// the top of Push and stamped onto every pushed session's
	// source_archive_id column.
	archiveID string
	// databaseGeneration identifies the exact local database generation that
	// produced each pushed session and its identity snapshot.
	databaseGeneration string
	// removals is the count under removalsPrefix that this push knows of.
	removals string
	// fullVectorSessions holds PushOptions.FullVectorSessions for the push
	// in progress.
	fullVectorSessions map[string]struct{}

	// Project filtering for push scope.
	projects        []string
	excludeProjects []string

	// vectorSource, when set, supplies the local vectors.db active generation
	// pushed as a phase at the end of Push. Nil disables the phase.
	vectorSource storage.VectorPushSource
	// recipePrivilegeLogged limits the notice that this writer cannot
	// publish embedding recipes to once per Sync.
	recipePrivilegeLogged bool
	// afterVectorApply is a full/scoped post-apply test hook.
	afterVectorApply func()
	// beforeVectorWitnessRecord is a generation-wide pre-witness test hook.
	beforeVectorWitnessRecord func()
	// afterVectorGenerationLookup is a scoped-promotion test hook.
	afterVectorGenerationLookup func()
	// afterScopedVectorApply is a scoped-retry test hook.
	afterScopedVectorApply func()

	// fullRun tracks the running full push's progress; nil outside one.
	fullRun *fullPushRunTracker
	// incRun tracks committed sessions during an incremental push; nil on full pushes.
	incRun *incrementalPushTracker
	// fullRunCheckpointInterval, when positive, replaces
	// fullPushRunCheckpointInterval.
	fullRunCheckpointInterval time.Duration
	// fullRunSaveTimeout, when positive, replaces
	// defaultFullRunSaveTimeout.
	fullRunSaveTimeout time.Duration
	// pushBatchSize, when positive, replaces the session batch size.
	pushBatchSize int
	// pushBatchRetryMaxTries, when positive, overrides the transient
	// connection retry budget for a push batch.
	pushBatchRetryMaxTries int
	// pushBatchRetryMaxElapsed, when positive, overrides the transient
	// connection elapsed-time retry budget for a push batch.
	pushBatchRetryMaxElapsed time.Duration
	// pushBatchRetryBackoff, when non-nil, overrides the backoff policy used
	// between transient connection retries in tests.
	pushBatchRetryBackoff func() backoff.BackOff
	// sequentialExistingSessions, a test hook, writes existing sessions one
	// statement at a time instead of using existingSessionBatch.
	sequentialExistingSessions bool
	// beforeExistingSessionBatch is a test hook called after a chunk's
	// existing metadata-only sessions are chosen and before their batched
	// writes are sent.
	beforeExistingSessionBatch func()
	// afterPushBatch is a test hook called after each session batch.
	afterPushBatch func()
	// afterMessagePage is a test hook called after each copied message page.
	afterMessagePage func()
	// sequentialNewSessions, a test hook, writes new sessions one statement
	// at a time, as sessions PostgreSQL already has are written.
	sequentialNewSessions bool
	// beforeNewSessionBatch is a test hook called after a chunk's new
	// sessions are chosen and before their batched writes are sent.
	beforeNewSessionBatch func()
	// afterMessageSnapshot is a test hook called once a session push has
	// opened its local message snapshot.
	afterMessageSnapshot func()

	closeOnce sync.Once
	closeErr  error

	schemaMu               sync.Mutex
	schemaDone             bool
	deferredContentIndexes bool
}

func (s *Sync) effectiveSyncState() syncStateStore {
	if s.syncState != nil {
		return s.syncState
	}
	return handoffSyncState{s.local}
}

func (s *Sync) aliasBackfillSyncStateOrDefault() syncStateStore {
	if s.aliasBackfillState != nil {
		return s.aliasBackfillState
	}
	return s.effectiveSyncState()
}

// New creates a Sync instance and verifies the PG connection.
// The machine name must not be "local", which is reserved as the
// SQLite sentinel for sessions that originated on this machine.
// When allowInsecure is true, non-loopback connections without TLS
// produce a warning instead of failing.
func New(
	ctx context.Context, pgURL, schema string, local *archivedb.DB,
	machine string, allowInsecure bool,
	opts storage.PusherOptions,
) (*Sync, error) {
	if pgURL == "" {
		return nil, errors.New("postgres URL is required")
	}
	if machine == "" {
		return nil, errors.New("machine name must not be empty")
	}
	if machine == "local" {
		return nil, fmt.Errorf(
			"machine name %q is reserved; "+
				"choose a different pg.machine_name",
			machine,
		)
	}
	if local == nil {
		return nil, errors.New("local db is required")
	}
	if err := storage.ValidateProjectFilters(
		opts.Projects,
		opts.ExcludeProjects,
	); err != nil {
		return nil, err
	}
	projects := projectdb.ProjectFilterNames(opts.Projects)
	excludeProjects := projectdb.ProjectFilterNames(opts.ExcludeProjects)

	pg, err := Open(ctx, pgURL, schema, allowInsecure)
	if err != nil {
		return nil, err
	}
	if err = RejectHostedPush(ctx, pg); err != nil {
		pg.Close()
		return nil, err
	}
	targetFingerprint, err := pgTargetFingerprint(pgURL, schema)
	if err != nil {
		pg.Close()
		return nil, fmt.Errorf(
			"computing pg target fingerprint: %w", err,
		)
	}
	syncStateScope := pushSyncStateScope(
		opts.SyncStateTarget,
		projects,
		excludeProjects,
	)
	aliasBackfillStateScope := opts.SyncStateTarget
	migrateLegacySyncState := opts.MigrateLegacySyncState &&
		!hasProjectFilter(projects, excludeProjects)

	return &Sync{
		pg:    pg,
		local: local,
		syncState: newScopedSyncStateStore(
			handoffSyncState{local},
			syncStateScope,
			migrateLegacySyncState,
		),
		aliasBackfillState: newScopedSyncStateStore(
			handoffSyncState{local},
			aliasBackfillStateScope,
			false,
		),
		machine:                machine,
		schema:                 schema,
		targetFingerprint:      targetFingerprint,
		syncStateTarget:        syncStateScope,
		migrateLegacySyncState: migrateLegacySyncState,
		projects:               projects,
		excludeProjects:        excludeProjects,
		vectorSource:           opts.VectorSource,
	}, nil
}

func hasProjectFilter(projects, excludeProjects []string) bool {
	return len(projects) > 0 || len(excludeProjects) > 0
}

func pushSyncStateScope(
	target string,
	projects, excludeProjects []string,
) string {
	if !hasProjectFilter(projects, excludeProjects) {
		return target
	}

	includeValues := normalizeProjectFilterValues(projects)
	excludeValues := normalizeProjectFilterValues(excludeProjects)

	sum := sha256.New()
	writeSyncScopeField(sum, "target")
	writeSyncScopeField(sum, target)
	writeSyncScopeField(sum, "include")
	writeSyncScopeField(sum, strconv.Itoa(len(includeValues)))
	for _, value := range includeValues {
		writeSyncScopeField(sum, value)
	}
	writeSyncScopeField(sum, "exclude")
	writeSyncScopeField(sum, strconv.Itoa(len(excludeValues)))
	for _, value := range excludeValues {
		writeSyncScopeField(sum, value)
	}
	fingerprint := hex.EncodeToString(sum.Sum(nil)[:8])
	if target == "" {
		return "project-filter:" + fingerprint
	}
	return target + ":project-filter:" + fingerprint
}

func normalizeProjectFilterValues(values []string) []string {
	out := append([]string{}, projectdb.ProjectFilterNames(values)...)
	sort.Strings(out)
	return slicesCompact(out)
}

func slicesCompact(values []string) []string {
	if len(values) == 0 {
		return values
	}
	write := 1
	for _, value := range values[1:] {
		if value == values[write-1] {
			continue
		}
		values[write] = value
		write++
	}
	return values[:write]
}

func writeSyncScopeField(sum interface{ Write([]byte) (int, error) }, value string) {
	_, _ = fmt.Fprintf(sum, "%d:", len(value))
	_, _ = sum.Write([]byte(value))
}

// isFiltered reports whether push scope is restricted by
// project include/exclude filters.
func (s *Sync) isFiltered() bool {
	return hasProjectFilter(s.projects, s.excludeProjects)
}

// DB returns the underlying PostgreSQL connection pool.
func (s *Sync) DB() *sql.DB { return s.pg }

// Close closes the PostgreSQL connection pool.
// Callers must ensure no Push operations are in-flight
// before calling Close; otherwise those operations will fail
// with connection errors.
func (s *Sync) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.pg.Close()
	})
	return s.closeErr
}

// EnsureSchema creates the schema and tables in PG if they
// don't already exist. It also marks the schema as initialized
// so subsequent Push calls skip redundant checks.
func (s *Sync) EnsureSchema(ctx context.Context) error {
	s.schemaMu.Lock()
	defer s.schemaMu.Unlock()
	return s.ensureSchemaLocked(ctx)
}

func (s *Sync) ensureSchemaLocked(ctx context.Context) error {
	if !s.schemaDone && s.schemaUnchangedSinceEnsuredLocked(ctx) {
		// Another machine may have pushed rows in a newer format without
		// changing the schema, so the version check still runs first.
		if err := CheckDataVersionCompat(ctx, s.pg); err != nil {
			return err
		}
		// Pushes since this process prepared the schema can leave rows the
		// repairs fix, such as sessions awaiting the automation audit, so a
		// new Sync still runs them. Only the schema probes and DDL are
		// skipped.
		if err := runSchemaDataRepairsPG(ctx, s.pg); err != nil {
			return err
		}
		s.schemaDone = true
		return nil
	}
	if s.schemaDone {
		// An older binary can push messages without usage counters between
		// this Sync's pushes, so the fill runs on every check, not only at
		// schema setup. A schema dropped since setup has nothing to fill;
		// push's marker check notices the reset and sets the schema up again.
		if _, err := fillMessageUsageCountersPG(ctx, s.pg); err != nil && !isUndefinedTable(err) {
			return err
		}
		return nil
	}
	if err := CheckDataVersionCompat(ctx, s.pg); err != nil {
		return err
	}
	if pushSchemaCurrent(ctx, s.pg) {
		// Optional setup that fails, such as for a missing privilege, leaves
		// the schema unrecorded so a later Sync tries it again.
		optional := ensureKeywordIndexes(ctx, s.pg, s.schema)
		if err := createMissingPreparationIndexesPG(ctx, s.pg); err != nil {
			if !isInsufficientPrivilege(err) {
				return err
			}
			optional = false
			log.Printf("pg schema: preparation indexes unavailable, insufficient privilege: %v", err)
		}
		if err := widenTokenColumnsPG(ctx, s.pg); err != nil {
			if !isInsufficientPrivilege(err) {
				return err
			}
			optional = false
			log.Printf("pg schema: token counters stay 32-bit, insufficient privilege: %v", err)
		}
		// Skip general index and column maintenance, and run correctness
		// repairs so is_automated and token-coverage flags stay current.
		// The one-time automation tracking installation still takes an
		// exclusive sessions lock, blocking reads and writes until commit.
		if err := runSchemaDataRepairsPG(ctx, s.pg); err != nil {
			return err
		}
		optional = ensureUsageChangeJournalPG(ctx, s.pg) && optional
		optional = ensureFrustrationCountsPG(ctx, s.pg) && optional
		// pushSchemaCurrent predates the vector tables, so a schema
		// created before this feature is "current" yet lacks them; a
		// plain post-upgrade pg push would never create them. Run the
		// same best-effort vector setup the full EnsureSchema path does
		// (schema.go), once per Sync via the schemaDone memo. Failure
		// leaves semantic search unavailable but must not fail the push.
		if _, err := ensureVectorBaseSchemaPG(ctx, s.pg); err != nil {
			optional = false
			log.Printf("pg schema: vector schema setup failed: %v", err)
		}
		// A restricted push role may lack CREATE on a schema that a
		// privileged role provisioned. Raw custody is server-side only,
		// so skip it here rather than failing every push; the full
		// EnsureSchema bootstrap path still requires it.
		if err := ensureRawIngestSchemaPG(ctx, s.pg); err != nil {
			if !isInsufficientPrivilege(err) {
				return err
			}
			optional = false
			log.Printf("pg schema: raw custody schema skipped, insufficient privilege: %v", err)
		}
		s.schemaDone = true
		if optional {
			s.recordEnsuredSchemaLocked(ctx)
		}
		return nil
	}
	optional, err := ensureSchemaPG(ctx, s.pg, s.schema, &s.deferredContentIndexes)
	if err != nil {
		return err
	}
	s.schemaDone = true
	if optional {
		s.recordEnsuredSchemaLocked(ctx)
	}
	return nil
}

// Status returns sync status information.
// Sync state reads (last_push_at) are non-fatal because these
// are informational watermarks stored in SQLite. PG query
// failures are fatal because they indicate a connectivity
// problem that the caller needs to know about.
func (s *Sync) Status(
	ctx context.Context,
) (SyncStatus, error) {
	lastPush, err := ReadLastPushAt(ctx,
		s.local, s.syncStateTarget, nil, nil,
		s.migrateLegacySyncState,
	)
	if err != nil {
		log.Printf(
			"warning: reading last_push_at: %v", err,
		)
		lastPush = ""
	}

	return readStatus(ctx, s.pg, s.machine, lastPush)
}

// ReadStatus reads PostgreSQL status without requiring a local SQLite sync
// handle. Callers pass any local last-push watermark they want displayed.
func ReadStatus(
	ctx context.Context,
	pgURL, schema, machine string,
	allowInsecure bool,
	lastPush string,
) (SyncStatus, error) {
	if machine == "" {
		return SyncStatus{}, errors.New("machine name must not be empty")
	}
	if machine == "local" {
		return SyncStatus{}, fmt.Errorf(
			"machine name %q is reserved; "+
				"choose a different pg.machine_name",
			machine,
		)
	}
	pg, err := Open(ctx, pgURL, schema, allowInsecure)
	if err != nil {
		return SyncStatus{}, err
	}
	defer pg.Close()
	return readStatus(ctx, pg, machine, lastPush)
}

func readStatus(
	ctx context.Context,
	pg *sql.DB,
	machine string,
	lastPush string,
) (SyncStatus, error) {
	var pgSessions int
	err := pg.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sessions",
	).Scan(&pgSessions)
	if err != nil {
		if isUndefinedTable(err) {
			return SyncStatus{
				Machine:    machine,
				LastPushAt: lastPush,
			}, nil
		}
		return SyncStatus{}, fmt.Errorf(
			"counting pg sessions: %w", err,
		)
	}

	var pgMessages int
	err = pg.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM messages",
	).Scan(&pgMessages)
	if err != nil {
		if isUndefinedTable(err) {
			return SyncStatus{
				Machine:    machine,
				LastPushAt: lastPush,
				PGSessions: pgSessions,
			}, nil
		}
		return SyncStatus{}, fmt.Errorf(
			"counting pg messages: %w", err,
		)
	}

	return SyncStatus{
		Machine:    machine,
		LastPushAt: lastPush,
		PGSessions: pgSessions,
		PGMessages: pgMessages,
	}, nil
}

func ReadLastPushAt(ctx context.Context,
	local storage.SyncStateStore,
	target string,
	projects, excludeProjects []string,
	migrateLegacy bool,
) (string, error) {
	if local == nil {
		return "", errors.New("local sync state is required")
	}
	scope := pushSyncStateScope(target, projects, excludeProjects)
	if scope == "" {
		return local.GetSyncState(ctx, "last_push_at")
	}
	store := newScopedSyncStateStore(
		local,
		scope,
		false,
	)
	lastPush, err := store.GetSyncState(ctx, "last_push_at")
	if err != nil {
		return "", err
	}
	if lastPush != "" ||
		!migrateLegacy ||
		hasProjectFilter(projects, excludeProjects) {
		return lastPush, nil
	}
	return local.GetSyncState(ctx, "last_push_at")
}

// SyncStatus holds summary information about the sync state.
type SyncStatus struct {
	Machine    string `json:"machine"`
	LastPushAt string `json:"last_push_at"`
	PGSessions int    `json:"pg_sessions"`
	PGMessages int    `json:"pg_messages"`
}
