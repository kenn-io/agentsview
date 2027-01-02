package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	ArchiveMetadataDatabaseIDKey  = "database_id"
	ArchiveMetadataArchiveIDKey   = "archive_id"
	ArchiveMetadataArchiveSaltKey = "archive_salt"
)

var (
	ErrDatabaseIDMissing  = errors.New("database id is missing")
	ErrArchiveIDMissing   = errors.New("archive id is missing")
	ErrArchiveSaltMissing = errors.New("archive salt is missing")
	ErrArchiveSaltInvalid = errors.New("archive salt is invalid")
)

func ValidateArchiveSalt(salt string) (string, error) {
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

func (db *DB) GetDatabaseID(ctx context.Context) (string, error) {
	if db.externalDatabaseID != nil {
		return db.externalDatabaseID(ctx)
	}
	id, _, err := db.DatabaseIDAndUsagePricingRevision(ctx)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", ErrDatabaseIDMissing
	}
	return id, nil
}

func (db *DB) DatabaseIDAndUsagePricingRevision(ctx context.Context) (string, int64, error) {
	return DatabaseIDAndUsagePricingRevisionFrom(ctx, db.Reader())
}

func DatabaseIDAndUsagePricingRevisionFrom(ctx context.Context, conn interface {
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
		ArchiveMetadataDatabaseIDKey, ArchiveMetadataUsagePricingRevisionKey,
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
	if err := db.RequireWritable(); err != nil {
		return "", ErrDatabaseIDMissing
	}

	db.Mu.Lock()
	defer db.Mu.Unlock()

	err = db.Writer().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataDatabaseIDKey,
	).Scan(&id)
	if err == nil && strings.TrimSpace(id) != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading database id: %w", err)
	}
	id, err = NewUUIDv4()
	if err != nil {
		return "", err
	}
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE trim(archive_metadata.value) = ''`,
		ArchiveMetadataDatabaseIDKey, id,
	); err != nil {
		return "", fmt.Errorf("creating database id: %w", err)
	}
	var persisted string
	if err := db.Writer().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataDatabaseIDKey,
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
	err := db.Reader().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataArchiveIDKey,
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
	if err := db.RequireWritable(); err != nil {
		return "", ErrArchiveIDMissing
	}

	db.Mu.Lock()
	defer db.Mu.Unlock()

	err = db.Writer().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataArchiveIDKey,
	).Scan(&id)
	if err == nil && strings.TrimSpace(id) != "" {
		return id, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading archive id: %w", err)
	}
	id, err = NewUUIDv4()
	if err != nil {
		return "", err
	}
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE trim(archive_metadata.value) = ''`,
		ArchiveMetadataArchiveIDKey, id,
	); err != nil {
		return "", fmt.Errorf("creating archive id: %w", err)
	}
	var persisted string
	if err := db.Writer().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataArchiveIDKey,
	).Scan(&persisted); err != nil {
		return "", fmt.Errorf("rereading archive id: %w", err)
	}
	return persisted, nil
}

// SetCachedArchiveSalt records the archive's validated salt on this DB handle
// so storage projections that lack a context can derive opaque turn keys.
func (db *DB) SetCachedArchiveSalt(salt string) {
	if db == nil {
		return
	}
	if validated, err := ValidateArchiveSalt(salt); err == nil {
		db.cachedArchiveSalt.Store(&validated)
	}
}

// CachedArchiveSalt returns the last validated archive salt loaded on this handle.
func (db *DB) CachedArchiveSalt() string {
	if db == nil {
		return ""
	}
	if p := db.cachedArchiveSalt.Load(); p != nil {
		return *p
	}
	return ""
}

func (db *DB) GetArchiveSalt(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var salt string
	err := db.Reader().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataArchiveSaltKey,
	).Scan(&salt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrArchiveSaltMissing
		}
		return "", fmt.Errorf("reading archive salt: %w", err)
	}
	validated, err := ValidateArchiveSalt(salt)
	if err == nil {
		db.SetCachedArchiveSalt(validated)
	}
	return validated, err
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
	if err := db.RequireWritable(); err != nil {
		return "", ErrArchiveSaltMissing
	}

	db.Mu.Lock()
	defer db.Mu.Unlock()
	err = db.Writer().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataArchiveSaltKey,
	).Scan(&salt)
	if err == nil && strings.TrimSpace(salt) != "" {
		validated, err := ValidateArchiveSalt(salt)
		if err == nil {
			db.SetCachedArchiveSalt(validated)
		}
		return validated, err
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading archive salt: %w", err)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generating archive salt: %w", err)
	}
	salt = hex.EncodeToString(random)
	if _, err := db.Writer().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE trim(archive_metadata.value) = ''`,
		ArchiveMetadataArchiveSaltKey, salt,
	); err != nil {
		return "", fmt.Errorf("creating archive salt: %w", err)
	}
	db.SetCachedArchiveSalt(salt)
	return salt, nil
}

func (db *DB) SetDatabaseIDForTest(ctx context.Context, id string) error {
	if err := db.RequireWritable(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("database id is required")
	}

	db.Mu.Lock()
	defer db.Mu.Unlock()
	_, err := db.Writer().ExecContext(ctx, `
		INSERT INTO archive_metadata (key, value)
		VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value = excluded.value,
			updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
		ArchiveMetadataDatabaseIDKey, id,
	)
	if err != nil {
		return fmt.Errorf("setting database id: %w", err)
	}
	return nil
}

