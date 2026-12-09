package db

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	archiveMetadataDatabaseIDKey              = "database_id"
	archiveMetadataArchiveIDKey               = "archive_id"
	archiveMetadataArchiveSaltKey             = "archive_salt"
	archiveMetadataProjectIdentityRevisionKey = "project_identity_publication_revision"
)

// ProjectIdentityPublicationRevision is an O(1) change token for the complete
// local identity publication. SQLite triggers advance it whenever an aggregate
// observation or immutable session snapshot changes.
func (db *DB) ProjectIdentityPublicationRevision(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var raw string
	err := db.getReader().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataProjectIdentityRevisionKey,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading project identity publication revision: %w", err)
	}
	revision, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || revision < 0 {
		return 0, fmt.Errorf("invalid project identity publication revision %q", raw)
	}
	return revision, nil
}

// ProjectIdentityObservationKey identifies one aggregate observation row in a
// downstream publication. SourceArchiveID is supplied by the publisher.
type ProjectIdentityObservationKey struct {
	Project   string
	Machine   string
	RootPath  string
	GitRemote string
}

// SessionProjectIdentitySnapshotKey identifies one immutable snapshot that a
// downstream publication must remove.
type SessionProjectIdentitySnapshotKey struct {
	SessionID string
	Project   string
}

// ProjectIdentityPublicationDelta contains current rows and durable tombstones
// whose latest local change falls inside one publication revision window.
type ProjectIdentityPublicationDelta struct {
	Observations       []export.ProjectIdentityObservation
	ObservationDeletes []ProjectIdentityObservationKey
	Snapshots          []export.ProjectIdentityObservation
	SnapshotDeletes    []SessionProjectIdentitySnapshotKey
}

// LoadProjectIdentityPublicationDelta returns the compact identity changes in
// (afterRevision, throughRevision]. Project filters apply to current rows and
// aggregate-observation tombstones. Snapshot tombstones remain unfiltered
// because current rows are scoped by the owning session project while their
// deletion journal retains the immutable snapshot project. Destinations decide
// whether a tombstone applies from their resident rows or publication owners.
func (db *DB) LoadProjectIdentityPublicationDelta(
	ctx context.Context,
	afterRevision, throughRevision int64,
	projects, excludeProjects []string,
) (ProjectIdentityPublicationDelta, error) {
	var delta ProjectIdentityPublicationDelta
	if ctx == nil {
		ctx = context.Background()
	}
	if afterRevision < 0 || throughRevision < afterRevision {
		return delta, fmt.Errorf(
			"invalid project identity publication window (%d, %d]",
			afterRevision, throughRevision,
		)
	}
	if afterRevision == throughRevision {
		return delta, nil
	}

	where, args := projectIdentityPublicationChangeWhere(
		"c", "c.project", afterRevision, throughRevision,
		projects, excludeProjects,
	)
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT o.source_archive_id, o.source_archive_salt,
			o.project, o.machine, o.root_path, o.git_remote, o.git_remote_name,
			o.repository_path, o.worktree_name, o.worktree_root_path,
			o.worktree_relationship, o.checkout_state, o.git_branch,
			o.remote_resolution, o.remote_candidate_count, o.observed_at,
			o.normalized_remote, o.key_source, o.key
		FROM project_identity_observation_changes c
		JOIN project_identity_observations o
		  ON o.project = c.project AND o.machine = c.machine
		 AND o.root_path = c.root_path AND o.git_remote = c.git_remote
		`+where+` AND c.deleted = 0
		ORDER BY c.project, c.machine, c.root_path, c.git_remote`, args...)
	if err != nil {
		return delta, fmt.Errorf("listing changed project identity observations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		var observedAt string
		if err := rows.Scan(
			&obs.SourceArchiveID, &obs.SourceArchiveSalt,
			&obs.Project, &obs.Machine, &obs.RootPath, &obs.GitRemote,
			&obs.GitRemoteName, &obs.RepositoryPath, &obs.WorktreeName,
			&obs.WorktreeRootPath, &obs.WorktreeRelationship, &obs.CheckoutState,
			&obs.GitBranch, &obs.RemoteResolution, &obs.RemoteCandidateCount,
			&observedAt, &obs.NormalizedRemote, &obs.KeySource, &obs.Key,
		); err != nil {
			rows.Close()
			return delta, fmt.Errorf("scanning changed project identity observation: %w", err)
		}
		obs.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
		if err != nil {
			rows.Close()
			return delta, fmt.Errorf("parsing changed project identity timestamp: %w", err)
		}
		delta.Observations = append(delta.Observations, obs)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return delta, fmt.Errorf("iterating changed project identity observations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return delta, fmt.Errorf("closing changed project identity observations: %w", err)
	}

	rows, err = db.getReader().QueryContext(ctx, `
		SELECT c.project, c.machine, c.root_path, c.git_remote
		FROM project_identity_observation_changes c
		`+where+` AND c.deleted = 1
		ORDER BY c.project, c.machine, c.root_path, c.git_remote`, args...)
	if err != nil {
		return delta, fmt.Errorf("listing project identity observation tombstones: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key ProjectIdentityObservationKey
		if err := rows.Scan(
			&key.Project, &key.Machine, &key.RootPath, &key.GitRemote,
		); err != nil {
			rows.Close()
			return delta, fmt.Errorf("scanning project identity observation tombstone: %w", err)
		}
		delta.ObservationDeletes = append(delta.ObservationDeletes, key)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return delta, fmt.Errorf("iterating project identity observation tombstones: %w", err)
	}
	if err := rows.Close(); err != nil {
		return delta, fmt.Errorf("closing project identity observation tombstones: %w", err)
	}

	snapshotWhere, snapshotArgs := projectIdentityPublicationChangeWhere(
		"c", "owner.project", afterRevision, throughRevision,
		projects, excludeProjects,
	)
	rows, err = db.getReader().QueryContext(ctx, `
		SELECT s.session_id, s.project, s.machine, s.root_path, s.git_remote,
			s.git_remote_name, s.repository_path, s.worktree_name,
			s.worktree_root_path, s.worktree_relationship, s.checkout_state,
			s.git_branch, s.remote_resolution, s.remote_candidate_count,
			s.observed_at, s.normalized_remote, s.key_source, s.key
		FROM session_project_identity_snapshot_changes c
		JOIN session_project_identity_snapshots s
		  ON s.session_id = c.session_id AND s.project = c.project
		JOIN sessions owner
		  ON owner.id = s.session_id AND owner.deleted_at IS NULL
		`+snapshotWhere+` AND c.deleted = 0
		  AND (TRIM(s.key_source) != '' OR TRIM(s.worktree_root_path) != '')
		ORDER BY c.session_id, c.project`, snapshotArgs...)
	if err != nil {
		return delta, fmt.Errorf("listing changed session project identity snapshots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var snapshot export.ProjectIdentityObservation
		var observedAt string
		if err := rows.Scan(
			&snapshot.SessionID, &snapshot.Project, &snapshot.Machine,
			&snapshot.RootPath, &snapshot.GitRemote, &snapshot.GitRemoteName,
			&snapshot.RepositoryPath, &snapshot.WorktreeName,
			&snapshot.WorktreeRootPath, &snapshot.WorktreeRelationship,
			&snapshot.CheckoutState, &snapshot.GitBranch,
			&snapshot.RemoteResolution, &snapshot.RemoteCandidateCount,
			&observedAt, &snapshot.NormalizedRemote,
			&snapshot.KeySource, &snapshot.Key,
		); err != nil {
			rows.Close()
			return delta, fmt.Errorf("scanning changed session project identity snapshot: %w", err)
		}
		snapshot.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
		if err != nil {
			rows.Close()
			return delta, fmt.Errorf("parsing changed session identity timestamp: %w", err)
		}
		delta.Snapshots = append(delta.Snapshots, snapshot)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return delta, fmt.Errorf("iterating changed session project identity snapshots: %w", err)
	}
	if err := rows.Close(); err != nil {
		return delta, fmt.Errorf("closing changed session project identity snapshots: %w", err)
	}

	tombstoneWhere, tombstoneArgs := projectIdentityPublicationChangeWhere(
		"c", "c.project", afterRevision, throughRevision,
		nil, nil,
	)
	rows, err = db.getReader().QueryContext(ctx, `
		SELECT c.session_id, c.project
		FROM session_project_identity_snapshot_changes c
		`+tombstoneWhere+` AND c.deleted = 1
		ORDER BY c.session_id, c.project`, tombstoneArgs...)
	if err != nil {
		return delta, fmt.Errorf("listing session project identity snapshot tombstones: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key SessionProjectIdentitySnapshotKey
		if err := rows.Scan(&key.SessionID, &key.Project); err != nil {
			return delta, fmt.Errorf("scanning session project identity snapshot tombstone: %w", err)
		}
		delta.SnapshotDeletes = append(delta.SnapshotDeletes, key)
	}
	if err := rows.Err(); err != nil {
		return delta, fmt.Errorf("iterating session project identity snapshot tombstones: %w", err)
	}
	return delta, nil
}

func projectIdentityPublicationChangeWhere(
	revisionAlias string,
	projectExpression string,
	afterRevision, throughRevision int64,
	projects, excludeProjects []string,
) (string, []any) {
	where := "WHERE " + revisionAlias + ".revision > ? AND " +
		revisionAlias + ".revision <= ?"
	args := []any{afterRevision, throughRevision}
	appendProjects := func(values []string, negate bool) {
		if len(values) == 0 {
			return
		}
		placeholders := make([]string, len(values))
		for i, value := range values {
			placeholders[i] = "?"
			args = append(args, value)
		}
		op := " IN "
		if negate {
			op = " NOT IN "
		}
		where += " AND " + projectExpression + op +
			"(" + strings.Join(placeholders, ",") + ")"
	}
	appendProjects(projects, false)
	appendProjects(excludeProjects, true)
	return where, args
}

var (
	ErrDatabaseIDMissing  = errors.New("database id is missing")
	ErrArchiveIDMissing   = errors.New("archive id is missing")
	ErrArchiveSaltMissing = errors.New("archive salt is missing")
	ErrArchiveSaltInvalid = errors.New("archive salt is invalid")
)

func validateArchiveSalt(salt string) (string, error) {
	salt = strings.TrimSpace(salt)
	if salt == "" {
		return "", ErrArchiveSaltMissing
	}
	decoded, err := hex.DecodeString(salt)
	if err != nil || len(decoded) != 32 || salt != strings.ToLower(salt) {
		return "", fmt.Errorf("%w: expected 64 lowercase hexadecimal characters",
			ErrArchiveSaltInvalid)
	}
	return salt, nil
}

// CopyArchiveIdentityFrom preserves the logical archive identity in a fresh
// resync database before any session is parsed. The database ID is deliberately
// not copied because it identifies the new physical generation.
func (db *DB) CopyArchiveIdentityFrom(ctx context.Context, sourcePath string) error {
	db.mu.Lock()
	defer db.mu.Unlock()

	conn, err := db.getWriter().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring archive identity connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS identity_source", sourcePath); err != nil {
		return fmt.Errorf("attaching archive identity source: %w", err)
	}
	defer func() {
		_, _ = execWithoutCancel(ctx, conn, "DETACH DATABASE identity_source")
	}()

	type metadataRow struct {
		value     string
		createdAt string
		updatedAt string
	}
	metadata := make(map[string]metadataRow, 3)
	// A rebuilt archive stays as cold or active as the archive it replaces.
	rows, err := conn.QueryContext(ctx, `
		SELECT key, value, created_at, updated_at
		FROM identity_source.archive_metadata
		WHERE key IN (?, ?, ?)`,
		archiveMetadataArchiveIDKey, archiveMetadataArchiveSaltKey, conversationExportInitializedKey,
	)
	if err != nil {
		return fmt.Errorf("reading archive identity source: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var row metadataRow
		if err := rows.Scan(&key, &row.value, &row.createdAt, &row.updatedAt); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning archive identity source: %w", err)
		}
		metadata[key] = row
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating archive identity source: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing archive identity source rows: %w", err)
	}
	if strings.TrimSpace(metadata[archiveMetadataArchiveIDKey].value) == "" {
		return ErrArchiveIDMissing
	}
	if _, err := validateArchiveSalt(
		metadata[archiveMetadataArchiveSaltKey].value,
	); err != nil {
		return err
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning archive identity copy: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, key := range []string{
		archiveMetadataArchiveIDKey,
		archiveMetadataArchiveSaltKey,
		conversationExportInitializedKey,
	} {
		row, ok := metadata[key]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO archive_metadata (key, value, created_at, updated_at)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value = excluded.value,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at`,
			key, row.value, row.createdAt, row.updatedAt,
		); err != nil {
			return fmt.Errorf("copying archive identity %s: %w", key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing archive identity copy: %w", err)
	}

	for _, key := range []string{
		archiveMetadataArchiveIDKey,
		archiveMetadataArchiveSaltKey,
	} {
		var persisted string
		if err := conn.QueryRowContext(ctx,
			`SELECT value FROM archive_metadata WHERE key = ?`, key,
		).Scan(&persisted); err != nil {
			return fmt.Errorf("verifying archive identity %s: %w", key, err)
		}
		if persisted != metadata[key].value {
			return fmt.Errorf("verifying archive identity %s: value mismatch", key)
		}
	}
	return nil
}

func (db *DB) GetDatabaseID(ctx context.Context) (string, error) {
	if db.usageSource != nil {
		// Every capture refreshes this identity and every prepared window
		// compares it with its capture, so a changed source is retried.
		if id := db.usageSourceDatabaseID.Load(); id != nil {
			return *id, nil
		}
		probe, err := db.usageSource.CaptureUsage(ctx, UsageSourceRequest{IDs: &[]string{}})
		if err == nil && probe.DatabaseID != "" {
			if !db.usageSourceDatabaseID.CompareAndSwap(nil, &probe.DatabaseID) {
				return *db.usageSourceDatabaseID.Load(), nil
			}
		}
		return probe.DatabaseID, err
	}
	id, _, err := db.databaseIDAndUsagePricingRevision(ctx)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", ErrDatabaseIDMissing
	}
	return id, nil
}

func (db *DB) databaseIDAndUsagePricingRevision(ctx context.Context) (string, int64, error) {
	return databaseIDAndUsagePricingRevisionFrom(ctx, db.getReader())
}

func databaseIDAndUsagePricingRevisionFrom(ctx context.Context, conn interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
},
) (string, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var id string
	var pricingRevision int64
	err := conn.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT value FROM archive_metadata WHERE key = ?), ''),
		COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?), 0)`,
		archiveMetadataDatabaseIDKey, archiveMetadataUsagePricingRevisionKey,
	).Scan(&id, &pricingRevision)
	if err != nil {
		return "", 0, fmt.Errorf("reading database id: %w", err)
	}
	id = strings.TrimSpace(id)
	return id, pricingRevision, nil
}

func (db *DB) GetOrCreateDatabaseID(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := db.GetDatabaseID(ctx)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, ErrDatabaseIDMissing) {
		return "", err
	}
	if err := db.requireWritable(); err != nil {
		return "", ErrDatabaseIDMissing
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	err = db.getWriter().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataDatabaseIDKey,
	).Scan(&id)
	if err == nil && strings.TrimSpace(id) != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading database id: %w", err)
	}
	id, err = newUUIDv4()
	if err != nil {
		return "", err
	}
	if _, err := db.getWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE trim(archive_metadata.value) = ''`,
		archiveMetadataDatabaseIDKey, id,
	); err != nil {
		return "", fmt.Errorf("creating database id: %w", err)
	}
	var persisted string
	if err := db.getWriter().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataDatabaseIDKey,
	).Scan(&persisted); err != nil {
		return "", fmt.Errorf("rereading database id: %w", err)
	}
	return persisted, nil
}

func (db *DB) GetArchiveID(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var id string
	err := db.getReader().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataArchiveIDKey,
	).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrArchiveIDMissing
		}
		return "", fmt.Errorf("reading archive id: %w", err)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", ErrArchiveIDMissing
	}
	return id, nil
}

func (db *DB) GetOrCreateArchiveID(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := db.GetArchiveID(ctx)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, ErrArchiveIDMissing) {
		return "", err
	}
	if err := db.requireWritable(); err != nil {
		return "", ErrArchiveIDMissing
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	err = db.getWriter().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataArchiveIDKey,
	).Scan(&id)
	if err == nil && strings.TrimSpace(id) != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading archive id: %w", err)
	}
	id, err = newUUIDv4()
	if err != nil {
		return "", err
	}
	if _, err := db.getWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE trim(archive_metadata.value) = ''`,
		archiveMetadataArchiveIDKey, id,
	); err != nil {
		return "", fmt.Errorf("creating archive id: %w", err)
	}
	var persisted string
	if err := db.getWriter().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataArchiveIDKey,
	).Scan(&persisted); err != nil {
		return "", fmt.Errorf("rereading archive id: %w", err)
	}
	return persisted, nil
}

func (db *DB) GetArchiveSalt(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var salt string
	err := db.getReader().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataArchiveSaltKey,
	).Scan(&salt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrArchiveSaltMissing
		}
		return "", fmt.Errorf("reading archive salt: %w", err)
	}
	return validateArchiveSalt(salt)
}

func (db *DB) GetOrCreateArchiveSalt(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	salt, err := db.GetArchiveSalt(ctx)
	if err == nil {
		return salt, nil
	}
	if !errors.Is(err, ErrArchiveSaltMissing) {
		return "", err
	}
	if err := db.requireWritable(); err != nil {
		return "", ErrArchiveSaltMissing
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	err = db.getWriter().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		archiveMetadataArchiveSaltKey,
	).Scan(&salt)
	if err == nil && strings.TrimSpace(salt) != "" {
		return validateArchiveSalt(salt)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading archive salt: %w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generating archive salt: %w", err)
	}
	salt = hex.EncodeToString(random)
	if _, err := db.getWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE trim(archive_metadata.value) = ''`,
		archiveMetadataArchiveSaltKey, salt,
	); err != nil {
		return "", fmt.Errorf("creating archive salt: %w", err)
	}
	return salt, nil
}

