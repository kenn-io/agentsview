package clickhouse

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
)

// syncWorktreeMappings publishes worktree mapping metadata to the
// ClickHouse mirror up through the local archive's current revision, using
// storedRev as the cursor, following the identity publication contract of
// syncProjectIdentityObservations: archive-scoped full rebuilds, tombstoned
// deltas, and a mirror-resident cursor persisted by the caller only after
// the push succeeds. Filtered mirrors rebuild a scoped explicit-rule
// snapshot on every push; dynamic rules cannot be attributed to one
// project without exposing out-of-scope path metadata. It returns the
// revision just published so the caller can persist it as mirror
// metadata's mapping revision.
func (s *Sync) syncWorktreeMappings(
	ctx context.Context, storedRev int64, full bool,
) (int64, error) {
	revision, err := s.local.WorktreeMappingPublicationRevision(ctx)
	if err != nil {
		return 0, err
	}
	if s.isFiltered() {
		mappings, err := s.local.ListAllWorktreeProjectMappings(ctx)
		if err != nil {
			return 0, err
		}
		mappings = db.FilterWorktreeMappingsForScope(
			mappings, s.projects, s.excludeProjects,
		)
		if err := s.commitWorktreeMappingPublication(
			ctx, true, mappings, nil,
		); err != nil {
			return 0, err
		}
		return revision, nil
	}

	fullPublication := full || storedRev <= 0 || storedRev > revision
	if !fullPublication && storedRev == revision {
		return revision, nil
	}

	var mappings []db.WorktreeProjectMapping
	var deletes []projectdb.WorktreeMappingKey
	if fullPublication {
		mappings, err = s.local.ListAllWorktreeProjectMappings(ctx)
		if err != nil {
			return 0, err
		}
	} else {
		delta, err := s.local.LoadWorktreeMappingPublicationDelta(
			ctx, storedRev, revision)
		if err != nil {
			return 0, err
		}
		mappings, deletes = delta.Mappings, delta.Deletes
	}

	if err := s.commitWorktreeMappingPublication(
		ctx, fullPublication, mappings, deletes,
	); err != nil {
		return 0, err
	}
	return revision, nil
}

// commitWorktreeMappingPublication writes one publication window (a full
// archive-scoped rebuild or a tombstoned delta) by inserting the current
// rows then deleting older versions of this archive's mapping keys.
func (s *Sync) commitWorktreeMappingPublication(
	ctx context.Context,
	fullPublication bool,
	mappings []db.WorktreeProjectMapping,
	deletes []projectdb.WorktreeMappingKey,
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
	if !fullPublication {
		if err := s.deleteWorktreeMappingKeys(ctx, deletes); err != nil {
			return err
		}
	}

	rows := make([][]any, 0, len(mappings))
	for _, m := range mappings {
		rows = append(rows, []any{
			s.archiveID, m.Machine, m.PathPrefix, m.Layout, m.Project,
			m.OriginalProject, m.Enabled, m.UpdatedAt, m.Pattern, version,
		})
	}
	if err := insertRows(ctx, s.conn, "source_worktree_project_mappings", rows); err != nil {
		return fmt.Errorf("upserting clickhouse mapping mirror row: %w", err)
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if len(rows) > 0 {
			if _, err := s.conn.ExecContext(ctx,
				`DELETE FROM source_worktree_project_mappings WHERE source_archive_id = ? AND push_version = ?`,
				s.archiveID, version,
			); err != nil {
				return fmt.Errorf("retracting superseded clickhouse mapping mirror rows: %w", err)
			}
		}
		if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
			return err
		}
		return errMetadataRunSuperseded
	}

	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	if fullPublication {
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_worktree_project_mappings
			WHERE source_archive_id = ? AND push_version < ?`+runGuardSQL,
			append([]any{s.archiveID, version}, runGuardArgs...)...,
		); err != nil {
			return fmt.Errorf("clearing clickhouse mapping mirror scope: %w", err)
		}
	} else if err := s.deleteOlderWorktreeMappingKeys(ctx, mappings, version); err != nil {
		return err
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if len(rows) > 0 {
			if _, err := s.conn.ExecContext(ctx,
				`DELETE FROM source_worktree_project_mappings WHERE source_archive_id = ? AND push_version = ?`,
				s.archiveID, version,
			); err != nil {
				return fmt.Errorf("retracting superseded clickhouse mapping mirror rows: %w", err)
			}
		}
		if err := s.ensureRecoveryRunIfSuperseded(ctx); err != nil {
			return err
		}
		return errMetadataRunSuperseded
	}
	return nil
}

func (s *Sync) deleteWorktreeMappingKeys(
	ctx context.Context, keys []projectdb.WorktreeMappingKey,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for start := 0; start < len(keys); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(keys))
		args := []any{s.archiveID}
		tuples := make([]string, 0, end-start)
		for _, key := range keys[start:end] {
			tuples = append(tuples, "(?, ?)")
			args = append(args, key.Machine, key.PathPrefix)
		}
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_worktree_project_mappings
			WHERE source_archive_id = ?
			  AND (machine, path_prefix) IN (`+strings.Join(tuples, ", ")+`)`+runGuardSQL,
			args...,
		); err != nil {
			return fmt.Errorf("deleting clickhouse mapping tombstone: %w", err)
		}
	}
	return nil
}

func (s *Sync) deleteOlderWorktreeMappingKeys(
	ctx context.Context,
	mappings []db.WorktreeProjectMapping,
	version uint64,
) error {
	runGuardSQL, runGuardArgs := runGuardPredicate(s.runGuard)
	for start := 0; start < len(mappings); start += projectIdentityDeleteBatchSize {
		end := min(start+projectIdentityDeleteBatchSize, len(mappings))
		args := []any{s.archiveID}
		tuples := make([]string, 0, end-start)
		for _, m := range mappings[start:end] {
			tuples = append(tuples, "(?, ?)")
			args = append(args, m.Machine, m.PathPrefix)
		}
		args = append(args, version)
		args = append(args, runGuardArgs...)
		if _, err := s.conn.ExecContext(ctx, `
			DELETE FROM source_worktree_project_mappings
			WHERE source_archive_id = ?
			  AND (machine, path_prefix) IN (`+strings.Join(tuples, ", ")+`)
			  AND push_version < ?`+runGuardSQL,
			args...,
		); err != nil {
			return fmt.Errorf("deleting older clickhouse mapping mirror rows: %w", err)
		}
	}
	return nil
}
