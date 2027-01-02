package clickhouse

import (
	"context"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/readbase"
)

func (s *Store) SessionCommitLinks(ctx context.Context, id string) (*annotationdb.SessionCommitList, error) {
	out, err := readbase.SessionCommitLinks(ctx, sessionsSQL{Store: s}, db.ClickHouseQueryDialect(), true, id)
	if isMissingTableOrColumnError(err) {
		return nil, annotationdb.ErrCommitLinksUnavailable
	}
	return out, err
}

func (s *Store) CommitSessionLinks(ctx context.Context, shas []string, origin string) (*annotationdb.CommitSessionList, error) {
	out, err := readbase.CommitSessionLinks(ctx, sessionsSQL{Store: s}, db.ClickHouseQueryDialect(), true, shas, origin)
	if isMissingTableOrColumnError(err) {
		return nil, annotationdb.ErrCommitLinksUnavailable
	}
	return out, err
}

func commitLinkBaseRow(r db.CommitLinkRow) []any {
	return []any{r.SessionID, r.SHA, r.Branch, r.Subject, r.Repository, r.Origin, r.MessageOrdinal, r.CallIndex, r.ToolUseID, r.CommittedAt}
}

func commitLinkRow(r db.CommitLinkRow, retained bool, version uint64) []any {
	return append(commitLinkBaseRow(r), nullIntPtr(r.TurnOrdinal), r.TurnText, r.Project, retained, version)
}

func (s *Sync) replaceRetainedCommitLinks(ctx context.Context, version uint64) error {
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return nil
	}
	rows, err := readbase.ScopedRetainedCommitLinks(ctx, s.local, s.projects, s.excludeProjects)
	if err != nil {
		return err
	}
	var block [][]any
	for _, r := range rows {
		block = append(block, append(append([]any{s.archiveID}, commitLinkBaseRow(r)...), version))
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return nil
	}
	if s.hooks != nil && s.hooks.beforeRetainedCommitLinksInsert != nil {
		if err := s.hooks.beforeRetainedCommitLinksInsert(); err != nil {
			return err
		}
	}
	if err := insertRows(ctx, s.conn, "retained_commit_links", block); err != nil {
		return err
	}
	if s.hooks != nil && s.hooks.afterRetainedCommitLinksInsert != nil {
		if err := s.hooks.afterRetainedCommitLinksInsert(); err != nil {
			return err
		}
	}
	retractOwn := func() error {
		if len(block) == 0 {
			return nil
		}
		if _, err := s.conn.ExecContext(ctx,
			`DELETE FROM retained_commit_links WHERE source_archive_id = ? AND push_version = ?`,
			s.archiveID, version,
		); err != nil {
			return err
		}
		// If our version was higher than or equal to the superseding run's
		// marker (for example after clock skew), a background merge could have
		// collapsed a kept row into version; ensure recovery runs if needed.
		if s.runGuard != nil {
			_, curVer, curFound, err := readMetadataKey(ctx, s.conn, s.runGuard.key)
			if err != nil {
				return err
			}
			if !curFound || version >= curVer {
				return s.ensureRecoveryRunIfSuperseded(ctx)
			}
		}
		return nil
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		return retractOwn()
	}
	predicate := `source_archive_id = ? AND push_version < ? AND (source_archive_id,sha,session_id) NOT IN (SELECT source_archive_id,sha,session_id FROM retained_commit_links WHERE source_archive_id = ? AND push_version >= ? SETTINGS final = 0)`
	args := []any{s.archiveID, version, s.archiveID, version}
	var vanished uint64
	if err := s.conn.QueryRowContext(ctx, `SELECT count() FROM retained_commit_links WHERE `+predicate, args...).Scan(&vanished); err != nil {
		return err
	}
	if vanished > 0 {
		guardSQL, guardArgs := runGuardPredicate(s.runGuard)
		delArgs := append(append([]any{}, args...), guardArgs...)
		if _, err := s.conn.ExecContext(ctx, `DELETE FROM retained_commit_links WHERE `+predicate+guardSQL, delArgs...); err != nil {
			return err
		}
	}
	if superseded, err := s.isRunSuperseded(ctx); err != nil {
		return err
	} else if superseded {
		if err := retractOwn(); err != nil {
			return err
		}
		if vanished > 0 {
			return s.ensureRecoveryRunIfSuperseded(ctx)
		}
	}
	return nil
}
