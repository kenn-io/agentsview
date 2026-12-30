package readbase

import (
	"context"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

func (s Sessions) GetMessages(ctx context.Context, sessionID string, from, limit int, asc bool) ([]db.Message, error) {
	return s.GetMessagesWindow(ctx, sessionID, db.MessageWindow{From: &from, Limit: limit, Asc: asc})
}

func (s Sessions) GetMessagesWindow(ctx context.Context, sessionID string, w db.MessageWindow) ([]db.Message, error) {
	if w.Limit <= 0 || w.Limit > db.MaxMessageLimit {
		w.Limit = db.DefaultMessageLimit
	}
	query, args, revision := s.backend.MessageWindowSQL(sessionID, w)
	operation := QueryMessages
	if w.Around != nil {
		operation = QueryAroundMessages
	}
	var msgs []db.Message
	var err error
	if revision {
		msgs, err = db.QueryMessagesWithRevision(ctx, s.backend.QueryContext, s.backend.ScanMessages, w.ObservedRevision, query, args...)
		if err != nil {
			return nil, s.backend.ReadError(operation, err)
		}
	} else {
		rows, err := s.backend.QueryContext(ctx, query, args...) //nolint:kennlint // rowserrcheck: ScanMessages checks rows.Err().
		if err != nil {
			return nil, s.backend.ReadError(operation, err)
		}
		defer rows.Close()
		msgs, err = s.backend.ScanMessages(rows)
		if err != nil {
			return nil, err
		}
	}
	ordinals := make([]any, len(msgs))
	for i, msg := range msgs {
		ordinals[i] = msg.Ordinal
	}
	if err := s.attachToolCalls(ctx, msgs, ordinals); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s Sessions) GetAllMessages(ctx context.Context, sessionID string) ([]db.Message, error) {
	rows, err := s.backend.QueryContext(ctx, s.backend.AllMessagesSQL(), sessionID) //nolint:kennlint // rowserrcheck: ScanMessages checks rows.Err().
	if err != nil {
		return nil, s.backend.ReadError(QueryAllMessages, err)
	}
	defer rows.Close()
	msgs, err := s.backend.ScanMessages(rows)
	if err != nil {
		return nil, s.backend.ReadError(ScanAllMessages, err)
	}
	if err := s.attachToolCalls(ctx, msgs, nil); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s Sessions) attachToolCalls(ctx context.Context, msgs []db.Message, ordinals []any) error {
	if len(msgs) == 0 {
		return nil
	}
	index := make(map[int]int, len(msgs))
	args := append([]any{msgs[0].SessionID}, ordinals...)
	for i, msg := range msgs {
		index[msg.Ordinal] = i
	}
	rows, err := s.backend.QueryContext(ctx, s.backend.ToolCallsSQL(len(ordinals)), args...)
	if err != nil {
		return s.backend.ReadError(QueryToolCalls, err)
	}
	defer rows.Close()
	for rows.Next() {
		var ordinal, callIndex int
		var tc db.ToolCall
		if err := rows.Scan(&ordinal, &callIndex, &tc.ToolName,
			&tc.Category, &tc.ToolUseID, &tc.InputJSON,
			&tc.SkillName, &tc.ResultContentLength,
			&tc.ResultContent, &tc.SubagentSessionID, &tc.FilePath, &tc.ObservedOutcome, &tc.ObservedRepeat, &tc.SequenceEnding); err != nil {
			return s.backend.ReadError(ScanToolCall, err)
		}
		tc.CallIndex = callIndex
		if i, ok := index[ordinal]; ok && callIndex >= 0 {
			msgs[i].ToolCalls = append(msgs[i].ToolCalls, tc)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.attachToolResultEvents(ctx, msgs, index, args, len(ordinals)); err != nil {
		return err
	}
	// Restore summaries omitted when one result event already carries the content.
	db.RestoreMessageResultContent(msgs)
	return nil
}

func (s Sessions) attachToolResultEvents(
	ctx context.Context, msgs []db.Message, index map[int]int, args []any, ordinalCount int,
) error {
	rows, err := s.backend.QueryContext(ctx, s.backend.ToolResultEventsSQL(ordinalCount), args...)
	if err != nil {
		return s.backend.ReadError(QueryToolResultEvents, err)
	}
	defer rows.Close()
	for rows.Next() {
		var ordinal, callIndex int
		var ev db.ToolResultEvent
		var ts any
		if err := rows.Scan(&ordinal, &callIndex, &ev.ToolUseID,
			&ev.AgentID, &ev.SubagentSessionID, &ev.Source, &ev.Status,
			&ev.Content, &ev.ContentLength, &ts, &ev.EventIndex); err != nil {
			return s.backend.ReadError(ScanToolResultEvent, err)
		}
		ev.Timestamp = s.backend.FormatTime(ts)
		if i, ok := index[ordinal]; ok {
			if tc := db.FindToolCallByIndex(msgs[i].ToolCalls, callIndex); tc != nil {
				tc.ResultEvents = append(tc.ResultEvents, ev)
			}
		}
	}
	return rows.Err()
}

// sessionActivitySQL reads only the fields activity buckets use. Content is
// needed only for the injected-prompt check, which applies to user rows.
const sessionActivitySQL = `SELECT ordinal, role, is_system, timestamp, source_subtype,
	CASE WHEN role = 'user' THEN content ELSE '' END
	FROM messages WHERE session_id = ?`

type activityMessage struct {
	ordinal       int
	role          string
	sourceSubtype string
	timestamp     time.Time
}

func (s Sessions) GetSessionActivity(ctx context.Context, sessionID string) (*analyticsdb.SessionActivityResponse, error) {
	rows, err := s.backend.QueryContext(ctx, sessionActivitySQL, sessionID)
	if err != nil {
		return nil, s.backend.ReadError(QueryAllMessages, err)
	}
	defer rows.Close()
	var total int
	var visible []activityMessage
	var minTime, maxTime time.Time
	for rows.Next() {
		var msg activityMessage
		var isSystem bool
		var ts any
		var content string
		if err := rows.Scan(&msg.ordinal, &msg.role, &isSystem, &ts, &msg.sourceSubtype, &content); err != nil {
			return nil, s.backend.ReadError(ScanAllMessages, err)
		}
		total++
		timestamp := s.backend.FormatTime(ts)
		if isSystem || db.IsSystemPrefixed(content, msg.role) || timestamp == "" {
			continue
		}
		t, ok := s.backend.ParseTime(timestamp)
		if !ok {
			continue
		}
		if len(visible) == 0 || t.Before(minTime) {
			minTime = t
		}
		if len(visible) == 0 || t.After(maxTime) {
			maxTime = t
		}
		msg.timestamp = t
		visible = append(visible, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, s.backend.ReadError(ScanAllMessages, err)
	}
	if len(visible) == 0 {
		return &analyticsdb.SessionActivityResponse{
			Buckets:       []analyticsdb.SessionActivityBucket{},
			TotalMessages: total,
		}, nil
	}

	anchor := minTime.Unix()
	interval := analyticsdb.SnapInterval(maxTime.Unix() - minTime.Unix())
	type bucketRow struct {
		userCount    int
		asstCount    int
		firstOrdinal *int
	}
	populated := map[int]bucketRow{}
	maxIdx := 0
	for _, msg := range visible {
		idx := int((msg.timestamp.Unix() - anchor) / interval)
		row := populated[idx]
		switch msg.role {
		case "user":
			if msg.sourceSubtype != "tool_result" {
				row.userCount++
			}
		case "assistant":
			row.asstCount++
		}
		if row.firstOrdinal == nil || msg.ordinal < *row.firstOrdinal {
			ord := msg.ordinal
			row.firstOrdinal = &ord
		}
		populated[idx] = row
		maxIdx = max(maxIdx, idx)
	}
	buckets := make([]analyticsdb.SessionActivityBucket, maxIdx+1)
	for i := range buckets {
		start := time.Unix(anchor+int64(i)*interval, 0).UTC()
		end := start.Add(time.Duration(interval) * time.Second)
		row := populated[i]
		buckets[i] = analyticsdb.SessionActivityBucket{
			StartTime:      start.Format(time.RFC3339),
			EndTime:        end.Format(time.RFC3339),
			UserCount:      row.userCount,
			AssistantCount: row.asstCount,
			FirstOrdinal:   row.firstOrdinal,
		}
	}
	return &analyticsdb.SessionActivityResponse{
		Buckets:         buckets,
		IntervalSeconds: interval,
		TotalMessages:   total,
	}, nil
}

func (s Sessions) GetSessionTiming(ctx context.Context, sessionID string) (*db.SessionTiming, error) {
	sess, err := s.GetSessionFull(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, err
	}
	turnRows, err := s.backend.TurnRows(ctx, sess)
	if err != nil {
		return nil, err
	}
	callRows, err := s.backend.CallRows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return analyticsdb.AssembleTiming(sess, turnRows, callRows, time.Now().UTC()), nil
}

// MessageWindowSQL builds ordinal windows while preserving each driver's revision projection.
func MessageWindowSQL(columns, revision string, nonSystemPredicate func(string) string, revisionArgs []any, sessionID string, w db.MessageWindow) (string, []any, bool) {
	var roleArgs []any
	roleClause := ""
	if len(w.Roles) > 0 {
		placeholders := make([]string, len(w.Roles))
		for i, role := range w.Roles {
			placeholders[i] = "?"
			roleArgs = append(roleArgs, role)
		}
		roleClause = " AND role IN (" + strings.Join(placeholders, ",") + ")"
	}
	args := append([]any(nil), revisionArgs...)
	if w.Around != nil {
		if w.ExcludeSystem {
			roleClause += " AND " + nonSystemPredicate("messages")
		}
		anchor := *w.Around
		args = append(args, sessionID, anchor)
		args = append(args, roleArgs...)
		args = append(args, max(w.Before, 0), sessionID, anchor, sessionID, anchor)
		args = append(args, roleArgs...)
		args = append(args, max(w.After, 0))
		projection := "w.*"
		if revision != "" {
			projection = revision + ", " + projection
		}
		return `SELECT ` + projection + ` FROM (
   SELECT * FROM (SELECT ` + columns + ` FROM messages
    WHERE session_id = ? AND ordinal < ?` + roleClause + ` ORDER BY ordinal DESC LIMIT ?) AS before_rows
   UNION ALL SELECT ` + columns + ` FROM messages WHERE session_id = ? AND ordinal = ?
   UNION ALL SELECT * FROM (SELECT ` + columns + ` FROM messages
    WHERE session_id = ? AND ordinal > ?` + roleClause + ` ORDER BY ordinal ASC LIMIT ?) AS after_rows
  ) AS w ORDER BY w.ordinal`, args, revision != ""
	}
	if w.CompactBoundaryOnly {
		roleClause += " AND is_compact_boundary = TRUE"
	}
	from := 0
	if w.From != nil {
		from = *w.From
	}
	dir, op := "ASC", ">="
	if !w.Asc {
		dir, op = "DESC", "<="
	}
	args = append(args, sessionID, from)
	args = append(args, roleArgs...)
	args = append(args, w.Limit)
	projection := columns
	if revision != "" {
		projection = revision + ", " + projection
	}
	return "SELECT " + projection + " FROM messages WHERE session_id = ? AND ordinal " + op + " ?" + roleClause + " ORDER BY ordinal " + dir + " LIMIT ?", args, revision != ""
}

// OrdinalFilterSQL restricts a tool query to loaded messages. Zero selects the whole session.
func OrdinalFilterSQL(column string, ordinals int) string {
	if ordinals == 0 {
		return ""
	}
	return " AND " + column + " IN (" + strings.TrimSuffix(strings.Repeat("?,", ordinals), ",") + ")"
}