func (db *DB) SetDatabaseIDForTest(ctx context.Context, id string) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("database id is required")
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	_, err := db.getWriter().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		archiveMetadataDatabaseIDKey, id,
	)
	if err != nil {
		return fmt.Errorf("setting database id: %w", err)
	}
	return nil
}

func (db *DB) SetArchiveIdentityForTest(ctx context.Context, id, salt string) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	salt = strings.TrimSpace(salt)
	if id == "" || salt == "" {
		return errors.New("archive id and salt are required")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	for key, value := range map[string]string{
		archiveMetadataArchiveIDKey: id, archiveMetadataArchiveSaltKey: salt,
	} {
		if _, err := db.getWriter().ExecContext(ctx, `
			INSERT INTO archive_metadata (key, value)
			VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value,
				updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
			key, value,
		); err != nil {
			return fmt.Errorf("setting archive identity: %w", err)
		}
	}
	return nil
}

func (db *DB) UpsertProjectIdentityObservation(
	ctx context.Context,
	obs export.ProjectIdentityObservation,
) error {
	_, err := db.upsertProjectIdentityObservationWithSnapshotProject(
		ctx, obs, obs.Project, false,
	)
	return err
}

// UpsertProjectIdentityObservationWithSnapshotProject publishes current
// aggregate evidence while preserving a separately labelled parser-time
// snapshot. Only the project label may differ, so both rows retain identical
// source evidence. An empty snapshot project preserves the aggregate and
// leaves any snapshot unchanged; session insertion paths use the state-aware
// variant below to remove only their newly created trigger fallback.
func (db *DB) UpsertProjectIdentityObservationWithSnapshotProject(
	ctx context.Context,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
) error {
	_, err := db.upsertProjectIdentityObservationWithSnapshotProject(
		ctx, obs, snapshotProject, true,
	)
	return err
}

// UpsertProjectIdentityObservationWithSnapshotProjectApplied behaves like
// UpsertProjectIdentityObservationWithSnapshotProject and reports false when a
// stale live observation was skipped because a newer remote is already stored.
func (db *DB) UpsertProjectIdentityObservationWithSnapshotProjectApplied(
	ctx context.Context,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
) (bool, error) {
	return db.upsertProjectIdentityObservationWithSnapshotProject(
		ctx, obs, snapshotProject, true,
	)
}

func (db *DB) upsertProjectIdentityObservationWithSnapshotProject(
	ctx context.Context,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	allowSnapshotProjectCorrection bool,
) (bool, error) {
	if err := db.requireWritable(); err != nil {
		return false, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	obs, err := normalizeProjectIdentityObservation(obs)
	if err != nil {
		return false, err
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("beginning project identity observation upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	applied, _, err := db.upsertProjectIdentityObservationWithSnapshotProjectTxContext(
		ctx, tx, obs, snapshotProject, false, allowSnapshotProjectCorrection, false,
	)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing project identity observation upsert: %w", err)
	}
	return applied, nil
}

// UpsertSessionWithProjectIdentity atomically writes the current session and
// aggregate identity while preserving parser-time snapshot evidence. The
// transaction-local insert result permits removal of only the fallback created
// by this session write.
func (db *DB) UpsertSessionWithProjectIdentity(ctx context.Context,
	s Session,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
) error {
	_, err := db.upsertSessionWithProjectIdentity(ctx,
		s, obs, snapshotProject, true,
	)
	return err
}

// UpsertSessionPendingContentWithProjectIdentity atomically updates a session
// and its parser-time project identity without reviving a source-missing
// tombstone. The returned bool reports whether retained content must be
// replaced before the caller makes the session visible again.
func (db *DB) UpsertSessionPendingContentWithProjectIdentity(ctx context.Context,
	s Session,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
) (bool, error) {
	result, err := db.upsertSessionWithProjectIdentity(ctx,
		s, obs, snapshotProject, false,
	)
	return result.sourceMissing, err
}

func (db *DB) upsertSessionWithProjectIdentity(ctx context.Context,
	s Session,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	reviveSourceMissing bool,
) (sessionUpsertResult, error) {
	s = db.sessionForStorage(s)
	if err := db.requireWritable(); err != nil {
		return sessionUpsertResult{}, err
	}
	if strings.TrimSpace(s.ID) == "" {
		return sessionUpsertResult{}, errors.New("session id is required")
	}
	normalized, err := normalizeProjectIdentityObservation(obs)
	if err != nil {
		return sessionUpsertResult{}, err
	}
	if normalized.SessionID == "" {
		return sessionUpsertResult{},
			errors.New("identity observation session id is required")
	}
	if normalized.SessionID != s.ID {
		return sessionUpsertResult{}, fmt.Errorf(
			"identity observation session id %q does not match session id %q",
			normalized.SessionID, s.ID,
		)
	}
	obs = normalized
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return sessionUpsertResult{},
			fmt.Errorf("beginning session identity upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.checkArchiveSessionProvenanceTx(ctx, tx, SessionBatchWrite{Session: s}); err != nil {
		return sessionUpsertResult{}, err
	}

	result, err := upsertSessionExec(
		ctx,
		tx.ExecContext,
		func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		s,
		reviveSourceMissing,
	)
	if err != nil {
		return sessionUpsertResult{}, err
	}
	if result.structuredPRLinksChanged && !db.usageOnlyStorage() {
		if err := refreshSessionPromptPRLinksTx(ctx, tx, s.ID); err != nil {
			return result, err
		}
	}
	if db.usageOnlyStorage() {
		if err := settleUsageOnlySessionTx(tx, s.ID); err != nil {
			return sessionUpsertResult{}, err
		}
	}
	reconcilePairs := map[projectMachineKey]struct{}{}
	if obs.Project != "" {
		if _, _, err := db.upsertProjectIdentityObservationWithSnapshotProjectDeferredTxContext(
			ctx, tx, obs, snapshotProject, result.inserted, true, s.RecordedProject, reconcilePairs,
		); err != nil {
			return sessionUpsertResult{}, err
		}
	}
	if !result.inserted && result.previousProject != result.currentProject {
		if err := reconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, s.ID,
			[]string{result.previousProject, result.currentProject},
		); err != nil {
			return sessionUpsertResult{}, err
		}
		if prev := strings.TrimSpace(result.previousProject); prev != "" {
			reconcilePairs[projectMachineKey{project: prev, machine: s.Machine}] = struct{}{}
		}
		if curr := strings.TrimSpace(result.currentProject); curr != "" {
			reconcilePairs[projectMachineKey{project: curr, machine: s.Machine}] = struct{}{}
		}
	}
	if err := db.reconcileProjectMachineSetTx(ctx, tx, reconcilePairs); err != nil {
		return sessionUpsertResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return sessionUpsertResult{},
			fmt.Errorf("committing session identity upsert: %w", err)
	}
	return result, nil
}

func (db *DB) upsertProjectIdentityObservationTxContext(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) error {
	_, _, err := db.upsertProjectIdentityObservationWithSnapshotProjectTxContext(
		ctx, tx, obs, obs.Project, false, false, false,
	)
	return err
}

type liveTouchPromotion struct {
	obs            export.ProjectIdentityObservation
	matchRemote    bool
	onlyRemote     string
	fromLiveUpdate bool
	fromRemote     string
}

func (db *DB) upsertProjectIdentityObservationWithSnapshotProjectTxContext(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	sessionInserted bool,
	allowSnapshotProjectCorrection bool,
	recordedProject bool,
) (bool, *liveTouchPromotion, error) {
	return db.upsertProjectIdentityObservationWithSnapshotProjectDeferredTxContext(
		ctx, tx, obs, snapshotProject, sessionInserted,
		allowSnapshotProjectCorrection, recordedProject, nil,
	)
}

func (db *DB) upsertProjectIdentityObservationWithSnapshotProjectDeferredTxContext(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	sessionInserted bool,
	allowSnapshotProjectCorrection bool,
	recordedProject bool,
	deferredReconcile map[projectMachineKey]struct{},
) (bool, *liveTouchPromotion, error) {
	normalized, err := normalizeProjectIdentityObservation(obs)
	if err != nil {
		return false, nil, err
	}
	if !recordedProject {
		normalized, err = db.attributeRepositoryObservationTx(ctx, tx, normalized, snapshotProject)
		if err != nil {
			return false, nil, err
		}
	}
	adopted := false
	if newer, err := findNewerLiveCheckoutRemoteTx(ctx, tx, normalized); err != nil {
		return false, nil, err
	} else if newer != nil {
		// Reject stale overwrites of existing snapshots. If a brand-new local
		// session arrives from a stale cache, adopt the checkout's newer live
		// remote so it does not stay unknown or reinsert superseded aggregates.
		var hasSnap int
		snapErr := tx.QueryRowContext(ctx,
			`SELECT 1 FROM session_project_identity_snapshots
			 WHERE session_id = ? AND (remote_resolution != ? OR key != '')`,
			normalized.SessionID, export.ProjectResolutionUnknown,
		).Scan(&hasSnap)
		if snapErr == nil {
			canonical := normalized
			canonical.GitRemote = newer.gitRemote
			canonical.GitRemoteName = newer.gitRemoteName
			canonical.ObservedAt = newer.observedAt
			canonical.NormalizedRemote = ""
			canonical.KeySource = ""
			canonical.Key = ""
			canonical, err = normalizeProjectIdentityObservation(canonical)
			if err != nil {
				return false, nil, err
			}
			return false, &liveTouchPromotion{
				obs:         canonical,
				matchRemote: true,
				onlyRemote:  normalized.NormalizedRemote,
			}, nil
		}
		if !errors.Is(snapErr, sql.ErrNoRows) {
			return false, nil, fmt.Errorf("checking existing snapshot before stale rejection: %w", snapErr)
		}
		normalized.GitRemote = newer.gitRemote
		normalized.GitRemoteName = newer.gitRemoteName
		normalized.ObservedAt = newer.observedAt
		normalized.NormalizedRemote = ""
		normalized.KeySource = ""
		normalized.Key = ""
		normalized, err = normalizeProjectIdentityObservation(normalized)
		if err != nil {
			return false, nil, err
		}
		adopted = true
	}
	staleMissing := false
	if isDeletedWorktreeInheritanceCandidate(normalized) && !normalized.SourceRecorded {
		newerPresent, presentAt, err := db.hasNewerPresentCheckoutEvidenceTx(
			ctx, tx, normalized.Machine, normalized.RootPath, normalized.ObservedAt,
		)
		if err != nil {
			return false, nil, err
		}
		if newerPresent {
			normalized.CheckoutMissing = false
			normalized.CheckoutPresent = true
			normalized.ObservedAt = presentAt
			staleMissing = true
		}
	}
	var inherited bool
	if deferredReconcile != nil {
		if isDeletedWorktreeInheritanceCandidate(normalized) {
			if proj := strings.TrimSpace(normalized.Project); proj != "" {
				if mach := strings.TrimSpace(normalized.Machine); mach != "" {
					deferredReconcile[projectMachineKey{project: proj, machine: mach}] = struct{}{}
				}
			}
		}
	} else {
		normalized, inherited, err = db.resolveDeletedWorktreeRemoteTx(ctx, tx, normalized)
		if err != nil {
			return false, nil, err
		}
	}
	var checkoutChanged, checkoutStale bool
	if !inherited {
		checkoutChanged, checkoutStale, err = upsertProjectIdentityCheckoutTx(ctx, tx, normalized)
		if err != nil {
			return false, nil, err
		}
	}
	var aggChanged bool
	if !checkoutStale {
		aggChanged, err = upsertProjectIdentityObservationExec(
			ctx, tx,
			func(ctx context.Context, query string, args ...any) rowScanner {
				return tx.QueryRowContext(ctx, query, args...)
			},
			normalized, inherited,
		)
		if err != nil {
			return false, nil, err
		}
	}
	promoted, err := writeSessionProjectIdentitySnapshotExec(
		ctx, tx,
		func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		normalized, snapshotProject, sessionInserted,
		allowSnapshotProjectCorrection, inherited, !checkoutStale,
	)
	if err != nil {
		return false, nil, err
	}
	if promoted == nil && adopted {
		promoted = &liveTouchPromotion{obs: normalized}
	}
	if !inherited && !checkoutStale && !staleMissing && normalized.SourceArchiveID == "" &&
		normalized.CheckoutPresent && normalized.Machine != "" && normalized.RootPath != "" {
		if err := db.retractInheritedSiblingsForPresentCheckoutTx(ctx, tx, normalized); err != nil {
			return false, nil, err
		}
	}
	if !inherited && !checkoutStale && normalized.SourceArchiveID == "" &&
		normalized.RemoteResolution != export.ProjectResolutionUnknown &&
		(checkoutChanged || aggChanged || (promoted != nil && promoted.fromLiveUpdate)) {
		mach := strings.TrimSpace(normalized.Machine)
		if mach != "" {
			affected := map[projectMachineKey]struct{}{}
			if proj := strings.TrimSpace(normalized.Project); proj != "" {
				affected[projectMachineKey{project: proj, machine: mach}] = struct{}{}
			}
			if checkoutChanged || (promoted != nil && promoted.fromLiveUpdate) {
				if checkoutKey := checkoutKeyForObservation(normalized); checkoutKey != "" {
					linkedProjects, linkErr := projectsReferencingCheckoutTx(ctx, tx, mach, checkoutKey)
					if linkErr != nil {
						return false, nil, linkErr
					}
					for _, proj := range linkedProjects {
						affected[projectMachineKey{project: proj, machine: mach}] = struct{}{}
					}
				}
			}
			if deferredReconcile != nil {
				for key := range affected {
					deferredReconcile[key] = struct{}{}
				}
			} else if err := db.reconcileProjectMachineSetTx(ctx, tx, affected); err != nil {
				return false, nil, err
			}
		}
	}
	return true, promoted, nil
}

type newerLiveCheckoutRemote struct {
	gitRemote        string
	gitRemoteName    string
	normalizedRemote string
	observedAt       time.Time
}

// findNewerLiveCheckoutRemoteTx checks the latest live snapshot per checkout
// column (one indexed LIMIT 1 seek each, without filtering by remote so
// unchanged-remote observations never scan history) and returns the newest
// remote when a strictly newer live observation already established a
// different one.
func findNewerLiveCheckoutRemoteTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) (*newerLiveCheckoutRemote, error) {
	if obs.SourceArchiveID != "" || obs.SourceRecorded || obs.OriginImported ||
		obs.GitRemote == "" || obs.GitRemoteName == "" ||
		obs.RemoteResolution != export.ProjectResolutionResolved ||
		obs.ObservedAt.IsZero() {
		return nil, nil
	}
	fetchLatest := func(query string, matchPath string) (*newerLiveCheckoutRemote, error) {
		if matchPath == "" {
			return nil, nil
		}
		var observedAtStr, gitRemote, gitRemoteName, normalizedRemote string
		err := tx.QueryRowContext(ctx, query, obs.Machine, matchPath).Scan(
			&observedAtStr, &gitRemote, &gitRemoteName, &normalizedRemote,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("checking live checkout freshness: %w", err)
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, observedAtStr); parseErr == nil {
			return &newerLiveCheckoutRemote{
				gitRemote:        gitRemote,
				gitRemoteName:    gitRemoteName,
				normalizedRemote: normalizedRemote,
				observedAt:       t,
			}, nil
		}
		return nil, nil
	}
	best, err := fetchLatest(`
		SELECT snap.observed_at, snap.git_remote, snap.git_remote_name, snap.normalized_remote
		FROM session_project_identity_snapshots snap
		WHERE snap.machine = ? AND snap.root_path = ? AND snap.root_path != ''
		  AND snap.recorded_git_remote = '' AND snap.remote_inherited = 0
		  AND snap.remote_resolution = 'resolved'
		  AND snap.git_remote != ''
		  AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = snap.session_id AND s.deleted_at IS NULL)
		ORDER BY snap.observed_at DESC LIMIT 1`, obs.RootPath)
	if err != nil {
		return nil, err
	}
	repoLatest, err := fetchLatest(`
		SELECT snap.observed_at, snap.git_remote, snap.git_remote_name, snap.normalized_remote
		FROM session_project_identity_snapshots snap
		WHERE snap.machine = ? AND snap.repository_path = ? AND snap.repository_path != ''
		  AND snap.recorded_git_remote = '' AND snap.remote_inherited = 0
		  AND snap.remote_resolution = 'resolved'
		  AND snap.git_remote != ''
		  AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = snap.session_id AND s.deleted_at IS NULL)
		ORDER BY snap.observed_at DESC LIMIT 1`, obs.RepositoryPath)
	if err != nil {
		return nil, err
	}
	if repoLatest != nil && (best == nil || repoLatest.observedAt.After(best.observedAt)) {
		best = repoLatest
	}
	if best != nil && best.normalizedRemote != obs.NormalizedRemote && obs.ObservedAt.Before(best.observedAt) {
		return best, nil
	}
	return nil, nil
}

func isLiveGitCheckoutObservation(obs export.ProjectIdentityObservation) bool {
	if obs.SourceRecorded || obs.SourceArchiveID != "" {
		return false
	}
	if obs.RemoteResolution != export.ProjectResolutionResolved &&
		obs.RemoteResolution != export.ProjectResolutionAmbiguous {
		return false
	}
	return obs.RepositoryPath != "" ||
		obs.WorktreeRelationship == export.WorktreeMain ||
		obs.WorktreeRelationship == export.WorktreeLinked
}

func checkoutKeyForObservation(obs export.ProjectIdentityObservation) string {
	if obs.RepositoryPath != "" {
		return obs.RepositoryPath
	}
	return obs.RootPath
}

// upsertProjectIdentityCheckoutTx persists the newest verified live state for
// a local Git checkout so remote removals survive across transactions and
// rebuilds, and older cached observations cannot overwrite newer checkout state.
func upsertProjectIdentityCheckoutTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) (changed bool, stale bool, err error) {
	if !isLiveGitCheckoutObservation(obs) {
		return false, false, nil
	}
	checkoutKey := checkoutKeyForObservation(obs)
	if checkoutKey == "" || obs.Machine == "" {
		return false, false, nil
	}
	var existingRemote, existingNormalized, existingObservedAt string
	var existingResolution export.ProjectResolution
	err = tx.QueryRowContext(ctx, `
		SELECT git_remote, normalized_remote, remote_resolution, observed_at
		FROM project_identity_checkouts
		WHERE machine = ? AND checkout_path = ?`,
		obs.Machine, checkoutKey,
	).Scan(&existingRemote, &existingNormalized, &existingResolution, &existingObservedAt)
	if err == nil {
		existingTime, parseErr := time.Parse(time.RFC3339Nano, existingObservedAt)
		if parseErr == nil && existingTime.After(obs.ObservedAt) {
			return false, true, nil
		}
		sameState := existingResolution == obs.RemoteResolution &&
			existingNormalized == obs.NormalizedRemote &&
			(existingRemote == "") == (obs.GitRemote == "")
		if parseErr == nil && existingTime.Equal(obs.ObservedAt) && sameState {
			return false, false, nil
		}
		changed = !sameState
	} else if errors.Is(err, sql.ErrNoRows) {
		changed = true
	} else {
		return false, false, fmt.Errorf("reading project identity checkout state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO project_identity_checkouts (
			machine, checkout_path, git_remote, normalized_remote,
			remote_resolution, observed_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(machine, checkout_path) DO UPDATE SET
			git_remote = excluded.git_remote,
			normalized_remote = excluded.normalized_remote,
			remote_resolution = excluded.remote_resolution,
			observed_at = excluded.observed_at`,
		obs.Machine, checkoutKey, obs.GitRemote, obs.NormalizedRemote,
		obs.RemoteResolution, obs.ObservedAt.UTC().Format(time.RFC3339Nano),
	); err != nil {
		return false, false, fmt.Errorf("upserting project identity checkout state: %w", err)
	}
	return changed, false, nil
}

func projectsReferencingCheckoutTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, checkoutKey string,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.project
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE snap.machine = ? AND snap.root_path = ?
		  AND s.deleted_at IS NULL AND s.project != ''
		UNION
		SELECT s.project
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE snap.machine = ? AND snap.repository_path = ?
		  AND s.deleted_at IS NULL AND s.project != ''
		UNION
		SELECT project
		FROM project_identity_observations
		WHERE machine = ? AND (root_path = ? OR repository_path = ?)
		  AND project != ''`,
		machine, checkoutKey,
		machine, checkoutKey,
		machine, checkoutKey, checkoutKey,
	)
	if err != nil {
		return nil, fmt.Errorf("listing projects referencing checkout: %w", err)
	}
	defer rows.Close()
	var projects []string
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, fmt.Errorf("scanning project referencing checkout: %w", err)
		}
		if trimmed := strings.TrimSpace(project); trimmed != "" {
			projects = append(projects, trimmed)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating projects referencing checkout: %w", err)
	}
	return projects, nil
}

func isDeletedWorktreeInheritanceCandidate(obs export.ProjectIdentityObservation) bool {
	return obs.SourceArchiveID == "" &&
		obs.CheckoutMissing &&
		obs.GitRemote == "" &&
		obs.RemoteResolution == export.ProjectResolutionUnknown &&
		obs.RootPath != "" &&
		obs.RepositoryPath == ""
}

// resolveDeletedWorktreeRemoteTx inherits an unambiguous git remote for a
// deleted ephemeral worktree whose checkout disappeared before inspection,
// when the same (project, machine) already has authoritative remote evidence
// and no conflicting remotes or remote-less repositories.
func (db *DB) resolveDeletedWorktreeRemoteTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) (export.ProjectIdentityObservation, bool, error) {
	if !isDeletedWorktreeInheritanceCandidate(obs) {
		return obs, false, nil
	}
	eligible, err := db.isInheritedWorktreeEligibleTx(
		ctx, tx, obs.Machine, obs.RootPath, obs.Project, obs.Project,
	)
	if err != nil || !eligible {
		return obs, false, err
	}
	gitRemote, ok, err := db.unambiguousRemoteForProjectMachineTx(ctx, tx, obs.Project, obs.Machine)
	if err != nil || !ok {
		return obs, false, err
	}
	upgraded, err := applyInheritedWorktreeRemote(obs, gitRemote)
	return upgraded, err == nil, err
}

func (db *DB) isInheritedWorktreeEligibleTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, rootPath, originalProject, effectiveProject string,
) (bool, error) {
	if isEphemeralWorktreePath(rootPath) {
		return true, nil
	}
	return db.matchesActiveWorktreeMappingTx(
		ctx, tx, machine, rootPath, originalProject, effectiveProject,
	)
}

func applyInheritedWorktreeRemote(
	obs export.ProjectIdentityObservation,
	gitRemote string,
) (export.ProjectIdentityObservation, error) {
	obs.GitRemote = gitRemote
	obs.GitRemoteName = ""
	obs.RemoteResolution = export.ProjectResolutionResolved
	obs.RemoteCandidateCount = 1
	if obs.WorktreeRelationship == "" || obs.WorktreeRelationship == export.WorktreeUnknown {
		obs.WorktreeRelationship = export.WorktreeLinked
	}
	return normalizeProjectIdentityObservation(obs)
}

func retractInheritedWorktreeRemote(
	obs export.ProjectIdentityObservation,
) (export.ProjectIdentityObservation, error) {
	obs.GitRemote = ""
	obs.GitRemoteName = ""
	obs.NormalizedRemote = ""
	obs.RemoteResolution = export.ProjectResolutionUnknown
	obs.RemoteCandidateCount = 0
	obs.CheckoutMissing = true
	if obs.RepositoryPath == "" {
		obs.WorktreeRelationship = export.WorktreeUnknown
	}
	return normalizeProjectIdentityObservation(obs)
}

type inheritedWorktreeCandidate struct {
	obs       export.ProjectIdentityObservation
	inherited bool
}

type projectMachineKey struct {
	project string
	machine string
}

func (db *DB) reconcileProjectMachineSetTx(
	ctx context.Context,
	tx *sql.Tx,
	pairs map[projectMachineKey]struct{},
) error {
	if len(pairs) == 0 {
		return nil
	}
	sorted := slices.SortedFunc(maps.Keys(pairs), func(a, b projectMachineKey) int {
		if c := strings.Compare(a.project, b.project); c != 0 {
			return c
		}
		return strings.Compare(a.machine, b.machine)
	})
	for _, pair := range sorted {
		if err := db.reconcileInheritedWorktreeIdentitiesTx(
			ctx, tx, pair.project, pair.machine,
		); err != nil {
			return err
		}
	}
	return nil
}

// reconcileInheritedWorktreeIdentitiesTx reevaluates unknown ephemeral worktree
// rows and previously inherited rows on (project, machine) whenever
// authoritative evidence changes, upgrading, refreshing, or retracting derived
// identities while leaving directly observed and source-recorded rows intact.
func (db *DB) reconcileInheritedWorktreeIdentitiesTx(
	ctx context.Context,
	tx *sql.Tx,
	project, machine string,
) error {
	project = strings.TrimSpace(project)
	machine = strings.TrimSpace(machine)
	if project == "" || machine == "" {
		return nil
	}
	snapCandidates, err := listInheritedWorktreeSnapshotCandidatesTx(ctx, tx, project, machine)
	if err != nil {
		return err
	}
	aggOnlyCandidates, err := listInheritedWorktreeAggregateOnlyCandidatesTx(ctx, tx, project, machine)
	if err != nil {
		return err
	}
	if len(snapCandidates) == 0 && len(aggOnlyCandidates) == 0 {
		return nil
	}
	gitRemote, hasRemote, err := db.unambiguousRemoteForProjectMachineTx(
		ctx, tx, project, machine,
	)
	if err != nil {
		return err
	}
	targetNormalized := ""
	if hasRemote {
		targetNormalized, _ = export.NormalizeGitRemote(gitRemote)
	}
	queryRow := func(ctx context.Context, query string, args ...any) rowScanner {
		return tx.QueryRowContext(ctx, query, args...)
	}
	evaluate := func(candidate inheritedWorktreeCandidate) (apply bool, change bool, presentAt time.Time, err error) {
		newerPresent, seenPresentAt, presErr := db.hasNewerPresentCheckoutEvidenceTx(
			ctx, tx, candidate.obs.Machine, candidate.obs.RootPath, candidate.obs.ObservedAt,
		)
		if presErr != nil {
			return false, false, time.Time{}, presErr
		}
		if newerPresent {
			if !candidate.inherited {
				return false, false, seenPresentAt, nil
			}
			return false, true, seenPresentAt, nil
		}
		if hasRemote {
			eligible, eligErr := db.isInheritedWorktreeEligibleTx(
				ctx, tx, candidate.obs.Machine, candidate.obs.RootPath, candidate.obs.Project, project,
			)
			if eligErr != nil {
				return false, false, time.Time{}, eligErr
			}
			if eligible {
				if candidate.inherited && candidate.obs.NormalizedRemote == targetNormalized {
					return false, false, time.Time{}, nil
				}
				return true, true, time.Time{}, nil
			}
		}
		if !candidate.inherited {
			return false, false, time.Time{}, nil
		}
		return false, true, time.Time{}, nil
	}

	transform := func(obs export.ProjectIdentityObservation, apply bool, presentAt time.Time) (export.ProjectIdentityObservation, error) {
		if apply {
			return applyInheritedWorktreeRemote(obs, gitRemote)
		}
		next, err := retractInheritedWorktreeRemote(obs)
		if err != nil {
			return export.ProjectIdentityObservation{}, err
		}
		if !presentAt.IsZero() {
			next.CheckoutMissing = false
			next.CheckoutPresent = true
			next.ObservedAt = presentAt
		}
		return next, nil
	}

	type aggKey struct {
		rootPath  string
		gitRemote string
	}
	reconcileSet := map[aggKey]struct{}{}
	for _, candidate := range snapCandidates {
		apply, change, presentAt, evalErr := evaluate(candidate)
		if evalErr != nil {
			return evalErr
		}
		if !change {
			continue
		}
		next, normErr := transform(candidate.obs, apply, presentAt)
		if normErr != nil {
			return normErr
		}
		if _, err := upsertSessionProjectIdentitySnapshotExec(
			ctx, tx, queryRow, next, false, apply, false,
		); err != nil {
			return err
		}
		reconcileSet[aggKey{rootPath: candidate.obs.RootPath, gitRemote: candidate.obs.GitRemote}] = struct{}{}
		reconcileSet[aggKey{rootPath: next.RootPath, gitRemote: next.GitRemote}] = struct{}{}
	}

	// Reconcile non-empty remote keys before empty-remote fallback keys so both
	// upgrades ("" -> remote) and retractions (remote -> "") leave exact aggregates
	// while preserving independent direct aggregate-only observations.
	reconcileKeys := slices.SortedFunc(maps.Keys(reconcileSet), func(a, b aggKey) int {
		aEmpty := a.gitRemote == ""
		bEmpty := b.gitRemote == ""
		if aEmpty != bEmpty {
			if aEmpty {
				return 1
			}
			return -1
		}
		if c := strings.Compare(a.rootPath, b.rootPath); c != 0 {
			return c
		}
		return strings.Compare(a.gitRemote, b.gitRemote)
	})
	for _, key := range reconcileKeys {
		if err := reconcileInheritedAggregateKeyExec(
			ctx, tx, machine, key.rootPath, key.gitRemote, project,
		); err != nil {
			return err
		}
	}

	for _, candidate := range aggOnlyCandidates {
		apply, change, presentAt, evalErr := evaluate(candidate)
		if evalErr != nil {
			return evalErr
		}
		if !change {
			continue
		}
		if candidate.inherited {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM project_identity_observations
				WHERE project = ? AND machine = ?
				  AND root_path = ? AND git_remote = ?
				  AND remote_inherited = 1`,
				candidate.obs.Project, candidate.obs.Machine,
				candidate.obs.RootPath, candidate.obs.GitRemote,
			); err != nil {
				return fmt.Errorf("removing superseded inherited observation: %w", err)
			}
		}
		nextAggregate, normErr := transform(candidate.obs, apply, presentAt)
		if normErr != nil {
			return normErr
		}
		if _, err := upsertProjectIdentityObservationExec(
			ctx, tx, queryRow, nextAggregate, apply,
		); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) reconcileAllInheritedWorktreeIdentitiesTx(
	ctx context.Context,
	tx *sql.Tx,
) error {
	return db.reconcileInheritedWorktreeIdentitiesForMachineTx(ctx, tx, "")
}

func (db *DB) reconcileInheritedWorktreeIdentitiesForMachineTx(
	ctx context.Context,
	tx *sql.Tx,
	machine string,
) error {
	machine = strings.TrimSpace(machine)
	var rows *sql.Rows
	var err error
	if machine != "" {
		rows, err = tx.QueryContext(ctx, `
			SELECT DISTINCT project, machine
			FROM (
				SELECT s.project AS project, s.machine AS machine
				FROM session_project_identity_snapshots snap
				JOIN sessions s ON s.id = snap.session_id
				WHERE snap.machine = ?
				  AND s.deleted_at IS NULL
				  AND snap.recorded_git_remote = ''
				  AND snap.root_path != ''
				  AND (snap.remote_inherited = 1
				    OR (snap.git_remote = '' AND snap.remote_resolution = 'unknown' AND snap.remote_inherited = 0 AND snap.repository_path = '' AND snap.checkout_missing = 1))
				UNION
				SELECT project, machine
				FROM project_identity_observations
				WHERE machine = ?
				  AND source_archive_id = ''
				  AND root_path != ''
				  AND ((git_remote = '' AND remote_resolution = 'unknown' AND repository_path = '' AND checkout_missing = 1)
				    OR remote_inherited = 1)
			)`,
			machine, machine,
		)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT DISTINCT project, machine
			FROM (
				SELECT s.project AS project, s.machine AS machine
				FROM session_project_identity_snapshots snap
				JOIN sessions s ON s.id = snap.session_id
				WHERE s.deleted_at IS NULL
				  AND snap.recorded_git_remote = ''
				  AND snap.root_path != ''
				  AND (snap.remote_inherited = 1
				    OR (snap.git_remote = '' AND snap.remote_resolution = 'unknown' AND snap.remote_inherited = 0 AND snap.repository_path = '' AND snap.checkout_missing = 1))
				UNION
				SELECT project, machine
				FROM project_identity_observations
				WHERE source_archive_id = ''
				  AND root_path != ''
				  AND ((git_remote = '' AND remote_resolution = 'unknown' AND repository_path = '' AND checkout_missing = 1)
				    OR remote_inherited = 1)
			)`,
		)
	}
	if err != nil {
		return fmt.Errorf("listing project machines for worktree reconciliation: %w", err)
	}
	defer rows.Close()
	var pairs []projectMachineKey
	for rows.Next() {
		var pm projectMachineKey
		if err := rows.Scan(&pm.project, &pm.machine); err != nil {
			return fmt.Errorf("scanning project machine for worktree reconciliation: %w", err)
		}
		pairs = append(pairs, pm)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating project machines for worktree reconciliation: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing project machines for worktree reconciliation: %w", err)
	}
	for _, pm := range pairs {
		if err := db.reconcileInheritedWorktreeIdentitiesTx(
			ctx, tx, pm.project, pm.machine,
		); err != nil {
			return err
		}
	}
	return nil
}

func scanInheritedWorktreeCandidates(
	rows *sql.Rows,
	label string,
	scanDest func(*export.ProjectIdentityObservation, *string, *int, *int) []any,
) ([]inheritedWorktreeCandidate, error) {
	var candidates []inheritedWorktreeCandidate
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		var observedAt string
		var inheritedInt, missingInt int
		if err := rows.Scan(scanDest(&obs, &observedAt, &inheritedInt, &missingInt)...); err != nil {
			return nil, fmt.Errorf("scanning %s: %w", label, err)
		}
		if t, parseErr := time.Parse(time.RFC3339Nano, observedAt); parseErr == nil {
			obs.ObservedAt = t
		}
		obs.RemoteInherited = inheritedInt != 0
		obs.CheckoutMissing = missingInt > 0
		obs.CheckoutPresent = missingInt < 0
		candidates = append(candidates, inheritedWorktreeCandidate{
			obs:       obs,
			inherited: inheritedInt != 0,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating %s: %w", label, err)
	}
	return candidates, nil
}

const (
	inheritedWorktreeSnapshotColumnsSQL = `snap.machine, snap.root_path,
		snap.git_remote, snap.git_remote_name, snap.remote_inherited,
		snap.checkout_missing,
		snap.repository_path, snap.worktree_name, snap.worktree_root_path,
		snap.worktree_relationship, snap.checkout_state, snap.git_branch,
		snap.remote_resolution, snap.remote_candidate_count,
		snap.observed_at, snap.normalized_remote, snap.key_source, snap.key`
	inheritedOrMissingWorktreeSnapshotWhereSQL = `snap.recorded_git_remote = ''
		AND (snap.remote_inherited = 1
		  OR (snap.git_remote = '' AND snap.remote_resolution = 'unknown' AND snap.remote_inherited = 0 AND snap.repository_path = '' AND snap.checkout_missing = 1))`
)

func listInheritedWorktreeSnapshotCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	project, machine string,
) ([]inheritedWorktreeCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT snap.session_id, snap.project, `+inheritedWorktreeSnapshotColumnsSQL+`
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE s.deleted_at IS NULL
		  AND s.machine = ? AND s.project = ?
		  AND snap.machine = ?
		  AND snap.root_path != ''
		  AND `+inheritedOrMissingWorktreeSnapshotWhereSQL,
		machine, project, machine,
	)
	if err != nil {
		return nil, fmt.Errorf("listing worktree snapshot inheritance candidates: %w", err)
	}
	defer rows.Close()
	return scanInheritedWorktreeCandidates(rows, "worktree snapshot inheritance candidate", snapshotCandidateScanDest)
}

