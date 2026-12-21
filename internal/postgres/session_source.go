package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"go.kenn.io/agentsview/internal/db"
)

func (s *Store) SessionSourceRevision(ctx context.Context, id string) (db.SessionSourceRevision, bool, error) {
	var result db.SessionSourceRevision
	err := s.pg.QueryRowContext(ctx, `SELECT transcript_revision, source_archive_id, source_database_generation FROM sessions WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&result.TranscriptRevision, &result.SourceArchiveID, &result.SourceDatabaseGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	if _, err := strconv.ParseUint(result.TranscriptRevision, 10, 64); err != nil || result.SourceArchiveID == "" || result.SourceDatabaseGeneration == "" {
		return result, false, db.ErrSessionRevisionUnavailable
	}
	return result, true, nil
}
