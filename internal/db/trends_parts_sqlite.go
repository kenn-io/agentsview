package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

func (db *DB) trendsPartsDisk() {
	db.trendsDiskOnce.Do(func() {
		if db.readOnly || db.usageOnlyStorage() || db.path == "" {
			return
		}
		sum := sha256.Sum256([]byte(db.path))
		if db.trendsDisk.Open("sqlite-trends", hex.EncodeToString(sum[:8]), 128<<20, 256<<20) == nil {
			db.trendsDisk.Sweep(time.Now())
		}
	})
}

// Offset timestamps cannot be ordered against UTC bounds as text. Widen the
// candidate window by the largest RFC3339 offset Go accepts, then apply the
// exact local date and hour after parsing.
func sqliteTrendWindowPred(col, from, to string) (string, []any) {
	pred, args := analyticsMessageWindowPred(col, from, to)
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
	offsetRange, offsetArgs := analyticsMessageRangePred(col, offsetBound(from, -25*time.Hour), offsetBound(to, 25*time.Hour))
	return "(" + pred + " OR (substr(" + col + ", -6, 1) IN ('+', '-') AND " + offsetRange + "))", append(args, offsetArgs...)
}

// sqliteTrendSessionWindow selects sessions that start or have a message in the padded window.
func sqliteTrendSessionWindow(f AnalyticsFilter) (string, []any) {
	from, to := f.messageWindowBoundsUTC()
	sessionWindow, args := sqliteTrendWindowPred("COALESCE(NULLIF(started_at, ''), created_at)", from, to)
	if sessionWindow == "" {
		return "", nil
	}
	messageWindow, messageArgs := sqliteTrendWindowPred("wm.timestamp", from, to)
	return "(" + sessionWindow + " OR EXISTS (SELECT 1 FROM messages wm WHERE wm.session_id = sessions.id AND wm.timestamp != '' AND " + messageWindow + "))", append(args, messageArgs...)
}

func (db *DB) TrendSessionVersions(ctx context.Context, f AnalyticsFilter) (map[string]string, error) {
	where, args := f.TrendsSessionFilter().buildWhereWithDate("", false, "s.id")
	return ScanTrendVersions(db.getReader().QueryContext(ctx, `SELECT s.id, s.transcript_revision || '|' || COALESCE(s.trends_generation, '') || '|' || s.created_at || '|' || COALESCE(s.started_at, '') FROM sessions s WHERE `+where, args...))
}

func (db *DB) TrendWindowSessions(ctx context.Context, f AnalyticsFilter, ids []string) ([]string, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	query, args := `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, []any{string(encoded)}
	if window, wargs := sqliteTrendSessionWindow(f); window != "" {
		query += " AND " + window
		args = append(args, wargs...)
	}
	return ScanTrendIDs(db.getReader().QueryContext(ctx, query, args...))
}

func (db *DB) VisitTrendMessages(ctx context.Context, f AnalyticsFilter, ids []string, visit func(string, string, time.Time)) error {
	release, ok := db.tryAcquireBulkRead()
	if !ok || len(ids) < 2 {
		if ok {
			release()
		}
		return db.visitTrendMessages(ctx, f, ids, visit)
	}
	defer release()
	parent := ctx
	group, ctx := errgroup.WithContext(ctx)
	var mu sync.Mutex
	for i := range 2 {
		chunk := ids[len(ids)*i/2 : len(ids)*(i+1)/2]
		group.Go(func() error {
			batch := make([]trendWork, 0, 64)
			flush := func() {
				mu.Lock()
				defer mu.Unlock()
				for _, row := range batch {
					if ctx.Err() != nil {
						break
					}
					visit(row.sessionID, row.content, row.local)
				}
				batch = batch[:0]
			}
			err := db.visitTrendMessages(ctx, f, chunk, func(id, content string, local time.Time) {
				batch = append(batch, trendWork{id, content, local})
				if len(batch) == cap(batch) {
					flush()
				}
			})
			flush()
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return parent.Err()
}

func (db *DB) visitTrendMessages(ctx context.Context, f AnalyticsFilter, ids []string, visit func(string, string, time.Time)) error {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	type fallback struct{ started, created string }
	fallbacks := make(map[string]fallback, len(ids))
	sessions, err := db.getReader().QueryContext(ctx, `SELECT id, COALESCE(started_at, ''), created_at FROM sessions WHERE id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return err
	}
	for sessions.Next() {
		var id string
		var value fallback
		if err := sessions.Scan(&id, &value.started, &value.created); err != nil {
			sessions.Close()
			return err
		}
		fallbacks[id] = value
	}
	err = sessions.Err()
	sessions.Close()
	if err != nil {
		return err
	}
	rows, err := db.getReader().QueryContext(ctx, `SELECT m.session_id, m.content, COALESCE(m.timestamp, '') FROM messages m WHERE m.session_id IN (SELECT value FROM json_each(?)) AND m.role IN ('user', 'assistant') AND m.is_system = 0 AND `+SystemPrefixSQL("m.content", "m.role")+` ORDER BY m.session_id, m.ordinal`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	loc := f.location()
	for rows.Next() {
		var id, content, timestamp string
		if err := rows.Scan(&id, &content, &timestamp); err != nil {
			return err
		}
		parsed, err := time.Parse(time.RFC3339Nano, timestamp)
		if err != nil {
			fallback := fallbacks[id]
			var value string
			parsed, value = trendTimestamp(timestamp, fallback.started, fallback.created)
			if value == "" {
				continue
			}
		}
		visit(id, content, parsed.In(loc))
	}
	return rows.Err()
}

func trendTimestamp(message, started, created string) (time.Time, string) {
	for _, value := range []string{message, started, created} {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed, value
		}
	}
	return time.Time{}, ""
}
