package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
)

const projectIdentityDeleteBatchSize = 300

// syncProjectIdentityObservations publishes project identity observations
// and per-session snapshots up through the local archive's current
// revision, using storedRev as the cursor. It performs a full publication
// when full is set, storedRev predates any real publication, or the
// mirror's source_archives scope looks stale; otherwise it applies the
// compact (storedRev, revision] delta. It returns the revision just
// published so the caller can persist it as mirror metadata's identity
// revision.
func (s *Sync) syncProjectIdentityObservations(
	ctx context.Context, storedRev int64, full bool,
	refreshSessionIDs []string,
) (int64, error) {
	revision, err := s.local.ProjectIdentityPublicationRevision(ctx)
	if err != nil {
		return 0, err
	}
	databaseGeneration, err := s.local.GetDatabaseID(ctx)
	if err != nil {
		return 0, fmt.Errorf("loading source database generation: %w", err)
	}
	archiveID, err := s.local.GetArchiveID(ctx)
	if err != nil {
		return 0, fmt.Errorf("loading source archive id: %w", err)
	}

	fullPublication := full || storedRev <= 0 || storedRev > revision
	if !fullPublication && storedRev == revision {
		present, err := s.identityArchivePresent(ctx, archiveID)
		if err != nil {
			return 0, err
		}
		if present && len(refreshSessionIDs) == 0 {
			return revision, nil
		}
		if !present {
			fullPublication = true
		}
	}

	observations, snapshots, delta, err := s.loadIdentityPublicationScope(
		ctx, fullPublication, storedRev, revision, refreshSessionIDs,
	)
	if err != nil {
		return 0, err
	}
	archiveSalt, err := s.local.GetArchiveSalt(ctx)
	if err != nil {
		return 0, fmt.Errorf("loading source archive salt: %w", err)
	}
	if err := s.writeIdentityPublication(
		ctx, archiveID, archiveSalt, databaseGeneration,
		fullPublication, delta, observations, snapshots, refreshSessionIDs,
	); err != nil {
		return 0, err
	}
	return revision, nil
}

func (s *Sync) identityArchivePresent(
	ctx context.Context, archiveID string,
) (bool, error) {
	var n int64
	if err := s.conn.QueryRowContext(ctx, `
		SELECT toInt64(COUNT(*)) FROM source_archives
		WHERE source_archive_id = ?`, archiveID).Scan(&n); err != nil {
		return false, fmt.Errorf("checking clickhouse project identity publication: %w", err)
	}
	return n > 0, nil
}

// loadIdentityPublicationScope loads either the full in-scope identity
// publication (observations plus session snapshots) or the compact delta
// for (priorRevision, revision], depending on fullPublication.
func (s *Sync) loadIdentityPublicationScope(
	ctx context.Context, fullPublication bool, priorRevision, revision int64,
	refreshSessionIDs []string,
) (
	observations, snapshots []export.ProjectIdentityObservation,
	delta projectdb.ProjectIdentityPublicationDelta, err error,
) {
	if !fullPublication {
		delta, err = s.local.LoadProjectIdentityPublicationDelta(
			ctx, priorRevision, revision, s.projects, s.excludeProjects,
		)
		if err != nil {
			return nil, nil, delta, err
		}
		observations = delta.Observations
		snapshots = delta.Snapshots
	} else {
		observations, err = s.local.ListProjectIdentityObservations(ctx, nil)
		if err != nil {
			return nil, nil, delta, fmt.Errorf(
				"loading project identity observations: %w", err,
			)
		}
		observations = projectdb.FilterIdentityScope(
			observations, s.projects, s.excludeProjects,
		)
		snapshots, err = s.local.ListPublishableSessionProjectIdentitySnapshots(
			ctx, nil, s.projects, s.excludeProjects,
		)
		if err != nil {
			return nil, nil, delta, fmt.Errorf(
				"loading session project identity snapshots: %w", err,
			)
		}
	}
	if len(refreshSessionIDs) > 0 {
		refreshSnapshots, loadErr := s.local.ListPublishableSessionProjectIdentitySnapshots(
			ctx, refreshSessionIDs, s.projects, s.excludeProjects,
		)
		if loadErr != nil {
			return nil, nil, delta, fmt.Errorf(
				"loading refreshed session project identity snapshots: %w",
				loadErr,
			)
		}
		snapshots = projectdb.MergeProjectIdentitySnapshots(snapshots, refreshSnapshots)
	}
	return observations, snapshots, delta, nil
}

