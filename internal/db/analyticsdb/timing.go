package analyticsdb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/stringutil"
)

// GetSessionTiming computes the per-session timing summary. Returns
// (nil, nil) when the session does not exist (mirrors GetSession's
// contract; the HTTP handler turns this into a 404).
func (store *Analytics) GetSessionTiming(
	ctx context.Context, sessionID string,
) (*db.SessionTiming, error) {
	sess, err := store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, nil
	}

	turnRows, err := store.queryTurnRows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	callRows, err := store.queryCallRows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return AssembleTiming(sess, turnRows, callRows, time.Now().UTC()), nil
}

func (store *Analytics) queryTurnRows(
	ctx context.Context, sessionID string,
) ([]db.TurnRow, error) {
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT
		  m2.id, m2.ordinal, m2.timestamp, m2.has_tool_use,
		  CASE
		    WHEN m2.has_tool_use = 0 THEN NULL
		    WHEN m2.delta_ms < 0    THEN NULL
		    ELSE m2.delta_ms
		  END AS turn_duration_ms,
		  m2.role, m2.is_system, m2.is_system_prefixed,
		  m2.source_subtype, m2.content_length, m2.direct_skills
		FROM (
		  SELECT
		    m.*,
		    CASE WHEN `+db.SystemPrefixSQL("m.content", "m.role")+` THEN 0 ELSE 1 END AS is_system_prefixed,
		    CAST(
		      ROUND(
		        (julianday(
		          COALESCE(
		            LEAD(m.timestamp) OVER (ORDER BY m.ordinal),
		            s.ended_at
		          )
		        ) - julianday(m.timestamp)) * 86400000
		      ) AS INTEGER
		    ) AS delta_ms
		  FROM messages m
		  LEFT JOIN sessions s ON s.id = m.session_id
		  WHERE m.session_id = ?
		    AND `+db.ExcludeClaudeHooksSQL("m.source_subtype")+`
		) m2
		ORDER BY m2.ordinal
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []db.TurnRow
	for rows.Next() {
		var r db.TurnRow
		var ts sql.NullString
		var hasFlag int
		var dur sql.NullInt64
		if err := rows.Scan(
			&r.MessageID, &r.Ordinal, &ts, &hasFlag, &dur,
			&r.Role, &r.IsSystem, &r.IsSystemPrefixed, &r.SourceSubtype, &r.ContentLength, &r.DirectSkills,
		); err != nil {
			return nil, err
		}
		if ts.Valid {
			r.Timestamp = ts.String
		}
		r.HasToolUse = hasFlag == 1
		if dur.Valid {
			v := dur.Int64
			r.DurationMs = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (store *Analytics) queryCallRows(
	ctx context.Context, sessionID string,
) ([]db.CallRow, error) {
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT
		  tc.message_id,
		  tc.call_index,
		  tc.tool_use_id,
		  tc.tool_name,
		  tc.category,
		  tc.skill_name,
		  tc.subagent_session_id,
		  tc.input_json, COALESCE(tc.file_path, ''),
		  `+db.ToolExecutionStartedSQL+` AS execution_started_at,
		  `+db.ToolExecutionCompletedSQL+` AS execution_completed_at
		  ,s_sub.started_at
		  ,s_sub.ended_at
		FROM tool_calls tc
		JOIN messages m ON m.id = tc.message_id
		LEFT JOIN sessions s_sub ON s_sub.id = tc.subagent_session_id
		WHERE tc.session_id = ?
		ORDER BY tc.message_id, COALESCE(tc.call_index, 2147483647), tc.id
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []db.CallRow
	for rows.Next() {
		var r db.CallRow
		var callIndex sql.NullInt64
		var toolUseID, inputJSON sql.NullString
		var skill, sub, executionStarted, executionCompleted, subagentStarted, subagentEnded sql.NullString
		if err := rows.Scan(
			&r.MessageID, &callIndex, &toolUseID, &r.ToolName, &r.Category,
			&skill, &sub, &inputJSON, &r.FilePath, &executionStarted, &executionCompleted,
			&subagentStarted, &subagentEnded,
		); err != nil {
			return nil, err
		}
		if callIndex.Valid {
			r.CallIndex = int(callIndex.Int64)
		}
		if toolUseID.Valid {
			r.ToolUseID = toolUseID.String
		}
		if skill.Valid {
			s := skill.String
			r.SkillName = &s
		}
		if sub.Valid {
			s := sub.String
			r.SubagentSessionID = &s
		}
		if inputJSON.Valid {
			r.InputJSON = inputJSON.String
		}
		r.ExecutionStart = executionStarted.String
		r.ExecutionEnd = executionCompleted.String
		r.SubagentStart = subagentStarted.String
		r.SubagentEnd = subagentEnded.String
		out = append(out, r)
	}
	return out, rows.Err()
}

func visibleTimingRows(turns []db.TurnRow, calls []db.CallRow) ([]db.TurnRow, []db.CallRow) {
	withdrawn := map[int64]bool{}
	for _, turn := range turns {
		if turn.SourceSubtype == parser.SourceSubtypeWithdrawn {
			withdrawn[turn.MessageID] = true
		}
	}
	if len(withdrawn) == 0 {
		return turns, calls
	}
	turns = slices.DeleteFunc(slices.Clone(turns), func(t db.TurnRow) bool { return withdrawn[t.MessageID] })
	calls = slices.DeleteFunc(slices.Clone(calls), func(c db.CallRow) bool { return withdrawn[c.MessageID] })
	return turns, calls
}

// AssembleTiming stitches scanned per-turn and per-call rows plus
// session metadata into a SessionTiming. Pure logic — shared by the
// SQLite and PostgreSQL backends. `now` is captured by the caller so
// tests can be deterministic if needed.
func AssembleTiming(
	sess *db.Session, turns []db.TurnRow, calls []db.CallRow, now time.Time,
) *db.SessionTiming {
	turns, calls = visibleTimingRows(turns, calls)

	out := &db.SessionTiming{
		SessionID:  sess.ID,
		ByCategory: []db.CategoryTotal{},
		Turns:      []db.TurnTiming{},
		Running:    sess.EndedAt == nil || *sess.EndedAt == "",
	}

	switch {
	case sess.StartedAt == nil || *sess.StartedAt == "":
		// No start timestamp: leave total at 0.
	case sess.EndedAt != nil && *sess.EndedAt != "":
		out.TotalDurationMs = millisBetween(
			*sess.StartedAt, *sess.EndedAt,
		)
	default:
		out.TotalDurationMs = millisBetween(
			*sess.StartedAt, now.Format(time.RFC3339),
		)
	}

	intervals := db.AssembleTurnActivity(out, sess, turns, calls, now)
	callsByMsg := map[int64][]db.CallTiming{}
	// A patch has one row per file but is one call that lists every file.
	type patchCall struct {
		message int64
		id      string
	}
	patches := map[patchCall]int{}
	for i, r := range calls {
		preview := makeInputPreview(r.Category, r.ToolName, r.InputJSON, r.FilePath)
		msgCalls, exists := callsByMsg[r.MessageID]
		if !exists {
			msgCalls = []db.CallTiming{}
		}
		pos := len(msgCalls)
		if id := signals.PatchID(r.ToolName, r.ToolUseID); id != "" {
			key := patchCall{r.MessageID, id}
			if first, ok := patches[key]; ok {
				if preview != "" {
					msgCalls[first].InputPreview += ", " + preview
				}
				continue
			}
			patches[key] = pos
		}
		callIndex := max(pos, r.CallIndex)
		c := db.CallTiming{
			CallIndex:         callIndex,
			ToolUseID:         r.ToolUseID,
			ToolName:          r.ToolName,
			Category:          r.Category,
			SkillName:         r.SkillName,
			SubagentSessionID: r.SubagentSessionID,
			InputPreview:      preview,
		}
		if interval := intervals[i]; interval != nil {
			v := interval.End - interval.Start
			c.DurationMs = &v
		}
		callsByMsg[r.MessageID] = append(msgCalls, c)
	}

	out.PromptSkills = promptSkills(turns, callsByMsg)
	boundaries := completedCallBoundaries(calls)
	for _, t := range turns {
		if !t.HasToolUse {
			continue
		}
		out.TurnCount++
		turnCalls := callsByMsg[t.MessageID]
		if turnCalls == nil {
			turnCalls = []db.CallTiming{}
		}
		if completed := boundaries[t.MessageID]; completed.ok {
			if start, valid := db.TimingTimestamp(t.Timestamp); valid && completed.at >= start {
				v := completed.at - start
				t.DurationMs = &v
			}
		}
		for i := range turnCalls {
			turnCalls[i].IsParallel = len(turnCalls) > 1
			if turnCalls[i].SubagentSessionID != nil {
				out.SubagentCount++
			}
			if turnCalls[i].DurationMs != nil && (out.SlowestCall == nil || *turnCalls[i].DurationMs > *out.SlowestCall.DurationMs) {
				c := turnCalls[i]
				out.SlowestCall = &c
			}
		}
		out.ToolCallCount += len(turnCalls)
		out.Turns = append(out.Turns, db.TurnTiming{
			MessageID:       t.MessageID,
			Ordinal:         int(t.Ordinal),
			StartedAt:       t.Timestamp,
			DurationMs:      t.DurationMs,
			PrimaryCategory: primaryTimingCategory(turnCalls),
			Calls:           turnCalls,
		})
	}
	return out
}

type callBoundary struct {
	at int64
	ok bool
}

// completedCallBoundaries maps each message to the end of its last call. A
// message with any call that lacks a closed interval has no boundary.
func completedCallBoundaries(calls []db.CallRow) map[int64]callBoundary {
	out := make(map[int64]callBoundary)
	for _, call := range calls {
		interval, ok := db.ExecutionInterval(call)
		held, seen := out[call.MessageID]
		switch {
		case !ok:
			out[call.MessageID] = callBoundary{}
		case !seen || held.ok && interval.End > held.at:
			out[call.MessageID] = callBoundary{at: interval.End, ok: true}
		}
	}
	return out
}

func primaryTimingCategory(calls []db.CallTiming) string {
	counts := map[string]int{}
	for _, call := range calls {
		counts[call.Category]++
	}
	for category, count := range counts {
		if count*2 > len(calls) {
			return category
		}
	}
	return "Mixed"
}

// millisBetween parses two RFC3339 timestamps and returns
// (b - a) in milliseconds. Returns 0 when either parse fails.
func millisBetween(a, b string) int64 {
	ta, err := time.Parse(time.RFC3339, a)
	if err != nil {
		return 0
	}
	tb, err := time.Parse(time.RFC3339, b)
	if err != nil {
		return 0
	}
	return tb.Sub(ta).Milliseconds()
}

// inputPreviewArgs holds the tool input keys makeInputPreview reads. The
// decoder skips every other key without building a value for it, so the
// large arguments of a Write or Edit cost a scan, not a copy. Each field
// stays raw because a key may hold a non-string, which makeInputPreview
// ignores rather than treating as a decode error.
type inputPreviewArgs struct {
	FilePath      jsontext.Value `json:"file_path"`
	Path          jsontext.Value `json:"path"`
	FilePathCamel jsontext.Value `json:"filePath"`
	File          jsontext.Value `json:"file"`
	Pattern       jsontext.Value `json:"pattern"`
	Query         jsontext.Value `json:"query"`
	Command       jsontext.Value `json:"command"`
	Cmd           jsontext.Value `json:"cmd"`
	Skill         jsontext.Value `json:"skill"`
	Name          jsontext.Value `json:"name"`
}

// makeInputPreview returns a short snippet of the tool's input args,
// suitable for display in the timing summary's call list. Mirrors the
// most common cases from frontend/src/lib/utils/tool-params.ts;
// returns "" when no familiar key is found.
//
// Keep this minimal — the frontend rebuilds the full label from raw
// input_json on display. This is purely a hint surfaced via the API
// for clients that don't fetch the full message.
//
// Dispatches on the normalized category first so codex's exec_command
// (category Bash, args under "cmd") shares an arm with Claude's Bash
// (args under "command"). Falls back to the raw tool name when the
// category is too generic ("Tool", "Other") to identify arg shape.
func makeInputPreview(category, toolName, inputJSON, filePath string) string {
	const maxLen = 100
	if filePath != "" {
		return stringutil.TruncateRunes(filePath, maxLen, "…")
	}
	if inputJSON == "" {
		return ""
	}
	var args inputPreviewArgs
	if err := json.Unmarshal([]byte(inputJSON), &args); err != nil {
		return ""
	}

	// pickStr returns the first value that is a non-empty JSON string.
	pickStr := func(values ...jsontext.Value) string {
		for _, v := range values {
			var s string
			if v.Kind() == '"' && json.Unmarshal(v, &s) == nil && s != "" {
				return s
			}
		}
		return ""
	}

	key := category
	if key == "" || key == "Other" || key == "Tool" {
		key = toolName
	}

	var raw string
	switch key {
	case "Read":
		raw = pickStr(args.FilePath, args.Path)
	case "Edit":
		raw = pickStr(args.FilePath, args.Path, args.FilePathCamel, args.File)
	case "Write":
		raw = pickStr(args.FilePath, args.Path, args.File)
	case "Grep":
		raw = pickStr(args.Pattern, args.Query)
	case "Glob":
		raw = pickStr(args.Pattern, args.Path)
	case "Bash":
		raw, _, _ = strings.Cut(pickStr(args.Command, args.Cmd), "\n")
	case "Skill", "skill":
		raw = pickStr(args.Skill, args.Name)
	default:
		raw = pickStr(args.FilePath, args.Path, args.Pattern, args.Command, args.Cmd)
	}

	return stringutil.TruncateRunes(raw, maxLen, "…")
}
