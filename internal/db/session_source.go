package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

func (db *DB) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	var revision sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT transcript_revision FROM sessions WHERE id = ? AND deleted_at IS NULL", id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, err := strconv.ParseUint(revision.String, 10, 64); err != nil {
		return "", false, ErrSessionRevisionUnavailable
	}
	archive, err := sessionExportMetadataValue(ctx, tx, archiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id")
	if err != nil {
		if errors.Is(err, ErrArchiveIDMissing) {
			err = fmt.Errorf("%w: %w", ErrSessionRevisionUnavailable, err)
		}
		return "", false, err
	}
	generation, err := sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
	if err != nil {
		if errors.Is(err, ErrDatabaseIDMissing) {
			err = fmt.Errorf("%w: %w", ErrSessionRevisionUnavailable, err)
		}
		return "", false, err
	}
	return SourceToken(archive, generation, revision.String), true, nil
}