func (s *Sync) retractIdentityPublication(ctx context.Context, archiveID string, version uint64) error {
	for _, table := range []string{
		"source_session_project_identity_snapshots",
		"source_project_identity_observations",
	} {
		if _, err := s.conn.ExecContext(ctx,
			"DELETE FROM "+table+" WHERE source_archive_id = ? AND push_version = ?",
			archiveID, version,
		); err != nil {
			return fmt.Errorf("retracting superseded clickhouse %s rows: %w", table, err)
		}
	}
	return nil
}

func (s *Sync) writeIdentityPublication(
	ctx context.Context,
	archiveID, archiveSalt, databaseGeneration string,
	fullPublication bool,
	delta projectdb.ProjectIdentityPublicationDelta,
	observations, snapshots []export.ProjectIdentityObservation,
	refreshSessionIDs []string,
) error {
	if s.hooks != nil && s.hooks.beforeMetadataPublish != nil {
		if err := s.hooks.beforeMetadataPublish(); err != nil {
			return err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return errMetadataRunSuperseded
	}
	version := s.nextPushVersion()
	if err := s.persistVersionFloorIfNeeded(ctx, version); err != nil {
		return err
	}
	if err := s.upsertSourceArchiveScope(ctx, archiveID, archiveSalt, version); err != nil {
		return err
	}
	if !fullPublication {
		if err := s.deleteProjectIdentityDelta(
			ctx, archiveID, databaseGeneration,
			delta.ObservationDeletes, delta.SnapshotDeletes,
		); err != nil {
			return err
		}
	}
	for i, obs := range observations {
		obs.SourceArchiveID = archiveID
		obs.SourceArchiveSalt = archiveSalt
		observations[i] = export.SanitizeStoredProjectIdentityObservation(obs)
	}
	if err := s.publishProjectIdentityObservations(
		ctx, archiveID, fullPublication, observations, version,
	); err != nil {
		return err
	}
	for i := range snapshots {
		snapshots[i] = export.SanitizeStoredProjectIdentityObservation(snapshots[i])
	}
	if err := s.publishSessionProjectIdentitySnapshots(
		ctx, archiveID, databaseGeneration, fullPublication,
		snapshots, refreshSessionIDs, version,
	); err != nil {
		return err
	}
	return nil
}

func (s *Sync) upsertSourceArchiveScope(
	ctx context.Context, archiveID, archiveSalt string, version uint64,
) error {
	var existingSalt string
	err := s.conn.QueryRowContext(ctx, `
		SELECT source_archive_salt
		FROM source_archives
		WHERE source_archive_id = ?`, archiveID).Scan(&existingSalt)
	if err == nil {
		if existingSalt != archiveSalt {
			return fmt.Errorf("archive salt mismatch for %q", archiveID)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading clickhouse source archive scope: %w", err)
	}
	if err := insertRows(ctx, s.conn, "source_archives", [][]any{
		{archiveID, archiveSalt, version},
	}); err != nil {
		return fmt.Errorf("upserting clickhouse source archive scope: %w", err)
	}
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	if _, err := s.conn.ExecContext(ctx,
		"DELETE FROM source_archives WHERE source_archive_id = ? AND push_version < ?"+runGuardSQL,
		append([]any{archiveID, version}, runGuardArgs...)...,
	); err != nil {
		return fmt.Errorf("deleting older clickhouse source archive rows: %w", err)
	}
	if err := s.conn.QueryRowContext(ctx, `
		SELECT source_archive_salt
		FROM source_archives
		WHERE source_archive_id = ?`, archiveID).Scan(&existingSalt); err != nil {
		return fmt.Errorf("verifying clickhouse source archive scope: %w", err)
	}
	if existingSalt != archiveSalt {
		return fmt.Errorf("archive salt mismatch for %q", archiveID)
	}
	return nil
}

func (s *Sync) deleteProjectIdentityDelta(
	ctx context.Context,
	archiveID, databaseGeneration string,
	observationKeys []projectdb.ProjectIdentityObservationKey,
	snapshotKeys []projectdb.SessionProjectIdentitySnapshotKey,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for start := 0; start < len(observationKeys); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(observationKeys))
		args := []any{archiveID}
		tuples := make([]string, 0, end-start)
		for _, key := range observationKeys[start:end] {
			tuples = append(tuples, "(?, ?, ?, ?)")
			args = append(args, key.Project, key.Machine, key.RootPath, key.GitRemote)
		}
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_project_identity_observations
			WHERE source_archive_id = ?
			  AND (project, machine, root_path, git_remote) IN (`+
			strings.Join(tuples, ", ")+`)`+runGuardSQL, args...); err != nil {
			return fmt.Errorf("deleting clickhouse project identity observation delta: %w", err)
		}
	}
	for start := 0; start < len(snapshotKeys); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(snapshotKeys))
		args := []any{archiveID, databaseGeneration}
		tuples := make([]string, 0, end-start)
		for _, key := range snapshotKeys[start:end] {
			args = append(args, key.SessionID, key.Project)
			tuples = append(tuples, "(?, ?)")
		}
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_session_project_identity_snapshots
			WHERE source_archive_id = ?
			  AND source_database_generation = ?
			  AND (source_session_id, project) IN (`+
			strings.Join(tuples, ", ")+`)`+runGuardSQL,
			args...,
		); err != nil {
			return fmt.Errorf("deleting clickhouse session identity snapshot delta: %w", err)
		}
	}
	return nil
}

