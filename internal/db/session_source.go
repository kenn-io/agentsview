package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// SessionSourceRevision returns the token a replica holds once it has
// committed this session's current transcript, or found=false for a missing
// or deleted session.
func (db *DB) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	var revision, createdAt string
	err = tx.QueryRowContext(ctx, "SELECT transcript_revision, created_at FROM sessions WHERE id = ? AND deleted_at IS NULL", id).Scan(&revision, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	created, ok := ParseStoredTimestamp(createdAt)
	if _, err := strconv.ParseUint(revision, 10, 64); err != nil || !ok {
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
	return SourceToken(archive, generation, revision, created), true, nil
}
