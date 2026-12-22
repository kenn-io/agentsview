package db

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/secrets"
)

// Match sync's per-message field identity. Keep the first file's coordinates
// for repeated fields, and preserve calls without IDs and orphan events.
const storedSecretFields = `
	WITH calls AS (
		SELECT m.ordinal, COALESCE(tc.call_index, 0) AS idx,
		       tc.tool_use_id, tc.tool_name, COALESCE(tc.input_json, '') AS input,
		       COALESCE(tc.result_content, '') AS result
		FROM tool_calls tc JOIN messages m ON m.id = tc.message_id
		WHERE tc.session_id = ?1
	), events AS (
		SELECT tool_call_message_ordinal AS ordinal, call_index AS idx, event_index, content
		FROM tool_result_events WHERE session_id = ?1
	), fields AS (
		SELECT 'tool_input' AS kind, ordinal, idx, NULL AS event_index, input AS content,
		       tool_use_id, tool_name, input FROM calls
		UNION ALL
		SELECT 'tool_result', ordinal, idx, NULL, result, tool_use_id, tool_name, input
		FROM calls WHERE NOT EXISTS (
			SELECT 1 FROM events WHERE events.ordinal = calls.ordinal AND events.idx = calls.idx)
		UNION ALL
		SELECT 'tool_result_event', ordinal, idx, event_index, content, tool_use_id, tool_name, input
		FROM events LEFT JOIN calls USING (ordinal, idx)
	)
	SELECT 'message', ordinal, NULL, NULL, content FROM messages WHERE session_id = ?1
	UNION ALL
	SELECT kind, ordinal, MIN(idx), event_index, content FROM fields
	GROUP BY ordinal, tool_use_id, tool_name, input, kind, event_index, content,
	         CASE WHEN COALESCE(tool_use_id, '') = '' THEN idx END
`

// scanStoredSecretFindingsTx scans canonical stored content using its original
// coordinates, including result events without a surviving tool call.
func scanStoredSecretFindingsTx(
	ctx context.Context, tx *sql.Tx, sessionID string,
) ([]SecretFinding, int, error) {
	rows, err := tx.QueryContext(ctx, storedSecretFields, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("querying stripped session for secret scan: %w", err)
	}
	defer rows.Close()
	findings := make([]SecretFinding, 0)
	definiteCount := 0
	for rows.Next() {
		var source SecretFinding
		var content string
		if err := rows.Scan(&source.LocationKind, &source.MessageOrdinal,
			&source.CallIndex, &source.EventIndex, &content); err != nil {
			return nil, 0, err
		}
		for _, match := range secrets.Scan(content) {
			finding := source
			finding.SessionID = sessionID
			finding.RuleName = match.Rule
			finding.Confidence = match.Confidence
			finding.MatchStart = match.Start
			finding.MatchEnd = match.End
			finding.MatchIndex = match.Index
			finding.RedactedMatch = match.Redacted
			finding.RulesVersion = secrets.RulesVersion()
			findings = append(findings, finding)
			if match.Confidence == secrets.ConfidenceDefinite {
				definiteCount++
			}
		}
	}
	return findings, definiteCount, rows.Err()
}