func (s *Sync) publishProjectIdentityObservations(
	ctx context.Context,
	archiveID string,
	fullPublication bool,
	observations []export.ProjectIdentityObservation,
	version uint64,
) error {
	plan := projectdb.PlanProjectIdentityObservationSync(observations)
	toInsert := make([]export.ProjectIdentityObservation, 0,
		len(plan.RealRemote)+len(plan.Ambiguous)+len(plan.Fallbacks))
	toInsert = append(toInsert, plan.RealRemote...)
	toInsert = append(toInsert, plan.Ambiguous...)
	if fullPublication {
		toInsert = append(toInsert, plan.Fallbacks...)
	} else {
		if err := s.deleteProjectIdentityFallbackRows(ctx, plan.RealRoots); err != nil {
			return err
		}
		fallbacks, err := s.projectIdentityFallbacksWithoutRealRemote(ctx, plan.Fallbacks)
		if err != nil {
			return err
		}
		toInsert = append(toInsert, fallbacks...)
	}

	rows := make([][]any, 0, len(toInsert))
	for _, obs := range toInsert {
		rows = append(rows, projectIdentityObservationRow(obs, version))
	}
	if err := insertRows(ctx, s.conn, "source_project_identity_observations", rows); err != nil {
		return fmt.Errorf("syncing clickhouse project identity observations: %w", err)
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := s.retractIdentityPublication(ctx, archiveID, version); err != nil {
			return err
		}
		if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
			return err
		}
		return errMetadataRunSuperseded
	}
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	if fullPublication {
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_project_identity_observations
			WHERE source_archive_id = ? AND push_version < ?`+runGuardSQL,
			append([]any{archiveID, version}, runGuardArgs...)...,
		); err != nil {
			return fmt.Errorf("deleting older clickhouse project identity observations: %w", err)
		}
	} else if err := s.deleteOlderObservationKeys(ctx, archiveID, toInsert, version); err != nil {
		return err
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := s.retractIdentityPublication(ctx, archiveID, version); err != nil {
			return err
		}
		if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
			return err
		}
		return errMetadataRunSuperseded
	}
	return nil
}

func (s *Sync) deleteOlderObservationKeys(
	ctx context.Context,
	archiveID string,
	observations []export.ProjectIdentityObservation,
	version uint64,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for start := 0; start < len(observations); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(observations))
		args := []any{archiveID}
		tuples := make([]string, 0, end-start)
		for _, obs := range observations[start:end] {
			tuples = append(tuples, "(?, ?, ?, ?)")
			args = append(args, obs.Project, obs.Machine, obs.RootPath, obs.GitRemote)
		}
		args = append(args, version)
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_project_identity_observations
			WHERE source_archive_id = ?
			  AND (project, machine, root_path, git_remote) IN (`+
			strings.Join(tuples, ", ")+`)
			  AND push_version < ?`+runGuardSQL, args...); err != nil {
			return fmt.Errorf("deleting older clickhouse project identity observations: %w", err)
		}
	}
	return nil
}

