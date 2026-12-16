package db

import (
	"context"
	"fmt"
)

const piSourceUUIDScopeVersion = 231

// A Pi fork keeps the original entry timestamp. Use the same UTC timestamp
// as the parser even for archived sessions whose files have disappeared.
// A bare parent or evidence endpoint can only be resolved while its message
// still has the original ID, so update those references first.
func scopeLegacyPiSourceUUIDsLocked(ctx context.Context, w *writerHandle) error {
	tx, err := w.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning Pi source UUID rewrite: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	version, _, err := readUserVersion(ctx, tx)
	if err != nil || version >= piSourceUUIDScopeVersion {
		return err
	}

	const piSessions = `SELECT id FROM sessions WHERE agent = 'pi'`
	const bare = `source_uuid != '' AND instr(source_uuid, '@') = 0`
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT session_id FROM messages
		WHERE session_id IN (`+piSessions+`) AND `+bare)
	if err != nil {
		return fmt.Errorf("finding legacy Pi messages: %w", err)
	}
	ids, err := scanStrings(rows)
	if err != nil || len(ids) == 0 {
		return err
	}

	// Materialize the mapping so SQLite can index both session and ID.
	// A self-join using just the session index rescans the entire transcript
	// for each parent link.
	const mapping = `WITH scoped AS MATERIALIZED (
		SELECT session_id, source_uuid, source_uuid || '@' || COALESCE(timestamp, '') AS uuid
		FROM messages WHERE session_id IN (` + piSessions + `) AND ` + bare + `
	) `
	for _, ref := range []struct{ table, column string }{
		{"recall_evidence", "message_start_source_uuid"},
		{"recall_evidence", "message_end_source_uuid"},
		{"messages", "source_parent_uuid"},
	} {
		_, err := tx.ExecContext(ctx, mapping+`UPDATE `+ref.table+` AS target
			SET `+ref.column+` = m.uuid FROM scoped AS m
			WHERE target.session_id IN (`+piSessions+`)
			  AND m.session_id = target.session_id
			  AND m.source_uuid = target.`+ref.column)
		if err != nil {
			return fmt.Errorf("scoping Pi %s: %w", ref.column, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages
		SET source_uuid = source_uuid || '@' || COALESCE(timestamp, '')
		WHERE session_id IN (`+piSessions+`) AND `+bare); err != nil {
		return fmt.Errorf("scoping Pi messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE conversation_messages
		SET source_id = source_id || '@' || timestamp
		WHERE session_id IN (`+piSessions+`)
		  AND source_id != '' AND instr(source_id, '@') = 0`); err != nil {
		return fmt.Errorf("scoping Pi conversation exports: %w", err)
	}
	for _, id := range ids {
		if err := bumpTranscriptRevisionTx(tx, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
