package db

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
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
	Project   string `json:"project"`
	FilePath  string `json:"file_path"`
	Outcome   string `json:"outcome"`
	InputJSON string `json:"-"`
	id        int64
	instant   time.Time
	valid     bool
}
type FileHistoryResult struct {
	Calls            []FileHistoryCall
	Total, EditCount int
	HasMore          bool
}

// IsWindowsAbsolutePath reports whether s is an absolute Windows path.
func IsWindowsAbsolutePath(s string) bool {
	return len(s) >= 3 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' && (s[2] == '/' || s[2] == '\\') || strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, `//`)
}

// ResolveRecordedPath resolves paths lexically using the style of the recorded cwd.
func ResolveRecordedPath(recorded, cwd string) string {
	win := (IsWindowsAbsolutePath(recorded) && !(strings.HasPrefix(recorded, "//") && strings.HasPrefix(cwd, "/"))) || (!strings.HasPrefix(recorded, "/") && IsWindowsAbsolutePath(cwd))
	if win {
		recorded = strings.ReplaceAll(recorded, `\`, "/")
		cwd = strings.ReplaceAll(cwd, `\`, "/")
		if !IsWindowsAbsolutePath(recorded) && !strings.HasPrefix(recorded, "//") && !strings.HasPrefix(recorded, "/") {
			recorded = cwd + "/" + recorded
		}
		if strings.HasPrefix(recorded, "//") {
			parts := strings.Split(strings.TrimPrefix(recorded, "//"), "/")
			if len(parts) >= 2 {
				root := "//" + parts[0] + "/" + parts[1]
				rest := path.Clean("/" + strings.Join(parts[2:], "/"))
				return strings.ToLower(root + strings.TrimSuffix(rest, "/"))
			}
			return strings.ToLower("//" + path.Clean(strings.TrimPrefix(recorded, "//")))
		}
		if len(recorded) >= 3 && recorded[1] == ':' && recorded[2] == '/' {
			return strings.ToLower(recorded[:2] + path.Clean("/"+recorded[3:]))
		}
		return strings.ToLower(path.Clean(recorded))
	}
	if !strings.HasPrefix(recorded, "/") && strings.HasPrefix(cwd, "/") {
		recorded = path.Join(cwd, recorded)
	}
	return path.Clean(recorded)
}

// FileHistory returns calls on one lexical path from a consistent archive snapshot.
func (db *DB) FileHistory(ctx context.Context, p FileHistoryParams) (FileHistoryResult, error) {
	result := FileHistoryResult{Calls: []FileHistoryCall{}}
	if p.Limit < 1 || p.Limit > 200 || p.Offset < 0 || p.Path == "" {
		return result, fmt.Errorf("invalid file history parameters")
	}
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	name := path.Base(strings.ReplaceAll(p.Path, `\`, "/"))
	target := ResolveRecordedPath(p.Path, "")
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	query := `SELECT tc.id, tc.tool_use_id, tc.session_id, m.ordinal, tc.call_index, tc.tool_name, tc.category, tc.file_path, m.timestamp, s.cwd, s.machine, s.project, COALESCE(tc.observed_outcome, 'unknown') FROM tool_calls tc JOIN messages m ON m.id=tc.message_id JOIN sessions s ON s.id=tc.session_id WHERE s.deleted_at IS NULL AND tc.file_path IS NOT NULL AND tc.file_path <> '' `
	// SQLite LIKE folds only ASCII; Windows path normalization also folds Unicode.
	if !IsWindowsAbsolutePath(p.Path) {
		query += filePathSearchClause(name, b)
	}
	rows, err := tx.QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return result, fmt.Errorf("querying file history: %w", err)
	}
	all := []FileHistoryCall{}
	for rows.Next() {
		var c FileHistoryCall
		var toolID, stamp sql.NullString
		var index sql.NullInt64
		var cwd string
		if err = rows.Scan(&c.id, &toolID, &c.SessionID, &c.Ordinal, &index, &c.ToolName, &c.Category, &c.FilePath, &stamp, &cwd, &c.Machine, &c.Project, &c.Outcome); err != nil {
			rows.Close()
			return result, err
		}
		resolved := ResolveRecordedPath(c.FilePath, cwd)
		if resolved != target {
			continue
		}
		c.ToolUseID = toolID.String
		c.CallIndex = int(index.Int64)
		c.Timestamp = stamp.String
		c.instant, err = parseTimestamp(c.Timestamp)
		c.valid = err == nil
		if !p.Since.IsZero() && (!c.valid || c.instant.Before(p.Since)) {
			continue
		}
		all = append(all, c)
		result.Total++
		if (c.Category == "Edit" || c.Category == "Write") && c.Outcome != "errored" {
			result.EditCount++
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.valid != b.valid {
			return a.valid
		}
		if a.valid && !a.instant.Equal(b.instant) {
			return a.instant.After(b.instant)
		}
		if a.SessionID != b.SessionID {
			return a.SessionID > b.SessionID
		}
		if a.Ordinal != b.Ordinal {
			return a.Ordinal > b.Ordinal
		}
		if a.CallIndex != b.CallIndex {
			return a.CallIndex > b.CallIndex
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
		end := p.Offset + p.Limit
		if end > len(filtered) {
			end = len(filtered)
		}
		result.HasMore = end < len(filtered)
		result.Calls = filtered[p.Offset:end]
	}
	if len(result.Calls) > 0 {
		args := make([]any, len(result.Calls))
		marks := make([]string, len(args))
		positions := make(map[int64]int, len(args))
		for i, c := range result.Calls {
			args[i] = c.id
			marks[i] = "?"
			positions[c.id] = i
		}
		rows, err = tx.QueryContext(ctx, `SELECT id, input_json FROM tool_calls WHERE id IN (`+strings.Join(marks, ",")+")", args...)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var id int64
			var input sql.NullString
			if err = rows.Scan(&id, &input); err != nil {
				rows.Close()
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