func (s *Sync) publishSessionProjectIdentitySnapshots(
	ctx context.Context,
	archiveID, databaseGeneration string,
	fullPublication bool,
	snapshots []export.ProjectIdentityObservation,
	refreshSessionIDs []string,
	version uint64,
) error {
	rows := make([][]any, 0, len(snapshots))
	sessionIDs := make([]string, 0, len(snapshots))
	for _, snap := range snapshots {
		rows = append(rows, sessionProjectIdentitySnapshotRow(
			archiveID, databaseGeneration, snap, version,
		))
		sessionIDs = append(sessionIDs, snap.SessionID)
	}
	if err := insertRows(ctx, s.conn, "source_session_project_identity_snapshots", rows); err != nil {
		return fmt.Errorf("syncing clickhouse session project identity snapshots: %w", err)
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := s.retractIdentityPublication(ctx, archiveID, version); err != nil {
			return err
		}
		if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
			return err
		}
		return errMetadataRunSuperseded
	}
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	if fullPublication {
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_session_project_identity_snapshots
			WHERE source_archive_id = ? AND push_version < ?`+runGuardSQL,
			append([]any{archiveID, version}, runGuardArgs...)...,
		); err != nil {
			return fmt.Errorf("deleting older clickhouse session identity snapshots: %w", err)
		}
	} else {
		if err := s.deleteOlderSnapshotSessionIDs(
			ctx, archiveID, refreshSessionIDs, version,
		); err != nil {
			return err
		}
		if err := s.deleteOlderSnapshotKeys(ctx, archiveID, databaseGeneration, sessionIDs, version); err != nil {
			return err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := s.retractIdentityPublication(ctx, archiveID, version); err != nil {
			return err
		}
		if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
			return err
		}
		return errMetadataRunSuperseded
	}
	return nil
}

func (s *Sync) deleteOlderSnapshotSessionIDs(
	ctx context.Context, archiveID string, sessionIDs []string, version uint64,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for batch := range idBatches(uniqueIDs(sessionIDs)) {
		placeholders, args := inArgs(batch)
		args = append([]any{archiveID}, args...)
		args = append(args, version)
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_session_project_identity_snapshots
			WHERE source_archive_id = ?
			  AND source_session_id IN (`+placeholders+`)
			  AND push_version < ?`+runGuardSQL, args...); err != nil {
			return fmt.Errorf(
				"deleting older clickhouse session identity snapshots by session id: %w", err,
			)
		}
	}
	return nil
}