func snapshotCandidateScanDest(
	obs *export.ProjectIdentityObservation, observedAt *string, inheritedInt, missingInt *int,
) []any {
	return []any{
		&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath,
		&obs.GitRemote, &obs.GitRemoteName, inheritedInt, missingInt,
		&obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath,
		&obs.WorktreeRelationship, &obs.CheckoutState, &obs.GitBranch,
		&obs.RemoteResolution, &obs.RemoteCandidateCount, observedAt,
		&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
	}
}

func rootOrDescendantFilter(col, rootPath string) (string, []any) {
	normRoot := normalizedMappingPath(rootPath)
	if normRoot == "" {
		return col + ` = ?`, []any{rootPath}
	}
	normCol := `replace(rtrim(` + col + `, '/\'), '\', '/')`
	return `(` + col + ` = ? OR ` + normCol + ` = ? OR substr(` + normCol + `, 1, length(?) + 1) = ? || '/')`,
		[]any{rootPath, normRoot, normRoot, normRoot}
}

func pathWithinNormalizedRoot(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	if path == root {
		return true
	}
	return strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

func parentNormalizedPath(p string) string {
	p = strings.TrimSuffix(p, "/")
	idx := strings.LastIndex(p, "/")
	if idx <= 0 {
		return ""
	}
	return p[:idx]
}

func checkoutBoundaryForPath(mappings []WorktreeProjectMapping, normPath string) (string, bool) {
	if normPath == "" {
		return "", false
	}
	known, _ := knownWorktreeCheckoutRoot(normPath)
	custom, customExact := mappingCheckoutBoundary(mappings, normPath)
	if custom != "" && (known == "" || (custom != known && pathWithinNormalizedRoot(custom, known))) {
		return custom, customExact
	}
	if known != "" {
		return known, true
	}
	return "", false
}

func presentCheckoutScopeRoot(mappings []WorktreeProjectMapping, present export.ProjectIdentityObservation) string {
	normRoot := normalizedMappingPath(present.RootPath)
	if normBound := normalizedMappingPath(present.CheckoutBoundaryPath); normBound != "" &&
		pathWithinNormalizedRoot(normRoot, normBound) {
		return present.CheckoutBoundaryPath
	}
	if bound, exact := checkoutBoundaryForPath(mappings, normRoot); bound != "" && exact {
		return bound
	}
	return present.RootPath
}

// samePresentCheckoutDescendant reports whether normCand belongs to the same
// checkout as normScope so presence propagation and aggregate cleanup stay
// within one checkout and never cross into independent nested worktrees or
// out of a plain non-Git parent directory or explicit mapping container.
func samePresentCheckoutDescendant(
	mappings []WorktreeProjectMapping,
	normScope string,
	isGitCheckout bool,
	normCand string,
) bool {
	if normScope == "" || normCand == "" {
		return false
	}
	if normCand == normScope {
		return true
	}
	if !pathWithinNormalizedRoot(normCand, normScope) {
		return false
	}
	scopeBound, scopeExact := checkoutBoundaryForPath(mappings, normScope)
	candBound, _ := checkoutBoundaryForPath(mappings, normCand)
	if isGitCheckout {
		return candBound == scopeBound
	}
	if scopeBound == "" {
		return false
	}
	if normScope == scopeBound && !scopeExact {
		return false
	}
	return candBound == scopeBound
}

func (db *DB) hasNewerPresentCheckoutEvidenceTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, rootPath string,
	observedAt time.Time,
) (bool, time.Time, error) {
	machine = strings.TrimSpace(machine)
	normRoot := normalizedMappingPath(rootPath)
	if machine == "" || normRoot == "" || observedAt.IsZero() {
		return false, time.Time{}, nil
	}
	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return false, time.Time{}, err
	}
	bound, exact := checkoutBoundaryForPath(mappings, normRoot)
	var rows *sql.Rows
	if bound != "" && exact {
		filterSQL, filterArgs := rootOrDescendantFilter("snap.root_path", bound)
		args := append([]any{machine}, filterArgs...)
		rows, err = tx.QueryContext(ctx, `
			SELECT snap.root_path, snap.observed_at
			FROM session_project_identity_snapshots snap
			JOIN sessions s ON s.id = snap.session_id
			WHERE s.deleted_at IS NULL
			  AND snap.machine = ?
			  AND snap.remote_inherited = 0
			  AND snap.checkout_missing < 0
			  AND `+filterSQL,
			args...,
		)
	} else {
		matchPaths := []string{normRoot}
		if bound != "" {
			for cur := parentNormalizedPath(normRoot); cur != "" && cur != bound && pathWithinNormalizedRoot(cur, bound); cur = parentNormalizedPath(cur) {
				matchPaths = append(matchPaths, cur)
			}
		}
		placeholders := make([]string, len(matchPaths))
		args := make([]any, 0, len(matchPaths)+3)
		args = append(args, machine)
		for i, p := range matchPaths {
			placeholders[i] = "?"
			args = append(args, p)
		}
		normCol := `replace(rtrim(snap.root_path, '/\'), '\', '/')`
		normBoundCol := `replace(rtrim(snap.checkout_boundary_path, '/\'), '\', '/')`
		pathClause := `(` + normCol + ` IN (` + strings.Join(placeholders, ",") + `)` +
			` OR (snap.checkout_boundary_path != '' AND ` + normBoundCol + ` IN (` + strings.Join(placeholders, ",") + `)))`
		for _, p := range matchPaths {
			args = append(args, p)
		}
		if bound != "" && normRoot != bound {
			pathClause = `(` + pathClause + ` OR substr(` + normCol + `, 1, length(?) + 1) = ? || '/')`
			args = append(args, normRoot, normRoot)
		}
		rows, err = tx.QueryContext(ctx, `
			SELECT snap.root_path, snap.checkout_boundary_path, snap.observed_at
			FROM session_project_identity_snapshots snap
			JOIN sessions s ON s.id = snap.session_id
			WHERE s.deleted_at IS NULL
			  AND snap.machine = ?
			  AND snap.remote_inherited = 0
			  AND snap.checkout_missing < 0
			  AND `+pathClause,
			args...,
		)
	}
	if err != nil {
		return false, time.Time{}, fmt.Errorf("checking newer checkout presence: %w", err)
	}
	defer rows.Close()
	var newest time.Time
	for rows.Next() {
		var candRoot, candBound, obsStr string
		if bound != "" && exact {
			if err := rows.Scan(&candRoot, &obsStr); err != nil {
				return false, time.Time{}, fmt.Errorf("scanning checkout presence: %w", err)
			}
		} else {
			if err := rows.Scan(&candRoot, &candBound, &obsStr); err != nil {
				return false, time.Time{}, fmt.Errorf("scanning checkout presence: %w", err)
			}
		}
		t, parseErr := time.Parse(time.RFC3339Nano, obsStr)
		if parseErr != nil || !t.After(observedAt) {
			continue
		}
		normCand := normalizedMappingPath(candRoot)
		if bound != "" && exact {
			if !samePresentCheckoutDescendant(mappings, bound, false, normCand) {
				continue
			}
		} else if normCandBound := normalizedMappingPath(candBound); normCandBound != "" &&
			pathWithinNormalizedRoot(normRoot, normCandBound) {
			if !samePresentCheckoutDescendant(mappings, normCandBound, false, normRoot) {
				continue
			}
		} else if bound != "" && normRoot != bound && pathWithinNormalizedRoot(normCand, normRoot) &&
			!samePresentCheckoutDescendant(mappings, normRoot, false, normCand) {
			continue
		}
		if t.After(newest) {
			newest = t
		}
	}
	if err := rows.Err(); err != nil {
		return false, time.Time{}, fmt.Errorf("iterating checkout presence: %w", err)
	}
	return !newest.IsZero(), newest, nil
}

func listPresentCheckoutSiblingCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, scopeRoot string,
	mappings []WorktreeProjectMapping,
) ([]inheritedWorktreeCandidate, error) {
	rootFilter, filterArgs := rootOrDescendantFilter("snap.root_path", scopeRoot)
	args := append([]any{machine}, filterArgs...)
	rows, err := tx.QueryContext(ctx, `
		SELECT snap.session_id, s.project, `+inheritedWorktreeSnapshotColumnsSQL+`
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE s.deleted_at IS NULL
		  AND snap.machine = ?
		  AND `+rootFilter+`
		  AND `+inheritedOrMissingWorktreeSnapshotWhereSQL,
		args...,
	)
	if err != nil {
		return nil, fmt.Errorf("listing sibling snapshots for present checkout: %w", err)
	}
	defer rows.Close()
	all, err := scanInheritedWorktreeCandidates(rows, "present checkout sibling candidate", snapshotCandidateScanDest)
	if err != nil {
		return nil, err
	}
	normScope := normalizedMappingPath(scopeRoot)
	filtered := all[:0]
	for _, c := range all {
		if samePresentCheckoutDescendant(mappings, normScope, false, normalizedMappingPath(c.obs.RootPath)) {
			filtered = append(filtered, c)
		}
	}
	return filtered, nil
}

func (db *DB) retractInheritedSiblingsForPresentCheckoutTx(
	ctx context.Context,
	tx *sql.Tx,
	present export.ProjectIdentityObservation,
) error {
	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, present.Machine)
	if err != nil {
		return err
	}
	scopeRoot := presentCheckoutScopeRoot(mappings, present)
	candidates, err := listPresentCheckoutSiblingCandidatesTx(ctx, tx, present.Machine, scopeRoot, mappings)
	if err != nil {
		return err
	}
	queryRow := func(ctx context.Context, query string, args ...any) rowScanner {
		return tx.QueryRowContext(ctx, query, args...)
	}
	type aggKey struct {
		project   string
		rootPath  string
		gitRemote string
	}
	reconcileSet := map[aggKey]struct{}{}
	presentAtStr := present.ObservedAt.UTC().Format(time.RFC3339Nano)
	for _, c := range candidates {
		if c.obs.SessionID == present.SessionID || c.obs.ObservedAt.After(present.ObservedAt) {
			continue
		}
		if c.inherited {
			next, normErr := retractInheritedWorktreeRemote(c.obs)
			if normErr != nil {
				return normErr
			}
			next.CheckoutMissing = false
			next.CheckoutPresent = true
			next.CheckoutBoundaryPath = scopeRoot
			next.ObservedAt = present.ObservedAt
			if _, err := upsertSessionProjectIdentitySnapshotExec(
				ctx, tx, queryRow, next, false, false, false,
			); err != nil {
				return err
			}
			reconcileSet[aggKey{project: c.obs.Project, rootPath: c.obs.RootPath, gitRemote: c.obs.GitRemote}] = struct{}{}
			reconcileSet[aggKey{project: next.Project, rootPath: next.RootPath, gitRemote: ""}] = struct{}{}
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET checkout_missing = -1, checkout_boundary_path = ?, observed_at = ?
			WHERE session_id = ?`,
			scopeRoot, presentAtStr, c.obs.SessionID,
		); err != nil {
			return fmt.Errorf("marking sibling checkout present: %w", err)
		}
	}
	for _, wantEmpty := range []bool{false, true} {
		for key := range reconcileSet {
			if (key.gitRemote == "") != wantEmpty {
				continue
			}
			if err := reconcileInheritedAggregateKeyExec(
				ctx, tx, present.Machine, key.rootPath, key.gitRemote, key.project,
			); err != nil {
				return err
			}
		}
	}
	return db.deleteUnbackedInheritedAggregatesTx(ctx, tx, present.Machine, scopeRoot, false)
}

func (db *DB) deleteUnbackedInheritedAggregatesTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, rootPath string,
	isGitCheckout bool,
) error {
	if machine == "" || rootPath == "" {
		return nil
	}
	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return err
	}
	rootFilter, filterArgs := rootOrDescendantFilter("root_path", rootPath)
	args := append([]any{machine}, filterArgs...)
	rows, err := tx.QueryContext(ctx, `
		SELECT rowid, root_path
		FROM project_identity_observations
		WHERE machine = ? AND `+rootFilter+` AND remote_inherited = 1
		  AND NOT EXISTS (
			SELECT 1 FROM session_project_identity_snapshots snap
			JOIN sessions s ON s.id = snap.session_id
			WHERE s.deleted_at IS NULL
			  AND snap.machine = project_identity_observations.machine
			  AND snap.root_path = project_identity_observations.root_path
			  AND snap.remote_inherited = 1
		  )`, args...,
	)
	if err != nil {
		return fmt.Errorf("listing stale inherited aggregates for present checkout: %w", err)
	}
	defer rows.Close()
	normScope := normalizedMappingPath(rootPath)
	var deleteIDs []int64
	for rows.Next() {
		var rowID int64
		var candRoot string
		if err := rows.Scan(&rowID, &candRoot); err != nil {
			return fmt.Errorf("scanning stale inherited aggregate: %w", err)
		}
		if samePresentCheckoutDescendant(mappings, normScope, isGitCheckout, normalizedMappingPath(candRoot)) {
			deleteIDs = append(deleteIDs, rowID)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating stale inherited aggregates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing stale inherited aggregates: %w", err)
	}
	if len(deleteIDs) == 0 {
		return nil
	}
	for chunk := range slices.Chunk(deleteIDs, 500) {
		placeholders := make([]string, len(chunk))
		delArgs := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			delArgs[i] = id
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM project_identity_observations WHERE rowid IN (`+strings.Join(placeholders, ",")+`)`,
			delArgs...,
		); err != nil {
			return fmt.Errorf("cleaning stale inherited aggregates for present checkout: %w", err)
		}
	}
	return nil
}

func listInheritedWorktreeAggregateOnlyCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	project, machine string,
) ([]inheritedWorktreeCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT obs.source_archive_id, obs.source_archive_salt,
			obs.project, obs.machine, obs.root_path, obs.git_remote, obs.git_remote_name,
			obs.remote_inherited, obs.checkout_missing,
			obs.repository_path, obs.worktree_name, obs.worktree_root_path,
			obs.worktree_relationship, obs.checkout_state, obs.git_branch,
			obs.remote_resolution, obs.remote_candidate_count, obs.observed_at,
			obs.normalized_remote, obs.key_source, obs.key
		FROM project_identity_observations obs
		WHERE obs.project = ? AND obs.machine = ?
		  AND obs.source_archive_id = ''
		  AND obs.root_path != ''
		  AND ((obs.git_remote = '' AND obs.remote_resolution = ? AND obs.repository_path = '' AND obs.checkout_missing = 1)
		    OR obs.remote_inherited = 1)
		  AND NOT EXISTS (
			SELECT 1
			FROM session_project_identity_snapshots snap
			JOIN sessions s ON s.id = snap.session_id
			WHERE s.deleted_at IS NULL
			  AND s.machine = obs.machine AND s.project = obs.project
			  AND snap.machine = obs.machine AND snap.root_path = obs.root_path
			  AND snap.git_remote = obs.git_remote
		  )`,
		project, machine, export.ProjectResolutionUnknown,
	)
	if err != nil {
		return nil, fmt.Errorf("listing aggregate-only worktree inheritance candidates: %w", err)
	}
	defer rows.Close()
	return scanInheritedWorktreeCandidates(rows, "aggregate-only worktree inheritance candidate",
		func(obs *export.ProjectIdentityObservation, observedAt *string, inheritedInt, missingInt *int) []any {
			return []any{
				&obs.SourceArchiveID, &obs.SourceArchiveSalt,
				&obs.Project, &obs.Machine, &obs.RootPath, &obs.GitRemote,
				&obs.GitRemoteName, inheritedInt, missingInt, &obs.RepositoryPath,
				&obs.WorktreeName, &obs.WorktreeRootPath, &obs.WorktreeRelationship,
				&obs.CheckoutState, &obs.GitBranch, &obs.RemoteResolution,
				&obs.RemoteCandidateCount, observedAt, &obs.NormalizedRemote,
				&obs.KeySource, &obs.Key,
			}
		},
	)
}

func (db *DB) matchesActiveWorktreeMappingTx(
	ctx context.Context,
	tx *sql.Tx,
	machine, rootPath, originalProject, effectiveProject string,
) (bool, error) {
	mappings, err := db.loadActiveWorktreeMappings(ctx, tx, machine)
	if err != nil {
		return false, err
	}
	current := strings.TrimSpace(originalProject)
	if current == "" {
		current = effectiveProject
	}
	mapped, ok := ResolveWorktreeProjectFromMappings(mappings, rootPath, current)
	return ok && mapped == effectiveProject, nil
}

func (db *DB) unambiguousRemoteForProjectMachineTx(
	ctx context.Context,
	tx *sql.Tx,
	project, machine string,
) (string, bool, error) {
	if db.onUnambiguousRemoteLookup != nil {
		db.onUnambiguousRemoteLookup(project, machine)
	}
	rows, err := tx.QueryContext(ctx, `
		WITH active_snaps AS (
			SELECT snap.root_path, snap.git_remote, snap.normalized_remote,
				snap.remote_resolution, snap.repository_path,
				snap.worktree_relationship, snap.observed_at,
				CASE WHEN snap.recorded_git_remote != '' AND snap.git_remote_name = '' THEN 1 ELSE 0 END AS is_recorded
			FROM session_project_identity_snapshots snap
			JOIN sessions s ON s.id = snap.session_id
			WHERE s.deleted_at IS NULL
			  AND s.project = ?1 AND s.machine = ?2
			  AND snap.machine = ?2
			  AND snap.remote_inherited = 0
		)
		SELECT root_path, git_remote, normalized_remote, remote_resolution,
			repository_path, worktree_relationship, observed_at, is_recorded
		FROM active_snaps
		UNION ALL
		SELECT obs.root_path, obs.git_remote, obs.normalized_remote,
			obs.remote_resolution, obs.repository_path,
			obs.worktree_relationship, obs.observed_at,
			CASE WHEN obs.git_remote != '' AND obs.git_remote_name = '' THEN 1 ELSE 0 END AS is_recorded
		FROM project_identity_observations obs
		WHERE obs.project = ?1 AND obs.machine = ?2
		  AND obs.remote_inherited = 0
		  AND NOT EXISTS (
			SELECT 1 FROM active_snaps a
			WHERE a.root_path = obs.root_path
			  AND a.git_remote = obs.git_remote
		  )`,
		project, machine,
	)
	if err != nil {
		return "", false, fmt.Errorf("checking unambiguous project remote: %w", err)
	}
	defer rows.Close()

	type checkoutEvidence struct {
		observedAt       time.Time
		hasTime          bool
		live             bool
		gitRemote        string
		normalizedRemote string
		resolution       export.ProjectResolution
		remoteLessRepo   bool
		conflict         bool
	}
	byCheckout := map[string]checkoutEvidence{}
	var checkoutOrder []string
	mergeEvidence := func(checkoutKey string, ev checkoutEvidence) {
		existing, ok := byCheckout[checkoutKey]
		if !ok {
			byCheckout[checkoutKey] = ev
			checkoutOrder = append(checkoutOrder, checkoutKey)
			return
		}
		// Verified live checkout observations supersede historical source-recorded
		// transcript URLs regardless of when an older transcript was ingested.
		if ev.live != existing.live {
			if ev.live {
				byCheckout[checkoutKey] = ev
			}
			return
		}
		if ev.live {
			if ev.hasTime && (!existing.hasTime || ev.observedAt.After(existing.observedAt)) {
				byCheckout[checkoutKey] = ev
				return
			}
			if existing.hasTime && (!ev.hasTime || ev.observedAt.Before(existing.observedAt)) {
				return
			}
		}
		if existing.resolution != ev.resolution ||
			existing.remoteLessRepo != ev.remoteLessRepo ||
			existing.normalizedRemote != ev.normalizedRemote {
			existing.conflict = true
			byCheckout[checkoutKey] = existing
		}
	}
	for rows.Next() {
		var rootPath, gitRemote, normalizedRemote, repoPath, observedAtStr string
		var resolution export.ProjectResolution
		var relationship export.WorktreeRelationship
		var isRecordedInt int
		if err := rows.Scan(
			&rootPath, &gitRemote, &normalizedRemote, &resolution,
			&repoPath, &relationship, &observedAtStr, &isRecordedInt,
		); err != nil {
			return "", false, fmt.Errorf("scanning project remote candidate: %w", err)
		}
		if resolution == export.ProjectResolutionUnknown {
			continue
		}
		remoteLessRepo := gitRemote == "" && resolution == export.ProjectResolutionResolved &&
			(repoPath != "" || relationship == export.WorktreeMain || relationship == export.WorktreeLinked)
		if resolution != export.ProjectResolutionAmbiguous && !remoteLessRepo &&
			(gitRemote == "" || resolution != export.ProjectResolutionResolved || normalizedRemote == "") {
			continue
		}
		checkoutKey := repoPath
		if checkoutKey == "" {
			checkoutKey = rootPath
		}
		obsTime, parseErr := time.Parse(time.RFC3339Nano, observedAtStr)
		mergeEvidence(checkoutKey, checkoutEvidence{
			observedAt:       obsTime,
			hasTime:          parseErr == nil,
			live:             isRecordedInt == 0,
			gitRemote:        gitRemote,
			normalizedRemote: normalizedRemote,
			resolution:       resolution,
			remoteLessRepo:   remoteLessRepo,
		})
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("iterating project remote candidates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return "", false, fmt.Errorf("closing project remote candidates: %w", err)
	}
	if len(checkoutOrder) > 0 {
		if err := queryChunked(checkoutOrder, func(chunk []string) error {
			placeholders := make([]string, len(chunk))
			args := make([]any, 0, len(chunk)+1)
			args = append(args, machine)
			for i, path := range chunk {
				placeholders[i] = "?"
				args = append(args, path)
			}
			stateRows, err := tx.QueryContext(ctx, `
				SELECT checkout_path, git_remote, normalized_remote,
					remote_resolution, observed_at
				FROM project_identity_checkouts
				WHERE machine = ?
				  AND checkout_path IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if err != nil {
				return fmt.Errorf("reading project checkout states: %w", err)
			}
			defer stateRows.Close()
			for stateRows.Next() {
				var checkoutPath, gitRemote, normalizedRemote, observedAtStr string
				var resolution export.ProjectResolution
				if err := stateRows.Scan(
					&checkoutPath, &gitRemote, &normalizedRemote,
					&resolution, &observedAtStr,
				); err != nil {
					return fmt.Errorf("scanning project checkout state: %w", err)
				}
				stateTime, parseErr := time.Parse(time.RFC3339Nano, observedAtStr)
				mergeEvidence(checkoutPath, checkoutEvidence{
					observedAt:       stateTime,
					hasTime:          parseErr == nil,
					live:             true,
					gitRemote:        gitRemote,
					normalizedRemote: normalizedRemote,
					resolution:       resolution,
					remoteLessRepo:   gitRemote == "" && resolution == export.ProjectResolutionResolved,
				})
			}
			return stateRows.Err()
		}); err != nil {
			return "", false, err
		}
	}
	var chosenRemote, chosenNormalized string
	for _, checkoutKey := range checkoutOrder {
		ev := byCheckout[checkoutKey]
		if ev.conflict || ev.resolution == export.ProjectResolutionAmbiguous || ev.remoteLessRepo {
			return "", false, nil
		}
		if ev.gitRemote == "" || ev.resolution != export.ProjectResolutionResolved || ev.normalizedRemote == "" {
			continue
		}
		if chosenNormalized == "" {
			chosenRemote = ev.gitRemote
			chosenNormalized = ev.normalizedRemote
		} else if chosenNormalized != ev.normalizedRemote {
			return "", false, nil
		}
	}
	if chosenRemote == "" {
		return "", false, nil
	}
	return chosenRemote, true, nil
}

func isEphemeralWorktreePath(rootPath string) bool {
	_, inheritable := knownWorktreeCheckoutRoot(rootPath)
	return inheritable
}

// knownWorktreeCheckoutRoot returns the deepest normalized worktree root
// directory matching a recognized ephemeral worktree layout, and whether that
// layout is eligible for project-based DB remote inheritance.
func knownWorktreeCheckoutRoot(rootPath string) (string, bool) {
	p := normalizedMappingPath(rootPath)
	if p == "" {
		return "", false
	}
	var bestRoot string
	var bestInheritable bool
	consider := func(root string, inheritable bool) {
		if len(root) > len(bestRoot) {
			bestRoot = root
			bestInheritable = inheritable
		}
	}
	validSeg := func(s string) bool {
		return s != "" && s != "." && s != ".."
	}
	scanMarker := func(marker string, visit func(before, after string)) {
		for offset := 0; offset < len(p); {
			idx := strings.Index(p[offset:], marker)
			if idx < 0 {
				return
			}
			pos := offset + idx
			offset = pos + 1
			visit(p[:pos], p[pos+len(marker):])
		}
	}

	for _, marker := range []string{"/.claude/worktrees/", "/.worktrees/"} {
		scanMarker(marker, func(before, after string) {
			if before == "" {
				return
			}
			leaf, _, _ := strings.Cut(after, "/")
			if validSeg(leaf) {
				consider(before+marker+leaf, true)
			}
		})
	}
	for _, marker := range []string{
		"/.roborev/ci-worktrees/",
		"/.codex/worktrees/",
		"/.superset/worktrees/",
		"/conductor/workspaces/",
		"/.t3/worktrees/",
		"/.t3code/worktrees/",
	} {
		scanMarker(marker, func(before, after string) {
			first, rest, hasSecond := strings.Cut(after, "/")
			if !validSeg(first) {
				return
			}
			if marker == "/.roborev/ci-worktrees/" && parser.IsRoborevCIWorktreeLeaf(first) {
				consider(before+marker+first, false)
				return
			}
			if !hasSecond {
				return
			}
			second, _, _ := strings.Cut(rest, "/")
			if validSeg(second) {
				consider(before+marker+first+"/"+second, true)
			}
		})
	}
	for _, marker := range []string{"/worktrees/github/github.com/", "/worktrees/github.com/"} {
		scanMarker(marker, func(before, after string) {
			parts := strings.Split(after, "/")
			if len(parts) >= 3 && validSeg(parts[0]) && validSeg(parts[1]) && validSeg(parts[2]) {
				consider(before+marker+parts[0]+"/"+parts[1]+"/"+parts[2], true)
			}
		})
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		if strings.HasSuffix(part, ".worktrees") && part != ".worktrees" && i+1 < len(parts) {
			leaf := parts[i+1]
			if !validSeg(leaf) {
				continue
			}
			container := strings.Join(parts[:i+1], "/")
			if container != "" {
				consider(container+"/"+leaf, true)
			}
		}
	}
	return bestRoot, bestInheritable
}

func writeSessionProjectIdentitySnapshotExec(
	ctx context.Context,
	tx *sql.Tx,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	sessionInserted bool,
	allowProjectCorrection bool,
	inherited bool,
	allowTimestampRefresh bool,
) (*liveTouchPromotion, error) {
	snapshotProject = strings.TrimSpace(snapshotProject)
	if snapshotProject == "" {
		if !sessionInserted {
			return nil, nil
		}
		sessionID := strings.TrimSpace(obs.SessionID)
		if sessionID == "" {
			return nil, nil
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM session_project_identity_snapshots
			WHERE session_id = ?`, sessionID); err != nil {
			return nil, fmt.Errorf("deleting session project identity snapshot: %w", err)
		}
		return nil, nil
	}
	snapshot := obs
	snapshot.Project = snapshotProject
	snapshot, err := normalizeProjectIdentityObservation(snapshot)
	if err != nil {
		return nil, err
	}
	return upsertSessionProjectIdentitySnapshotExec(
		ctx, tx, queryRow, snapshot, allowProjectCorrection, inherited, allowTimestampRefresh,
	)
}

// RestoreSessionProjectsFromIdentitySnapshots resets current project labels to
// resolved Git-backed parser-source snapshots. Full resync calls this after
// copying snapshots from the old archive and before reapplying active worktree
// mappings, so a missing checkout cannot replace resolved historical identity
// with a basename fallback.
func (db *DB) RestoreSessionProjectsFromIdentitySnapshots(
	ctx context.Context,
) (int, error) {
	if err := db.requireWritable(); err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf(
			"beginning session project identity restore: %w", err,
		)
	}
	defer func() { _ = tx.Rollback() }()

	type projectRestore struct {
		sessionID       string
		machine         string
		previousProject string
		currentProject  string
	}
	var restores []projectRestore
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.machine, s.project, snap.project
		FROM sessions s
		JOIN session_project_identity_snapshots snap
		  ON snap.session_id = s.id
		WHERE snap.project != ''
		  AND snap.remote_inherited = 0
		  AND snap.remote_resolution = 'resolved'
		  AND snap.git_remote != ''
		  AND s.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM session_project_assignments a WHERE a.session_id = s.id)
		  AND s.project != snap.project`)
	if err != nil {
		return 0, fmt.Errorf(
			"listing session project identity restores: %w", err,
		)
	}
	defer rows.Close()
	for rows.Next() {
		var restore projectRestore
		if err := rows.Scan(
			&restore.sessionID,
			&restore.machine,
			&restore.previousProject,
			&restore.currentProject,
		); err != nil {
			rows.Close()
			return 0, fmt.Errorf(
				"scanning session project identity restore: %w", err,
			)
		}
		restores = append(restores, restore)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf(
			"iterating session project identity restores: %w", err,
		)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf(
			"closing session project identity restores: %w", err,
		)
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET project = (
			SELECT snap.project
			FROM session_project_identity_snapshots snap
			WHERE snap.session_id = sessions.id
		)
		WHERE sessions.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM session_project_assignments a WHERE a.session_id = sessions.id)
		  AND EXISTS (
			SELECT 1
			FROM session_project_identity_snapshots snap
			WHERE snap.session_id = sessions.id
			  AND snap.project != ''
			  AND snap.remote_inherited = 0
			  AND snap.remote_resolution = 'resolved'
			  AND snap.git_remote != ''
			  AND snap.project != sessions.project
		)`)
	if err != nil {
		return 0, fmt.Errorf(
			"restoring session projects from identity snapshots: %w", err,
		)
	}
	restored, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(
			"counting restored session projects: %w", err,
		)
	}
	type machineProject struct{ machine, project string }
	reconcilePairs := map[machineProject]struct{}{}
	for _, restore := range restores {
		if err := reconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, restore.sessionID,
			[]string{restore.previousProject, restore.currentProject},
		); err != nil {
			return 0, err
		}
		reconcilePairs[machineProject{restore.machine, restore.previousProject}] = struct{}{}
		reconcilePairs[machineProject{restore.machine, restore.currentProject}] = struct{}{}
	}
	for pair := range reconcilePairs {
		if err := db.reconcileInheritedWorktreeIdentitiesTx(
			ctx, tx, pair.project, pair.machine,
		); err != nil {
			return 0, err
		}
	}
	if _, err := db.repairRepositoryProjectsTx(ctx, tx, "", true); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf(
			"committing session project identity restore: %w", err,
		)
	}
	return int(restored), nil
}

// reconcileSessionProjectIdentityAggregatesTx republishes only the immutable
// evidence key carried by sessionID under the supplied current project labels.
// Aggregate-only legacy evidence has no session snapshot and remains untouched.
func reconcileSessionProjectIdentityAggregatesTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	projects []string,
) error {
	var machine, rootPath, gitRemote string
	var remoteInherited int
	err := tx.QueryRowContext(ctx, `
		SELECT machine, root_path, git_remote, remote_inherited
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, sessionID,
	).Scan(&machine, &rootPath, &gitRemote, &remoteInherited)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading session project identity key: %w", err)
	}
	if remoteInherited != 0 {
		seen := make(map[string]struct{}, len(projects))
		for _, project := range projects {
			project = strings.TrimSpace(project)
			if project == "" {
				continue
			}
			if _, ok := seen[project]; ok {
				continue
			}
			seen[project] = struct{}{}
			if err := reconcileInheritedAggregateKeyExec(
				ctx, tx, machine, rootPath, gitRemote, project,
			); err != nil {
				return err
			}
		}
		return nil
	}
	return reconcileProjectIdentityAggregateKeyExec(
		ctx, tx, machine, rootPath, gitRemote, projects,
	)
}

