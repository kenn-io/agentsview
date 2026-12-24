package codex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

const CodexRetryLogFilename = "logs_2.sqlite"

// RetryLogFiles returns the log stores for configured local Codex roots,
// using the same metadata directories as the title index.
func (m CodexMetadata) RetryLogFiles(roots []string) []string {
	var paths []string
	seen := make(map[string]bool)
	for _, root := range roots {
		if parser.IsS3URI(root) {
			continue
		}
		for _, home := range m.dirs(root) {
			path := filepath.Join(home, CodexRetryLogFilename)
			if !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	return paths
}

// ReadCodexRetryLog reads one consistent, WAL-aware snapshot. Each callback
// receives a completed page and the cursor safe to commit alongside it.
func ReadCodexRetryLog(
	ctx context.Context, path string, cursor parser.CodexRetryLogCursor,
	consume func(context.Context, []parser.CodexRetryLogEvent, parser.CodexRetryLogCursor) error,
) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil
	}
	store, err := parser.OpenSQLite(path, parser.SqliteReadOptions{BusyTimeoutMS: 50})
	if err != nil {
		return err
	}
	defer store.Close()
	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var last parser.CodexRetryLogCursor
	err = tx.QueryRowContext(ctx, `SELECT id, ts, ts_nanos FROM logs ORDER BY id DESC LIMIT 1`).
		Scan(&last.ID, &last.Seconds, &last.Nanos)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && last == cursor) {
		return nil
	}
	if err != nil {
		return err
	}
	var anchored bool
	if cursor.ID > 0 && cursor.ID < last.ID {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM logs WHERE id = ? AND ts = ? AND ts_nanos = ?)`,
			cursor.ID, cursor.Seconds, cursor.Nanos).Scan(&anchored)
		if err != nil {
			return err
		}
	}
	if !anchored {
		cursor = parser.CodexRetryLogCursor{}
	}
	for cursor.ID < last.ID {
		events, next, err := readCodexRetryLogPage(ctx, tx, cursor.ID, last)
		if err != nil {
			return err
		}
		if err := consume(ctx, events, next); err != nil {
			return err
		}
		cursor = next
	}
	return nil
}

func readCodexRetryLogPage(ctx context.Context, tx *sql.Tx, after int64, last parser.CodexRetryLogCursor) ([]parser.CodexRetryLogEvent, parser.CodexRetryLogCursor, error) {
	const pageSize = 256
	rows, err := tx.QueryContext(ctx, `
		SELECT id, ts, ts_nanos, thread_id, feedback_log_body FROM logs
		WHERE id > ? AND level = 'WARN' AND target = 'codex_core::responses_retry'
		  AND thread_id IS NOT NULL AND feedback_log_body IS NOT NULL
		ORDER BY id LIMIT ?`, after, pageSize)
	if err != nil {
		return nil, parser.CodexRetryLogCursor{}, err
	}
	defer rows.Close()
	var events []parser.CodexRetryLogEvent
	var next parser.CodexRetryLogCursor
	count := 0
	for rows.Next() {
		var thread, body string
		if err := rows.Scan(&next.ID, &next.Seconds, &next.Nanos, &thread, &body); err != nil {
			return nil, parser.CodexRetryLogCursor{}, err
		}
		count++
		if event, ok := parseCodexRetryLogEvent(next, thread, body); ok {
			events = append(events, event)
		}
	}
	if count < pageSize {
		next = last
	}
	return events, next, rows.Err()
}

var (
	// Codex formats the wait only into the message, as a Rust Duration Debug
	// value such as 331.995495834s or 183ms; the event fields are retries,
	// max_retries and sampling_error.
	codexRetryFields = regexp.MustCompile(`(?s)retrying sampling request \([0-9]+/[0-9]+ in ([^)\s]+)\)\.\.\..*?\bretries=([0-9]+)\s+max_retries=([0-9]+)\s+sampling_error=(.+)$`)
	codexRetryTurn   = regexp.MustCompile(`\bturn(?:_id|\.id)="?([a-fA-F0-9-]{36})\b`)
)

func parseCodexRetryLogEvent(row parser.CodexRetryLogCursor, thread, body string) (parser.CodexRetryLogEvent, bool) {
	if !isCodexHistorySessionID(thread) || row.Seconds <= 0 || row.Nanos < 0 || row.Nanos >= int64(time.Second) {
		return parser.CodexRetryLogEvent{}, false
	}
	at := time.Unix(row.Seconds, row.Nanos).UTC()
	if !time.Unix(0, at.UnixNano()).Equal(at) {
		return parser.CodexRetryLogEvent{}, false
	}
	fields := codexRetryFields.FindStringSubmatchIndex(body)
	if fields == nil {
		return parser.CodexRetryLogEvent{}, false
	}
	wait, waitErr := time.ParseDuration(body[fields[2]:fields[3]])
	retries, retryErr := strconv.Atoi(body[fields[4]:fields[5]])
	maxRetries, maxErr := strconv.Atoi(body[fields[6]:fields[7]])
	reason := strings.TrimSpace(body[fields[8]:fields[9]])
	if retryErr != nil || maxErr != nil || waitErr != nil || wait < 0 || retries <= 0 || retries > maxRetries || reason == "" {
		return parser.CodexRetryLogEvent{}, false
	}
	var turn string
	// Span fields precede the retry fields; a turn identifier in an error
	// message must not become the event's owning turn.
	matches := codexRetryTurn.FindAllStringSubmatch(body[:fields[4]], -1)
	if len(matches) > 0 && isCodexHistorySessionID(matches[len(matches)-1][1]) {
		turn = matches[len(matches)-1][1]
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%d:%d:%d:%s:%s", row.ID, row.Seconds, row.Nanos, thread, body))
	return parser.CodexRetryLogEvent{
		Key: hex.EncodeToString(key[:]), ThreadID: thread, TurnID: turn,
		OccurredAt: at, Retries: retries,
		MaxRetries: maxRetries, Wait: wait, Reason: reason,
	}, true
}
