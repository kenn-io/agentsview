package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

func (d *DB) CodexRetryCursor(ctx context.Context, sourceKey string) (parser.CodexRetryLogCursor, error) {
	var cursor parser.CodexRetryLogCursor
	err := d.getReader().QueryRowContext(ctx, `SELECT row_id, ts, ts_nanos FROM codex_retry_cursors WHERE source_key = ?`, sourceKey).
		Scan(&cursor.ID, &cursor.Seconds, &cursor.Nanos)
	if errors.Is(err, sql.ErrNoRows) {
		return cursor, nil
	}
	return cursor, err
}

// SaveCodexRetryPage applies the optional workspace gate in the same
// transaction as the inserts. It reports whether any thread is still missing
// its archived root session's cwd. Such a log page must not move the cursor
// past that thread.
// A nil cursor lets later pages save known events without moving the anchor.
func (d *DB) SaveCodexRetryPage(
	ctx context.Context, sourceKey, sessionPrefix string, events []parser.CodexRetryLogEvent,
	cursor *parser.CodexRetryLogCursor, allowsCwd func(string) bool,
) (awaitsRollout bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ArchiveContent().OmitsToolContent() {
		return false, nil
	}
	tx, err := d.getWriter().Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, event := range events {
		id := sessionPrefix + "codex:" + event.ThreadID
		if allowsCwd != nil {
			var cwd sql.NullString
			var excluded bool
			if err := tx.QueryRowContext(ctx, `SELECT
				(SELECT cwd FROM sessions WHERE id = ? AND agent = 'codex'),
				EXISTS (SELECT 1 FROM excluded_sessions WHERE id = ?)`, id, id).Scan(&cwd, &excluded); err != nil {
				return false, fmt.Errorf("checking Codex retry workspace: %w", err)
			}
			if excluded {
				continue
			}
			if !cwd.Valid || cwd.String == "" {
				awaitsRollout = true
				continue
			}
			if !allowsCwd(cwd.String) {
				continue
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO codex_retry_events (session_id, event_key, turn_id, event_at_ns, retries, max_retries, wait_ns, reason)
			SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM excluded_sessions WHERE id = ?)
			ON CONFLICT (session_id, event_key) DO NOTHING`, id, event.Key, event.TurnID, event.OccurredAt.UnixNano(),
			event.Retries, event.MaxRetries, event.Wait.Nanoseconds(), strings.ToValidUTF8(event.Reason, "\uFFFD"), id); err != nil {
			return false, fmt.Errorf("saving Codex retry event: %w", err)
		}
	}
	if cursor != nil && !awaitsRollout {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO codex_retry_cursors (source_key, row_id, ts, ts_nanos) VALUES (?, ?, ?, ?)
			ON CONFLICT (source_key) DO UPDATE SET row_id = excluded.row_id, ts = excluded.ts, ts_nanos = excluded.ts_nanos`,
			sourceKey, cursor.ID, cursor.Seconds, cursor.Nanos); err != nil {
			return false, fmt.Errorf("saving Codex retry cursor: %w", err)
		}
	}
	return awaitsRollout, tx.Commit()
}

type CodexRetryFilter struct {
	SessionID string
	TurnID    string
	ErrorText string
	Since     time.Time
	Until     time.Time
	Limit     int
}

