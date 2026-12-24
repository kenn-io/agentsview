package projectdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

const ArchiveMetadataProjectIdentityRevisionKey = "project_identity_publication_revision"

// ProjectIdentityPublicationRevision is an O(1) change token for the complete
// local identity publication. SQLite triggers advance it whenever an aggregate
// observation or immutable session snapshot changes.
func (store *Project) ProjectIdentityPublicationRevision(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var raw string
	err := store.Reader().QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`,
		ArchiveMetadataProjectIdentityRevisionKey,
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
func (store *Project) LoadProjectIdentityPublicationDelta(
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
	rows, err := store.Reader().QueryContext(ctx, `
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

	rows, err = store.Reader().QueryContext(ctx, `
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
	rows, err = store.Reader().QueryContext(ctx, `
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
	rows, err = store.Reader().QueryContext(ctx, `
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

// CopyArchiveIdentityFrom preserves the logical archive identity in a fresh
// resync database before any session is parsed. The database ID is deliberately
// not copied because it identifies the new physical generation.
func (store *Project) CopyArchiveIdentityFrom(ctx context.Context, sourcePath string) error {
	store.Mu.Lock()
	defer store.Mu.Unlock()

	conn, err := store.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring archive identity connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS identity_source", sourcePath); err != nil {
		return fmt.Errorf("attaching archive identity source: %w", err)
	}
	defer func() {
		_, _ = db.ExecWithoutCancel(ctx, conn, "DETACH DATABASE identity_source")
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
		db.ArchiveMetadataArchiveIDKey, db.ArchiveMetadataArchiveSaltKey, db.ConversationExportInitializedKey,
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
	if strings.TrimSpace(metadata[db.ArchiveMetadataArchiveIDKey].value) == "" {
		return db.ErrArchiveIDMissing
	}
	if _, err := db.ValidateArchiveSalt(
		metadata[db.ArchiveMetadataArchiveSaltKey].value,
	); err != nil {
		return err
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning archive identity copy: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, key := range []string{
		db.ArchiveMetadataArchiveIDKey,
		db.ArchiveMetadataArchiveSaltKey,
		db.ConversationExportInitializedKey,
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
		db.ArchiveMetadataArchiveIDKey,
		db.ArchiveMetadataArchiveSaltKey,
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

// UpsertSessionWithProjectIdentity atomically writes the current session and
// aggregate identity while preserving parser-time snapshot evidence. The
// transaction-local insert result permits removal of only the fallback created
// by this session write.
func (store *Project) UpsertSessionWithProjectIdentity(ctx context.Context,
	s db.Session,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
) error {
	_, err := store.upsertSessionWithProjectIdentity(ctx,
		s, obs, snapshotProject, true, false,
	)
	return err
}

// UpsertSessionPendingContentWithProjectIdentity atomically updates a session
// and its parser-time project identity without reviving a source-missing
// tombstone. The returned bool reports whether retained content must be
// replaced before the caller makes the session visible again.
func (store *Project) UpsertSessionPendingContentWithProjectIdentity(ctx context.Context,
	s db.Session,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
) (bool, error) {
	result, err := store.upsertSessionWithProjectIdentity(ctx,
		s, obs, snapshotProject, false, true,
	)
	return result.SourceMissing, err
}

func (store *Project) upsertSessionWithProjectIdentity(ctx context.Context,
	s db.Session,
	obs export.ProjectIdentityObservation,
	snapshotProject string,
	reviveSourceMissing, preserveUsageTotals bool,
) (db.SessionUpsertResult, error) {
	s = store.SessionForStorage(s)
	if err := store.RequireWritable(); err != nil {
		return db.SessionUpsertResult{}, err
	}
	if strings.TrimSpace(s.ID) == "" {
		return db.SessionUpsertResult{}, errors.New("session id is required")
	}
	normalized, err := db.NormalizeProjectIdentityObservation(obs)
	if err != nil {
		return db.SessionUpsertResult{}, err
	}
	if normalized.SessionID == "" {
		return db.SessionUpsertResult{},
			errors.New("identity observation session id is required")
	}
	if normalized.SessionID != s.ID {
		return db.SessionUpsertResult{}, fmt.Errorf(
			"identity observation session id %q does not match session id %q",
			normalized.SessionID, s.ID,
		)
	}
	obs = normalized
	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().Begin(ctx)
	if err != nil {
		return db.SessionUpsertResult{},
			fmt.Errorf("beginning session identity upsert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := store.CheckArchiveSessionProvenanceTx(ctx, tx, db.SessionBatchWrite{Session: s}); err != nil {
		return db.SessionUpsertResult{}, err
	}

	if strings.TrimSpace(s.GitBranch) == "" {
		fallbackBranch := ""
		if obs.Project != "" && strings.TrimSpace(snapshotProject) != "" {
			fallbackBranch = strings.TrimSpace(obs.GitBranch)
		}
		if s.GitBranch, err = db.ResolveSessionGitBranchTx(ctx, tx, s.ID, s.Agent, fallbackBranch); err != nil {
			return db.SessionUpsertResult{}, err
		}
	}

	result, err := db.UpsertSessionExec(ctx, tx,
		s,
		reviveSourceMissing,
		preserveUsageTotals,
	)
	if err != nil {
		return db.SessionUpsertResult{}, err
	}
	if result.StructuredPRLinksChanged && !store.UsageOnlyStorage() {
		if err := db.RefreshSessionPromptPRLinksTx(ctx, tx, s.ID); err != nil {
			return result, err
		}
	}
	if store.UsageOnlyStorage() {
		if err := db.SettleUsageOnlySessionTx(tx, s.ID); err != nil {
			return db.SessionUpsertResult{}, err
		}
	}
	if obs.Project != "" {
		if _, err := store.UpsertProjectIdentityObservationWithSnapshotProjectTxContext(
			ctx, tx, obs, snapshotProject, result.Inserted, true, s.RecordedProject,
		); err != nil {
			return db.SessionUpsertResult{}, err
		}
	}
	if err := result.ReconcileProjectIdentityTx(ctx, tx, s, obs.Project); err != nil {
		return db.SessionUpsertResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.SessionUpsertResult{},
			fmt.Errorf("committing session identity upsert: %w", err)
	}
	return result, nil
}

func (store *Project) upsertProjectIdentityObservationTxContext(
	ctx context.Context,
	tx *sql.Tx,
	obs export.ProjectIdentityObservation,
) error {
	_, err := store.UpsertProjectIdentityObservationWithSnapshotProjectTxContext(
		ctx, tx, obs, obs.Project, false, false, false,
	)
	return err
}

// RestoreSessionProjectsFromIdentitySnapshots resets current project labels to
// resolved Git-backed parser-source snapshots. Full resync calls this after
// copying snapshots from the old archive and before reapplying active worktree
// mappings, so a missing checkout cannot replace resolved historical identity
// with a basename fallback.
func (store *Project) RestoreSessionProjectsFromIdentitySnapshots(
	ctx context.Context,
) (int, error) {
	if err := store.RequireWritable(); err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	store.Mu.Lock()
	defer store.Mu.Unlock()
	tx, err := store.Writer().BeginTx(ctx, nil)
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
		if err := db.ReconcileSessionProjectIdentityAggregatesTx(
			ctx, tx, restore.sessionID,
			[]string{restore.previousProject, restore.currentProject},
		); err != nil {
			return 0, err
		}
	}
	if _, err := store.RepairRepositoryProjectsTx(ctx, tx, "", true); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf(
			"committing session project identity restore: %w", err,
		)
	}
	return int(restored), nil
}

// ListSessionProjectIdentitySnapshotsByID returns the durable source identity
// for the requested sessions. The result is keyed by session ID and omits IDs
// without a snapshot.
func (store *Project) ListSessionProjectIdentitySnapshotsByID(
	ctx context.Context,
	sessionIDs []string,
) (map[string]export.ProjectIdentityObservation, error) {
	return store.listSessionProjectIdentitySnapshotsFrom(ctx, store.Reader(), sessionIDs)
}

type ExportArchiveIdentity struct {
	DatabaseID string
	Scope      export.IdentityScope
}

func LoadExportArchiveIdentity(
	ctx context.Context, q db.SessionExportQuerier,
) (ExportArchiveIdentity, error) {
	databaseID, err := db.SessionExportMetadataValue(
		ctx, q, db.ArchiveMetadataDatabaseIDKey, db.ErrDatabaseIDMissing, "database id",
	)
	if err != nil {
		return ExportArchiveIdentity{}, err
	}
	scope, err := db.LoadExportArchiveScope(ctx, q)
	if err != nil {
		return ExportArchiveIdentity{}, err
	}
	return ExportArchiveIdentity{DatabaseID: databaseID, Scope: scope}, nil
}

func ResolveExportProjectRef(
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

// LoadExportProjectReferences loads session_project_identity_snapshots in
// bounded chunks using only the columns needed by ResolveProjectReferenceFromObservation
// and resolves each row through memo. Sessions without a snapshot are omitted.
func LoadExportProjectReferences(
	ctx context.Context,
	q db.SessionExportQuerier,
	sessionIDs []string,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
) (map[string]export.ProjectReference, error) {
	loaded, err := LoadExportProjectReferencesWithDetails(ctx, q, sessionIDs, scope, memo, false)
	return loaded.References, err
}

type exportProjectReferences struct {
	References   map[string]export.ProjectReference
	Observations map[string]export.ProjectIdentityObservation
}

func LoadExportProjectReferencesWithDetails(
	ctx context.Context,
	q db.SessionExportQuerier,
	sessionIDs []string,
	scope export.IdentityScope,
	memo map[export.ProjectIdentityObservation]export.ProjectReference,
	includeObservations bool,
) (exportProjectReferences, error) {
	out := exportProjectReferences{References: make(map[string]export.ProjectReference, len(sessionIDs))}
	if includeObservations {
		out.Observations = make(map[string]export.ProjectIdentityObservation, len(sessionIDs))
	}
	if len(sessionIDs) == 0 {
		return out, nil
	}
	if memo == nil {
		memo = make(map[export.ProjectIdentityObservation]export.ProjectReference, 64)
	}
	err := db.QueryChunked(sessionIDs, func(chunk []string) error {
		placeholders, args := db.InPlaceholders(chunk)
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
				full := ResolveExportProjectRef(obs, scope, memo)
				withheld = full.Resolution == export.ProjectResolutionResolved && full.Identity != nil
				obs.RootPath, obs.RepositoryPath, obs.WorktreeRootPath = "", "", ""
			}
			if includeObservations {
				out.Observations[obs.SessionID] = obs
			}
			ref := ResolveExportProjectRef(obs, scope, memo)
			ref.PathWithheld = withheld
			out.References[obs.SessionID] = ref
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating session project identity snapshots: %w", err)
		}
		return nil
	})
	return out, err
}

func (store *Project) listSessionProjectIdentitySnapshotsFrom(
	ctx context.Context,
	q db.SessionExportQuerier,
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
func (store *Project) ListSessionProjectIdentitySnapshots(
	ctx context.Context,
) ([]export.ProjectIdentityObservation, error) {
	rows, err := store.Reader().QueryContext(ctx, `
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
func (store *Project) ListPublishableSessionProjectIdentitySnapshots(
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

		rows, err := store.Reader().QueryContext(ctx, `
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
	chunkSize := max(db.MaxSQLVars-len(projects)-len(excludeProjects), 1)
	var out []export.ProjectIdentityObservation
	err := db.QueryChunkedSize(sessionIDs, chunkSize, func(ids []string) error {
		rows, err := query(ids)
		if err != nil {
			return err
		}
		out = append(out, rows...)
		return nil
	})
	return out, err
}
