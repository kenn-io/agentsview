package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func (db *DB) SessionSourceRevision(ctx context.Context, id string) (string, bool, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	var revision int64
	// The persisted random generation separates equal counters in diverged archive copies.
	var witness string
	err = tx.QueryRowContext(ctx, "SELECT transcript_revision, COALESCE((SELECT witness FROM session_source_witnesses WHERE session_id=sessions.id AND NOT EXISTS (SELECT 1 FROM session_source_witness_batches b WHERE b.session_id=sessions.id)), '') FROM sessions WHERE id = ? AND deleted_at IS NULL", id).Scan(&revision, &witness)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, witnessQueryError(err)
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
	if witness == "" {
		return "", false, ErrSessionRevisionUnavailable
	}
	return SourceToken("revision", archive, generation, strconv.FormatInt(revision, 10)+":"+witness), true, nil
}

// SessionSourceRevisions reads the revision tokens of many sessions in one
// snapshot: one query per chunk of IDs plus one read each of the archive and
// database identity. Missing, deleted, and unavailable sessions are absent
// from the map. When the archive cannot attest revisions at all, it returns
// an empty map and ErrSessionRevisionUnavailable.
func (db *DB) SessionSourceRevisions(ctx context.Context, ids []string) (map[string]string, error) {
	return db.sessionSourceRevisions(ctx, ids, sessionFingerprintBatchSize)
}

