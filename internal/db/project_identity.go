package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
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
	applied, err := db.upsertProjectIdentityObservationWithSnapshotProjectTxContext(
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

	if strings.TrimSpace(s.GitBranch) == "" {
		fallbackBranch := ""
		if obs.Project != "" && strings.TrimSpace(snapshotProject) != "" {
			fallbackBranch = strings.TrimSpace(obs.GitBranch)
		}
		if s.GitBranch, err = resolveSessionGitBranchTx(ctx, tx, s.ID, s.Agent, fallbackBranch); err != nil {
			return sessionUpsertResult{}, err
		}
	}

	result, err := upsertSessionExec(ctx, tx,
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
	if obs.Project != "" {
		if _, err := db.upsertProjectIdentityObservationWithSnapshotProjectTxContext(
			ctx, tx, obs, snapshotProject, result.inserted, true, s.RecordedProject,
		); err != nil {
			return sessionUpsertResult{}, err
		}
	}
	if err := result.reconcileProjectIdentityTx(ctx, tx, s, obs.Project); err != nil {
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
	_, err := db.upsertProjectIdentityObservationWithSnapshotProjectTxContext(
		ctx, tx, obs, obs.Project, false, false, false,
	)
	return err
}

func (db *DB) upsertProjectIdentityObservationWithSnapshotProjectTxContext(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	sessionInserted bool,
	allowSnapshotProjectCorrection bool,
	recordedProject bool,
) (bool, error) {
	normalized, err := normalizeProjectIdentityObservation(obs)
	if err != nil {
		return false, err
	}
	if !recordedProject {
		normalized, err = db.attributeRepositoryObservationTx(ctx, tx, normalized, snapshotProject)
		if err != nil {
			return false, err
		}
	}
	if newer, err := findNewerLiveCheckoutRemoteTx(ctx, tx, normalized); err != nil {
		return false, err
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
			return false, nil
		}
		if !errors.Is(snapErr, sql.ErrNoRows) {
			return false, fmt.Errorf("checking existing snapshot before stale rejection: %w", snapErr)
		}
		normalized.GitRemote = newer.gitRemote
		normalized.GitRemoteName = newer.gitRemoteName
		normalized.ObservedAt = newer.observedAt
		normalized.NormalizedRemote = ""
		normalized.KeySource = ""
		normalized.Key = ""
		normalized, err = normalizeProjectIdentityObservation(normalized)
		if err != nil {
			return false, err
		}
	}
	if err := upsertProjectIdentityObservationExec(
		ctx, tx,
		func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		normalized,
	); err != nil {
		return false, err
	}
	if err := writeSessionProjectIdentitySnapshotExec(
		ctx, tx,
		func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		normalized, snapshotProject, sessionInserted,
		allowSnapshotProjectCorrection,
	); err != nil {
		return false, err
	}
	return true, nil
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
		  AND snap.recorded_git_remote = '' AND snap.remote_resolution = 'resolved'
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
		  AND snap.recorded_git_remote = '' AND snap.remote_resolution = 'resolved'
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

func writeSessionProjectIdentitySnapshotExec(
	ctx context.Context,
	tx *sql.Tx,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	sessionInserted bool,
	allowProjectCorrection bool,
) error {
	snapshotProject = strings.TrimSpace(snapshotProject)
	if snapshotProject == "" {
		if !sessionInserted {
			return nil
		}
		sessionID := strings.TrimSpace(obs.SessionID)
		if sessionID == "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM session_project_identity_snapshots
			WHERE session_id = ?`, sessionID); err != nil {
			return fmt.Errorf("deleting session project identity snapshot: %w", err)
		}
		return nil
	}
	snapshot := obs
	snapshot.Project = snapshotProject
	snapshot, err := normalizeProjectIdentityObservation(snapshot)
	if err != nil {
		return err
	}
	return upsertSessionProjectIdentitySnapshotExec(
		ctx, tx, queryRow, snapshot, allowProjectCorrection,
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
		previousProject string
		currentProject  string
	}
	var restores []projectRestore
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.project, snap.project
		FROM sessions s
		JOIN session_project_identity_snapshots snap
		  ON snap.session_id = s.id
		WHERE snap.project != ''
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
	for _, restore := range restores {
		if err := reconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, restore.sessionID,
			[]string{restore.previousProject, restore.currentProject},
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

func (r sessionUpsertResult) reconcileProjectIdentityTx(ctx context.Context, tx *sql.Tx, s Session, observed string) error {
	if (r.inserted || r.previousProject == r.currentProject) && s.Project == r.currentProject &&
		(observed == "" || observed == r.currentProject) {
		return nil
	}
	return reconcileSessionProjectIdentityAggregatesTx(ctx, tx, s.ID,
		[]string{r.previousProject, s.Project, observed, r.currentProject})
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
	err := tx.QueryRowContext(ctx, `
		SELECT machine, root_path, git_remote
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, sessionID,
	).Scan(&machine, &rootPath, &gitRemote)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading session project identity key: %w", err)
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
				root_path, git_remote, git_remote_name, repository_path,
				worktree_name, worktree_root_path, worktree_relationship,
				checkout_state, git_branch, remote_resolution,
				remote_candidate_count, observed_at, normalized_remote,
				key_source, key
			)
			SELECT '', '', ?, snap.machine,
				snap.root_path, snap.git_remote, snap.git_remote_name,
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
			ORDER BY (snap.remote_resolution = 'ambiguous') DESC,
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

func upsertSessionProjectIdentitySnapshotExec(
	ctx context.Context,
	tx *sql.Tx,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	allowProjectCorrection bool,
) error {
	if obs.SessionID == "" {
		return nil
	}
	var sessionProject, sessionCwd, sessionGitBranch, sessionAgent string
	if err := queryRow(ctx, `SELECT project, cwd, git_branch, agent FROM sessions WHERE id = ?`,
		obs.SessionID).Scan(&sessionProject, &sessionCwd, &sessionGitBranch, &sessionAgent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("checking session for project identity snapshot: %w", err)
	}
	var existing export.ProjectResolution
	var existingKey string
	var existingProject string
	var existingPathExact bool
	var existingRemote string
	var existingRecordedRemote string
	var existingMachine, existingRoot, existingRepoPath, existingWorktreeRoot, existingNormalizedRemote, existingObservedAtStr string
	var existingCheckoutState export.CheckoutState
	var existingGitBranch string
	err := queryRow(ctx, `
		SELECT remote_resolution, key, project, git_remote, recorded_git_remote,
			machine, root_path, repository_path, worktree_root_path, normalized_remote,
			observed_at, path_exact, checkout_state, git_branch
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, obs.SessionID).Scan(
		&existing, &existingKey, &existingProject, &existingRemote,
		&existingRecordedRemote, &existingMachine, &existingRoot,
		&existingRepoPath, &existingWorktreeRoot, &existingNormalizedRemote,
		&existingObservedAtStr, &existingPathExact, &existingCheckoutState, &existingGitBranch,
	)
	liveRemoteUpdate := false
	sourceOverridesCheckout := false
	exactCheckout := false
	if err == nil {
		existingObservedAt, parseErr := time.Parse(time.RFC3339Nano, existingObservedAtStr)
		hasExistingObservedAt := parseErr == nil
		// A source-recorded URL repairs an empty or ambiguous remote.
		recordedRepair := obs.SourceRecorded && obs.GitRemote != "" &&
			(existing == export.ProjectResolutionAmbiguous ||
				(existing == export.ProjectResolutionResolved &&
					strings.TrimSpace(existingRemote) == ""))
		// A recorded URL supersedes a checkout URL when this cwd is verified
		// or the stored path is unverified. Keep earlier source URLs intact.
		sourceOverridesCheckout = obs.SourceRecorded && (obs.PathExact || !existingPathExact) && obs.GitRemote != "" &&
			existing == export.ProjectResolutionResolved && existingRemote != "" &&
			existingNormalizedRemote != obs.NormalizedRemote &&
			(existingRecordedRemote == "" || existingRecordedRemote == obs.GitRemote)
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
		liveRemoteUpdate = !obs.SourceRecorded &&
			(!obs.PathExact || obs.WorktreeRelationship != export.WorktreeLinked || existingNormalizedRemote == "" || (existingPathExact && existingRepoPath == obs.RepositoryPath)) &&
			strings.TrimSpace(existingRecordedRemote) == "" &&
			existing == export.ProjectResolutionResolved &&
			obs.RemoteResolution == export.ProjectResolutionResolved &&
			obs.GitRemote != "" &&
			existingNormalizedRemote != obs.NormalizedRemote &&
			notOlder &&
			(exactCheckout || descendantCheckout)
		// A source-backed root equal to the stored one verifies it.
		confirmsStoredPaths := obs.PathExact && !existingPathExact &&
			existingMachine == obs.Machine && existingRoot == obs.RootPath &&
			existingRepoPath == obs.RepositoryPath && (existingWorktreeRoot == "" || existingWorktreeRoot == obs.WorktreeRootPath)
		confirmsLinkedPaths := obs.PathExact && (!existingPathExact || existingRepoPath == existingRoot) &&
			obs.WorktreeRelationship == export.WorktreeLinked &&
			(existingNormalizedRemote == "" || existingNormalizedRemote == obs.NormalizedRemote) &&
			existingMachine == obs.Machine && existingRoot == obs.RootPath &&
			(existingRepoPath == "" || existingRepoPath == existingRoot || existingRepoPath == obs.RepositoryPath) &&
			(existingWorktreeRoot == "" || existingWorktreeRoot == existingRoot)
		adoptsSourceRoot := !existingPathExact && existing == export.ProjectResolutionUnknown && existingMachine == obs.Machine && sourceRootAdoptsCwd(obs, existingRoot, existingRepoPath, existingWorktreeRoot, existingRemote+existingRecordedRemote)
		preserveExisting := !recordedRepair && !sourceOverridesCheckout && !liveRemoteUpdate && !adoptsSourceRoot &&
			(existing == export.ProjectResolutionResolved ||
				existing == export.ProjectResolutionAmbiguous ||
				(obs.RemoteResolution == export.ProjectResolutionUnknown &&
					(obs.Key == "" || strings.TrimSpace(existingKey) != "")))
		if preserveExisting {
			if confirmsLinkedPaths {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET path_exact = 1, repository_path = ?, worktree_root_path = ?, worktree_relationship = ?
					WHERE session_id = ?`,
					obs.RepositoryPath, obs.WorktreeRootPath, obs.WorktreeRelationship, obs.SessionID); err != nil {
					return fmt.Errorf("verifying linked worktree paths: %w", err)
				}
			}
			if err := recordPreservedEvidenceExec(
				ctx, tx, obs, confirmsStoredPaths, existingRecordedRemote,
			); err != nil {
				return err
			}
			// Advance observed_at when a verified live checkout re-confirms the
			// stored remote at a newer timestamp so delayed older observations
			// cannot replace it.
			if !obs.SourceRecorded && obs.GitRemote != "" && obs.GitRemoteName != "" &&
				existing == export.ProjectResolutionResolved &&
				obs.RemoteResolution == export.ProjectResolutionResolved &&
				existingNormalizedRemote == obs.NormalizedRemote &&
				exactCheckout && (!hasExistingObservedAt || obs.ObservedAt.After(existingObservedAt)) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET observed_at = ? WHERE session_id = ?`,
					obs.ObservedAt.UTC().Format(time.RFC3339Nano), obs.SessionID); err != nil {
					return fmt.Errorf("refreshing confirmed checkout timestamp: %w", err)
				}
			}
			if allowProjectCorrection && existingProject != obs.Project {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET project = ?
					WHERE session_id = ?`, obs.Project, obs.SessionID); err != nil {
					return fmt.Errorf(
						"correcting session project identity snapshot label: %w", err,
					)
				}
			}
			if (existingCheckoutState == "" || existingCheckoutState == export.CheckoutUnknown) &&
				obs.CheckoutState != "" && obs.CheckoutState != export.CheckoutUnknown {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_project_identity_snapshots
					SET checkout_state = ?, git_branch = ?
					WHERE session_id = ?`,
					obs.CheckoutState, obs.GitBranch, obs.SessionID); err != nil {
					return fmt.Errorf("recording newly discovered checkout state: %w", err)
				}
				existingCheckoutState = obs.CheckoutState
				existingGitBranch = obs.GitBranch
			}
			if existingGitBranch != "" {
				if _, err := syncSessionGitBranchFromSnapshotTx(ctx, tx, obs.SessionID, sessionAgent); err != nil {
					return err
				}
			}
			return nil
		}
		if (liveRemoteUpdate || sourceOverridesCheckout) && !allowProjectCorrection && existingProject != "" {
			obs.Project = existingProject
		}
		// Keep a previously recorded checkout state (branch or detached HEAD)
		// across remote/root identity repairs unless the session itself holds a
		// different parser-supplied branch.
		if existingCheckoutState != "" && existingCheckoutState != export.CheckoutUnknown &&
			(sessionGitBranch == "" || sessionGitBranch == existingGitBranch) {
			obs.CheckoutState = existingCheckoutState
			obs.GitBranch = existingGitBranch
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("checking session project identity snapshot: %w", err)
	}

	recordedRemote := ""
	if obs.SourceRecorded {
		recordedRemote = obs.GitRemote
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_project_identity_snapshots (
			session_id, project, machine, root_path, git_remote,
			git_remote_name, recorded_git_remote, repository_path, worktree_name,
			worktree_root_path, worktree_relationship, checkout_state,
			git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key, path_exact
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			project = excluded.project,
			machine = excluded.machine,
			root_path = excluded.root_path,
			git_remote = excluded.git_remote,
			git_remote_name = excluded.git_remote_name,
			recorded_git_remote = COALESCE(NULLIF(excluded.recorded_git_remote, ''),
				session_project_identity_snapshots.recorded_git_remote),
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
			key = excluded.key,
			path_exact = CASE
				WHEN excluded.path_exact = 1 THEN 1
				WHEN root_path != excluded.root_path OR repository_path != excluded.repository_path OR worktree_root_path != excluded.worktree_root_path OR machine != excluded.machine THEN 0
				ELSE path_exact END`,
		obs.SessionID, obs.Project, obs.Machine, obs.RootPath,
		obs.GitRemote, obs.GitRemoteName, recordedRemote, obs.RepositoryPath,
		obs.WorktreeName, obs.WorktreeRootPath, obs.WorktreeRelationship,
		obs.CheckoutState, obs.GitBranch, obs.RemoteResolution,
		obs.RemoteCandidateCount, obs.ObservedAt.UTC().Format(time.RFC3339Nano),
		obs.NormalizedRemote, obs.KeySource, obs.Key, obs.PathExact,
	)
	if err != nil {
		return fmt.Errorf("upserting session project identity snapshot: %w", err)
	}
	if strings.TrimSpace(obs.GitBranch) != "" {
		if _, err := syncSessionGitBranchFromSnapshotTx(ctx, tx, obs.SessionID, sessionAgent); err != nil {
			return err
		}
	}
	if existingMachine != "" && obs.SourceRecorded && (existingRemote == "" || sourceOverridesCheckout) {
		// Reconcile the old evidence across source and effective labels.
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, existingMachine, existingRoot, existingRemote,
			[]string{existingProject, obs.Project, sessionProject},
		); err != nil {
			return fmt.Errorf("reconciling recovered project identity root: %w", err)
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
				return fmt.Errorf("reconciling sibling checkout snapshots: %w", err)
			}
		}
		if err := reconcileProjectIdentityAggregateKeyExec(
			ctx, tx, existingMachine, existingRoot, existingRemote,
			[]string{existingProject, obs.Project, sessionProject},
		); err != nil {
			return fmt.Errorf("reconciling updated checkout remote: %w", err)
		}
	}
	return nil
}

