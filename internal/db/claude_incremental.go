package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

func int64Placeholders(ids []int64) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return "(" + strings.Join(placeholders, ",") + ")", args
}

// ClaudeLateHookPlan describes an in-place splice of late Claude hook rows
// into the tail of a stored session.
type ClaudeLateHookPlan struct {
	SpliceFrom   int
	HookOrdinals []int
}

// HasStoredClaudeAttachmentAfter reports whether sessionID has any stored
// Claude attachment row (hook or queued command) timestamped strictly after ts,
// using idx_messages_session_timestamp so work is bounded by rows at/after ts.
func (db *DB) HasStoredClaudeAttachmentAfter(
	ctx context.Context, sessionID string, ts time.Time,
) (bool, error) {
	if ts.IsZero() {
		return false, nil
	}
	minSec := ts.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05")
	rows, err := db.Reader().QueryContext(ctx, `
		SELECT timestamp
		FROM messages
		WHERE session_id = ? AND timestamp != '' AND timestamp >= ?
		  AND (source_subtype IN ('hook_success', 'stop_hook_summary', 'queued_command')
		       OR (role = 'user' AND is_system = 1))`,
		sessionID, minSec,
	)
	if err != nil {
		return false, fmt.Errorf("checking stored attachments after %s for %s: %w", minSec, sessionID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, fmt.Errorf("scanning stored attachment timestamp for %s: %w", sessionID, err)
		}
		parsed, ok := ParseStoredTimestamp(raw)
		if !ok || parsed.After(ts) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// HasActiveSourceUUID reports whether sessionID has a stored message row with
// source_uuid = uuid, using idx_messages_source_uuid.
func (db *DB) HasActiveSourceUUID(ctx context.Context, sessionID, uuid string) (bool, error) {
	if uuid == "" {
		return true, nil
	}
	var found bool
	err := db.Reader().QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM messages
			WHERE source_uuid = ? AND source_uuid != '' AND session_id = ?
		)`, uuid, sessionID,
	).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("checking active source uuid %s in %s: %w", uuid, sessionID, err)
	}
	return found, nil
}

// PlanClaudeLateHookSplice determines whether Claude hook records with
// timestamps earlier than the stored tail can be spliced into the database in
// place without re-reading the full transcript. hookTimes must be sorted in
// ascending timestamp order with every timestamp non-zero.
//
// It verifies via idx_messages_session_timestamp that no message before the
// bounded tail window sorts after hookTimes[0], resolves any single-message
// tool_result gap unambiguously from tool_result_events, and rejects ordinal-0
// insertions, multi-row gaps, or rows with dependent ordinal-keyed side tables.
func (db *DB) PlanClaudeLateHookSplice(
	ctx context.Context,
	sessionID string,
	nextOrdinal int,
	hookTimes []time.Time,
	maxTailRows int,
) (ClaudeLateHookPlan, bool, error) {
	if db.UsageOnlyStorage() || nextOrdinal <= 0 || len(hookTimes) == 0 || maxTailRows <= 0 {
		return ClaudeLateHookPlan{}, false, nil
	}
	minLateTS := hookTimes[0]
	for _, ts := range hookTimes {
		if ts.IsZero() {
			return ClaudeLateHookPlan{}, false, nil
		}
		if ts.Before(minLateTS) {
			minLateTS = ts
		}
	}
	windowStart := max(0, nextOrdinal-maxTailRows)
	// RFC3339Nano fractional seconds do not compare lexically against whole
	// seconds ("...01.5Z" < "...01Z"), but the 19-byte UTC second prefix
	// ("2006-01-02T15:04:05") is strictly less than every timestamp in that
	// second and every later second. Comparing timestamp >= minSec directly
	// uses idx_messages_session_timestamp without scanning earlier rows.
	minSec := minLateTS.UTC().Format("2006-01-02T15:04:05")
	if windowStart > 0 {
		rows, err := db.Reader().QueryContext(ctx, `
			SELECT timestamp FROM messages
			WHERE session_id = ? AND timestamp != '' AND timestamp >= ? AND ordinal < ?`,
			sessionID, minSec, windowStart,
		)
		if err != nil {
			return ClaudeLateHookPlan{}, false, fmt.Errorf("checking earlier timestamps for %s: %w", sessionID, err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return ClaudeLateHookPlan{}, false, fmt.Errorf("scanning earlier timestamp for %s: %w", sessionID, err)
			}
			ts, ok := ParseStoredTimestamp(raw)
			if !ok || minLateTS.Before(ts) {
				return ClaudeLateHookPlan{}, false, nil
			}
		}
		if err := rows.Err(); err != nil {
			return ClaudeLateHookPlan{}, false, fmt.Errorf("reading earlier timestamps for %s: %w", sessionID, err)
		}
	}

	type tailRow struct {
		ordinal    int
		ts         time.Time
		hasTS      bool
		role       string
		hasToolUse bool
	}

	// Load the single stored row immediately preceding windowStart (if any) so
	// gap checks at the start of the window know the real preceding ordinal.
	var prevBeforeWindow tailRow
	hasPrevBeforeWindow := false
	if windowStart > 0 {
		var raw string
		err := db.Reader().QueryRowContext(ctx, `
			SELECT ordinal, COALESCE(timestamp, ''), role, has_tool_use
			FROM messages
			WHERE session_id = ? AND ordinal < ?
			ORDER BY ordinal DESC
			LIMIT 1`,
			sessionID, windowStart,
		).Scan(&prevBeforeWindow.ordinal, &raw, &prevBeforeWindow.role, &prevBeforeWindow.hasToolUse)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ClaudeLateHookPlan{}, false, fmt.Errorf("reading row before tail window for %s: %w", sessionID, err)
		}
		if err == nil {
			if raw != "" {
				ts, ok := ParseStoredTimestamp(raw)
				if !ok {
					return ClaudeLateHookPlan{}, false, nil
				}
				prevBeforeWindow.ts = ts
				prevBeforeWindow.hasTS = true
			}
			hasPrevBeforeWindow = true
		}
	}

	rows, err := db.Reader().QueryContext(ctx, `
		SELECT ordinal, COALESCE(timestamp, ''), role, has_tool_use
		FROM messages
		WHERE session_id = ? AND ordinal >= ? AND ordinal < ?
		ORDER BY ordinal ASC`,
		sessionID, windowStart, nextOrdinal,
	)
	if err != nil {
		return ClaudeLateHookPlan{}, false, fmt.Errorf("reading tail timestamps for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var tail []tailRow
	for rows.Next() {
		var r tailRow
		var raw string
		if err := rows.Scan(&r.ordinal, &raw, &r.role, &r.hasToolUse); err != nil {
			return ClaudeLateHookPlan{}, false, fmt.Errorf("scanning tail timestamp for %s: %w", sessionID, err)
		}
		if raw != "" {
			ts, ok := ParseStoredTimestamp(raw)
			if !ok {
				return ClaudeLateHookPlan{}, false, nil
			}
			r.ts = ts
			r.hasTS = true
		}
		tail = append(tail, r)
	}
	if err := rows.Err(); err != nil {
		return ClaudeLateHookPlan{}, false, fmt.Errorf("iterating tail timestamps for %s: %w", sessionID, err)
	}

	// Cache single-tool-result timestamps resolved for a gap after prev.ordinal.
	gapResultTS := make(map[int]time.Time)
	gapResolved := make(map[int]bool)
	resolveGapResultTS := func(prev, next tailRow) (time.Time, bool, error) {
		if ok, cached := gapResolved[prev.ordinal]; cached {
			return gapResultTS[prev.ordinal], ok, nil
		}
		if prev.role != "assistant" || !prev.hasToolUse {
			gapResolved[prev.ordinal] = false
			return time.Time{}, false, nil
		}
		evRows, err := db.Reader().QueryContext(ctx, `
			SELECT COALESCE(timestamp, '')
			FROM tool_result_events
			WHERE session_id = ? AND tool_call_message_ordinal = ?`,
			sessionID, prev.ordinal,
		)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("reading tool result timestamps for %s/%d: %w", sessionID, prev.ordinal, err)
		}
		defer evRows.Close()
		var resolved time.Time
		haveTS := false
		for evRows.Next() {
			var raw string
			if err := evRows.Scan(&raw); err != nil {
				return time.Time{}, false, fmt.Errorf("scanning tool result timestamp for %s/%d: %w", sessionID, prev.ordinal, err)
			}
			ts, ok := ParseStoredTimestamp(raw)
			if !ok {
				gapResolved[prev.ordinal] = false
				return time.Time{}, false, nil
			}
			if !haveTS {
				resolved = ts
				haveTS = true
			} else if !ts.Equal(resolved) {
				// Multiple distinct result timestamps cannot prove which single
				// omitted row occupied the gap.
				gapResolved[prev.ordinal] = false
				return time.Time{}, false, nil
			}
		}
		if err := evRows.Err(); err != nil {
			return time.Time{}, false, fmt.Errorf("iterating tool result timestamps for %s/%d: %w", sessionID, prev.ordinal, err)
		}
		if !haveTS || (prev.hasTS && resolved.Before(prev.ts)) || (next.hasTS && resolved.After(next.ts)) {
			gapResolved[prev.ordinal] = false
			return time.Time{}, false, nil
		}
		gapResultTS[prev.ordinal] = resolved
		gapResolved[prev.ordinal] = true
		return resolved, true, nil
	}

	hookOrdinals := make([]int, len(hookTimes))
	spliceFrom := nextOrdinal
	i, j := 0, 0
	for i < len(tail) && j < len(hookTimes) {
		var prev tailRow
		hasPrev := false
		if i > 0 {
			prev = tail[i-1]
			hasPrev = true
		} else if hasPrevBeforeWindow {
			prev = prevBeforeWindow
			hasPrev = true
		}
		// Validate any omitted-row gap before tail[i] BEFORE comparing
		// hookTimes[j] with tail[i].ts: an omitted tool_result in the gap
		// could be timestamped later than a clock-skewed tail[i], in which
		// case skipping past tail[i] would place the hook after that result.
		if hasPrev {
			gap := tail[i].ordinal - prev.ordinal - 1
			if gap == 1 {
				resTS, ok, err := resolveGapResultTS(prev, tail[i])
				if err != nil {
					return ClaudeLateHookPlan{}, false, err
				}
				if !ok {
					return ClaudeLateHookPlan{}, false, nil
				}
				if hookTimes[j].Before(resTS) {
					if spliceFrom == nextOrdinal {
						spliceFrom = tail[i].ordinal
					}
					hookOrdinals[j] = (tail[i].ordinal - 1) + j
					j++
					continue
				}
			} else if gap > 1 {
				// Multi-row gap cannot be ordered without reading the transcript.
				return ClaudeLateHookPlan{}, false, nil
			}
		}
		if tail[i].hasTS && hookTimes[j].Before(tail[i].ts) {
			if !hasPrev || tail[i].ordinal == 0 {
				// Inserting before ordinal 0 could change started_at or first_message.
				return ClaudeLateHookPlan{}, false, nil
			}
			if spliceFrom == nextOrdinal {
				spliceFrom = tail[i].ordinal
			}
			hookOrdinals[j] = tail[i].ordinal + j
			j++
		} else {
			i++
		}
	}
	if j < len(hookTimes) {
		trailingGap := nextOrdinal
		if len(tail) > 0 {
			trailingGap = nextOrdinal - (tail[len(tail)-1].ordinal + 1)
		}
		switch {
		case trailingGap == 0:
			for ; j < len(hookTimes); j++ {
				if spliceFrom == nextOrdinal {
					hookOrdinals[j] = nextOrdinal + j
				} else {
					// A hook that sorted after every tail row cannot land before the tail.
					return ClaudeLateHookPlan{}, false, nil
				}
			}
		case trailingGap == 1 && len(tail) > 0:
			resTS, ok, err := resolveGapResultTS(tail[len(tail)-1], tailRow{})
			if err != nil {
				return ClaudeLateHookPlan{}, false, err
			}
			if !ok {
				return ClaudeLateHookPlan{}, false, nil
			}
			for ; j < len(hookTimes); j++ {
				if hookTimes[j].Before(resTS) {
					if spliceFrom == nextOrdinal {
						spliceFrom = nextOrdinal - 1
					} else if spliceFrom < nextOrdinal-1 {
						return ClaudeLateHookPlan{}, false, nil
					}
					hookOrdinals[j] = (nextOrdinal - 1) + j
				} else {
					if spliceFrom < nextOrdinal-1 {
						return ClaudeLateHookPlan{}, false, nil
					}
					hookOrdinals[j] = nextOrdinal + j
				}
			}
		default:
			// Multi-row or unresolved trailing gap cannot be ordered without
			// reading the transcript.
			return ClaudeLateHookPlan{}, false, nil
		}
	}

	if spliceFrom < nextOrdinal {
		var hasSideRows bool
		err := db.Reader().QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM usage_events WHERE session_id = ? AND message_ordinal >= ?)
			    OR EXISTS(SELECT 1 FROM tool_call_occurrence_agent_state WHERE session_id = ? AND message_ordinal >= ?)`,
			sessionID, spliceFrom, sessionID, spliceFrom,
		).Scan(&hasSideRows)
		if err != nil {
			return ClaudeLateHookPlan{}, false, fmt.Errorf("checking ordinal side tables for %s: %w", sessionID, err)
		}
		if hasSideRows {
			return ClaudeLateHookPlan{}, false, nil
		}
	}
	return ClaudeLateHookPlan{
		SpliceFrom:   spliceFrom,
		HookOrdinals: hookOrdinals,
	}, true, nil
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
	if err := attachStoredRepositoryTouchesTx(ctx, tx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// attachStoredRepositoryTouchesTx reads saved repository_touches only for the
// selected tail message IDs via idx_tool_calls_message, avoiding a session-wide
// tool_calls scan inside the write transaction.
func attachStoredRepositoryTouchesTx(
	ctx context.Context, tx *sql.Tx, msgs []Message,
) error {
	if len(msgs) == 0 {
		return nil
	}
	byID := make(map[int64]int, len(msgs))
	ids := make([]int64, len(msgs))
	for i := range msgs {
		ids[i] = msgs[i].ID
		byID[msgs[i].ID] = i
	}
	for start := 0; start < len(ids); start += attachToolCallBatchSize {
		end := min(start+attachToolCallBatchSize, len(ids))
		batch := ids[start:end]
		placeholders, args := int64Placeholders(batch)
		rows, err := tx.QueryContext(ctx, `
			SELECT message_id, COALESCE(call_index, 0), COALESCE(repository_touches, '')
			FROM tool_calls
			WHERE message_id IN `+placeholders+`
			  AND repository_touches IS NOT NULL AND repository_touches != ''`,
			args...,
		)
		if err != nil {
			return fmt.Errorf("querying tail repository touches: %w", err)
		}
		for rows.Next() {
			var msgID int64
			var callIdx int
			var raw string
			if err := rows.Scan(&msgID, &callIdx, &raw); err != nil {
				rows.Close()
				return fmt.Errorf("scanning tail repository touches: %w", err)
			}
			refs, err := DecodeRepositoryTouches(raw)
			if err != nil {
				rows.Close()
				return err
			}
			if len(refs) == 0 {
				continue
			}
			msgIdx, ok := byID[msgID]
			if !ok {
				continue
			}
			if tc := FindToolCallByIndex(msgs[msgIdx].ToolCalls, callIdx); tc != nil {
				tc.RepositoryTouches = refs
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

// mergeLateHookMessages merges lateHooks (each carrying its precomputed final
// ordinal from PlanClaudeLateHookSplice) into storedTail using the same
// timestamp-before rule as MergeQueuedCommandsContext, shifts each storedTail
// row by the number of late hooks inserted before it (preserving ordinal gaps),
// and appends newly parsed messages whose ordinals already include len(lateHooks).
func mergeLateHookMessages(
	storedTail, lateHooks, appended []Message,
) []Message {
	hooks := slices.Clone(lateHooks)
	out := make([]Message, 0, len(storedTail)+len(hooks)+len(appended))
	i, j := 0, 0
	for i < len(storedTail) && j < len(hooks) {
		th, okH := ParseStoredTimestamp(hooks[j].Timestamp)
		ts, okS := ParseStoredTimestamp(storedTail[i].Timestamp)
		if okH && okS && th.Before(ts) {
			out = append(out, hooks[j])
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
	out = append(out, hooks[j:]...)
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
	ID         int64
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
// provider tool_use_id using idx_tool_calls_session_tool_use.
func (db *DB) LookupClaudeToolCallByUseID(
	ctx context.Context, sessionID, toolUseID string,
) (toolName string, messageID int64, ordinal int, claudeMessageID string, found bool, err error) {
	if toolUseID == "" {
		return "", 0, 0, "", false, nil
	}
	// Select call_index (outside idx_tool_calls_session_category) so SQLite
	// does not treat that session-wide index as covering and seeks directly
	// through idx_tool_calls_session_tool_use on (session_id, tool_use_id).
	var callIndex sql.NullInt64
	err = db.Reader().QueryRowContext(ctx, `
		SELECT tc.tool_name, tc.call_index, m.id, m.ordinal, COALESCE(m.claude_message_id, '')
		FROM tool_calls tc
		JOIN messages m ON m.id = tc.message_id
		WHERE tc.session_id = ? AND tc.tool_use_id = ? AND tc.tool_use_id IS NOT NULL
		ORDER BY m.ordinal ASC
		LIMIT 1`,
		sessionID, toolUseID,
	).Scan(&toolName, &callIndex, &messageID, &ordinal, &claudeMessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, 0, "", false, nil
	}
	if err != nil {
		return "", 0, 0, "", false, fmt.Errorf("looking up tool call %s in %s: %w", toolUseID, sessionID, err)
	}
	return toolName, messageID, ordinal, claudeMessageID, true, nil
}

// LookupClaudeResponseWebSearchState loads the stored assistant rows and
// WebSearch tool_use IDs belonging to one Claude response using indexed seeks
// (idx_messages_session_claude_msg and idx_tool_calls_message) so lookup work
// stays O(response) regardless of session length and includes response rows
// even when output_tokens is zero or usage is absent.
func (db *DB) LookupClaudeResponseWebSearchState(
	ctx context.Context, sessionID, claudeMessageID string, singleOrdinal int,
) (ClaudeWebSearchResponseState, error) {
	var state ClaudeWebSearchResponseState
	var (
		msgRows *sql.Rows
		err     error
	)
	if claudeMessageID != "" {
		// Omit ORDER BY ordinal ASC so SQLite picks idx_messages_session_claude_msg
		// on (session_id, claude_message_id) instead of scanning the session
		// through idx_messages_session_ordinal; sort the small result in Go.
		msgRows, err = db.Reader().QueryContext(ctx, `
			SELECT id, ordinal, COALESCE(token_usage, '')
			FROM messages
			WHERE session_id = ? AND claude_message_id = ? AND claude_message_id != ''`,
			sessionID, claudeMessageID,
		)
	} else {
		msgRows, err = db.Reader().QueryContext(ctx, `
			SELECT id, ordinal, COALESCE(token_usage, '')
			FROM messages
			WHERE session_id = ? AND ordinal = ?`,
			sessionID, singleOrdinal,
		)
	}
	if err != nil {
		return state, fmt.Errorf("querying response usage for %s: %w", sessionID, err)
	}
	defer msgRows.Close()
	var msgIDs []int64
	for msgRows.Next() {
		var row ClaudeStoredMessageUsage
		if err := msgRows.Scan(&row.ID, &row.Ordinal, &row.TokenUsage); err != nil {
			return state, fmt.Errorf("scanning response usage for %s: %w", sessionID, err)
		}
		state.Messages = append(state.Messages, row)
		msgIDs = append(msgIDs, row.ID)
	}
	if err := msgRows.Err(); err != nil {
		return state, fmt.Errorf("reading response usage for %s: %w", sessionID, err)
	}
	if len(msgIDs) == 0 {
		return state, nil
	}
	slices.SortFunc(state.Messages, func(a, b ClaudeStoredMessageUsage) int {
		return cmp.Compare(a.Ordinal, b.Ordinal)
	})

	seenCallIDs := make(map[string]struct{})
	for start := 0; start < len(msgIDs); start += attachToolCallBatchSize {
		end := min(start+attachToolCallBatchSize, len(msgIDs))
		placeholders, args := int64Placeholders(msgIDs[start:end])
		callRows, err := db.Reader().QueryContext(ctx, `
			SELECT DISTINCT COALESCE(tool_use_id, '')
			FROM tool_calls
			WHERE message_id IN `+placeholders+`
			  AND tool_name = 'WebSearch' AND tool_use_id IS NOT NULL AND tool_use_id != ''`,
			args...,
		)
		if err != nil {
			return state, fmt.Errorf("querying response web searches for %s: %w", sessionID, err)
		}
		for callRows.Next() {
			var id string
			if err := callRows.Scan(&id); err != nil {
				callRows.Close()
				return state, fmt.Errorf("scanning response web search id for %s: %w", sessionID, err)
			}
			if _, ok := seenCallIDs[id]; !ok {
				seenCallIDs[id] = struct{}{}
				state.WebSearchIDs = append(state.WebSearchIDs, id)
			}
		}
		if err := callRows.Err(); err != nil {
			callRows.Close()
			return state, fmt.Errorf("reading response web searches for %s: %w", sessionID, err)
		}
		if err := callRows.Close(); err != nil {
			return state, fmt.Errorf("closing response web searches for %s: %w", sessionID, err)
		}
	}
	return state, nil
}
