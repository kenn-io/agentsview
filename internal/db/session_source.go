package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type SessionSourceRevision struct {
	TranscriptRevision       string `json:"transcript_revision"`
	SourceArchiveID          string `json:"source_archive_id"`
	SourceDatabaseGeneration string `json:"source_database_generation"`
}

type SessionSourceStore interface {
	SessionSourceRevision(context.Context, string) (SessionSourceRevision, bool, error)
}

func (db *DB) SessionSourceRevision(ctx context.Context, id string) (SessionSourceRevision, bool, error) {
	var result SessionSourceRevision
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, false, err
	}
	defer func() { _ = tx.Rollback() }()
	err = tx.QueryRowContext(ctx, "SELECT transcript_revision FROM sessions WHERE id = ? AND deleted_at IS NULL", id).Scan(&result.TranscriptRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	if result.TranscriptRevision == "0" {
		return result, false, ErrSessionRevisionUnavailable
	}
	result.SourceArchiveID, err = sessionExportMetadataValue(ctx, tx, archiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id")
	if err == nil {
		result.SourceDatabaseGeneration, err = sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
	}
	if errors.Is(err, ErrArchiveIDMissing) || errors.Is(err, ErrDatabaseIDMissing) {
		return result, false, fmt.Errorf("%w: %w", ErrSessionRevisionUnavailable, err)
	}
	return result, err == nil, err
}
