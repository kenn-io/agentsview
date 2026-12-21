package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

func (s *Store) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	revision, _, found, err := s.sessionSource(ctx, id, false)
	return revision, found, err
}
func (s *Store) SessionSourceProof(ctx context.Context, id string) (string, string, bool, error) {
	return s.sessionSource(ctx, id, true)
}
func (s *Store) sessionSource(ctx context.Context, id string, proof bool) (string, string, bool, error) {
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return "", "", false, err
	}
	defer tx.Rollback()
	var archive, generation sql.NullString
	var revision int64
	err = tx.QueryRowContext(ctx, "SELECT source_archive_id, source_database_generation, transcript_revision FROM sessions WHERE id = $1 AND deleted_at IS NULL", id).Scan(&archive, &generation, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if strings.TrimSpace(archive.String) == "" || strings.TrimSpace(generation.String) == "" {
		return "", "", false, db.ErrSessionRevisionUnavailable
	}
	token := db.SourceToken("revision", archive.String, generation.String, strconv.FormatInt(revision, 10))
	if !proof {
		return token, "", true, nil
	}
	comparisons, err := readPushSessionMessageComparisons(ctx, tx, []string{id}, false, false)
	if err != nil {
		return "", "", false, err
	}
	h := db.NewSourceProofHasher()
	h.Add(comparisons.messageFields(id), "")
	rows, err := tx.QueryContext(ctx, "SELECT ordinal, claude_message_id, claude_request_id FROM messages WHERE session_id = $1 ORDER BY ordinal", id)
	if err != nil {
		return "", "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var m db.Message
		var a, b sql.NullString
		if err := rows.Scan(&m.Ordinal, &a, &b); err != nil {
			return "", "", false, err
		}
		m.ClaudeMessageID = a.String
		m.ClaudeRequestID = b.String
		h.Add(db.MessageComparisonFields{}, db.ClaudeIDComparisonRow(m))
	}
	if err := rows.Err(); err != nil {
		return "", "", false, err
	}
	return token, db.SourceToken("proof", archive.String, generation.String, h.Sum()), true, nil
}
