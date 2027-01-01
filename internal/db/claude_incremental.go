package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// PlanClaudeLateHookSplice determines whether Claude hook records with
// timestamps earlier than the stored tail can be spliced into the database in
// place without re-reading the full transcript. It returns the first stored
// ordinal that must be shifted (or nextOrdinal if no stored row sorts after
// minLateTS) and ok=true when the splice stays within maxTailRows and does not
// touch ordinal 0 or rows with dependent ordinal-keyed side tables.
func (db *DB) PlanClaudeLateHookSplice(
	ctx context.Context,
	sessionID string,
	nextOrdinal int,
	minLateTS time.Time,
	maxTailRows int,
) (int, bool, error) {
	if db.UsageOnlyStorage() || nextOrdinal <= 0 || minLateTS.IsZero() || maxTailRows <= 0 {
		return 0, false, nil
	}
	windowStart := max(0, nextOrdinal-maxTailRows)
	// RFC3339Nano fractional seconds do not compare lexically against whole
	// seconds ("...01.5Z" < "...01Z"), but the 19-byte UTC second prefix is
	// strictly monotonic. Narrow the scan before windowStart by second prefix
	// and verify any candidate in Go.
	minSec := minLateTS.UTC().Format("2006-01-02T15:04:05")
	if windowStart > 0 {
		rows, err := db.Reader().QueryContext(ctx, `
			SELECT timestamp FROM messages
			WHERE session_id = ? AND ordinal < ?
			  AND timestamp != '' AND substr(timestamp, 1, 19) >= ?`,
			sessionID, windowStart, minSec,
		)
		if err != nil {
			return 0, false, fmt.Errorf("checking earlier timestamps for %s: %w", sessionID, err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return 0, false, fmt.Errorf("scanning earlier timestamp for %s: %w", sessionID, err)
			}
			ts, ok := ParseStoredTimestamp(raw)
			if !ok || minLateTS.Before(ts) {
				return 0, false, nil
			}
		}
		if err := rows.Err(); err != nil {
			return 0, false, fmt.Errorf("reading earlier timestamps for %s: %w", sessionID, err)
		}
	}

	rows, err := db.Reader().QueryContext(ctx, `
		SELECT ordinal, COALESCE(timestamp, '') FROM messages
		WHERE session_id = ? AND ordinal >= ? AND ordinal < ?
		ORDER BY ordinal ASC`,
		sessionID, windowStart, nextOrdinal,
	)
	if err != nil {
		return 0, false, fmt.Errorf("reading tail timestamps for %s: %w", sessionID, err)
	}
	defer rows.Close()

	spliceOrd := nextOrdinal
	for rows.Next() {
		var ord int
		var raw string
		if err := rows.Scan(&ord, &raw); err != nil {
			return 0, false, fmt.Errorf("scanning tail timestamp for %s: %w", sessionID, err)
		}
		if spliceOrd == nextOrdinal && raw != "" {
			ts, ok := ParseStoredTimestamp(raw)
			if !ok {
				return 0, false, nil
			}
			if minLateTS.Before(ts) {
				spliceOrd = ord
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, fmt.Errorf("iterating tail timestamps for %s: %w", sessionID, err)
	}
	if spliceOrd == 0 {
		// Inserting before ordinal 0 could change started_at or first_message.
		return 0, false, nil
	}
	if spliceOrd < nextOrdinal {
		var hasSideRows bool
		err := db.Reader().QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM usage_events WHERE session_id = ? AND message_ordinal >= ?)
			    OR EXISTS(SELECT 1 FROM tool_call_occurrence_agent_state WHERE session_id = ? AND message_ordinal >= ?)`,
			sessionID, spliceOrd, sessionID, spliceOrd,
		).Scan(&hasSideRows)
		if err != nil {
			return 0, false, fmt.Errorf("checking ordinal side tables for %s: %w", sessionID, err)
		}
		if hasSideRows {
			return 0, false, nil
		}
	}
	return spliceOrd, true, nil
}

// sessionMessagesFromWithTouchesTx loads stored messages at ordinal >= fromOrdinal
// together with their tool calls, tool result events, and saved repository touches.
func sessionMessagesFromWithTouchesTx(
	ctx context.Context, tx *sql.Tx, sessionID string, fromOrdinal int,
) ([]Message, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = ? AND ordinal >= ?
		ORDER BY ordinal ASC`, selectMessageCols), sessionID, fromOrdinal)
	if err != nil {
		return nil, fmt.Errorf("querying stored tail messages for %s from %d: %w", sessionID, fromOrdinal, err)
	}
	defer rows.Close()
	msgs, scanErr := ScanMessages(rows)
	closeErr := rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	if err := attachToolCallsWithQuerier(ctx, tx, msgs); err != nil {
		return nil, err
	}
	if err := attachStoredRepositoryTouchesTx(ctx, tx, sessionID, fromOrdinal, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

func attachStoredRepositoryTouchesTx(
	ctx context.Context, tx *sql.Tx, sessionID string, fromOrdinal int, msgs []Message,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.ordinal, COALESCE(t.call_index, 0), COALESCE(t.repository_touches, '')
		FROM tool_calls t
		JOIN messages m ON m.id = t.message_id
		WHERE t.session_id = ? AND m.ordinal >= ? AND t.repository_touches IS NOT NULL AND t.repository_touches != ''`,
		sessionID, fromOrdinal,
	)
	if err != nil {
		return fmt.Errorf("querying tail repository touches for %s: %w", sessionID, err)
	}
	defer rows.Close()

	byOrd := make(map[int]int, len(msgs))
	for i := range msgs {
		byOrd[msgs[i].Ordinal] = i
	}
	for rows.Next() {
		var ord, callIdx int
		var raw string
		if err := rows.Scan(&ord, &callIdx, &raw); err != nil {
			return fmt.Errorf("scanning tail repository touches for %s: %w", sessionID, err)
		}
		refs, err := DecodeRepositoryTouches(raw)
		if err != nil {
			return err
		}
		if len(refs) == 0 {
			continue
		}
		msgIdx, ok := byOrd[ord]
		if !ok {
			continue
		}
		if tc := FindToolCallByIndex(msgs[msgIdx].ToolCalls, callIdx); tc != nil {
			tc.RepositoryTouches = refs
		}
	}
	return rows.Err()
}

// mergeLateHookMessages merges lateHooks into storedTail using the same
// timestamp-before rule as MergeQueuedCommandsContext, preserving ordinal gaps
// left by paired tool_result rows in storedTail, and appends newly parsed
// messages whose ordinals already include len(lateHooks).
func mergeLateHookMessages(
	storedTail, lateHooks, appended []Message, startOrdinal int,
) []Message {
	hooks := slices.Clone(lateHooks)
	slices.SortStableFunc(hooks, func(a, b Message) int {
		ta, okA := ParseStoredTimestamp(a.Timestamp)
		tb, okB := ParseStoredTimestamp(b.Timestamp)
		if !okA {
			if !okB {
				return 0
			}
			return 1
		}
		if !okB {
			return -1
		}
		return ta.Compare(tb)
	})
	out := make([]Message, 0, len(storedTail)+len(hooks)+len(appended))
	i, j := 0, 0
	for i < len(storedTail) && j < len(hooks) {
		th, okH := ParseStoredTimestamp(hooks[j].Timestamp)
		ts, okS := ParseStoredTimestamp(storedTail[i].Timestamp)
		if okH && okS && th.Before(ts) {
			h := hooks[j]
			h.Ordinal = storedTail[i].Ordinal + j
			out = append(out, h)
			j++
		} else {
			m := storedTail[i]
			m.Ordinal = storedTail[i].Ordinal + j
			out = append(out, m)
			i++
		}
	}
	for ; i < len(storedTail); i++ {
		m := storedTail[i]
		m.Ordinal = storedTail[i].Ordinal + j
		out = append(out, m)
	}
	for ; j < len(hooks); j++ {
		h := hooks[j]
		if len(out) > 0 {
			h.Ordinal = out[len(out)-1].Ordinal + 1
		} else {
			h.Ordinal = startOrdinal + j
		}
		out = append(out, h)
	}
	out = append(out, appended...)
	for k := range out {
		out[k].ID = 0
		for c := range out[k].ToolCalls {
			out[k].ToolCalls[c].MessageID = 0
		}
	}
	return out
}

// ClaudeStoredMessageUsage identifies one stored Claude assistant message row
// participating in a response's billed web search count.
type ClaudeStoredMessageUsage struct {
	Ordinal    int
	TokenUsage string
}

// ClaudeWebSearchResponseState holds the stored assistant rows and WebSearch
// tool call IDs for one Claude response.
type ClaudeWebSearchResponseState struct {
	Messages     []ClaudeStoredMessageUsage
	WebSearchIDs []string
}

// LookupClaudeToolCallByUseID looks up a stored tool call in sessionID by its
// provider tool_use_id.
func (db *DB) LookupClaudeToolCallByUseID(
	ctx context.Context, sessionID, toolUseID string,
) (toolName string, ordinal int, claudeMessageID string, found bool, err error) {
	err = db.Reader().QueryRowContext(ctx, `
		SELECT tc.tool_name, m.ordinal, COALESCE(m.claude_message_id, '')
		FROM tool_calls tc
		JOIN messages m ON m.id = tc.message_id
		WHERE tc.session_id = ? AND tc.tool_use_id = ?
		ORDER BY m.ordinal ASC
		LIMIT 1`,
		sessionID, toolUseID,
	).Scan(&toolName, &ordinal, &claudeMessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, "", false, nil
	}
	if err != nil {
		return "", 0, "", false, fmt.Errorf("looking up tool call %s in %s: %w", toolUseID, sessionID, err)
	}
	return toolName, ordinal, claudeMessageID, true, nil
}

// LookupClaudeResponseWebSearchState loads the stored assistant rows and
// WebSearch tool_use IDs belonging to one Claude response (identified by
// claudeMessageID when non-empty, or by singleOrdinal when empty).
func (db *DB) LookupClaudeResponseWebSearchState(
	ctx context.Context, sessionID, claudeMessageID string, singleOrdinal int,
) (ClaudeWebSearchResponseState, error) {
	var state ClaudeWebSearchResponseState
	var (
		msgRows  *sql.Rows
		callRows *sql.Rows
		err      error
	)
	if claudeMessageID != "" {
		msgRows, err = db.Reader().QueryContext(ctx, `
			SELECT ordinal, COALESCE(token_usage, '')
			FROM messages
			WHERE session_id = ? AND claude_message_id = ?
			ORDER BY ordinal ASC`,
			sessionID, claudeMessageID,
		)
	} else {
		msgRows, err = db.Reader().QueryContext(ctx, `
			SELECT ordinal, COALESCE(token_usage, '')
			FROM messages
			WHERE session_id = ? AND ordinal = ?`,
			sessionID, singleOrdinal,
		)
	}
	if err != nil {
		return state, fmt.Errorf("querying response usage for %s: %w", sessionID, err)
	}
	defer msgRows.Close()
	for msgRows.Next() {
		var row ClaudeStoredMessageUsage
		if err := msgRows.Scan(&row.Ordinal, &row.TokenUsage); err != nil {
			return state, fmt.Errorf("scanning response usage for %s: %w", sessionID, err)
		}
		state.Messages = append(state.Messages, row)
	}
	if err := msgRows.Err(); err != nil {
		return state, fmt.Errorf("reading response usage for %s: %w", sessionID, err)
	}
	if len(state.Messages) == 0 {
		return state, nil
	}

	if claudeMessageID != "" {
		callRows, err = db.Reader().QueryContext(ctx, `
			SELECT DISTINCT COALESCE(tc.tool_use_id, '')
			FROM tool_calls tc
			JOIN messages m ON m.id = tc.message_id
			WHERE tc.session_id = ? AND m.claude_message_id = ?
			  AND tc.tool_name = 'WebSearch' AND tc.tool_use_id IS NOT NULL AND tc.tool_use_id != ''`,
			sessionID, claudeMessageID,
		)
	} else {
		callRows, err = db.Reader().QueryContext(ctx, `
			SELECT DISTINCT COALESCE(tc.tool_use_id, '')
			FROM tool_calls tc
			JOIN messages m ON m.id = tc.message_id
			WHERE tc.session_id = ? AND m.ordinal = ?
			  AND tc.tool_name = 'WebSearch' AND tc.tool_use_id IS NOT NULL AND tc.tool_use_id != ''`,
			sessionID, singleOrdinal,
		)
	}
	if err != nil {
		return state, fmt.Errorf("querying response web searches for %s: %w", sessionID, err)
	}
	defer callRows.Close()
	for callRows.Next() {
		var id string
		if err := callRows.Scan(&id); err != nil {
			return state, fmt.Errorf("scanning response web search id for %s: %w", sessionID, err)
		}
		state.WebSearchIDs = append(state.WebSearchIDs, id)
	}
	if err := callRows.Err(); err != nil {
		return state, fmt.Errorf("reading response web searches for %s: %w", sessionID, err)
	}
	return state, nil
}
