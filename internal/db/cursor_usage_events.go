package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/money"
)

const CursorAttributionPendingPrefix = "cursor_attribution_pending_v1:"

// CursorUsageEvent stores authoritative account billing data. Agent defaults
// to cursor for Cursor admin API imports; xAI CSV imports identify each product.
// Events are deduped by a stable fingerprint; account attribution can update existing rows.
type CursorUsageEvent struct {
	ConversationID   string
	ID               int64
	Agent            string
	OccurredAt       string
	Model            string
	Kind             string
	InputTokens      int
	OutputTokens     int
	CacheWriteTokens int
	CacheReadTokens  int
	Charged          money.Money
	CursorTokenFee   money.Money
	UserID           string
	UserEmail        string
	IsHeadless       bool
	DedupKey         string
}

const cursorAccountPollsSchemaSQL = `
CREATE TABLE IF NOT EXISTS cursor_account_polls (
    account_user_id TEXT NOT NULL,
    hour_start INTEGER NOT NULL,
    polled_at TEXT NOT NULL,
    PRIMARY KEY (account_user_id, hour_start)
);`

// Created after column migrations so older archives can open without a rebuild.
const cursorAccountEventIndexSQL = `CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_account_time
ON cursor_usage_events(agent, account_user_id, occurred_at, account_polled_at)`

const cursorCacheSourceIndexSQL = `CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_cache_source
ON cursor_usage_events(COALESCE(cache_source_id, id))`

