package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

func (db *DB) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	revision, _, found, err := db.sessionSource(ctx, id, false)
	return revision, found, err
}
func (db *DB) SessionSourceProof(ctx context.Context, id string) (string, string, bool, error) {
	return db.sessionSource(ctx, id, true)
}
func (db *DB) sessionSource(ctx context.Context, id string, proof bool) (string, string, bool, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", "", false, err
	}
	defer tx.Rollback()
	var revision int64
	err = tx.QueryRowContext(ctx, "SELECT transcript_revision FROM sessions WHERE id = ? AND deleted_at IS NULL", id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	archive, err := sessionExportMetadataValue(ctx, tx, archiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id")
	if err != nil {
		if errors.Is(err, ErrArchiveIDMissing) {
			err = fmt.Errorf("%w: %w", ErrSessionRevisionUnavailable, err)
		}
		return "", "", false, err
	}
	generation, err := sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
	if err != nil {
		if errors.Is(err, ErrDatabaseIDMissing) {
			err = fmt.Errorf("%w: %w", ErrSessionRevisionUnavailable, err)
		}
		return "", "", false, err
	}
	token := SourceToken("revision", archive, generation, strconv.FormatInt(revision, 10))
	if !proof {
		return token, "", true, nil
	}
	h := NewSourceProofHasher()
	for from := 0; ; {
		messages, err := getMessagesWith(ctx, tx, id, from, MaxMessageLimit, true)
		if err != nil {
			return "", "", false, err
		}
		for _, m := range messages {
			h.Add(MessageComparisonRow(m, PGProofTimestampText), ClaudeIDComparisonRow(m))
		}
		if len(messages) < MaxMessageLimit {
			break
		}
		from = messages[len(messages)-1].Ordinal + 1
	}
	return token, SourceToken("proof", archive, generation, h.Sum()), true, nil
}
