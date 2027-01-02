package annotationdb

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/secrets"
)

// ScanStoredSecretFindingsTx scans canonical stored content using its original
// coordinates, including result events without a surviving tool call.
// Expanded multi-file patch calls (apply_patch / patch) duplicate the full
// patch payload across one row per file; identical rows within the same
// message are scanned once (keeping the lowest call_index) so one secret in a
// multi-file patch is counted and reported once.
func ScanStoredSecretFindingsTx(
	ctx context.Context, tx *sql.Tx, sessionID string,
) ([]db.SecretFinding, int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT 'message' AS loc, ordinal, NULL AS call_idx, NULL AS ev_idx,
		       '' AS tool_name, '' AS tool_use_id, content
		FROM messages WHERE session_id = ?
		UNION ALL
		SELECT 'tool_input' AS loc, m.ordinal, COALESCE(tc.call_index, 0) AS call_idx, NULL AS ev_idx,
		       tc.tool_name, COALESCE(tc.tool_use_id, ''), COALESCE(tc.input_json, '')
		FROM tool_calls tc JOIN messages m ON m.id = tc.message_id
		WHERE tc.session_id = ?
		UNION ALL
		SELECT 'tool_result' AS loc, m.ordinal, COALESCE(tc.call_index, 0) AS call_idx, NULL AS ev_idx,
		       tc.tool_name, COALESCE(tc.tool_use_id, ''), COALESCE(tc.result_content, '')
		FROM tool_calls tc JOIN messages m ON m.id = tc.message_id
		WHERE tc.session_id = ? AND NOT EXISTS (
		 SELECT 1 FROM tool_result_events ev
		 WHERE ev.session_id = tc.session_id
		   AND ev.tool_call_message_ordinal = m.ordinal
		   AND ev.call_index = COALESCE(tc.call_index, 0))
		UNION ALL
		SELECT 'tool_result_event' AS loc, ev.tool_call_message_ordinal, ev.call_index AS call_idx,
		       ev.event_index AS ev_idx,
		       COALESCE((
		         SELECT tc.tool_name FROM tool_calls tc
		         WHERE tc.message_id = (
		           SELECT m.id FROM messages m
		           WHERE m.session_id = ev.session_id
		             AND m.ordinal = ev.tool_call_message_ordinal
		         ) AND COALESCE(tc.call_index, 0) = ev.call_index
		         ORDER BY tc.id LIMIT 1
		       ), ''),
		       COALESCE(ev.tool_use_id, ''),
		       ev.content
		FROM tool_result_events ev WHERE ev.session_id = ?
		ORDER BY loc, ordinal, call_idx, ev_idx
	`, sessionID, sessionID, sessionID, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("querying stripped session for secret scan: %w", err)
	}
	defer rows.Close()
	type patchDedupKey struct {
		location  string
		ordinal   int
		eventIdx  int
		hasEvent  bool
		toolName  string
		toolUseID string
		content   string
	}
	var seenPatch map[patchDedupKey]bool
	findings := make([]db.SecretFinding, 0)
	definiteCount := 0
	for rows.Next() {
		var source db.SecretFinding
		var toolName, toolUseID, content string
		if err := rows.Scan(&source.LocationKind, &source.MessageOrdinal,
			&source.CallIndex, &source.EventIndex, &toolName, &toolUseID, &content); err != nil {
			return nil, 0, err
		}
		if (toolName == "apply_patch" || toolName == "patch") && content != "" {
			if seenPatch == nil {
				seenPatch = make(map[patchDedupKey]bool)
			}
			key := patchDedupKey{
				location:  source.LocationKind,
				ordinal:   source.MessageOrdinal,
				toolName:  toolName,
				toolUseID: toolUseID,
				content:   content,
			}
			if source.EventIndex != nil {
				key.eventIdx = *source.EventIndex
				key.hasEvent = true
			}
			if seenPatch[key] {
				continue
			}
			seenPatch[key] = true
		}
		for _, match := range secrets.ScanField(source.LocationKind, content, secrets.Scan) {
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
