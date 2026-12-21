package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"go.kenn.io/agentsview/internal/db"
)

// SessionSourceRevision builds the same token as the local archive from the
// values the push wrote into the session row with its messages.
func (s *Store) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	var revision, archive, generation sql.NullString
	var createdAt sql.NullTime
	err := s.pg.QueryRowContext(ctx, `SELECT transcript_revision, source_archive_id, source_database_generation, created_at
 FROM sessions WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&revision, &archive, &generation, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, err := strconv.ParseUint(revision.String, 10, 64); err != nil || archive.String == "" || generation.String == "" || !createdAt.Valid {
		return "", false, db.ErrSessionRevisionUnavailable
	}
	return db.SourceToken(archive.String, generation.String, revision.String, createdAt.Time), true, nil
}