func reconcileProjectIdentityAggregateKeyExec(
	ctx context.Context,
	exec sqlContextExecer,
	machine, rootPath, gitRemote string,
	projects []string,
) error {
	seen := make(map[string]struct{}, len(projects))
	for _, project := range projects {
		project = strings.TrimSpace(project)
		if project == "" {
			continue
		}
		if _, ok := seen[project]; ok {
			continue
		}
		seen[project] = struct{}{}

		if _, err := exec.ExecContext(ctx, `
			DELETE FROM project_identity_observations
			WHERE project = ? AND machine = ?
			  AND root_path = ? AND git_remote = ?`,
			project, machine, rootPath, gitRemote,
		); err != nil {
			return fmt.Errorf(
				"removing stale project identity aggregate key: %w", err,
			)
		}

		_, err := exec.ExecContext(ctx, `
			INSERT INTO project_identity_observations (
				source_archive_id, source_archive_salt, project, machine,
				root_path, git_remote, git_remote_name, remote_inherited,
				checkout_missing, repository_path, worktree_name, worktree_root_path,
				worktree_relationship, checkout_state, git_branch,
				remote_resolution, remote_candidate_count, observed_at,
				normalized_remote, key_source, key
			)
			SELECT '', '', ?, snap.machine,
				snap.root_path, snap.git_remote, snap.git_remote_name,
				snap.remote_inherited, snap.checkout_missing,
				snap.repository_path, snap.worktree_name,
				snap.worktree_root_path, snap.worktree_relationship,
				snap.checkout_state, snap.git_branch,
				snap.remote_resolution, snap.remote_candidate_count,
				snap.observed_at, snap.normalized_remote,
				snap.key_source, snap.key
			FROM session_project_identity_snapshots snap
				INDEXED BY idx_session_project_identity_snapshots_evidence
			WHERE snap.machine = ? AND snap.root_path = ?
			  AND snap.git_remote = ?
			  AND EXISTS (
				SELECT 1 FROM sessions s
				WHERE s.id = snap.session_id AND s.deleted_at IS NULL
				  AND s.machine = ? AND s.project = ?
			  )
			  AND (snap.git_remote != '' OR snap.remote_resolution = 'ambiguous'
			    OR NOT EXISTS (
				SELECT 1 FROM project_identity_observations remote
				WHERE remote.project = ? AND remote.machine = snap.machine
				  AND remote.root_path = snap.root_path AND remote.git_remote != ''
			    ))
			ORDER BY snap.remote_inherited ASC,
				(snap.remote_resolution = 'ambiguous') DESC,
				snap.observed_at DESC, snap.session_id
			LIMIT 1`,
			project, machine, rootPath, gitRemote, machine, project, project,
		)
		if err != nil {
			return fmt.Errorf(
				"reconciling project identity aggregate key: %w", err,
			)
		}
	}
	return nil
}

// reconcileInheritedAggregateKeyExec refreshes or removes derived aggregate
// rows touched by inherited worktree snapshot transitions without deleting
// independent direct (remote_inherited = 0) aggregate-only observations.
func reconcileInheritedAggregateKeyExec(
	ctx context.Context,
	exec sqlContextExecer,
	machine, rootPath, gitRemote, project string,
) error {
	project = strings.TrimSpace(project)
	if project == "" {
		return nil
	}
	if gitRemote != "" {
		if _, err := exec.ExecContext(ctx, `
			DELETE FROM project_identity_observations
			WHERE project = ? AND machine = ?
			  AND root_path = ? AND git_remote = ?
			  AND remote_inherited = 1`,
			project, machine, rootPath, gitRemote,
		); err != nil {
			return fmt.Errorf(
				"removing stale inherited project identity aggregate key: %w", err,
			)
		}
	} else {
		if _, err := exec.ExecContext(ctx, `
			DELETE FROM project_identity_observations
			WHERE project = ? AND machine = ?
			  AND root_path = ? AND git_remote = ''
			  AND remote_resolution = ?`,
			project, machine, rootPath, export.ProjectResolutionUnknown,
		); err != nil {
			return fmt.Errorf(
				"removing stale unknown project identity aggregate key: %w", err,
			)
		}
	}
	_, err := exec.ExecContext(ctx, `
		INSERT INTO project_identity_observations (
			source_archive_id, source_archive_salt, project, machine,
			root_path, git_remote, git_remote_name, remote_inherited,
			checkout_missing, repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		)
		SELECT '', '', ?, snap.machine,
			snap.root_path, snap.git_remote, snap.git_remote_name,
			snap.remote_inherited, snap.checkout_missing,
			snap.repository_path, snap.worktree_name,
			snap.worktree_root_path, snap.worktree_relationship,
			snap.checkout_state, snap.git_branch,
			snap.remote_resolution, snap.remote_candidate_count,
			snap.observed_at, snap.normalized_remote,
			snap.key_source, snap.key
		FROM session_project_identity_snapshots snap
			INDEXED BY idx_session_project_identity_snapshots_evidence
		WHERE snap.machine = ? AND snap.root_path = ?
		  AND snap.git_remote = ?
		  AND EXISTS (
			SELECT 1 FROM sessions s
			WHERE s.id = snap.session_id AND s.deleted_at IS NULL
			  AND s.machine = ? AND s.project = ?
		  )
		  AND (snap.git_remote != '' OR snap.remote_resolution = 'ambiguous'
		    OR NOT EXISTS (
			SELECT 1 FROM project_identity_observations remote
			WHERE remote.project = ? AND remote.machine = snap.machine
			  AND remote.root_path = snap.root_path AND remote.git_remote != ''
		    ))
		ORDER BY snap.remote_inherited ASC,
			(snap.remote_resolution = 'ambiguous') DESC,
			snap.observed_at DESC, snap.session_id
		LIMIT 1
		ON CONFLICT(project, machine, root_path, git_remote) DO NOTHING`,
		project, machine, rootPath, gitRemote, machine, project, project,
	)
	if err != nil {
		return fmt.Errorf(
			"reconciling inherited project identity aggregate key: %w", err,
		)
	}
	return nil
}

func upsertSessionProjectIdentitySnapshotExec(
	ctx context.Context,
	tx *sql.Tx,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	allowProjectCorrection bool,
	inherited bool,
	allowTimestampRefresh bool,
) (*liveTouchPromotion, error) {
	if obs.SessionID == "" {
		return nil, nil
	}
	var sessionProject, sessionCwd string
	if err := queryRow(ctx, `SELECT project, cwd FROM sessions WHERE id = ?`,
		obs.SessionID).Scan(&sessionProject, &sessionCwd); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("checking session for project identity snapshot: %w", err)
	}
	var existing export.ProjectResolution
	var existingKey string
	var existingProject string
	var existingRemote string
	var existingRecordedRemote string
	var existingInherited, existingCheckoutMissing int
	var existingCheckoutBoundary string
	var existingMachine, existingRoot, existingRepoPath, existingNormalizedRemote, existingObservedAtStr string
	err := queryRow(ctx, `
		SELECT remote_resolution, key, project, git_remote, recorded_git_remote,
			remote_inherited, checkout_missing, checkout_boundary_path, machine, root_path, repository_path, normalized_remote,
			observed_at
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, obs.SessionID).Scan(
		&existing, &existingKey, &existingProject, &existingRemote,
		&existingRecordedRemote, &existingInherited, &existingCheckoutMissing, &existingCheckoutBoundary,
		&existingMachine, &existingRoot, &existingRepoPath,
		&existingNormalizedRemote, &existingObservedAtStr,
	)
	liveRemoteUpdate := false
	exactCheckout := false
	obsCheckoutMissingInt := checkoutMissingColumnValue(obs)
	obsCheckoutBoundary := ""
	if obsCheckoutMissingInt < 0 {
		obsCheckoutBoundary = strings.TrimSpace(obs.CheckoutBoundaryPath)
	}
	if err == nil {
		existingObservedAt, parseErr := time.Parse(time.RFC3339Nano, existingObservedAtStr)
		hasExistingObservedAt := parseErr == nil
		// A source-recorded repository URL repairs a checkout-derived
		// snapshot that never had a remote, but never replaces one that did.
		recordedRepair := obs.SourceRecorded && obs.GitRemote != "" &&
			(existing == export.ProjectResolutionAmbiguous ||
				(existing == export.ProjectResolutionResolved &&
					strings.TrimSpace(existingRemote) == ""))
		// When a verified local checkout changes its remote on disk (for
		// example after a repository rename or transfer), adopt the checkout's
		// current remote so snapshots stay aligned with refreshed touches.
		// Never match an ancestor root (such as after a nested .git disappears)
		// or overwrite newer evidence with a stale cached observation.
		exactCheckout = existingMachine == obs.Machine &&
			((existingRoot != "" && existingRoot == obs.RootPath) ||
				(existingRepoPath != "" && existingRepoPath == obs.RepositoryPath))
		descendantCheckout := false
		if existingMachine == obs.Machine && obs.GitRemoteName != "" {
			normExisting, ok1 := export.NormalizeStoredRootPath(existingRoot)
			normObs, ok2 := export.NormalizeStoredRootPath(obs.RootPath)
			normCwd, ok3 := export.NormalizeStoredRootPath(sessionCwd)
			descendantCheckout = ok1 && ok2 && ok3 &&
				strings.HasPrefix(normObs, normExisting+"/") &&
				(normCwd == normObs || strings.HasPrefix(normCwd, normObs+"/"))
		}
		notOlder := !hasExistingObservedAt || obs.ObservedAt.IsZero() || !obs.ObservedAt.Before(existingObservedAt)
		liveRemoteUpdate = existingInherited == 0 && !obs.SourceRecorded &&
			strings.TrimSpace(existingRecordedRemote) == "" &&
			existing == export.ProjectResolutionResolved &&
			obs.RemoteResolution == export.ProjectResolutionResolved &&
			obs.GitRemote != "" &&
			existingNormalizedRemote != obs.NormalizedRemote &&
			notOlder &&
			(exactCheckout || descendantCheckout)
		preserveExisting := existingInherited == 0 && !recordedRepair && !liveRemoteUpdate &&
			(existing == export.ProjectResolutionResolved ||
				existing == export.ProjectResolutionAmbiguous ||
				(obs.RemoteResolution == export.ProjectResolutionUnknown &&
					(obs.Key == "" || strings.TrimSpace(existingKey) != "")))
		if preserveExisting {
			// Keep parser evidence even when the historical identity wins.
			if obs.SourceRecorded {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET recorded_git_remote = ? WHERE session_id = ?`,
					obs.GitRemote, obs.SessionID); err != nil {
					return nil, fmt.Errorf("saving recorded repository URL: %w", err)
				}
			}
			// Advance observed_at when a verified live checkout re-confirms the
			// stored remote at a newer timestamp so delayed older observations
			// cannot replace it and inheritance sees restored checkout freshness.
			if allowTimestampRefresh && !inherited && !obs.SourceRecorded &&
				obs.GitRemote != "" && obs.GitRemoteName != "" &&
				existing == export.ProjectResolutionResolved &&
				obs.RemoteResolution == export.ProjectResolutionResolved &&
				existingNormalizedRemote == obs.NormalizedRemote &&
				exactCheckout && (!hasExistingObservedAt || obs.ObservedAt.After(existingObservedAt)) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET observed_at = ? WHERE session_id = ?`,
					obs.ObservedAt.UTC().Format(time.RFC3339Nano), obs.SessionID); err != nil {
					return nil, fmt.Errorf("refreshing confirmed checkout timestamp: %w", err)
				}
			}
			// Record missing-checkout state on an existing unknown snapshot
			// when permitted local discovery updates whether the directory exists,
			// without letting stale cached observations overwrite newer presence.
			if !obs.SourceRecorded &&
				existing == export.ProjectResolutionUnknown &&
				obs.RemoteResolution == export.ProjectResolutionUnknown &&
				exactCheckout && notOlder {
				if existingCheckoutMissing != obsCheckoutMissingInt ||
					(obsCheckoutMissingInt < 0 && existingCheckoutBoundary != obsCheckoutBoundary) {
					updateAt := existingObservedAtStr
					if !obs.ObservedAt.IsZero() && (!hasExistingObservedAt || obs.ObservedAt.After(existingObservedAt)) {
						updateAt = obs.ObservedAt.UTC().Format(time.RFC3339Nano)
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE session_project_identity_snapshots
						SET checkout_missing = ?, checkout_boundary_path = ?, observed_at = ? WHERE session_id = ?`,
						obsCheckoutMissingInt, obsCheckoutBoundary, updateAt, obs.SessionID); err != nil {
						return nil, fmt.Errorf("updating checkout missing flag: %w", err)
					}
				} else if obsCheckoutMissingInt < 0 && !obs.ObservedAt.IsZero() &&
					(!hasExistingObservedAt || obs.ObservedAt.After(existingObservedAt)) {
					if _, err := tx.ExecContext(ctx, `
						UPDATE session_project_identity_snapshots
						SET observed_at = ? WHERE session_id = ?`,
						obs.ObservedAt.UTC().Format(time.RFC3339Nano), obs.SessionID); err != nil {
						return nil, fmt.Errorf("refreshing checkout presence timestamp: %w", err)
					}
				}
			}
			if allowProjectCorrection && existingProject != obs.Project {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET project = ?
					WHERE session_id = ?`, obs.Project, obs.SessionID); err != nil {
					return nil, fmt.Errorf(
						"correcting session project identity snapshot label: %w", err,
					)
				}
			}
			return nil, nil
		}
		if liveRemoteUpdate && !allowProjectCorrection && existingProject != "" {
			obs.Project = existingProject
		}
		if existingInherited != 0 && !allowProjectCorrection && existingProject != "" {
			obs.Project = existingProject
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("checking session project identity snapshot: %w", err)
	}

	recordedRemote := ""
	if obs.SourceRecorded {
		recordedRemote = obs.GitRemote
	}
	inheritedInt := 0
	if inherited {
		inheritedInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_project_identity_snapshots (
			session_id, project, machine, root_path, git_remote,
			git_remote_name, recorded_git_remote, remote_inherited,
			checkout_missing, checkout_boundary_path, repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			project = excluded.project,
			machine = excluded.machine,
			root_path = excluded.root_path,
			git_remote = excluded.git_remote,
			git_remote_name = excluded.git_remote_name,
			recorded_git_remote = COALESCE(NULLIF(excluded.recorded_git_remote, ''),
				session_project_identity_snapshots.recorded_git_remote),
			remote_inherited = excluded.remote_inherited,
			checkout_missing = excluded.checkout_missing,
			checkout_boundary_path = excluded.checkout_boundary_path,
			repository_path = excluded.repository_path,
			worktree_name = excluded.worktree_name,
			worktree_root_path = excluded.worktree_root_path,
			worktree_relationship = excluded.worktree_relationship,
			checkout_state = excluded.checkout_state,
			git_branch = excluded.git_branch,
			remote_resolution = excluded.remote_resolution,
			remote_candidate_count = excluded.remote_candidate_count,
			observed_at = excluded.observed_at,
			normalized_remote = excluded.normalized_remote,
			key_source = excluded.key_source,
			key = excluded.key`,
		obs.SessionID, obs.Project, obs.Machine, obs.RootPath,
		obs.GitRemote, obs.GitRemoteName, recordedRemote, inheritedInt,
		obsCheckoutMissingInt, obsCheckoutBoundary, obs.RepositoryPath, obs.WorktreeName, obs.WorktreeRootPath,
		obs.WorktreeRelationship, obs.CheckoutState, obs.GitBranch,
		obs.RemoteResolution, obs.RemoteCandidateCount,
		obs.ObservedAt.UTC().Format(time.RFC3339Nano),
		obs.NormalizedRemote, obs.KeySource, obs.Key,
	)
	if err != nil {
		return nil, fmt.Errorf("upserting session project identity snapshot: %w", err)
	}
	if existingInherited != 0 && !inherited && existingMachine != "" && existingRemote != "" && existingRemote != obs.GitRemote {
		if err := reconcileInheritedAggregateKeyExec(
			ctx, tx, existingMachine, existingRoot, existingRemote, sessionProject,
		); err != nil {
			return nil, fmt.Errorf("reconciling retracted inherited aggregate: %w", err)
		}
	}
	if existingMachine != "" && existingRemote == "" && obs.SourceRecorded {
		// Reconcile the old evidence key across source and effective labels,
		// even if the checkout disappeared and discovery now returns cwd.
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, existingMachine, existingRoot, "",
			[]string{existingProject, obs.Project, sessionProject},
		); err != nil {
			return nil, fmt.Errorf("reconciling recovered project identity root: %w", err)
		}
	}
	if liveRemoteUpdate && existingMachine != "" {
		// Propagate to sibling sessions only when the verified checkout root
		// itself matches. When a nested child directory gains its own .git,
		// sibling sessions in the parent repository must keep the parent remote.
		if exactCheckout {
			if err := reconcileSiblingCheckoutSnapshotsTx(
				ctx, tx, obs, existingMachine, existingRoot, existingRepoPath,
				existingNormalizedRemote,
			); err != nil {
				return nil, fmt.Errorf("reconciling sibling checkout snapshots: %w", err)
			}
		}
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, existingMachine, existingRoot, existingRemote,
			[]string{existingProject, obs.Project, sessionProject},
		); err != nil {
			return nil, fmt.Errorf("reconciling updated checkout remote: %w", err)
		}
		if err := promoteLiveSnapshotRepositoryTouchesTx(ctx, tx, obs); err != nil {
			return nil, fmt.Errorf("promoting stored touches for updated checkout remote: %w", err)
		}
		return &liveTouchPromotion{
			obs:            obs,
			fromLiveUpdate: true,
			fromRemote:     existingNormalizedRemote,
		}, nil
	}
	return nil, nil
}