type CodexRetryEvent struct {
	SessionID  string    `json:"session_id"`
	TurnID     string    `json:"turn_id,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
	Retries    int       `json:"retries"`
	MaxRetries int       `json:"max_retries"`
	WaitNS     int64     `json:"wait_ns"`
	Reason     string    `json:"reason"`
}

type CodexRetryGroup struct {
	Reason      string `json:"reason"`
	Count       int    `json:"count"`
	TotalWaitNS int64  `json:"total_wait_ns"`
}

func (filter CodexRetryFilter) queryArgs() (string, []any) {
	where := []string{`NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = e.session_id AND s.deleted_at IS NOT NULL)`}
	var args []any
	if filter.SessionID != "" {
		threadSessionID := filter.SessionID
		_, rawID := parser.StripHostPrefix(filter.SessionID)
		if key, ok := strings.CutPrefix(rawID, "codex:"); ok {
			if thread := parser.CodexThreadIDFromSessionKey(key); thread != key {
				// Logs name the native thread, not the rollout. Only visible
				// archived pages can alias it, and the machine prefix stays intact.
				threadSessionID = strings.TrimSuffix(filter.SessionID, key) + thread
				where = append(where, `EXISTS (SELECT 1 FROM sessions s WHERE s.id = ? AND s.agent = 'codex' AND s.deleted_at IS NULL)`)
				args = append(args, filter.SessionID)
			}
		}
		where = append(where, "e.session_id = ?")
		args = append(args, threadSessionID)
	}
	if filter.TurnID != "" {
		where = append(where, "e.turn_id = ?")
		args = append(args, filter.TurnID)
	}
	if filter.ErrorText != "" {
		where = append(where, "instr(lower(e.reason), lower(?)) > 0")
		args = append(args, filter.ErrorText)
	}
	if !filter.Since.IsZero() {
		where = append(where, "e.event_at_ns >= ?")
		args = append(args, filter.Since.UnixNano())
	}
	if !filter.Until.IsZero() {
		where = append(where, "e.event_at_ns < ?")
		args = append(args, filter.Until.UnixNano())
	}
	return strings.Join(where, " AND "), append(args, NormalizeSessionLimit(filter.Limit))
}

func (d *DB) hasCodexRetryEvents(ctx context.Context) (bool, error) {
	if d.ArchiveContent().OmitsToolContent() {
		return false, nil
	}
	// Direct reads also work on archives created before diagnostics existed.
	var exists bool
	err := d.getReader().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'codex_retry_events')`).Scan(&exists)
	return exists, err
}

func (d *DB) ListCodexRetryEvents(ctx context.Context, filter CodexRetryFilter) ([]CodexRetryEvent, error) {
	out := []CodexRetryEvent{}
	ok, err := d.hasCodexRetryEvents(ctx)
	if err != nil || !ok {
		return out, err
	}
	if filter.SessionID == "" {
		release, err := d.acquireBulkRead(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	where, args := filter.queryArgs()
	rows, err := d.getReader().QueryContext(ctx, `
		SELECT e.session_id, e.turn_id, e.event_at_ns, e.retries, e.max_retries, e.wait_ns, e.reason
		FROM codex_retry_events e WHERE `+where+`
		ORDER BY e.event_at_ns DESC, e.session_id, e.event_key LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var event CodexRetryEvent
		var at int64
		if err := rows.Scan(&event.SessionID, &event.TurnID, &at, &event.Retries, &event.MaxRetries, &event.WaitNS, &event.Reason); err != nil {
			return nil, err
		}
		event.OccurredAt = time.Unix(0, at).UTC()
		out = append(out, event)
	}
	return out, rows.Err()
}

func (d *DB) SummarizeCodexRetryEvents(ctx context.Context, filter CodexRetryFilter) ([]CodexRetryGroup, error) {
	out := []CodexRetryGroup{}
	ok, err := d.hasCodexRetryEvents(ctx)
	if err != nil || !ok {
		return out, err
	}
	release, err := d.acquireBulkRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	where, args := filter.queryArgs()
	rows, err := d.getReader().QueryContext(ctx, `
		SELECT e.reason, COUNT(*) AS count, SUM(e.wait_ns) FROM codex_retry_events e WHERE `+where+`
		GROUP BY e.reason ORDER BY count DESC, e.reason LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var group CodexRetryGroup
		if err := rows.Scan(&group.Reason, &group.Count, &group.TotalWaitNS); err != nil {
			return nil, err
		}
		out = append(out, group)
	}
	return out, rows.Err()
}

func copyCodexRetryStateTx(ctx context.Context, tx *sql.Tx) error {
	if !oldDBHasTable(ctx, tx, "codex_retry_events") {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO main.codex_retry_events (session_id, event_key, turn_id, event_at_ns, retries, max_retries, wait_ns, reason)
		SELECT e.session_id, e.event_key, e.turn_id, e.event_at_ns, e.retries, e.max_retries, e.wait_ns, e.reason
		FROM old_db.codex_retry_events e WHERE NOT EXISTS (SELECT 1 FROM main.excluded_sessions x WHERE x.id = e.session_id)
		ON CONFLICT (session_id, event_key) DO NOTHING`); err != nil {
		return fmt.Errorf("copying Codex retry events: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO main.codex_retry_cursors (source_key, row_id, ts, ts_nanos)
		SELECT source_key, row_id, ts, ts_nanos FROM old_db.codex_retry_cursors WHERE true
		ON CONFLICT (source_key) DO NOTHING`); err != nil {
		return fmt.Errorf("copying Codex retry cursors: %w", err)
	}
	return nil
}
