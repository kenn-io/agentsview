package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"go.kenn.io/agentsview/internal/db"
)

func (s *Store) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	var token, archive, generation sql.NullString
	err := s.pg.QueryRowContext(ctx, `SELECT transcript_revision, source_archive_id, source_database_generation
 FROM sessions WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&token, &archive, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, err := strconv.ParseUint(token.String, 10, 64); err != nil || archive.String == "" || generation.String == "" {
		return "", false, db.ErrSessionRevisionUnavailable
	}
	return db.SourceToken(archive.String, generation.String, token.String), true, nil
}