func (db *DB) sessionSourceRevisions(ctx context.Context, ids []string, batchSize int) (map[string]string, error) {
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	suffixes := make(map[string]string, len(ids))
	err = forEachSessionIDBatchSize(ids, batchSize, func(chunk []string) error {
		ph, args := sessionIDArgs(chunk)
		rows, err := tx.QueryContext(ctx, "SELECT id, transcript_revision, COALESCE((SELECT witness FROM session_source_witnesses WHERE session_id=sessions.id AND NOT EXISTS (SELECT 1 FROM session_source_witness_batches b WHERE b.session_id=sessions.id)), '') FROM sessions WHERE deleted_at IS NULL AND id IN ("+ph+")", args...)
		if err != nil {
			return witnessQueryError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, witness string
			var revision int64
			if err := rows.Scan(&id, &revision, &witness); err != nil {
				return err
			}
			if witness != "" {
				suffixes[id] = strconv.FormatInt(revision, 10) + ":" + witness
			}
		}
		return rows.Err()
	})
	if errors.Is(err, ErrSessionRevisionUnavailable) || err == nil && len(suffixes) == 0 {
		return map[string]string{}, err
	}
	if err != nil {
		return nil, err
	}
	archive, err := sessionExportMetadataValue(ctx, tx, archiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id")
	if err == nil {
		var generation string
		generation, err = sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
		for id, suffix := range suffixes {
			suffixes[id] = SourceToken("revision", archive, generation, suffix)
		}
	}
	if errors.Is(err, ErrArchiveIDMissing) || errors.Is(err, ErrDatabaseIDMissing) {
		return map[string]string{}, fmt.Errorf("%w: %w", ErrSessionRevisionUnavailable, err)
	}
	if err != nil {
		return nil, err
	}
	return suffixes, nil
}

// witnessQueryError reports a read-only archive that predates the witness table
// as having no revision, since it cannot create the table.
func witnessQueryError(err error) error {
	if strings.Contains(err.Error(), "no such table: session_source_witness") { //nolint:kennlint // errtext: SQLite has no distinct error code for a missing table.
		return ErrSessionRevisionUnavailable
	}
	return err
}

// deferSourceWitnessTx coalesces row witnesses only for writes that will bump
// transcript_revision in this transaction. That bump rotates the witness and
// removes the deferral. Older writers continue to use the row triggers.
func deferSourceWitnessTx(tx transactionQueries, sessionID string) error {
	_, err := tx.Exec("INSERT OR IGNORE INTO session_source_witness_batches(session_id) VALUES(?)", sessionID)
	return err
}

const sessionSourceWitnessSchemaSQL = `
CREATE TABLE IF NOT EXISTS session_source_witness_batches (session_id TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS session_source_witnesses (
 session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 witness TEXT NOT NULL
);
INSERT OR IGNORE INTO session_source_witnesses
 SELECT id, lower(hex(randomblob(16))) FROM sessions
 WHERE NOT EXISTS (SELECT 1 FROM session_source_witnesses WHERE session_id=sessions.id);
CREATE TRIGGER IF NOT EXISTS session_source_witness_marker AFTER UPDATE OF witness ON session_source_witnesses BEGIN
 UPDATE sessions SET sync_marker=strftime('%Y-%m-%dT%H:%M:%fZ','now')
 WHERE id=NEW.session_id AND COALESCE(sync_marker, '') < strftime('%Y-%m-%dT%H:%M:%fZ','now');
END;
CREATE TRIGGER IF NOT EXISTS session_source_witness_insert AFTER INSERT ON sessions BEGIN
 INSERT OR REPLACE INTO session_source_witnesses VALUES(NEW.id, lower(hex(randomblob(16))));
END;
DROP TRIGGER IF EXISTS session_source_witness_update;
CREATE TRIGGER session_source_witness_update AFTER UPDATE OF transcript_revision, deleted_at ON sessions
WHEN OLD.transcript_revision IS NOT NEW.transcript_revision OR OLD.deleted_at IS NOT NEW.deleted_at BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=NEW.id;
 DELETE FROM session_source_witness_batches WHERE session_id=NEW.id;
END;
DROP TRIGGER IF EXISTS source_witness_messages_insert;
CREATE TRIGGER source_witness_messages_insert AFTER INSERT ON messages
WHEN NOT EXISTS (SELECT 1 FROM session_source_witness_batches WHERE session_id=NEW.session_id) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=NEW.session_id;
END;
DROP TRIGGER IF EXISTS source_witness_messages_update;
CREATE TRIGGER source_witness_messages_update AFTER UPDATE ON messages
WHEN (CASE WHEN OLD.dialogue_is_content THEN OLD.content ELSE OLD.dialogue_text END, OLD.id, OLD.session_id, OLD.ordinal, OLD.role, OLD.content, OLD.thinking_text, OLD.timestamp, OLD.has_thinking, OLD.has_tool_use, OLD.content_length, OLD.is_system, OLD.model, OLD.reasoning_effort, OLD.token_usage, OLD.context_tokens, OLD.output_tokens, OLD.provider_id, OLD.has_context_tokens, OLD.has_output_tokens, OLD.claude_message_id, OLD.claude_request_id, OLD.source_type, OLD.source_subtype, OLD.prompt_source, OLD.direct_skills, OLD.source_uuid, OLD.source_parent_uuid, OLD.is_sidechain, OLD.is_compact_boundary)
 IS NOT (CASE WHEN NEW.dialogue_is_content THEN NEW.content ELSE NEW.dialogue_text END, NEW.id, NEW.session_id, NEW.ordinal, NEW.role, NEW.content, NEW.thinking_text, NEW.timestamp, NEW.has_thinking, NEW.has_tool_use, NEW.content_length, NEW.is_system, NEW.model, NEW.reasoning_effort, NEW.token_usage, NEW.context_tokens, NEW.output_tokens, NEW.provider_id, NEW.has_context_tokens, NEW.has_output_tokens, NEW.claude_message_id, NEW.claude_request_id, NEW.source_type, NEW.source_subtype, NEW.prompt_source, NEW.direct_skills, NEW.source_uuid, NEW.source_parent_uuid, NEW.is_sidechain, NEW.is_compact_boundary) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id IN (OLD.session_id, NEW.session_id) AND NOT EXISTS (SELECT 1 FROM session_source_witness_batches b WHERE b.session_id=session_source_witnesses.session_id);
END;
DROP TRIGGER IF EXISTS source_witness_messages_delete;
CREATE TRIGGER source_witness_messages_delete AFTER DELETE ON messages
WHEN NOT EXISTS (SELECT 1 FROM session_source_witness_batches WHERE session_id=OLD.session_id) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=OLD.session_id;
END;
DROP TRIGGER IF EXISTS source_witness_tool_calls_insert;
CREATE TRIGGER source_witness_tool_calls_insert AFTER INSERT ON tool_calls
WHEN NOT EXISTS (SELECT 1 FROM session_source_witness_batches WHERE session_id=NEW.session_id) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=NEW.session_id;
END;
DROP TRIGGER IF EXISTS source_witness_tool_calls_update;
CREATE TRIGGER source_witness_tool_calls_update AFTER UPDATE ON tool_calls
WHEN (OLD.id, OLD.message_id, OLD.session_id, OLD.tool_name, OLD.category, OLD.tool_use_id, OLD.input_json, OLD.skill_name, OLD.result_content_length, OLD.result_content, OLD.subagent_session_id, OLD.file_path, OLD.call_index)
 IS NOT (NEW.id, NEW.message_id, NEW.session_id, NEW.tool_name, NEW.category, NEW.tool_use_id, NEW.input_json, NEW.skill_name, NEW.result_content_length, NEW.result_content, NEW.subagent_session_id, NEW.file_path, NEW.call_index) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id IN (OLD.session_id, NEW.session_id) AND NOT EXISTS (SELECT 1 FROM session_source_witness_batches b WHERE b.session_id=session_source_witnesses.session_id);
END;
DROP TRIGGER IF EXISTS source_witness_tool_calls_delete;
CREATE TRIGGER source_witness_tool_calls_delete AFTER DELETE ON tool_calls
WHEN NOT EXISTS (SELECT 1 FROM session_source_witness_batches WHERE session_id=OLD.session_id) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=OLD.session_id;
END;
DROP TRIGGER IF EXISTS source_witness_tool_result_events_insert;
CREATE TRIGGER source_witness_tool_result_events_insert AFTER INSERT ON tool_result_events
WHEN NOT EXISTS (SELECT 1 FROM session_source_witness_batches WHERE session_id=NEW.session_id) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=NEW.session_id;
END;
DROP TRIGGER IF EXISTS source_witness_tool_result_events_update;
CREATE TRIGGER source_witness_tool_result_events_update AFTER UPDATE ON tool_result_events BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id IN (OLD.session_id, NEW.session_id) AND NOT EXISTS (SELECT 1 FROM session_source_witness_batches b WHERE b.session_id=session_source_witnesses.session_id);
END;
DROP TRIGGER IF EXISTS source_witness_tool_result_events_delete;
CREATE TRIGGER source_witness_tool_result_events_delete AFTER DELETE ON tool_result_events
WHEN NOT EXISTS (SELECT 1 FROM session_source_witness_batches WHERE session_id=OLD.session_id) BEGIN
 UPDATE session_source_witnesses SET witness=lower(hex(randomblob(16))) WHERE session_id=OLD.session_id;
END;
`
