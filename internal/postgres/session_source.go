package postgres

import (
	"context"
	"database/sql"
	"errors"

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
	if _, valid := db.ParseSourceRevision(token.String, archive.String, generation.String); !valid {
		return "", false, db.ErrSessionRevisionUnavailable
	}
	return token.String, true, nil
}
