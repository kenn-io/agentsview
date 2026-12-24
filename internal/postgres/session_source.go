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
	var createdAt sql.NullTime
	err := s.pg.QueryRowContext(ctx, `SELECT created_at, transcript_revision, source_archive_id, source_database_generation FROM sessions WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&createdAt, &result.TranscriptRevision, &result.SourceArchiveID, &result.SourceDatabaseGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	revision, err := strconv.ParseUint(result.TranscriptRevision, 10, 64)
	// Older replica rows can have the default revision even with source IDs.
	if err != nil || revision == 0 || !createdAt.Valid || result.SourceArchiveID == "" || result.SourceDatabaseGeneration == "" {
		return result, false, db.ErrSessionRevisionUnavailable
	}
	result.CreatedAt = createdAt.Time.UTC()
	return result, true, nil
}
