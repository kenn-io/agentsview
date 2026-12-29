package db

import (
	"context"
	"database/sql"
)

// Keep the response lookup current while older messages are copied in short
// writer steps. A native index on messages would block sync for the whole build.
const claudeOutputSchemaSQL = `
CREATE TABLE IF NOT EXISTS claude_output (
	id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
	session_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	claude_message_id TEXT NOT NULL,
	claude_request_id TEXT NOT NULL,
	output_tokens INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_claude_output_response ON claude_output(
	session_id, claude_message_id, claude_request_id, ordinal, output_tokens
);
CREATE TABLE IF NOT EXISTS claude_output_covered (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE TRIGGER IF NOT EXISTS claude_output_insert AFTER INSERT ON messages
WHEN NEW.has_output_tokens != 0 AND NEW.claude_message_id != ''
BEGIN
	INSERT INTO claude_output VALUES(NEW.id, NEW.session_id, NEW.ordinal,
		NEW.claude_message_id, NEW.claude_request_id, NEW.output_tokens);
END;
CREATE TRIGGER IF NOT EXISTS claude_output_update
AFTER UPDATE OF session_id, ordinal, claude_message_id, claude_request_id, output_tokens, has_output_tokens ON messages
BEGIN
	DELETE FROM claude_output WHERE id = OLD.id;
	INSERT INTO claude_output SELECT NEW.id, NEW.session_id, NEW.ordinal,
		NEW.claude_message_id, NEW.claude_request_id, NEW.output_tokens
	WHERE NEW.has_output_tokens != 0 AND NEW.claude_message_id != '';
END;
INSERT OR IGNORE INTO stats(key, value)
	SELECT 'claude_output_remaining', COALESCE(MAX(id), 0) FROM messages;
`

const copyClaudeOutputSQL = `INSERT OR IGNORE INTO claude_output
	SELECT id, session_id, ordinal, claude_message_id, claude_request_id, output_tokens
	FROM messages WHERE has_output_tokens != 0 AND claude_message_id != ''`

const claudeOutputRemainingSQL = "SELECT value FROM stats WHERE key = 'claude_output_remaining'"

func backfillClaudeOutputBatchLocked(ctx context.Context, w *WriteHandle) (bool, error) {
	tx, err := w.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var high int64
	if err := tx.QueryRowContext(ctx, claudeOutputRemainingSQL).Scan(&high); err != nil || high == 0 {
		return true, err
	}
	var next int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT id FROM messages
		WHERE id <= ? ORDER BY id DESC LIMIT 1 OFFSET 500), 0)`, high).Scan(&next); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, copyClaudeOutputSQL+" AND id > ? AND id <= ?", next, high); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE stats SET value = ? WHERE key = 'claude_output_remaining'", next); err != nil {
		return false, err
	}
	return next == 0, tx.Commit()
}

// The first edit of an old response can precede the background copy. Fill
// only that session's remaining rows once, before computing either total.
func ensureClaudeOutputTx(ctx context.Context, tx *sql.Tx, id string, from int) error {
	var high int64
	if err := tx.QueryRowContext(ctx, claudeOutputRemainingSQL).Scan(&high); err != nil || high == 0 {
		return err
	}
	var needed bool
	err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM claude_output_covered WHERE session_id = ?1
	) AND EXISTS (
		SELECT 1 FROM messages WHERE session_id = ?1 AND ordinal >= ?2
		AND has_output_tokens != 0 AND claude_message_id != ''
	)`, id, from).Scan(&needed)
	if err != nil || !needed {
		return err
	}
	if _, err := tx.ExecContext(ctx, copyClaudeOutputSQL+" AND session_id = ? AND id <= ?", id, high); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO claude_output_covered VALUES (?)", id)
	return err
}