func (db *DB) ensureCursorUsageEventsSchemaLocked(ctx context.Context, w *writerHandle, deferIndexes bool) error {
	if _, err := w.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS cursor_usage_events (
			id INTEGER PRIMARY KEY,
			cache_source_id INTEGER,
			agent TEXT NOT NULL DEFAULT 'cursor',
			occurred_at TEXT NOT NULL,
			model TEXT NOT NULL,
			kind TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cache_write_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			charged_microdollars INTEGER NOT NULL DEFAULT 0,
			cursor_token_fee_microdollars INTEGER NOT NULL DEFAULT 0,
			user_id TEXT NOT NULL DEFAULT '',
			user_email TEXT NOT NULL DEFAULT '',
			account_user_id TEXT NOT NULL DEFAULT '',
			account_polled_at TEXT NOT NULL DEFAULT '',
			conversation_id TEXT NOT NULL DEFAULT '',
			is_headless INTEGER NOT NULL DEFAULT 0,
			dedup_key TEXT NOT NULL DEFAULT ''
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_cursor_usage_events_dedup
			ON cursor_usage_events(dedup_key)
			WHERE dedup_key != '';
		CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_occurred
			ON cursor_usage_events(occurred_at);
		CREATE INDEX IF NOT EXISTS idx_cursor_usage_events_model
			ON cursor_usage_events(model);
	`); err != nil {
		return fmt.Errorf("creating cursor_usage_events: %w", err)
	}
	if !deferIndexes {
		if _, err := w.Exec(ctx, cursorCacheSourceIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor usage cache source: %w", err)
		}
		if _, err := w.Exec(ctx, cursorAccountEventIndexSQL); err != nil {
			return fmt.Errorf("indexing Cursor account usage: %w", err)
		}
	}
	return nil
}

const cursorUsageConversationsQuery = `SELECT conversation_id FROM cursor_usage_events WHERE dedup_key != '' AND dedup_key = ?
UNION ALL SELECT conversation_id FROM cursor_usage_events WHERE dedup_key != '' AND dedup_key >= ? AND dedup_key < ?`

// CursorUsageConversations returns the stored conversations for a fingerprint.
func (db *DB) CursorUsageConversations(ctx context.Context, key string) ([]string, error) {
	rows, err := db.getReader().Query(ctx, cursorUsageConversationsQuery, key, key+":", key+";")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var conversations []string
	for rows.Next() {
		var conversation string
		if err := rows.Scan(&conversation); err != nil {
			return nil, err
		}
		conversations = append(conversations, conversation)
	}
	return conversations, rows.Err()
}

type CursorAccountHour struct {
	UserID   string
	Start    time.Time
	Preserve bool
}

const cursorAccountHoursQuery = `SELECT account_user_id, hour_start FROM cursor_account_polls WHERE hour_start >= ? AND hour_start < ?`

// CursorAccountHours returns account-hours with a recorded poll within a range.
func (db *DB) CursorAccountHours(ctx context.Context, start, end time.Time) ([]CursorAccountHour, error) {
	rows, err := db.getReader().Query(ctx, cursorAccountHoursQuery, start.Unix(), end.Unix()+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hours []CursorAccountHour
	for rows.Next() {
		var id string
		var seconds int64
		if err := rows.Scan(&id, &seconds); err != nil {
			return nil, err
		}
		hour := CursorAccountHour{UserID: id, Start: time.Unix(seconds, 0).UTC()}
		if !hour.Start.Before(start) && !hour.Start.Add(time.Hour).After(end) {
			hours = append(hours, hour)
		}
	}
	return hours, rows.Err()
}

const cursorFingerprintLen = sha256.Size * 2

var (
	cursorAccountKeyMatch          = fmt.Sprintf(`dedup_key != '' AND dedup_key IN (SELECT value FROM json_each(?3) UNION SELECT substr(value,1,%[1]d) FROM json_each(?3) WHERE substr(value,%[2]d,1) = ':') AND (dedup_key IN (SELECT value FROM json_each(?3)) OR (conversation_id != '' AND substr(dedup_key,1,%[1]d) || ':' || conversation_id IN (SELECT value FROM json_each(?3))))`, cursorFingerprintLen, cursorFingerprintLen+1)
	cursorAccountPreviousPollQuery = `INSERT INTO cursor_account_polls(account_user_id,hour_start,polled_at) SELECT account_user_id, ` + reportingCursorHour + `, ? FROM cursor_usage_events WHERE account_user_id != '' AND account_user_id != ? AND ` + cursorAccountKeyMatch + ` AND account_polled_at < ? ON CONFLICT(account_user_id,hour_start) DO UPDATE SET polled_at = max(polled_at,excluded.polled_at)`
	cursorAccountAssignQuery       = `UPDATE cursor_usage_events SET account_user_id = ?, account_polled_at = ? WHERE ` + cursorAccountKeyMatch + ` AND account_polled_at < ?`
)

// RecordCursorAccountPoll commits matched events and completed prior hours together.
func (db *DB) RecordCursorAccountPoll(ctx context.Context, assignments map[string][]string, polledAt time.Time, hours []CursorAccountHour) error {
	stamp := polledAt.UTC().Format("2006-01-02T15:04:05.000000Z")
	return db.Update(ctx, func(tx *sql.Tx) error {
		priorPolls := map[CursorAccountHour]string{}
		for _, hour := range hours {
			if hour.Preserve {
				var prior string
				if err := tx.QueryRowContext(ctx, `SELECT max(COALESCE((SELECT polled_at FROM cursor_account_polls WHERE account_user_id=? AND hour_start=?),''), COALESCE((SELECT max(account_polled_at) FROM cursor_usage_events WHERE agent='cursor' AND account_user_id=? AND occurred_at >= ? AND occurred_at < ? AND `+reportingCursorHour+` = ?),''))`, hour.UserID, hour.Start.Unix(), hour.UserID, hour.Start.Add(-time.Second).UTC().Format(time.RFC3339), hour.Start.Add(time.Hour+time.Second).UTC().Format(time.RFC3339), hour.Start.Unix()).Scan(&prior); err != nil {
					return err
				}
				priorPolls[hour] = prior
			}
		}
		for id, keys := range assignments {
			encoded, err := json.Marshal(keys)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, cursorAccountPreviousPollQuery, stamp, id, string(encoded), stamp); err != nil {
				return fmt.Errorf("recording previous Cursor account poll: %w", err)
			}
			if _, err := tx.ExecContext(ctx, cursorAccountAssignQuery, id, stamp, string(encoded), stamp); err != nil {
				return fmt.Errorf("assigning Cursor usage account: %w", err)
			}
		}
		for hour, prior := range priorPolls {
			if _, err := tx.ExecContext(ctx, `UPDATE cursor_usage_events SET account_polled_at=? WHERE agent='cursor' AND account_user_id=? AND account_polled_at != '' AND account_polled_at >= ? AND account_polled_at < ? AND occurred_at >= ? AND occurred_at < ? AND `+reportingCursorHour+` = ?`, stamp, hour.UserID, prior, stamp, hour.Start.Add(-time.Second).UTC().Format(time.RFC3339), hour.Start.Add(time.Hour+time.Second).UTC().Format(time.RFC3339), hour.Start.Unix()); err != nil {
				return fmt.Errorf("preserving unresolved Cursor account usage: %w", err)
			}
		}
		for _, hour := range hours {
			if _, err := tx.ExecContext(ctx, `INSERT INTO cursor_account_polls(account_user_id,hour_start,polled_at) VALUES (?,?,?) ON CONFLICT(account_user_id,hour_start) DO UPDATE SET polled_at = max(polled_at,excluded.polled_at)`, hour.UserID, hour.Start.Unix(), stamp); err != nil {
				return fmt.Errorf("recording Cursor account poll: %w", err)
			}
		}
		return nil
	})
}

const (
	cursorUsageFindQuery  = `SELECT conversation_id FROM cursor_usage_events WHERE dedup_key != '' AND dedup_key=?`
	cursorUsageClaimQuery = `UPDATE cursor_usage_events SET cache_source_id=COALESCE(cache_source_id,id), conversation_id=?, id=(SELECT MAX(id)+1 FROM cursor_usage_events) WHERE dedup_key != '' AND dedup_key=?`
)

// InsertCursorUsageEvents appends account usage rows and ignores duplicates
// with the same billing identity or stable fingerprint.
func (db *DB) InsertCursorUsageEvents(ctx context.Context,
	events []CursorUsageEvent,
) error {
	if len(events) == 0 {
		return nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning cursor usage tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, ev := range events {
		if ev.Agent == "" {
			ev.Agent = "cursor"
		}
		if ev.OccurredAt == "" {
			return errors.New("cursor usage event timestamp is required")
		}
		if ev.DedupKey == "" {
			ev.DedupKey = CursorUsageEventDedupKey(ev)
		}
		if ev.DedupKey == "" {
			return errors.New("cursor usage event dedup key is required")
		}

		conversationID := SanitizeUTF8(strings.TrimSpace(ev.ConversationID))
		var storedConversation string
		err := tx.QueryRowContext(ctx, cursorUsageFindQuery, ev.DedupKey).Scan(&storedConversation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("querying cursor usage event: %w", err)
		}
		if err == nil {
			if conversationID == "" || storedConversation == conversationID {
				continue
			}
			if storedConversation == "" {
				if _, err := tx.ExecContext(ctx, cursorUsageClaimQuery, conversationID, ev.DedupKey); err != nil {
					return fmt.Errorf("updating Cursor conversation ID: %w", err)
				}
				continue
			}
			ev.DedupKey += ":" + conversationID
		}

		isHeadless := 0
		if ev.IsHeadless {
			isHeadless = 1
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO cursor_usage_events (
				agent, occurred_at, model, kind,
				input_tokens, output_tokens,
				cache_write_tokens, cache_read_tokens,
				charged_microdollars, cursor_token_fee_microdollars,
				user_id, user_email, is_headless, dedup_key, conversation_id
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			SanitizeUTF8(ev.Agent), ev.OccurredAt, SanitizeUTF8(ev.Model), SanitizeUTF8(ev.Kind),
			ev.InputTokens, ev.OutputTokens,
			ev.CacheWriteTokens, ev.CacheReadTokens,
			ev.Charged.Microdollars, ev.CursorTokenFee.Microdollars,
			SanitizeUTF8(ev.UserID), SanitizeUTF8(ev.UserEmail),
			isHeadless, ev.DedupKey, conversationID,
		); err != nil {
			return fmt.Errorf("inserting cursor usage event: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	db.notifyCursorUsage()
	return nil
}

// CursorUsageFingerprint extracts the fingerprint from a conversation key.
func CursorUsageFingerprint(key string) string {
	if len(key) > cursorFingerprintLen+1 && key[cursorFingerprintLen] == ':' {
		if _, err := hex.DecodeString(key[:cursorFingerprintLen]); err == nil {
			return key[:cursorFingerprintLen]
		}
	}
	return key
}

// CursorUsageMirrorRow selects and keys an event for the requested mirror table.
func CursorUsageMirrorRow(ev CursorUsageEvent, conversations bool) (CursorUsageEvent, bool) {
	if conversations {
		if ev.ConversationID == "" {
			return ev, false
		}
		// The same conversation keeps one key across archives.
		ev.DedupKey = CursorUsageFingerprint(ev.DedupKey) + ":" + ev.ConversationID
	} else if ev.DedupKey != CursorUsageFingerprint(ev.DedupKey) {
		return ev, false
	}
	return ev, true
}

// CursorUsageMirrorPredicate drops legacy rows when a conversation is known.
// bounds limits the subquery to the selected event-time range.
func CursorUsageMirrorPredicate(bounds string) string {
	return `cu.dedup_key NOT IN (SELECT fingerprint FROM cursor_usage_conversations WHERE 1=1` + bounds + `)`
}

// CursorUsageEventDedupKey returns the stable cross-backend identity for a
// Cursor usage event.
func CursorUsageEventDedupKey(ev CursorUsageEvent) string {
	var b strings.Builder
	b.Grow(256)
	if ev.Agent != "" && ev.Agent != "cursor" {
		fmt.Fprintf(&b, "%s|", ev.Agent)
	}
	fmt.Fprintf(&b, "%s|%s|%s|%d|%d|%d|%d|%s|%s|%t|%s|%s",
		cursorUsageEventFingerprintTimestamp(ev.OccurredAt),
		SanitizeUTF8(ev.Model),
		SanitizeUTF8(ev.Kind),
		ev.InputTokens,
		ev.OutputTokens,
		ev.CacheWriteTokens,
		ev.CacheReadTokens,
		formatMicrodollarsAsLegacyCents(ev.Charged.Microdollars),
		formatMicrodollarsAsLegacyCents(ev.CursorTokenFee.Microdollars),
		ev.IsHeadless,
		SanitizeUTF8(ev.UserID),
		SanitizeUTF8(ev.UserEmail),
	)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func cursorUsageEventFingerprintTimestamp(value string) string {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return value
	}
	return parsed.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

// formatMicrodollarsAsLegacyCents preserves the canonical decimal text used by
// the pre-microdollar Cursor fingerprint. Migrated rows are rekeyed after
// quantization, so a newly fetched copy hashes the same representable value.
func formatMicrodollarsAsLegacyCents(microdollars int64) string {
	negative := microdollars < 0
	magnitude := uint64(microdollars)
	if negative {
		magnitude = uint64(-(microdollars + 1)) + 1
	}

	whole := magnitude / 10_000
	fraction := magnitude % 10_000
	formatted := strconv.FormatUint(whole, 10)
	if fraction != 0 {
		fractional := strconv.FormatUint(fraction+10_000, 10)[1:]
		formatted += "." + strings.TrimRight(fractional, "0")
	}
	if negative {
		return "-" + formatted
	}
	return formatted
}

// MaxCursorUsageEventID returns the largest account usage row id, or 0
// when there are no rows. Mirrors compare it with their high-water id
// before asking their target for it.
func (db *DB) MaxCursorUsageEventID(ctx context.Context) (int64, error) {
	if !db.hasCursorUsageTable(ctx) {
		return 0, nil
	}
	var id int64
	if err := db.getReader().QueryRow(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM cursor_usage_events`).Scan(&id); err != nil {
		return 0, fmt.Errorf("querying max cursor usage event id: %w", err)
	}
	return id, nil
}