// resolveSessionGitBranchTx resolves a blank git_branch from checkout identity
// evidence for providers whose parser does not extract branch metadata,
// preserving any historical snapshot checkout state (named branch or detached
// HEAD) over fallbackBranch.
func resolveSessionGitBranchTx(
	ctx context.Context, tx *sql.Tx, sessionID, agent, fallbackBranch string,
) (string, error) {
	if parser.ProviderSupportsGitBranch(parser.AgentType(agent)) {
		return "", nil
	}
	var existingState export.CheckoutState
	var existingBranch string
	err := tx.QueryRowContext(ctx, `
		SELECT checkout_state, git_branch
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, sessionID).Scan(&existingState, &existingBranch)
	if errors.Is(err, sql.ErrNoRows) {
		return strings.TrimSpace(fallbackBranch), nil
	}
	if err != nil {
		return "", fmt.Errorf("reading session project identity branch: %w", err)
	}
	if trimmed := strings.TrimSpace(existingBranch); trimmed != "" {
		return trimmed, nil
	}
	if existingState != "" && existingState != export.CheckoutUnknown {
		return "", nil
	}
	return strings.TrimSpace(fallbackBranch), nil
}

// syncSessionGitBranchFromSnapshotTx copies a non-empty snapshot git_branch
// onto a blank sessions.git_branch for branchless providers and bumps
// local_modified_at so replica push windows re-select the session.
func syncSessionGitBranchFromSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID, agent string) (bool, error) {
	if strings.TrimSpace(sessionID) == "" || parser.ProviderSupportsGitBranch(parser.AgentType(agent)) {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET git_branch = (SELECT snap.git_branch FROM session_project_identity_snapshots snap WHERE snap.session_id = sessions.id),
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ? AND git_branch = ''
		  AND EXISTS (SELECT 1 FROM session_project_identity_snapshots snap WHERE snap.session_id = sessions.id AND snap.git_branch != '')`,
		sessionID)
	if err != nil {
		return false, fmt.Errorf("syncing session git_branch from snapshot: %w", err)
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0, nil
}

// recordPreservedEvidenceExec keeps source evidence on a snapshot whose
// historical identity wins.
func recordPreservedEvidenceExec(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	confirmsStoredPaths bool,
	existingRecordedRemote string,
) error {
	if confirmsStoredPaths {
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET path_exact = 1 WHERE session_id = ?`,
			obs.SessionID); err != nil {
			return fmt.Errorf("verifying stored session paths: %w", err)
		}
	}
	if obs.SourceRecorded && (existingRecordedRemote == "" || existingRecordedRemote == obs.GitRemote) {
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET recorded_git_remote = ? WHERE session_id = ?`,
			obs.GitRemote, obs.SessionID); err != nil {
			return fmt.Errorf("saving recorded repository URL: %w", err)
		}
	}
	return nil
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

type contextQueryRow func(context.Context, string, ...any) rowScanner

func upsertProjectIdentityObservationExec(
	ctx context.Context,
	exec sqlContextExecer,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
) error {
	return upsertProjectIdentityObservationExecExcludingRemote(
		ctx, exec, queryRow, obs, "")
}

func upsertProjectIdentityObservationExecExcludingRemote(
	ctx context.Context,
	exec sqlContextExecer,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
	excludeRemote string,
) error {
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
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("checking project identity remote observation: %w", err)
		}
	} else if _, err := exec.ExecContext(ctx, `
		DELETE FROM project_identity_observations
		WHERE project = ? AND machine = ? AND root_path = ?
		  AND git_remote = '' AND remote_resolution != ?`,
		obs.Project, obs.Machine, obs.RootPath,
		export.ProjectResolutionAmbiguous,
	); err != nil {
		return fmt.Errorf("removing stale project identity root fallback: %w", err)
	}

	_, err := exec.ExecContext(ctx, `
		INSERT INTO project_identity_observations (
			source_archive_id, source_archive_salt,
			project, machine, root_path, git_remote, git_remote_name,
			repository_path, worktree_name, worktree_root_path,
			worktree_relationship, checkout_state, git_branch,
			remote_resolution, remote_candidate_count, observed_at,
			normalized_remote, key_source, key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project, machine, root_path, git_remote) DO UPDATE SET
			source_archive_id = excluded.source_archive_id,
			source_archive_salt = excluded.source_archive_salt,
			git_remote_name = excluded.git_remote_name,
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
		obs.SourceArchiveID, obs.SourceArchiveSalt,
		obs.Project, obs.Machine, obs.RootPath, obs.GitRemote,
		obs.GitRemoteName, obs.RepositoryPath, obs.WorktreeName,
		obs.WorktreeRootPath, obs.WorktreeRelationship, obs.CheckoutState,
		obs.GitBranch, obs.RemoteResolution, obs.RemoteCandidateCount,
		obs.ObservedAt.UTC().Format(time.RFC3339Nano),
		obs.NormalizedRemote, obs.KeySource, obs.Key,
	)
	if err != nil {
		return fmt.Errorf("upserting project identity observation: %w", err)
	}
	return nil
}

func normalizeProjectIdentityObservation(
	obs export.ProjectIdentityObservation,
) (export.ProjectIdentityObservation, error) {
	// Another machine or a file can supply these values.
	for _, field := range []*string{
		&obs.SessionID, &obs.SourceArchiveID, &obs.SourceArchiveSalt, &obs.Project, &obs.Machine, &obs.RootPath,
		&obs.GitRemote, &obs.GitRemoteName, &obs.RepositoryPath, &obs.WorktreeName, &obs.WorktreeRootPath, &obs.GitBranch,
	} {
		*field = SanitizeUTF8(*field)
	}
	obs.RemoteCandidateCount = min(max(obs.RemoteCandidateCount, 0), math.MaxInt32)
	if !isPlausibleTime(obs.ObservedAt) {
		obs.ObservedAt = time.Time{}
	}
	obs.Project = strings.TrimSpace(obs.Project)
	obs.SessionID = strings.TrimSpace(obs.SessionID)
	obs.SourceArchiveID = strings.TrimSpace(obs.SourceArchiveID)
	obs.SourceArchiveSalt = strings.TrimSpace(obs.SourceArchiveSalt)
	obs.Machine = strings.TrimSpace(obs.Machine)
	if strings.TrimSpace(obs.RootPath) == "" {
		obs.RootPath = ""
	}
	obs.GitRemote = export.SanitizeGitRemoteForStorage(obs.GitRemote)
	obs.GitRemoteName = strings.TrimSpace(obs.GitRemoteName)
	if strings.TrimSpace(obs.RepositoryPath) == "" {
		obs.RepositoryPath = ""
	}
	obs.WorktreeName = strings.TrimSpace(obs.WorktreeName)
	if strings.TrimSpace(obs.WorktreeRootPath) == "" {
		obs.WorktreeRootPath = ""
	}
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
		if err := upsertProjectIdentityObservationExecExcludingRemote(
			ctx, tx,
			func(ctx context.Context, query string, args ...any) rowScanner {
				return tx.QueryRowContext(ctx, query, args...)
			},
			normalized, scrub.rawRemote,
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
func loadExportProjectReferences(
	ctx context.Context,
	q sessionExportQuerier,
	sessionIDs []string,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
) (map[string]export.ProjectReference, error) {
	loaded, err := loadExportProjectReferencesWithDetails(ctx, q, sessionIDs, scope, memo, false)
	return loaded.references, err
}

type exportProjectReferences struct {
	references   map[string]export.ProjectReference
	observations map[string]export.ProjectIdentityObservation
}

func loadExportProjectReferencesWithDetails(
	ctx context.Context,
	q sessionExportQuerier,
	sessionIDs []string,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
	includeObservations bool,
) (exportProjectReferences, error) {
	out := exportProjectReferences{references: make(map[string]export.ProjectReference, len(sessionIDs))}
	if includeObservations {
		out.observations = make(map[string]export.ProjectIdentityObservation, len(sessionIDs))
	}
	if len(sessionIDs) == 0 {
		return out, nil
	}
	if memo == nil {
		memo = make(map[export.ProjectIdentityObservation]export.ProjectReference, 64)
	}
	err := queryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := InPlaceholders(chunk)
		rows, err := q.QueryContext(ctx, `
			SELECT session_id, project, machine, root_path, git_remote,
				git_remote_name, repository_path, worktree_name,
				worktree_root_path, worktree_relationship, checkout_state,
				git_branch, remote_resolution, path_exact
			FROM session_project_identity_snapshots
			WHERE session_id IN `+placeholders, args...)
		if err != nil {
			return fmt.Errorf("listing session project identity snapshots: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var obs export.ProjectIdentityObservation
			var pathExact bool
			if err := rows.Scan(
				&obs.SessionID, &obs.Project, &obs.Machine, &obs.RootPath,
				&obs.GitRemote, &obs.GitRemoteName, &obs.RepositoryPath,
				&obs.WorktreeName, &obs.WorktreeRootPath,
				&obs.WorktreeRelationship, &obs.CheckoutState, &obs.GitBranch,
				&obs.RemoteResolution, &pathExact,
			); err != nil {
				return fmt.Errorf("scanning session project identity snapshot: %w", err)
			}
			var withheld bool
			if !pathExact {
				full := resolveExportProjectRef(obs, scope, memo)
				withheld = full.Resolution == export.ProjectResolutionResolved && full.Identity != nil
				obs.RootPath, obs.RepositoryPath, obs.WorktreeRootPath = "", "", ""
			}
			if includeObservations {
				out.observations[obs.SessionID] = obs
			}
			ref := resolveExportProjectRef(obs, scope, memo)
			ref.PathWithheld = withheld
			out.references[obs.SessionID] = ref
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating session project identity snapshots: %w", err)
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
			git_remote_name, repository_path, worktree_name,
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
		out[obs.SessionID] = obs
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating session project identity snapshots: %w", err)
	}
	return out, nil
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
			observed_at, normalized_remote, key_source, key, path_exact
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
			&obs.NormalizedRemote, &obs.KeySource, &obs.Key, &obs.PathExact,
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

// sourceRootAdoptsCwd reports whether a source-recorded git root replaces a
// stored root that was only ever a cwd at or inside it: no remote, recorded
// URL, or repository backs the stored root.
func sourceRootAdoptsCwd(obs export.ProjectIdentityObservation, root, repoPath, worktreeRoot, remotes string) bool {
	return obs.PathExact && obs.RepositoryPath == obs.RootPath && repoPath == "" && strings.TrimSpace(remotes) == "" &&
		(worktreeRoot == "" || worktreeRoot == root) && storedRootWithin(root, obs.RootPath)
}

// storedRootWithin reports whether stored is root or lies under it.
func storedRootWithin(stored, root string) bool {
	normStored, ok1 := export.NormalizeStoredRootPath(stored)
	normRoot, ok2 := export.NormalizeStoredRootPath(root)
	return ok1 && ok2 && (normStored == normRoot || strings.HasPrefix(normStored, strings.TrimSuffix(normRoot, "/")+"/"))
}
