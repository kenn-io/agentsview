package db

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// Before the tool-output marker, RooCode and Kilo Legacy flagged output
// as system content. gptme recorded it as an assistant row without a model.
// Do not apply the transcript-only fallback for indistinguishable prompts
// and replies to a full archive.
var storedToolOutput = `(m.role = 'tool' OR m.source_subtype = '` + parser.SourceSubtypeToolResult + `'
 OR ((m.is_system = 1 OR (m.role = 'assistant' AND m.model = '')) AND EXISTS (
    SELECT 1 FROM sessions s WHERE s.id = m.session_id
    AND s.data_version < ` + strconv.Itoa(ToolOutputMarkerDataVersion) + `
    AND ((m.is_system = 1 AND s.agent IN ('` + string(parser.AgentRooCode) + `','` + string(parser.AgentKiloLegacy) + `'))
     OR (m.role = 'assistant' AND m.model = '' AND s.agent = '` + string(parser.AgentGptme) + `'))
 )))`

// Use the same owner for the call, its summary and every result event, even
// when the provider reuses a tool ID. Compare instants, not RFC3339 strings.
var expiredToolMessage = `m.timestamp IS NOT NULL AND agentsview_tool_payload_expired(m.timestamp, ?) AND (
	(` + storedToolOutput + `
		AND (octet_length(m.content)>0 OR octet_length(m.dialogue_text)>0))
	OR EXISTS (SELECT 1 FROM tool_calls tc WHERE tc.message_id=m.id
		AND (tc.rendering_end IS NOT 0 OR octet_length(tc.input_json)>0 OR octet_length(tc.result_content)>0))
	OR EXISTS (SELECT 1 FROM tool_result_events ev WHERE ev.session_id=m.session_id
		AND ev.tool_call_message_ordinal=m.ordinal AND octet_length(ev.content)>0)
)`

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
	if err := dropStoredToolContentTx(ctx, tx, "session_id = ?1", cutoff, sessionID); err != nil {
		return false, err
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

// Both transcript-only rebuilds and age-based cleanup use the same stored
// projection. A cutoff narrows the session selection to individual messages.
func dropStoredToolContentTx(ctx context.Context, tx *sql.Tx, sessions string, cutoff time.Time, args ...any) error {
	messages, calls, state, events := sessions, sessions, sessions, sessions
	if !cutoff.IsZero() {
		args = append(args, cutoff.UnixMicro())
		messages += " AND timestamp IS NOT NULL AND agentsview_tool_payload_expired(timestamp, ?2)"
		ordinals := " IN (SELECT ordinal FROM messages WHERE " + messages + ")"
		calls += " AND message_id IN (SELECT id FROM messages WHERE " + messages + ")"
		state += " AND message_ordinal" + ordinals
		events += " AND tool_call_message_ordinal" + ordinals
	}
	// NULL is a legacy range. Even a call with no input can have a
	// provider summary. Only a zero end proves we already stripped it.
	renderings := "m." + messages + " AND tc.rendering_end IS NOT 0"
	if err := redactStoredToolUseRenderingsTx(ctx, tx, renderings, args...); err != nil {
		return err
	}
	for _, query := range []string{
		`UPDATE tool_calls SET observed_outcome = NULL, observed_repeat = NULL, sequence_ending = NULL,
			rendering_start = 0, rendering_end = 0, input_json = NULL, result_content = NULL WHERE ` + calls,
		`DELETE FROM tool_call_occurrence_agent_state WHERE ` + state,
		`UPDATE tool_result_events SET content = '' WHERE ` + events,
		`UPDATE messages AS m SET content = '', dialogue_text = NULL, dialogue_is_content = 0, content_length = 0
			WHERE ` + storedToolOutput + ` AND ` + messages,
	} {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}
