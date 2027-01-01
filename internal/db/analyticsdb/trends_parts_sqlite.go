package analyticsdb

import (
	"context"
	"encoding/json/v2"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// Offset timestamps cannot be ordered against UTC bounds as text. Widen the
// candidate window by the largest RFC3339 offset Go accepts, then apply the
// exact local date and hour after parsing.
func sqliteTrendWindowPred(col, from, to string) (string, []any) {
	pred, args := db.AnalyticsMessageWindowPred(col, from, to)
	if pred == "" {
		return pred, args
	}
	offsetBound := func(value string, shift time.Duration) string {
		t, err := time.Parse("2006-01-02T15:04:05", value)
		if err != nil {
			return value
		}
		return t.Add(shift).Format("2006-01-02T15:04:05")
	}
	offsetRange, offsetArgs := db.AnalyticsMessageRangePred(col, offsetBound(from, -25*time.Hour), offsetBound(to, 25*time.Hour))
	return "(" + pred + " OR (substr(" + col + ", -6, 1) IN ('+', '-') AND " + offsetRange + "))", append(args, offsetArgs...)
}

// sqliteTrendSessionWindow selects sessions that start or have a message in the padded window.
func sqliteTrendSessionWindow(f db.AnalyticsFilter) (string, []any) {
	from, to := f.MessageWindowBoundsUTC()
	sessionWindow, args := sqliteTrendWindowPred("COALESCE(NULLIF(started_at, ''), created_at)", from, to)
	if sessionWindow == "" {
		return "", nil
	}
	messageWindow, messageArgs := sqliteTrendWindowPred("wm.timestamp", from, to)
	return "(" + sessionWindow + " OR EXISTS (SELECT 1 FROM messages wm WHERE wm.session_id = sessions.id AND wm.timestamp != '' AND " + messageWindow + "))", append(args, messageArgs...)
}

func (store *Analytics) TrendSessionVersions(ctx context.Context, f db.AnalyticsFilter) (map[string]string, error) {
	where, args := f.TrendsSessionFilter().BuildWhereWithDate("", false, "s.id")
	return ScanTrendVersions(store.Reader().QueryContext(ctx, `SELECT s.id, s.transcript_revision || '|' || COALESCE(s.trends_generation, '') || '|' || s.created_at || '|' || COALESCE(s.started_at, '') FROM sessions s WHERE `+where, args...))
}

func (store *Analytics) TrendWindowSessions(ctx context.Context, f db.AnalyticsFilter, ids []string) ([]string, error) {
	window, args := sqliteTrendSessionWindow(f)
	return store.windowSessionIDs(ctx, ids, window, args)
}

func (store *Analytics) windowSessionIDs(ctx context.Context, ids []string, window string, wargs []any) ([]string, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	query, args := `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, []any{string(encoded)}
	if window != "" {
		query += " AND " + window
		args = append(args, wargs...)
	}
	return ScanTrendIDs(store.Reader().QueryContext(ctx, query, args...))
}

func (store *Analytics) VisitTrendMessages(ctx context.Context, f db.AnalyticsFilter, ids []string, visit func(string, string, time.Time)) error {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	type fallback struct{ started, created string }
	fallbacks := make(map[string]fallback, len(ids))
	sessions, err := store.Reader().QueryContext(ctx, `SELECT id, COALESCE(started_at, ''), created_at FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return err
	}
	defer sessions.Close()
	for sessions.Next() {
		var id string
		var value fallback
		if err := sessions.Scan(&id, &value.started, &value.created); err != nil {
			return err
		}
		fallbacks[id] = value
	}
	err = sessions.Err()
	sessions.Close()
	if err != nil {
		return err
	}
	rows, err := store.Reader().QueryContext(ctx, `SELECT m.session_id, CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END, COALESCE(m.timestamp, '') FROM messages m WHERE m.session_id IN (SELECT value FROM json_each(?)) AND m.role IN ('user', 'assistant') AND m.is_system = 0 AND `+db.SystemPrefixSQL("m.content", "m.role")+` ORDER BY m.session_id, m.ordinal`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	loc := f.Location()
	for rows.Next() {
		var id, content, timestamp string
		if err := rows.Scan(&id, &content, &timestamp); err != nil {
			return err
		}
		local, ok := db.LocalTime(timestamp, loc)
		if !ok {
			fallback := fallbacks[id]
			parsed, value := db.TrendTimestamp(timestamp, fallback.started, fallback.created)
			if value == "" {
				continue
			}
			local = parsed.In(loc)
		}
		visit(id, content, local)
	}
	return rows.Err()
}
