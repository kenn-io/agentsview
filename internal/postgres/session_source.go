package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/agentsview/internal/db"
)

func (s *Store) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	var token sql.NullString
	err := s.pg.QueryRowContext(ctx, `SELECT w.revision FROM sessions s
 LEFT JOIN session_source_witnesses w ON w.session_id=s.id
 AND w.archive_id=s.source_archive_id AND w.generation=s.source_database_generation
 AND w.transcript_revision=s.transcript_revision
 WHERE s.id=$1 AND s.deleted_at IS NULL`, id).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return "", false, db.ErrSessionRevisionUnavailable
	}
	if err != nil {
		return "", false, err
	}
	if !token.Valid || token.String == "" {
		return "", false, db.ErrSessionRevisionUnavailable
	}
	return token.String, true, nil
}