// reconcileSiblingCheckoutSnapshotsTx updates other non-recorded session
// snapshots on the same verified checkout when a live remote change is
// observed, keeping aggregate evidence and stored touches consistent across
// sessions sharing that checkout.
func reconcileSiblingCheckoutSnapshotsTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	existingMachine, existingRoot, existingRepoPath, existingNormalizedRemote string,
) error {
	if existingRoot == "" && existingRepoPath == "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT snap.session_id, snap.project, snap.root_path, snap.git_remote, s.project
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE ? != '' AND snap.machine = ? AND snap.root_path = ?
		  AND snap.session_id != ? AND snap.recorded_git_remote = ''
		  AND snap.remote_resolution = ? AND s.deleted_at IS NULL
		  AND ((? != '' AND snap.normalized_remote = ?) OR (? = '' AND snap.git_remote = ''))
		UNION
		SELECT snap.session_id, snap.project, snap.root_path, snap.git_remote, s.project
		FROM session_project_identity_snapshots snap
		JOIN sessions s ON s.id = snap.session_id
		WHERE ? != '' AND snap.machine = ? AND snap.repository_path = ? AND snap.repository_path != ''
		  AND snap.session_id != ? AND snap.recorded_git_remote = ''
		  AND snap.remote_resolution = ? AND s.deleted_at IS NULL
		  AND ((? != '' AND snap.normalized_remote = ?) OR (? = '' AND snap.git_remote = ''))`,
		existingRoot, existingMachine, existingRoot,
		obs.SessionID, export.ProjectResolutionResolved,
		existingNormalizedRemote, existingNormalizedRemote, existingNormalizedRemote,
		existingRepoPath, existingMachine, existingRepoPath,
		obs.SessionID, export.ProjectResolutionResolved,
		existingNormalizedRemote, existingNormalizedRemote, existingNormalizedRemote,
	)
	if err != nil {
		return fmt.Errorf("listing sibling checkout snapshots: %w", err)
	}
	defer rows.Close()

	type siblingRow struct {
		sessionID, snapProject, rootPath, oldRemote, sessionProject string
	}
	var siblings []siblingRow
	for rows.Next() {
		var row siblingRow
		if err := rows.Scan(&row.sessionID, &row.snapProject, &row.rootPath, &row.oldRemote, &row.sessionProject); err != nil {
			return fmt.Errorf("scanning sibling checkout snapshot: %w", err)
		}
		siblings = append(siblings, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating sibling checkout snapshots: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing sibling checkout snapshots: %w", err)
	}
	if len(siblings) == 0 {
		return nil
	}

	obsTimeStr := obs.ObservedAt.UTC().Format(time.RFC3339Nano)
	for _, sib := range siblings {
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET git_remote = ?, git_remote_name = ?,
				observed_at = CASE WHEN observed_at < ? THEN ? ELSE observed_at END,
				normalized_remote = ?, key_source = ?, key = ?
			WHERE session_id = ?`,
			obs.GitRemote, obs.GitRemoteName, obsTimeStr, obsTimeStr,
			obs.NormalizedRemote, obs.KeySource, obs.Key, sib.sessionID,
		); err != nil {
			return fmt.Errorf("updating sibling checkout snapshot %s: %w", sib.sessionID, err)
		}
		sibObs := obs
		sibObs.SessionID = sib.sessionID
		sibObs.Project = sib.snapProject
		sibObs.RootPath = sib.rootPath
		if err := promoteLiveSnapshotRepositoryTouchesTx(ctx, tx, sibObs); err != nil {
			return fmt.Errorf("promoting sibling touches for %s: %w", sib.sessionID, err)
		}
		projects := []string{sib.snapProject, sib.sessionProject}
		if err := reconcileProjectIdentityAggregateKeyExec(ctx, tx, existingMachine, sib.rootPath, obs.GitRemote, projects); err != nil {
			return err
		}
		if err := reconcileProjectIdentityAggregateKeyExec(ctx, tx, existingMachine, sib.rootPath, sib.oldRemote, projects); err != nil {
			return err
		}
	}
	return nil
}

// promoteLiveSnapshotRepositoryTouchesTx upgrades stored tool_calls touches on
// the session's checkout root when a live checkout's remote changes on disk,
// preserving independently captured touch labels and LocalAncestorRootKeys.
func promoteLiveSnapshotRepositoryTouchesTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) error {
	return promoteLiveSnapshotRepositoryTouchesFilteredTx(ctx, tx, obs, false, "")
}

func promoteLiveTouchPromotionTx(
	ctx context.Context,
	tx *sql.Tx,
	promo *liveTouchPromotion,
) error {
	if promo == nil {
		return nil
	}
	return promoteLiveSnapshotRepositoryTouchesFilteredTx(
		ctx, tx, promo.obs, promo.matchRemote, promo.onlyRemote,
	)
}

func promoteLiveSnapshotRepositoryTouchesFilteredTx(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	matchRemote bool,
	onlyRemote string,
) error {
	scope, err := loadExportArchiveScope(ctx, tx)
	if errors.Is(err, ErrArchiveIDMissing) || errors.Is(err, ErrArchiveSaltMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	var observed []export.ProjectReference
	for _, rootPath := range slices.Compact([]string{obs.RootPath, obs.RepositoryPath}) {
		if rootPath == "" {
			continue
		}
		candidate := obs
		candidate.RootPath = rootPath
		ref, ok := export.RepositoryTouchReference(candidate, scope)
		if !ok || ref.Identity == nil || ref.Identity.Kind != export.ProjectKindGitRemote {
			continue
		}
		if orig := export.ResolveProjectReferenceFromObservation(candidate, scope); orig.Identity != nil && orig.Identity.RootKey != "" {
			ref.Identity.RootKey = orig.Identity.RootKey
			observed = append(observed, ref)
		}
	}
	if len(observed) == 0 {
		return nil
	}
	return promoteSessionRepositoryTouches(tx, obs.SessionID, observed, true, matchRemote, onlyRemote)
}

type contextQueryRow func(context.Context, string, ...any) rowScanner

func upsertProjectIdentityObservationExec(
	ctx context.Context,
	exec sqlContextExecer,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	inherited bool,
) (bool, error) {
	return upsertProjectIdentityObservationExecExcludingRemote(
		ctx, exec, queryRow, obs, "", inherited)
}

func upsertProjectIdentityObservationExecExcludingRemote(
	ctx context.Context,
	exec sqlContextExecer,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	excludeRemote string,
	inherited bool,
) (bool, error) {
	if obs.GitRemote == "" && obs.RemoteResolution != export.ProjectResolutionAmbiguous {
		var exists int
		query := `
			SELECT 1 FROM project_identity_observations
			WHERE project = ? AND machine = ? AND root_path = ?
			  AND (git_remote != '' OR remote_resolution = ?)`
		args := []any{
			obs.Project, obs.Machine, obs.RootPath,
			export.ProjectResolutionAmbiguous,
		}
		if excludeRemote != "" {
			query += ` AND git_remote != ?`
			args = append(args, excludeRemote)
		}
		query += ` LIMIT 1`
		err := queryRow(ctx, `
			`+strings.TrimSpace(query),
			args...,
		).Scan(&exists)
		if err == nil && exists == 1 {
			return false, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("checking project identity remote observation: %w", err)
		}
	} else if _, err := exec.ExecContext(ctx, `
		DELETE FROM project_identity_observations
		WHERE project = ? AND machine = ? AND root_path = ?
		  AND git_remote = '' AND remote_resolution != ?`,
		obs.Project, obs.Machine, obs.RootPath,
		export.ProjectResolutionAmbiguous,
	); err != nil {
		return false, fmt.Errorf("removing stale project identity root fallback: %w", err)
	}

	inheritedInt := 0
	if inherited {
		inheritedInt = 1
	}
	checkoutMissingInt := checkoutMissingColumnValue(obs)
	var existingInherited int
	var existingResolution export.ProjectResolution
	var existingNormalized, existingRemoteName, existingRepoPath string
	existingErr := queryRow(ctx, `
		SELECT remote_inherited, remote_resolution, normalized_remote,
			git_remote_name, repository_path
		FROM project_identity_observations
		WHERE project = ? AND machine = ? AND root_path = ? AND git_remote = ?`,
		obs.Project, obs.Machine, obs.RootPath, obs.GitRemote,
	).Scan(
		&existingInherited, &existingResolution, &existingNormalized,
		&existingRemoteName, &existingRepoPath,
	)
	if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
		return false, fmt.Errorf("checking existing project identity observation: %w", existingErr)
	}
	evidenceChanged := errors.Is(existingErr, sql.ErrNoRows) ||
		existingInherited != inheritedInt ||
		existingResolution != obs.RemoteResolution ||
		existingNormalized != obs.NormalizedRemote ||
		(existingRemoteName == "") != (obs.GitRemoteName == "") ||
		existingRepoPath != obs.RepositoryPath

	_, err := exec.ExecContext(ctx, `
		INSERT INTO project_identity_observations (
			source_archive_id, source_archive_salt,
			project, machine, root_path, git_remote, git_remote_name,
			remote_inherited, checkout_missing, repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
			source_archive_id = excluded.source_archive_id,
			source_archive_salt = excluded.source_archive_salt,
			git_remote_name = excluded.git_remote_name,
			remote_inherited = excluded.remote_inherited,
			checkout_missing = excluded.checkout_missing,
			repository_path = excluded.repository_path,
			worktree_name = excluded.worktree_name,
			worktree_root_path = excluded.worktree_root_path,
			worktree_relationship = excluded.worktree_relationship,
			checkout_state = excluded.checkout_state,
			git_branch = excluded.git_branch,
			remote_resolution = excluded.remote_resolution,
			remote_candidate_count = excluded.remote_candidate_count,
			observed_at = excluded.observed_at,
			normalized_remote = excluded.normalized_remote,
			key_source = excluded.key_source,
			key = excluded.key
		WHERE excluded.remote_inherited = 0
		   OR project_identity_observations.remote_inherited = 1`,
		obs.SourceArchiveID, obs.SourceArchiveSalt,
		obs.Project, obs.Machine, obs.RootPath, obs.GitRemote,
		obs.GitRemoteName, inheritedInt, checkoutMissingInt, obs.RepositoryPath, obs.WorktreeName,
		obs.WorktreeRootPath, obs.WorktreeRelationship, obs.CheckoutState,
		obs.GitBranch, obs.RemoteResolution, obs.RemoteCandidateCount,
		obs.ObservedAt.UTC().Format(time.RFC3339Nano),
		obs.NormalizedRemote, obs.KeySource, obs.Key,
	)
	if err != nil {
		return false, fmt.Errorf("upserting project identity observation: %w", err)
	}
	return evidenceChanged, nil
}

func normalizeProjectIdentityObservation(
	obs export.ProjectIdentityObservation,
) (export.ProjectIdentityObservation, error) {
	obs.Project = strings.TrimSpace(obs.Project)
	obs.SessionID = strings.TrimSpace(obs.SessionID)
	obs.SourceArchiveID = strings.TrimSpace(obs.SourceArchiveID)
	obs.SourceArchiveSalt = strings.TrimSpace(obs.SourceArchiveSalt)
	obs.Machine = strings.TrimSpace(obs.Machine)
	obs.RootPath = strings.TrimSpace(obs.RootPath)
	obs.GitRemote = export.SanitizeGitRemoteForStorage(obs.GitRemote)
	obs.GitRemoteName = strings.TrimSpace(obs.GitRemoteName)
	obs.RepositoryPath = strings.TrimSpace(obs.RepositoryPath)
	obs.WorktreeName = strings.TrimSpace(obs.WorktreeName)
	obs.WorktreeRootPath = strings.TrimSpace(obs.WorktreeRootPath)
	obs.GitBranch = strings.TrimSpace(obs.GitBranch)
	if obs.Project == "" {
		return obs, errors.New("project is required")
	}
	if obs.Machine == "" {
		return obs, errors.New("machine is required")
	}
	if obs.ObservedAt.IsZero() {
		obs.ObservedAt = time.Now().UTC()
	}
	if obs.WorktreeRelationship == "" {
		obs.WorktreeRelationship = export.WorktreeUnknown
	}
	if obs.CheckoutState == "" {
		obs.CheckoutState = export.CheckoutUnknown
	}
	if obs.RemoteResolution == "" {
		if obs.GitRemote != "" {
			obs.RemoteResolution = export.ProjectResolutionResolved
		} else if obs.RemoteCandidateCount > 1 {
			obs.RemoteResolution = export.ProjectResolutionAmbiguous
		} else {
			obs.RemoteResolution = export.ProjectResolutionUnknown
		}
	}
	if obs.RemoteResolution == export.ProjectResolutionAmbiguous {
		obs.GitRemote = ""
		obs.GitRemoteName = ""
		obs.NormalizedRemote = ""
		obs.KeySource = ""
		obs.Key = ""
		return obs, nil
	}
	identity := export.BuildStoredProjectIdentity(
		export.ProjectIdentityInput{
			RootPath:         obs.RootPath,
			GitRemote:        obs.GitRemote,
			GitRemoteName:    obs.GitRemoteName,
			WorktreeName:     obs.WorktreeName,
			WorktreeRootPath: obs.WorktreeRootPath,
		},
	)
	obs.NormalizedRemote = identity.NormalizedRemote
	obs.KeySource = identity.KeySource
	obs.Key = identity.Key
	return obs, nil
}

func scrubProjectIdentityGitRemoteCredentialsTx(
	ctx context.Context, tx *sql.Tx,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT source_archive_id, source_archive_salt,
			project, machine, root_path, git_remote, git_remote_name,
			repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		FROM project_identity_observations
		WHERE git_remote != ''`)
	if err != nil {
		return fmt.Errorf("listing project identity remotes for scrub: %w", err)
	}
	defer rows.Close()

	type pendingScrub struct {
		obs       export.ProjectIdentityObservation
		rawRemote string
	}
	var pending []pendingScrub
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		var observedAt string
		if err := rows.Scan(
			&obs.SourceArchiveID,
			&obs.SourceArchiveSalt,
			&obs.Project,
			&obs.Machine,
			&obs.RootPath,
			&obs.GitRemote,
			&obs.GitRemoteName,
			&obs.RepositoryPath,
			&obs.WorktreeName,
			&obs.WorktreeRootPath,
			&obs.WorktreeRelationship,
			&obs.CheckoutState,
			&obs.GitBranch,
			&obs.RemoteResolution,
			&obs.RemoteCandidateCount,
			&observedAt,
			&obs.NormalizedRemote,
			&obs.KeySource,
			&obs.Key,
		); err != nil {
			return fmt.Errorf("scanning project identity remote for scrub: %w", err)
		}
		if t, err := time.Parse(time.RFC3339Nano, observedAt); err == nil {
			obs.ObservedAt = t
		}
		sanitized := export.SanitizeGitRemoteForStorage(obs.GitRemote)
		if sanitized == obs.GitRemote {
			continue
		}
		pending = append(pending, pendingScrub{obs: obs, rawRemote: obs.GitRemote})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating project identity remotes for scrub: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing project identity remotes scrub rows: %w", err)
	}

	for _, scrub := range pending {
		obs := scrub.obs
		obs = export.SanitizeStoredProjectIdentityObservation(obs)
		normalized, err := normalizeProjectIdentityObservation(obs)
		if err != nil {
			return fmt.Errorf("normalizing project identity remote scrub: %w", err)
		}
		if _, err := upsertProjectIdentityObservationExecExcludingRemote(
			ctx, tx,
			func(ctx context.Context, query string, args ...any) rowScanner {
				return tx.QueryRowContext(ctx, query, args...)
			},
			normalized, scrub.rawRemote, false,
		); err != nil {
			return fmt.Errorf("scrubbing project identity remote: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM project_identity_observations
			WHERE project = ? AND machine = ? AND root_path = ?
			  AND git_remote = ?`,
			scrub.obs.Project, scrub.obs.Machine, scrub.obs.RootPath,
			scrub.rawRemote,
		); err != nil {
			return fmt.Errorf("removing raw project identity remote: %w", err)
		}
	}
	return nil
}

// ListProjectIdentityObservations returns the aggregate identity
// observations for the given raw project labels, or every stored
// observation when labels is nil. Rows are ordered by (project, machine,
// root_path, git_remote). Label lists of any size are supported: labels
// are sorted, deduplicated, and split into maxSQLVars-sized chunks so the
// IN list never exceeds SQLite's bind-variable limit. Because project is
// the leading ORDER BY key, the chunks partition the sorted label list
// into disjoint ranges, and SQLite's default BINARY collation matches
// Go's byte-wise string order, concatenating per-chunk results preserves
// the single-query global ordering.
func (db *DB) ListProjectIdentityObservations(
	ctx context.Context,
	labels []string,
) ([]export.ProjectIdentityObservation, error) {
	return db.listProjectIdentityObservationsFrom(ctx, db.getReader(), labels)
}