// GetCursorUsageEvents returns account usage rows with id greater than
// sinceID, in (occurred_at, id) order. Account stamps can update existing rows;
// their IDs stay unchanged. Pass 0 for the full history, or the largest
// previously consumed ID to load only appended rows.
func (db *DB) GetCursorUsageEvents(
	ctx context.Context, sinceID int64,
) ([]CursorUsageEvent, error) {
	if !db.hasCursorUsageTable(ctx) {
		return nil, nil
	}
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT id, agent, occurred_at, model, kind,
			input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens,
			charged_microdollars, cursor_token_fee_microdollars,
			user_id, user_email, is_headless, dedup_key, conversation_id
		FROM cursor_usage_events
		WHERE id > ?
		ORDER BY occurred_at, id`, sinceID)
	if err != nil {
		return nil, fmt.Errorf("querying cursor usage events: %w", err)
	}
	defer rows.Close()

	var out []CursorUsageEvent
	for rows.Next() {
		var ev CursorUsageEvent
		var isHeadless int
		if err := rows.Scan(
			&ev.ID, &ev.Agent, &ev.OccurredAt, &ev.Model, &ev.Kind,
			&ev.InputTokens, &ev.OutputTokens,
			&ev.CacheWriteTokens, &ev.CacheReadTokens,
			&ev.Charged, &ev.CursorTokenFee,
			&ev.UserID, &ev.UserEmail, &isHeadless, &ev.DedupKey, &ev.ConversationID,
		); err != nil {
			return nil, fmt.Errorf("scanning cursor usage event: %w", err)
		}
		ev.IsHeadless = isHeadless != 0
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating cursor usage events: %w", err)
	}
	return out, nil
}

func (db *DB) CursorUsageEventFingerprint(ctx context.Context) (string, error) {
	if !db.hasCursorUsageTable(ctx) {
		return "", nil
	}
	rows, err := db.getReader().Query(ctx, `
		SELECT agent, occurred_at, model, kind,
			input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens,
			charged_microdollars, cursor_token_fee_microdollars,
			user_id, user_email, is_headless, dedup_key
		FROM cursor_usage_events
		ORDER BY occurred_at, id`)
	if err != nil {
		return "", fmt.Errorf("querying cursor usage fingerprint: %w", err)
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var ev CursorUsageEvent
		var isHeadless int
		if err := rows.Scan(
			&ev.Agent, &ev.OccurredAt, &ev.Model, &ev.Kind,
			&ev.InputTokens, &ev.OutputTokens,
			&ev.CacheWriteTokens, &ev.CacheReadTokens,
			&ev.Charged, &ev.CursorTokenFee,
			&ev.UserID, &ev.UserEmail, &isHeadless, &ev.DedupKey,
		); err != nil {
			return "", fmt.Errorf("scanning cursor usage fingerprint: %w", err)
		}
		ev.Model = SanitizeUTF8(ev.Model)
		ev.Kind = SanitizeUTF8(ev.Kind)
		ev.UserID = SanitizeUTF8(ev.UserID)
		ev.UserEmail = SanitizeUTF8(ev.UserEmail)
		ev.DedupKey = SanitizeUTF8(ev.DedupKey)
		if ev.Agent != "cursor" {
			fmt.Fprintf(&b, "%d:%s|", len(ev.Agent), ev.Agent)
		}
		fmt.Fprintf(&b, "%d:%s|%d:%s|%d:%s|%d|%d|%d|%d|%d|%d|%d:%s|%d:%s|%t|%d:%s;",
			len(ev.OccurredAt), ev.OccurredAt,
			len(ev.Model), ev.Model,
			len(ev.Kind), ev.Kind,
			ev.InputTokens,
			ev.OutputTokens,
			ev.CacheWriteTokens,
			ev.CacheReadTokens,
			ev.Charged.Microdollars,
			ev.CursorTokenFee.Microdollars,
			len(ev.UserID), ev.UserID,
			len(ev.UserEmail), ev.UserEmail,
			isHeadless != 0,
			len(ev.DedupKey), ev.DedupKey,
		)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterating cursor usage fingerprint: %w", err)
	}
	return b.String(), nil
}