func (s *Sync) deleteOlderSnapshotKeys(
	ctx context.Context,
	archiveID, databaseGeneration string,
	sessionIDs []string,
	version uint64,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for batch := range idBatches(uniqueIDs(sessionIDs)) {
		placeholders, args := inArgs(batch)
		args = append([]any{archiveID, databaseGeneration}, args...)
		args = append(args, version)
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_session_project_identity_snapshots
			WHERE source_archive_id = ?
			  AND source_database_generation = ?
			  AND source_session_id IN (`+placeholders+`)
			  AND push_version < ?`+runGuardSQL, args...); err != nil {
			return fmt.Errorf("deleting older clickhouse session identity snapshots: %w", err)
		}
	}
	return nil
}

func projectIdentityObservationRow(obs export.ProjectIdentityObservation, version uint64) []any {
	return []any{
		obs.SourceArchiveID, obs.SourceArchiveSalt,
		obs.Project, obs.Machine, obs.RootPath, obs.GitRemote,
		obs.GitRemoteName, obs.RepositoryPath, obs.WorktreeName,
		obs.WorktreeRootPath, string(obs.WorktreeRelationship),
		string(obs.CheckoutState),
		obs.GitBranch, string(obs.RemoteResolution),
		int64(obs.RemoteCandidateCount), observedAtValue(obs.ObservedAt),
		obs.NormalizedRemote, obs.KeySource, obs.Key,
		version,
	}
}

func sessionProjectIdentitySnapshotRow(
	archiveID, databaseGeneration string,
	obs export.ProjectIdentityObservation,
	version uint64,
) []any {
	return []any{
		archiveID, databaseGeneration, obs.SessionID,
		obs.Project, obs.Machine, obs.RootPath, obs.GitRemote,
		obs.GitRemoteName, obs.RepositoryPath, obs.WorktreeName,
		obs.WorktreeRootPath, string(obs.WorktreeRelationship),
		string(obs.CheckoutState),
		obs.GitBranch, string(obs.RemoteResolution),
		int64(obs.RemoteCandidateCount), observedAtValue(obs.ObservedAt),
		obs.NormalizedRemote, obs.KeySource, obs.Key,
		version,
	}
}

func observedAtValue(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func (s *Sync) deleteProjectIdentityFallbackRows(
	ctx context.Context,
	roots []projectdb.ProjectIdentityRootKey,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for start := 0; start < len(roots); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(roots))
		tuples, tupleArgs := rootKeyTupleArgs(roots[start:end])
		args := append([]any{export.ProjectResolutionAmbiguous}, tupleArgs...)
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_project_identity_observations
			WHERE git_remote = ''
			  AND remote_resolution != ?
			  AND (source_archive_id, project, machine, root_path) IN (`+tuples+`)`+runGuardSQL,
			args...,
		); err != nil {
			return fmt.Errorf(
				"removing stale clickhouse project identity root fallbacks: %w", err,
			)
		}
	}
	return nil
}

func rootKeyTupleArgs(keys []projectdb.ProjectIdentityRootKey) (string, []any) {
	tuples := make([]string, len(keys))
	args := make([]any, 0, len(keys)*4)
	for i, key := range keys {
		tuples[i] = "(?, ?, ?, ?)"
		args = append(args, key.ArchiveID, key.Project, key.Machine, key.RootPath)
	}
	return strings.Join(tuples, ", "), args
}

func (s *Sync) projectIdentityFallbacksWithoutRealRemote(
	ctx context.Context,
	candidates []export.ProjectIdentityObservation,
) ([]export.ProjectIdentityObservation, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	shadowed := make(map[projectdb.ProjectIdentityRootKey]bool)
	for start := 0; start < len(candidates); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(candidates))
		keys := make([]projectdb.ProjectIdentityRootKey, 0, end-start)
		for _, obs := range candidates[start:end] {
			keys = append(keys, projectdb.ObservationRootKey(obs))
		}
		tuples, tupleArgs := rootKeyTupleArgs(keys)
		args := append([]any{export.ProjectResolutionAmbiguous}, tupleArgs...)
		rows, err := s.conn.QueryContext(ctx, `
			SELECT DISTINCT source_archive_id, project, machine, root_path
			FROM source_project_identity_observations
			WHERE (git_remote != '' OR remote_resolution = ?)
			  AND (source_archive_id, project, machine, root_path) IN (`+tuples+`)`,
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"checking clickhouse project identity remote observations: %w", err,
			)
		}
		if err := scanProjectIdentityRootKeys(rows, shadowed); err != nil {
			return nil, err
		}
	}
	out := make([]export.ProjectIdentityObservation, 0, len(candidates))
	for _, obs := range candidates {
		if !shadowed[projectdb.ObservationRootKey(obs)] {
			out = append(out, obs)
		}
	}
	return out, nil
}

func scanProjectIdentityRootKeys(
	rows *sql.Rows, out map[projectdb.ProjectIdentityRootKey]bool,
) error {
	defer rows.Close()
	for rows.Next() {
		var key projectdb.ProjectIdentityRootKey
		if err := rows.Scan(
			&key.ArchiveID, &key.Project, &key.Machine, &key.RootPath,
		); err != nil {
			return fmt.Errorf(
				"scanning clickhouse project identity remote observation: %w", err,
			)
		}
		out[key] = true
	}
	return rows.Err()
}
