package db

import (
	"context"
	"database/sql"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// Older unmarked output cannot be distinguished from prompts, replies or notices.
const storedToolOutput = `(m.role = 'tool' OR m.source_subtype = '` + parser.SourceSubtypeToolResult + `')`

// Use the same owner for the call and every result event, even
// when the provider reuses a tool ID. Compare instants, not RFC3339 strings.
var expiredToolMessage = `m.timestamp IS NOT NULL AND agentsview_tool_payload_expired(m.timestamp, ?) AND (
	(` + storedToolOutput + `
		AND (octet_length(m.content)>0 OR octet_length(m.dialogue_text)>0))
	OR EXISTS (SELECT 1 FROM tool_calls tc WHERE tc.message_id=m.id
		AND (octet_length(tc.input_json)>0 OR octet_length(tc.result_content)>0))
	OR EXISTS (SELECT 1 FROM tool_result_events ev WHERE ev.session_id=m.session_id
		AND ev.tool_call_message_ordinal=m.ordinal AND octet_length(ev.content)>0)
)`

// AlignExpiredToolCheckpoints clears the buffered source tail even when
// a blocked result or a previous sweep left no payload bytes to select.
func (db *DB) AlignExpiredToolCheckpoints(ctx context.Context, cutoff time.Time) error {
	db.Mu.Lock()
	defer db.Mu.Unlock()
	_, err := db.Writer().Exec(ctx, `UPDATE parser_checkpoint_blobs
		SET hash_state = agentsview_aligned_checkpoint(hash_state)
		WHERE hash_state IS NOT NULL AND hash_state IS NOT agentsview_aligned_checkpoint(hash_state)
		AND EXISTS (SELECT 1 FROM messages m WHERE m.session_id = parser_checkpoint_blobs.session_id
			AND m.timestamp IS NOT NULL AND agentsview_tool_payload_expired(m.timestamp, ?)
			AND (`+storedToolOutput+` OR EXISTS (SELECT 1 FROM tool_calls tc WHERE tc.message_id = m.id)))`, cutoff.UnixMicro())
	return err
}

// ToolPayloadExpiryPage releases the read snapshot before any writes.
func (db *DB) ToolPayloadExpiryPage(ctx context.Context, cutoff time.Time, after string, limit int) ([]string, error) {
	release, err := db.AcquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := db.Reader().QueryContext(ctx, `SELECT s.id FROM sessions s
		WHERE s.id > ? AND EXISTS (SELECT 1 FROM messages m WHERE m.session_id=s.id AND `+expiredToolMessage+`)
		ORDER BY s.id LIMIT ?`, after, cutoff.UnixMicro(), limit)
	if err != nil {
		return nil, err
	}
	return ScanStrings(rows)
}

// ExpireToolPayloadsTx rechecks eligibility under the writer lock. Preserve
// event identities, lengths, status and the metadata used to join late results.
func ExpireToolPayloadsTx(ctx context.Context, tx *sql.Tx, sessionID string, cutoff time.Time) (bool, error) {
	eligible := "m.session_id=? AND " + expiredToolMessage
	args := []any{sessionID, cutoff.UnixMicro()}
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages m WHERE `+eligible+`)`, args...).Scan(&found); err != nil || !found {
		return false, err
	}
	// Only rows identified as tool output lose message text. Never parse or
	// rewrite a prompt or reply, even when it contains a copy of a tool call.
	const expired = "session_id = ?1 AND timestamp IS NOT NULL AND agentsview_tool_payload_expired(timestamp, ?2)"
	const ordinals = " IN (SELECT ordinal FROM messages WHERE " + expired + ")"
	for _, query := range []string{
		`UPDATE tool_calls SET observed_outcome = NULL, observed_repeat = NULL, sequence_ending = NULL,
			payload_stripped = 1, input_json = NULL, result_content = NULL
			WHERE session_id = ?1 AND message_id IN (SELECT id FROM messages WHERE ` + expired + ")",
		"DELETE FROM tool_call_occurrence_agent_state WHERE session_id = ?1 AND message_ordinal" + ordinals,
		"UPDATE tool_result_events SET content = '' WHERE session_id = ?1 AND tool_call_message_ordinal" + ordinals,
		`UPDATE messages AS m SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE ` + storedToolOutput + " AND " + expired,
	} {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return false, err
		}
	}
	// The incremental analysis cache can hold raw inputs. Drop it before
	// publication and let the existing deferred worker rebuild observations.
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_signal_state WHERE session_id = ?`, sessionID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET signals_pending_since =
		COALESCE(signals_pending_since, strftime('%Y-%m-%dT%H:%M:%SZ','now')) WHERE id = ?`, sessionID); err != nil {
		return false, err
	}
	return true, refreshCodexForkDigestsTx(ctx, tx, "session_id = ?", false, sessionID)
}
