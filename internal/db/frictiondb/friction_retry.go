package frictiondb

import (
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// FrictionRetrySQL returns the retry position projection and joins for a page
// of findings (ff, including the session's agent and finding freshness).
// SQLite keeps tool ordinals on messages; PostgreSQL keeps them on the calls
// themselves.
func FrictionRetrySQL(sqlite bool) (string, string) {
	failedOrdinal, trialOrdinal, retryOrdinal := "failed.message_ordinal", "trial.message_ordinal", "retry.message_ordinal"
	var failedJoin, trialJoin, retryJoin string
	byteLength := "octet_length(e.content)"
	if sqlite {
		failedJoin = " JOIN messages fm ON fm.id = failed.message_id"
		trialJoin = " JOIN messages tm ON tm.id = trial.message_id"
		retryJoin = " LEFT JOIN messages rm ON rm.id = retry.message_id"
		failedOrdinal, trialOrdinal, retryOrdinal = "fm.ordinal", "tm.ordinal", "rm.ordinal"
		byteLength = "length(CAST(e.content AS BLOB))"
	}
	// Probe the terminal result by archived call coordinates. fx supplies one
	// result per execution; competing results leave the outcome ambiguous.
	result := func(call, ordinal, status string) string {
		return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM tool_result_events e
			WHERE e.session_id = ff.session_id AND e.tool_call_message_ordinal = %s
				AND e.call_index = %s.call_index AND e.tool_use_id = %s.tool_use_id
				AND e.source = '%s' || %s.tool_name AND e.status = '%s'
				AND e.content_length > 0 AND e.content_length = %s
				AND NOT EXISTS (SELECT 1 FROM tool_result_events other
					WHERE other.session_id = e.session_id
						AND other.tool_call_message_ordinal = e.tool_call_message_ordinal
						AND other.call_index = e.call_index AND other.id <> e.id)
		)`, ordinal, call, call, parser.FXCompleteFileResultSourcePrefix, call, status, byteLength)
	}
	return retryOrdinal + ", retry.call_index", `
		LEFT JOIN tool_calls retry ON retry.id = (
			SELECT trial.id FROM tool_calls failed` + failedJoin + `
			JOIN tool_calls trial ON trial.session_id = failed.session_id
				AND trial.tool_name = failed.tool_name
				AND trial.input_json = failed.input_json
				AND trial.tool_use_id <> failed.tool_use_id AND trial.tool_use_id <> ''` + trialJoin + `
			WHERE ff.finding_current AND ff.kind = 'error' AND ff.agent = 'fx'
				AND failed.session_id = ff.session_id AND ` + failedOrdinal + ` = ff.message_ordinal
				AND failed.call_index = ff.call_index AND failed.tool_name = ff.tool_name
				AND failed.tool_name IN ('read_file', 'edit_file')
				AND failed.input_json <> '' AND failed.tool_use_id <> ''
				AND (` + trialOrdinal + `, trial.call_index) > (ff.message_ordinal, ff.call_index)
				AND ` + result("failed", failedOrdinal, "errored") + `
				AND ` + result("trial", trialOrdinal, "completed") + `
			ORDER BY ` + trialOrdinal + `, trial.call_index
			LIMIT 1
		)` + retryJoin
}

// FrictionRetryPosition converts the optional pair selected by FrictionRetrySQL.
func FrictionRetryPosition(ordinal, index sql.NullInt64) *db.FrictionRetry {
	if !ordinal.Valid || !index.Valid {
		return nil
	}
	return &db.FrictionRetry{MessageOrdinal: int(ordinal.Int64), CallIndex: int(index.Int64)}
}