func (db *DB) SetArchiveIdentityForTest(ctx context.Context, id, salt string) error {
	if err := db.RequireWritable(); err != nil {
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
	db.Mu.Lock()
	defer db.Mu.Unlock()
	for key, value := range map[string]string{
		ArchiveMetadataArchiveIDKey: id, ArchiveMetadataArchiveSaltKey: salt,
	} {
		if _, err := db.Writer().ExecContext(ctx, `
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
	if err := db.RequireWritable(); err != nil {
		return false, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	obs, err := NormalizeProjectIdentityObservation(obs)
	if err != nil {
		return false, err
	}

	db.Mu.Lock()
	defer db.Mu.Unlock()
	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("beginning project identity observation upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	applied, err := db.UpsertProjectIdentityObservationWithSnapshotProjectTxContext(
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

func (db *DB) UpsertProjectIdentityObservationWithSnapshotProjectTxContext(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	sessionInserted bool,
	allowSnapshotProjectCorrection bool,
	recordedProject bool,
) (bool, error) {
	normalized, err := NormalizeProjectIdentityObservation(obs)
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
		normalized, err = NormalizeProjectIdentityObservation(normalized)
		if err != nil {
			return false, err
		}
	}
	if err := upsertProjectIdentityObservationExec(
		ctx, tx,
		func(ctx context.Context, query string, args ...any) RowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		},
		normalized,
	); err != nil {
		return false, err
	}
	if err := writeSessionProjectIdentitySnapshotExec(
		ctx, tx,
		func(ctx context.Context, query string, args ...any) RowScanner {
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
	snapshot, err := NormalizeProjectIdentityObservation(snapshot)
	if err != nil {
		return err
	}
	return UpsertSessionProjectIdentitySnapshotExec(
		ctx, tx, queryRow, snapshot, allowProjectCorrection,
	)
}

func (r SessionUpsertResult) ReconcileProjectIdentityTx(ctx context.Context, tx *sql.Tx, s Session, observed string) error {
	if (r.Inserted || r.previousProject == r.currentProject) && s.Project == r.currentProject &&
		(observed == "" || observed == r.currentProject) {
		return nil
	}
	return ReconcileSessionProjectIdentityAggregatesTx(ctx, tx, s.ID,
		[]string{r.previousProject, s.Project, observed, r.currentProject})
}

// ReconcileSessionProjectIdentityAggregatesTx republishes only the immutable
// evidence key carried by sessionID under the supplied current project labels.
// Aggregate-only legacy evidence has no session snapshot and remains untouched.
func ReconcileSessionProjectIdentityAggregatesTx(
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
	return ReconcileProjectIdentityAggregateKeyExec(
		ctx, tx, machine, rootPath, gitRemote, projects,
	)
}

func ReconcileProjectIdentityAggregateKeyExec(
	ctx context.Context,
	exec SQLContextExecer,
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

func UpsertSessionProjectIdentitySnapshotExec(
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
				if _, err := SyncSessionGitBranchFromSnapshotTx(ctx, tx, obs.SessionID, sessionAgent); err != nil {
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
		if _, err := SyncSessionGitBranchFromSnapshotTx(ctx, tx, obs.SessionID, sessionAgent); err != nil {
			return err
		}
	}
	if existingMachine != "" && obs.SourceRecorded && (existingRemote == "" || sourceOverridesCheckout) {
		// Reconcile the old evidence across source and effective labels.
		if err := ReconcileProjectIdentityAggregateKeyExec(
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
			if err := ReconcileSiblingCheckoutSnapshotsTx(
				ctx, tx, obs, existingMachine, existingRoot, existingRepoPath,
				existingNormalizedRemote,
			); err != nil {
				return fmt.Errorf("reconciling sibling checkout snapshots: %w", err)
			}
		}
		if err := ReconcileProjectIdentityAggregateKeyExec(
			ctx, tx, existingMachine, existingRoot, existingRemote,
			[]string{existingProject, obs.Project, sessionProject},
		); err != nil {
			return fmt.Errorf("reconciling updated checkout remote: %w", err)
		}
	}
	return nil
}

// ResolveSessionGitBranchTx resolves a blank git_branch from checkout identity
// evidence for providers whose parser does not extract branch metadata,
// preserving any historical snapshot checkout state (named branch or detached
// HEAD) over fallbackBranch.
func ResolveSessionGitBranchTx(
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

// SyncSessionGitBranchFromSnapshotTx copies a non-empty snapshot git_branch
// onto a blank sessions.git_branch for branchless providers and bumps
// local_modified_at so replica push windows re-select the session.
func SyncSessionGitBranchFromSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID, agent string) (bool, error) {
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

// ReconcileSiblingCheckoutSnapshotsTx updates other non-recorded session
// snapshots on the same verified checkout when a live remote change is
// observed, keeping aggregate evidence and stored touches consistent across
// sessions sharing that checkout.
func ReconcileSiblingCheckoutSnapshotsTx(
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
		if err := ReconcileProjectIdentityAggregateKeyExec(ctx, tx, existingMachine, sib.rootPath, obs.GitRemote, projects); err != nil {
			return err
		}
		if err := ReconcileProjectIdentityAggregateKeyExec(ctx, tx, existingMachine, sib.rootPath, sib.oldRemote, projects); err != nil {
			return err
		}
	}
	return nil
}

type contextQueryRow func(context.Context, string, ...any) RowScanner

func upsertProjectIdentityObservationExec(
	ctx context.Context,
	exec SQLContextExecer,
	queryRow contextQueryRow,
	obs export.ProjectIdentityObservation,
) error {
	return upsertProjectIdentityObservationExecExcludingRemote(
		ctx, exec, queryRow, obs, "")
}

func upsertProjectIdentityObservationExecExcludingRemote(
	ctx context.Context,
	exec SQLContextExecer,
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

func NormalizeProjectIdentityObservation(
	obs export.ProjectIdentityObservation,
) (export.ProjectIdentityObservation, error) {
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
	if year := obs.ObservedAt.UTC().Year(); year < 1 || year > 9999 {
		// The stored text of such a date cannot be read again, which stops every
		// push. Another machine can send one.
		obs.ObservedAt = time.Unix(0, 0).UTC()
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

func ScrubProjectIdentityGitRemoteCredentialsTx(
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
		normalized, err := NormalizeProjectIdentityObservation(obs)
		if err != nil {
			return fmt.Errorf("normalizing project identity remote scrub: %w", err)
		}
		if err := upsertProjectIdentityObservationExecExcludingRemote(
			ctx, tx,
			func(ctx context.Context, query string, args ...any) RowScanner {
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
// are sorted, deduplicated, and split into MaxSQLVars-sized chunks so the
// IN list never exceeds SQLite's bind-variable limit. Because project is
// the leading ORDER BY key, the chunks partition the sorted label list
// into disjoint ranges, and SQLite's default BINARY collation matches
// Go's byte-wise string order, concatenating per-chunk results preserves
// the single-query global ordering.
func (db *DB) ListProjectIdentityObservations(
	ctx context.Context,
	labels []string,
) ([]export.ProjectIdentityObservation, error) {
	return db.ListProjectIdentityObservationsFrom(ctx, db.Reader(), labels)
}

func (db *DB) ListProjectIdentityObservationsFrom(
	ctx context.Context,
	q SessionExportQuerier,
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
	err := QueryChunked(sorted, func(chunk []string) error {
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
	q SessionExportQuerier,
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

func LoadExportArchiveScope(
	ctx context.Context, q SessionExportQuerier,
) (export.IdentityScope, error) {
	archiveID, err := SessionExportMetadataValue(
		ctx, q, ArchiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id",
	)
	if err != nil {
		return export.IdentityScope{}, err
	}
	archiveSalt, err := SessionExportMetadataValue(
		ctx, q, ArchiveMetadataArchiveSaltKey, ErrArchiveSaltMissing, "archive salt",
	)
	if err != nil {
		return export.IdentityScope{}, err
	}
	archiveSalt, err = ValidateArchiveSalt(archiveSalt)
	if err != nil {
		return export.IdentityScope{}, err
	}
	return export.IdentityScope{ArchiveID: archiveID, ArchiveSalt: archiveSalt}, nil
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

func NewUUIDv4() (string, error) {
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
