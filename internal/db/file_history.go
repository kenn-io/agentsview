package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/friction"
)

type FileHistoryParams struct {
	Path          string
	WritesOnly    bool
	Since         time.Time
	Limit, Offset int
}
type FileHistoryCall struct {
	FileToolCall
	Machine   string `json:"machine"`
	FilePath  string `json:"file_path"`
	Outcome   string `json:"outcome"`
	InputJSON string `json:"-"`
	id        int64
	instant   time.Time
	agent     string
}
type FileHistoryResult struct {
	Calls            []FileHistoryCall
	Total, EditCount int
	HasMore          bool
}

// IsWindowsAbsolutePath reports whether s is an absolute Windows path.
func IsWindowsAbsolutePath(s string) bool {
	return (strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//")) || len(s) >= 3 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

// ResolveRecordedPath resolves paths lexically using the style of the recorded cwd.
func ResolveRecordedPath(recorded, cwd string) string {
	key, _ := recordedPathKey(recorded, cwd)
	return key
}

func recordedPathKey(recorded, cwd string) (key, display string) {
	resolved, win := resolvedPath(recorded, cwd)
	if win {
		return strings.ToLower(resolved), resolved
	}
	return resolved, resolved
}

func resolvedPath(recorded, cwd string) (string, bool) {
	if IsWindowsAbsolutePath(recorded) || (!strings.HasPrefix(recorded, "/") && IsWindowsAbsolutePath(cwd)) {
		recorded = strings.ReplaceAll(recorded, `\`, "/")
		if !IsWindowsAbsolutePath(recorded) && !strings.HasPrefix(recorded, "/") {
			recorded = strings.ReplaceAll(cwd, `\`, "/") + "/" + recorded
		} else if strings.HasPrefix(recorded, "/") && !strings.HasPrefix(recorded, "//") && len(cwd) >= 2 && cwd[1] == ':' {
			recorded = cwd[:2] + recorded
		}
		if len(recorded) >= 3 && recorded[1] == ':' && recorded[2] == '/' {
			return recorded[:2] + path.Clean("/"+recorded[3:]), true
		}
		if strings.HasPrefix(recorded, "//") {
			return "//" + strings.TrimPrefix(path.Clean(recorded), "/"), true
		}
		return path.Clean(recorded), true
	}
	if !strings.HasPrefix(recorded, "/") && strings.HasPrefix(cwd, "/") {
		recorded = path.Join(cwd, recorded)
	}
	return path.Clean(recorded), false
}

// Pairing can attach a rejection to either end of a multi-file patch.
const fileHistoryQuery = `SELECT tc.id, tc.tool_use_id, tc.session_id, m.ordinal, tc.call_index, tc.tool_name, tc.category, tc.file_path, m.timestamp,
	COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, '')), s.cwd, s.machine, s.agent, COALESCE(
	(SELECT patch.observed_outcome FROM tool_calls patch
	 WHERE tc.tool_name = 'apply_patch' AND tc.tool_use_id <> ''
	   AND patch.message_id = tc.message_id AND patch.tool_use_id = tc.tool_use_id
	   AND patch.tool_name = tc.tool_name
	 ORDER BY patch.observed_outcome = 'errored' DESC, patch.call_index LIMIT 1),
	tc.observed_outcome, 'unknown') FROM tool_calls tc JOIN messages m ON m.id=tc.message_id JOIN sessions s ON s.id=tc.session_id WHERE s.deleted_at IS NULL AND tc.file_path IS NOT NULL AND tc.file_path <> '' `

// FileHistory returns calls on one lexical path from a consistent archive snapshot.
func (db *DB) FileHistory(ctx context.Context, p FileHistoryParams) (FileHistoryResult, error) {
	return db.fileHistory(ctx, p, 900)
}

func (db *DB) fileHistory(ctx context.Context, p FileHistoryParams, batchSize int) (FileHistoryResult, error) {
	result := FileHistoryResult{Calls: []FileHistoryCall{}}
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	name := path.Base(strings.ReplaceAll(p.Path, `\`, "/"))
	target := ResolveRecordedPath(p.Path, "")
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	query := fileHistoryQuery
	query += filePathSearchClause(name, b)
	rows, err := tx.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return result, fmt.Errorf("querying file history: %w", err)
	}
	defer rows.Close()
	all := []FileHistoryCall{}
	for rows.Next() {
		var c FileHistoryCall
		var toolID, stamp, sessionTime sql.NullString
		var index sql.NullInt64
		var cwd string
		if err = rows.Scan(&c.id, &toolID, &c.SessionID, &c.Ordinal, &index, &c.ToolName, &c.Category, &c.FilePath, &stamp, &sessionTime, &cwd, &c.Machine, &c.agent, &c.Outcome); err != nil {
			return result, err
		}
		resolved := ResolveRecordedPath(c.FilePath, cwd)
		if resolved != target {
			continue
		}
		c.ToolUseID = toolID.String
		c.CallIndex = int(index.Int64)
		c.Timestamp = stamp.String
		c.instant, _ = parseTimestamp(cmp.Or(c.Timestamp, sessionTime.String))
		if !p.Since.IsZero() && c.instant.Before(p.Since) {
			continue
		}
		all = append(all, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	for i := range all {
		c := &all[i]
		if c.agent == "codex" && c.ToolName == "apply_patch" {
			var source, status, content string
			err = tx.QueryRowContext(ctx, `SELECT source, status, content FROM tool_result_events WHERE session_id=? AND tool_call_message_ordinal=? ORDER BY event_index DESC, id DESC LIMIT 1`, c.SessionID, c.Ordinal).Scan(&source, &status, &content)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return result, err
			}
			if err == nil && source == "custom_tool_call_output" && (status == "errored" || status == "cancelled" || status == "denied" || status == "completed" && friction.CodexPatchFailed(content)) {
				c.Outcome = "errored"
			}
		}
		result.Total++
		if (c.Category == "Edit" || c.Category == "Write") && c.Outcome != "errored" {
			result.EditCount++
		}
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if !a.instant.Equal(b.instant) {
			return a.instant.After(b.instant)
		}
		return a.id > b.id
	})
	filtered := all[:0]
	for _, c := range all {
		if !p.WritesOnly || ((c.Category == "Edit" || c.Category == "Write") && c.Outcome != "errored") {
			filtered = append(filtered, c)
		}
	}
	if p.Offset < len(filtered) {
		end := p.Offset + min(p.Limit, len(filtered)-p.Offset)
		result.HasMore = end < len(filtered)
		result.Calls = filtered[p.Offset:end]
	}
	for start := 0; start < len(result.Calls); start += batchSize {
		end := min(start+batchSize, len(result.Calls))
		args := make([]any, end-start)
		marks := make([]string, len(args))
		positions := make(map[int64]int, len(args))
		for i, c := range result.Calls[start:end] {
			args[i] = c.id
			marks[i] = "?"
			positions[c.id] = start + i
		}
		rows, err = tx.QueryContext(ctx, `SELECT id, input_json FROM tool_calls WHERE id IN (`+strings.Join(marks, ",")+")", args...)
		if err != nil {
			return result, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var input sql.NullString
			if err = rows.Scan(&id, &input); err != nil {
				return result, err
			}
			result.Calls[positions[id]].InputJSON = input.String
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return result, err
		}
	}
	if err = tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}