func (db *DB) listProjectIdentityObservationsFrom(
	ctx context.Context,
	q sessionExportQuerier,
	labels []string,
) ([]export.ProjectIdentityObservation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if labels == nil {
		return listProjectIdentityObservationsChunk(ctx, q, nil)
	}
	if len(labels) == 0 {
		return []export.ProjectIdentityObservation{}, nil
	}
	sorted := slices.Clone(labels)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var out []export.ProjectIdentityObservation
	err := queryChunked(sorted, func(chunk []string) error {
		part, err := listProjectIdentityObservationsChunk(ctx, q, chunk)
		if err != nil {
			return err
		}
		out = append(out, part...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// listProjectIdentityObservationsChunk runs one observation query for a
// single label chunk (nil means "all rows"); the chunk must already be
// within SQLite's bind-variable budget.
func listProjectIdentityObservationsChunk(
	ctx context.Context,
	q sessionExportQuerier,
	labels []string,
) ([]export.ProjectIdentityObservation, error) {
	query := `SELECT source_archive_id, source_archive_salt,
		project, machine, root_path, git_remote, git_remote_name,
		repository_path, worktree_name, worktree_root_path,
		worktree_relationship, checkout_state, git_branch,
		remote_resolution, remote_candidate_count, observed_at,
		normalized_remote, key_source, key
		FROM project_identity_observations`
	args := make([]any, 0, len(labels))
	if len(labels) > 0 {
		placeholders := make([]string, 0, len(labels))
		for _, label := range labels {
			placeholders = append(placeholders, "?")
			args = append(args, label)
		}
		query += " WHERE project IN (" + strings.Join(placeholders, ",") + ")"
	}
	query += " ORDER BY project, machine, root_path, git_remote"

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing project identity observations: %w", err)
	}
	defer rows.Close()

	var out []export.ProjectIdentityObservation
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		var observedAt string
		if err := rows.Scan(
			&obs.SourceArchiveID,
			&obs.SourceArchiveSalt,
			&obs.Project,
			&obs.Machine,
			&obs.RootPath,
			&obs.GitRemote,
			&obs.GitRemoteName,
			&obs.RepositoryPath,
			&obs.WorktreeName,
			&obs.WorktreeRootPath,
			&obs.WorktreeRelationship,
			&obs.CheckoutState,
			&obs.GitBranch,
			&obs.RemoteResolution,
			&obs.RemoteCandidateCount,
			&observedAt,
			&obs.NormalizedRemote,
			&obs.KeySource,
			&obs.Key,
		); err != nil {
			return nil, fmt.Errorf("scanning project identity observation: %w", err)
		}
		if t, err := time.Parse(time.RFC3339Nano, observedAt); err == nil {
			obs.ObservedAt = t
		}
		out = append(out, obs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating project identity observations: %w", err)
	}
	return out, nil
}

func (db *DB) listSessionProjectIdentitySnapshots(
	ctx context.Context,
	sessionIDs []string,
) (map[string]export.ProjectIdentityObservation, error) {
	return db.listSessionProjectIdentitySnapshotsFrom(
		ctx, db.getReader(), sessionIDs)
}

// ListSessionProjectIdentitySnapshotsByID returns the durable source identity
// for the requested sessions. The result is keyed by session ID and omits IDs
// without a snapshot.
func (db *DB) ListSessionProjectIdentitySnapshotsByID(
	ctx context.Context,
	sessionIDs []string,
) (map[string]export.ProjectIdentityObservation, error) {
	return db.listSessionProjectIdentitySnapshots(ctx, sessionIDs)
}

type exportArchiveIdentity struct {
	databaseID string
	scope      export.IdentityScope
}

func loadExportArchiveScope(
	ctx context.Context, q sessionExportQuerier,
) (export.IdentityScope, error) {
	archiveID, err := sessionExportMetadataValue(
		ctx, q, archiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id",
	)
	if err != nil {
		return export.IdentityScope{}, err
	}
	archiveSalt, err := sessionExportMetadataValue(
		ctx, q, archiveMetadataArchiveSaltKey, ErrArchiveSaltMissing, "archive salt",
	)
	if err != nil {
		return export.IdentityScope{}, err
	}
	archiveSalt, err = validateArchiveSalt(archiveSalt)
	if err != nil {
		return export.IdentityScope{}, err
	}
	return export.IdentityScope{ArchiveID: archiveID, ArchiveSalt: archiveSalt}, nil
}

func loadExportArchiveIdentity(
	ctx context.Context, q sessionExportQuerier,
) (exportArchiveIdentity, error) {
	databaseID, err := sessionExportMetadataValue(
		ctx, q, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id",
	)
	if err != nil {
		return exportArchiveIdentity{}, err
	}
	scope, err := loadExportArchiveScope(ctx, q)
	if err != nil {
		return exportArchiveIdentity{}, err
	}
	return exportArchiveIdentity{databaseID: databaseID, scope: scope}, nil
}

func resolveExportProjectRef(
	obs export.ProjectIdentityObservation,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
) export.ProjectReference {
	key := obs
	key.SessionID = ""
	if memo != nil {
		if ref, ok := memo[key]; ok {
			return ref
		}
	}
	ref := export.ResolveProjectReferenceFromObservation(obs, scope)
	if memo != nil {
		memo[key] = ref
	}
	return ref
}

// loadExportProjectReferences loads session_project_identity_snapshots in
// bounded chunks using only the columns needed by ResolveProjectReferenceFromObservation
// and resolves each row through memo. Sessions without a snapshot are omitted.
func (db *DB) loadExportProjectReferences(
	ctx context.Context,
	q sessionExportQuerier,
	sessionIDs []string,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
) (map[string]export.ProjectReference, error) {
	return db.loadExportProjectReferencesWithRepoRoots(ctx, q, sessionIDs, scope, memo, nil)
}

func (db *DB) loadExportProjectReferencesWithRepoRoots(
	ctx context.Context,
	q sessionExportQuerier,
	sessionIDs []string,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
	repoRootKeys map[string]string,
) (map[string]export.ProjectReference, error) {
	out := make(map[string]export.ProjectReference, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}
	if memo == nil {
		memo = make(map[export.ProjectIdentityObservation]export.ProjectReference, 64)
	}
	err := queryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := q.QueryContext(ctx, `
			SELECT snap.session_id, snap.project, snap.machine, snap.root_path,
				snap.git_remote, snap.git_remote_name, snap.remote_inherited,
				snap.repository_path, snap.worktree_name,
				snap.worktree_root_path, snap.worktree_relationship, snap.checkout_state,
				snap.git_branch, snap.remote_resolution, COALESCE(s.project, ''),
				COALESCE(s.cwd, '')
			FROM session_project_identity_snapshots snap
			LEFT JOIN sessions s ON s.id = snap.session_id
			WHERE snap.session_id IN `+placeholders, args...)
		if err != nil {
			return fmt.Errorf("listing session project identity snapshots: %w", err)
		}
		defer rows.Close()
		snapshots := make(map[string]export.ProjectIdentityObservation, len(chunk))
		sessionProjects := make(map[string]string, len(chunk))
		sessionCwds := make(map[string]string, len(chunk))
		for rows.Next() {
			var obs export.ProjectIdentityObservation
			var inheritedInt int
			var sessionProject, sessionCwd string
			if err := rows.Scan(
				&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath,
				&obs.GitRemote, &obs.GitRemoteName, &inheritedInt,
				&obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath,
				&obs.WorktreeRelationship, &obs.CheckoutState, &obs.GitBranch,
				&obs.RemoteResolution, &sessionProject, &sessionCwd,
			); err != nil {
				return fmt.Errorf("scanning session project identity snapshot: %w", err)
			}
			obs.RemoteInherited = inheritedInt != 0
			snapshots[obs.SessionID] = obs
			sessionProjects[obs.SessionID] = sessionProject
			sessionCwds[obs.SessionID] = sessionCwd
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating session project identity snapshots: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("closing session project identity snapshots: %w", err)
		}
		if err := db.resolveMappedSnapshotProjects(ctx, q, snapshots, sessionProjects, sessionCwds); err != nil {
			return err
		}
		for id, obs := range snapshots {
			// Clear RemoteInherited before memo lookup so equivalent observations share entries.
			obs.RemoteInherited = false
			out[id] = resolveExportProjectRef(obs, scope, memo)
			if repoRootKeys != nil && obs.RepositoryPath != "" && obs.RepositoryPath != obs.RootPath {
				repoObs := obs
				repoObs.RootPath = obs.RepositoryPath
				if repoRef := resolveExportProjectRef(repoObs, scope, memo); repoRef.Identity != nil && repoRef.Identity.RootKey != "" {
					repoRootKeys[id] = repoRef.Identity.RootKey
				}
			}
		}
		return nil
	})
	return out, err
}

func (db *DB) listSessionProjectIdentitySnapshotsFrom(
	ctx context.Context,
	q sessionExportQuerier,
	sessionIDs []string,
) (map[string]export.ProjectIdentityObservation, error) {
	out := make(map[string]export.ProjectIdentityObservation, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(sessionIDs))
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `
		SELECT session_id, project, machine, root_path, git_remote,
			git_remote_name, remote_inherited, checkout_missing,
			repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		FROM session_project_identity_snapshots
		WHERE session_id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing session project identity snapshots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		var observedAt string
		var inheritedInt, missingInt int
		if err := rows.Scan(
			&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath,
			&obs.GitRemote, &obs.GitRemoteName, &inheritedInt, &missingInt,
			&obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath,
			&obs.WorktreeRelationship, &obs.CheckoutState, &obs.GitBranch,
			&obs.RemoteResolution, &obs.RemoteCandidateCount, &observedAt,
			&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
		); err != nil {
			return nil, fmt.Errorf("scanning session project identity snapshot: %w", err)
		}
		obs.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
		if err != nil {
			return nil, fmt.Errorf(
				"parsing session project identity snapshot timestamp: %w", err,
			)
		}
		obs.RemoteInherited = inheritedInt != 0
		obs.CheckoutMissing = missingInt > 0
		obs.CheckoutPresent = missingInt < 0
		out[obs.SessionID] = obs
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session project identity snapshots: %w", err)
	}
	return out, nil
}

func checkoutMissingColumnValue(obs export.ProjectIdentityObservation) int {
	if obs.CheckoutMissing {
		return 1
	}
	if obs.CheckoutPresent {
		return -1
	}
	return 0
}

// resolveMappedSnapshotProjects aligns a resolved remote-backed snapshot's
// export project label with its session's effective project only when an active
// worktree mapping proves that mapping and no manual session assignment exists.
// This covers both locally inherited custom-mapped worktrees and origin-imported
// snapshots whose remote_inherited flag was not carried over metadata sync.
// Stored snapshot source labels remain untouched in SQLite.
func (db *DB) resolveMappedSnapshotProjects(
	ctx context.Context,
	q sessionExportQuerier,
	snapshots map[string]export.ProjectIdentityObservation,
	sessionProjects map[string]string,
	sessionCwds map[string]string,
) error {
	var candidateIDs []string
	matchPaths := make(map[string]string)
	for id, obs := range snapshots {
		effective := strings.TrimSpace(sessionProjects[id])
		matchPath := cmp.Or(strings.TrimSpace(sessionCwds[id]), strings.TrimSpace(obs.RootPath))
		if obs.RemoteResolution != export.ProjectResolutionResolved ||
			obs.GitRemote == "" ||
			effective == "" ||
			obs.Project == effective ||
			matchPath == "" {
			continue
		}
		candidateIDs = append(candidateIDs, id)
		matchPaths[id] = matchPath
	}
	if len(candidateIDs) == 0 {
		return nil
	}
	assigned := map[string]bool{}
	if err := queryChunked(candidateIDs, func(chunk []string) error {
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, err := q.QueryContext(ctx, `
			SELECT session_id
			FROM session_project_assignments
			WHERE session_id IN (`+strings.Join(placeholders, ",")+`)`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("checking session project assignments for mapped export: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("scanning session project assignment: %w", err)
			}
			assigned[id] = true
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	mappingsByMachine := map[string][]WorktreeProjectMapping{}
	for _, id := range candidateIDs {
		if assigned[id] {
			continue
		}
		obs := snapshots[id]
		effective := strings.TrimSpace(sessionProjects[id])
		mappings, loaded := mappingsByMachine[obs.Machine]
		if !loaded {
			var err error
			mappings, err = db.loadActiveWorktreeMappings(ctx, q, obs.Machine)
			if err != nil {
				return fmt.Errorf("loading worktree mappings for mapped export: %w", err)
			}
			mappingsByMachine[obs.Machine] = mappings
		}
		current := cmp.Or(strings.TrimSpace(obs.Project), effective)
		if mapped, ok := ResolveWorktreeProjectFromMappings(mappings, matchPaths[id], current); ok && mapped == effective {
			obs.Project = effective
			snapshots[id] = obs
		}
	}
	return nil
}

// ListSessionProjectIdentitySnapshots returns the immutable per-session
// identity facts used by mirror push. Aggregate observations are deliberately
// not substituted because they lose historical worktree and remote context.
func (db *DB) ListSessionProjectIdentitySnapshots(
	ctx context.Context,
) ([]export.ProjectIdentityObservation, error) {
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT session_id, project, machine, root_path, git_remote,
			git_remote_name, repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		FROM session_project_identity_snapshots
		ORDER BY session_id`)
	if err != nil {
		return nil, fmt.Errorf("listing all session project identity snapshots: %w", err)
	}
	defer rows.Close()
	var out []export.ProjectIdentityObservation
	for rows.Next() {
		var obs export.ProjectIdentityObservation
		var observedAt string
		if err := rows.Scan(
			&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath,
			&obs.GitRemote, &obs.GitRemoteName, &obs.RepositoryPath,
			&obs.WorktreeName, &obs.WorktreeRootPath,
			&obs.WorktreeRelationship, &obs.CheckoutState, &obs.GitBranch,
			&obs.RemoteResolution, &obs.RemoteCandidateCount, &observedAt,
			&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
		); err != nil {
			return nil, fmt.Errorf("scanning session project identity snapshot: %w", err)
		}
		obs.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
		if err != nil {
			return nil, fmt.Errorf(
				"parsing session project identity snapshot timestamp: %w", err,
			)
		}
		out = append(out, obs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session project identity snapshots: %w", err)
	}
	return out, nil
}

// ListPublishableSessionProjectIdentitySnapshots returns authoritative source
// snapshots owned by sessions in the current project scope. sessionIDs limits
// the result when non-nil; an empty non-nil slice returns no rows. Placeholder
// snapshots created before a session is inspected are deliberately excluded.
func (db *DB) ListPublishableSessionProjectIdentitySnapshots(
	ctx context.Context,
	sessionIDs, projects, excludeProjects []string,
) ([]export.ProjectIdentityObservation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if sessionIDs != nil && len(sessionIDs) == 0 {
		return nil, nil
	}

	query := func(ids []string) ([]export.ProjectIdentityObservation, error) {
		predicates := []string{
			"owner.deleted_at IS NULL",
			"(TRIM(snap.key_source) != '' OR TRIM(snap.worktree_root_path) != '')",
		}
		var args []any
		appendSet := func(expression string, values []string, negate bool) {
			if len(values) == 0 {
				return
			}
			placeholders := make([]string, len(values))
			for i, value := range values {
				placeholders[i] = "?"
				args = append(args, value)
			}
			op := " IN "
			if negate {
				op = " NOT IN "
			}
			predicates = append(
				predicates,
				expression+op+"("+strings.Join(placeholders, ",")+")",
			)
		}
		appendSet("owner.project", projects, false)
		appendSet("owner.project", excludeProjects, true)
		appendSet("snap.session_id", ids, false)

		rows, err := db.getReader().QueryContext(ctx, `
			SELECT snap.session_id, snap.project, snap.machine, snap.root_path,
				snap.git_remote, snap.git_remote_name, snap.repository_path,
				snap.worktree_name, snap.worktree_root_path,
				snap.worktree_relationship, snap.checkout_state,
				snap.git_branch, snap.remote_resolution,
				snap.remote_candidate_count, snap.observed_at,
				snap.normalized_remote, snap.key_source, snap.key
			FROM session_project_identity_snapshots snap
			JOIN sessions owner ON owner.id = snap.session_id
			WHERE `+strings.Join(predicates, " AND ")+`
			ORDER BY snap.session_id`, args...)
		if err != nil {
			return nil, fmt.Errorf(
				"listing publishable session project identity snapshots: %w",
				err,
			)
		}
		defer rows.Close()

		var out []export.ProjectIdentityObservation
		for rows.Next() {
			var obs export.ProjectIdentityObservation
			var observedAt string
			if err := rows.Scan(
				&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath,
				&obs.GitRemote, &obs.GitRemoteName, &obs.RepositoryPath,
				&obs.WorktreeName, &obs.WorktreeRootPath,
				&obs.WorktreeRelationship, &obs.CheckoutState,
				&obs.GitBranch, &obs.RemoteResolution,
				&obs.RemoteCandidateCount, &observedAt,
				&obs.NormalizedRemote, &obs.KeySource, &obs.Key,
			); err != nil {
				return nil, fmt.Errorf(
					"scanning publishable session project identity snapshot: %w",
					err,
				)
			}
			obs.ObservedAt, err = time.Parse(time.RFC3339Nano, observedAt)
			if err != nil {
				return nil, fmt.Errorf(
					"parsing publishable session identity timestamp: %w", err,
				)
			}
			out = append(out, obs)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf(
				"iterating publishable session project identity snapshots: %w",
				err,
			)
		}
		return out, nil
	}

	if sessionIDs == nil {
		return query(nil)
	}
	chunkSize := max(maxSQLVars-len(projects)-len(excludeProjects), 1)
	var out []export.ProjectIdentityObservation
	err := QueryChunkedSize(sessionIDs, chunkSize, func(ids []string) error {
		rows, err := query(ids)
		if err != nil {
			return err
		}
		out = append(out, rows...)
		return nil
	})
	return out, err
}

func (db *DB) BuildProjectIdentityMap(
	ctx context.Context,
	labels []string,
) (map[string]export.ProjectMapEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if labels != nil && len(labels) == 0 {
		return map[string]export.ProjectMapEntry{}, nil
	}
	observations, err := db.ListProjectIdentityObservations(ctx, labels)
	if err != nil {
		return nil, err
	}
	archiveID, err := db.GetArchiveID(ctx)
	if err != nil {
		return nil, err
	}
	archiveSalt, err := db.GetArchiveSalt(ctx)
	if err != nil {
		return nil, err
	}
	return export.BuildProjectsMapWithScope(labels, observations, export.IdentityScope{
		ArchiveID: archiveID, ArchiveSalt: archiveSalt,
	}), nil
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating database id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(b[:])
	return fmt.Sprintf(
		"%s-%s-%s-%s-%s",
		encoded[0:8], encoded[8:12], encoded[12:16],
		encoded[16:20], encoded[20:32],
	), nil
}
