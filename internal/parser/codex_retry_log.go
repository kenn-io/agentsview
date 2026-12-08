package parser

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
)

const CodexRetryLogFilename = "logs_2.sqlite"

// CodexRetryLogPath maps a main-file or WAL event to the same log store. SHM
// changes describe SQLite locking, not new events.
func CodexRetryLogPath(path string) (string, bool) {
	path = filepath.Clean(path)
	switch filepath.Base(path) {
	case CodexRetryLogFilename, CodexRetryLogFilename + "-wal":
		return strings.TrimSuffix(path, "-wal"), true
	default:
		return "", false
	}
}

// CodexRetryLogFiles returns the log stores for configured local Codex roots,
// using the same metadata directories as the title index and shallow watches.
func (m CodexMetadata) RetryLogFiles(roots []string) []string {
	var paths []string
	seen := make(map[string]bool)
	for _, root := range roots {
		if isS3URI(root) {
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

// CodexRetryLogCursor anchors the highest row already consumed. If Codex
// rotates the database or prunes the anchor, replay the short retained window.
// The destination deduplicates replayed events by Key.
type CodexRetryLogCursor struct {
	ID      int64
	Seconds int64
	Nanos   int64
}

type CodexRetryLogEvent struct {
	Key        string
	ThreadID   string
	TurnID     string
	OccurredAt time.Time
	Retries    int
	MaxRetries int
	Wait       time.Duration
	Reason     string
}

// ReadCodexRetryLog reads one consistent, WAL-aware snapshot. Each callback
// receives a completed page and the cursor safe to commit alongside it.
func ReadCodexRetryLog(
	ctx context.Context, path string, cursor CodexRetryLogCursor,
	consume func(context.Context, []CodexRetryLogEvent, CodexRetryLogCursor) error,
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
	store, err := openSQLiteReadOnly(path, sqliteReadOptions{busyTimeoutMS: 50})
	if err != nil {
		return err
	}
	defer store.Close()
	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var last CodexRetryLogCursor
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
		cursor = CodexRetryLogCursor{}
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

func readCodexRetryLogPage(ctx context.Context, tx *sql.Tx, after int64, last CodexRetryLogCursor) ([]CodexRetryLogEvent, CodexRetryLogCursor, error) {
	const pageSize = 256
	rows, err := tx.QueryContext(ctx, `
		SELECT id, ts, ts_nanos, thread_id, feedback_log_body FROM logs
		WHERE id > ? AND level = 'WARN' AND target = 'codex_core::responses_retry'
		  AND thread_id IS NOT NULL AND feedback_log_body IS NOT NULL
		ORDER BY id LIMIT ?`, after, pageSize)
	if err != nil {
		return nil, CodexRetryLogCursor{}, err
	}
	defer rows.Close()
	var events []CodexRetryLogEvent
	var next CodexRetryLogCursor
	count := 0
	for rows.Next() {
		var thread, body string
		if err := rows.Scan(&next.ID, &next.Seconds, &next.Nanos, &thread, &body); err != nil {
			return nil, CodexRetryLogCursor{}, err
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

func parseCodexRetryLogEvent(row CodexRetryLogCursor, thread, body string) (CodexRetryLogEvent, bool) {
	if !isCodexHistorySessionID(thread) || row.Seconds <= 0 || row.Nanos < 0 || row.Nanos >= int64(time.Second) {
		return CodexRetryLogEvent{}, false
	}
	at := time.Unix(row.Seconds, row.Nanos).UTC()
	if !time.Unix(0, at.UnixNano()).Equal(at) {
		return CodexRetryLogEvent{}, false
	}
	fields := codexRetryFields.FindStringSubmatchIndex(body)
	if fields == nil {
		return CodexRetryLogEvent{}, false
	}
	wait, waitErr := time.ParseDuration(body[fields[2]:fields[3]])
	retries, retryErr := strconv.Atoi(body[fields[4]:fields[5]])
	maxRetries, maxErr := strconv.Atoi(body[fields[6]:fields[7]])
	reason := strings.TrimSpace(body[fields[8]:fields[9]])
	if retryErr != nil || maxErr != nil || waitErr != nil || wait < 0 || retries <= 0 || retries > maxRetries || reason == "" {
		return CodexRetryLogEvent{}, false
	}
	var turn string
	// Span fields precede the retry fields; a turn identifier in an error
	// message must not become the event's owning turn.
	matches := codexRetryTurn.FindAllStringSubmatch(body[:fields[4]], -1)
	if len(matches) > 0 && isCodexHistorySessionID(matches[len(matches)-1][1]) {
		turn = matches[len(matches)-1][1]
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%d:%d:%d:%s:%s", row.ID, row.Seconds, row.Nanos, thread, body))
	return CodexRetryLogEvent{
		Key: hex.EncodeToString(key[:]), ThreadID: thread, TurnID: turn,
		OccurredAt: at, Retries: retries,
		MaxRetries: maxRetries, Wait: wait, Reason: reason,
	}, true
}
