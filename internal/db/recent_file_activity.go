package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/signals"
)

// RecentFileActivityParams controls the cross-session file activity query.
type RecentFileActivityParams struct {
	Project         string // optional project filter ("" = all)
	Search          string // optional case-insensitive file_path substring ("" = all)
	Category        string // exact tool category ("" = Edit and Write)
	Limit           int    // max file groups per page
	Offset          int    // file groups to skip
	MaxCallsPerFile int    // maximum matching calls to inline per file
}

// FileToolCall is one matching tool call inlined under its file.
type FileToolCall struct {
	SessionID       string `json:"session_id"`
	Ordinal         int    `json:"ordinal"`
	ToolUseID       string `json:"tool_use_id,omitempty"`
	CallIndex       int    `json:"call_index"`
	ToolName        string `json:"tool_name"`
	Category        string `json:"category"`
	Timestamp       string `json:"timestamp,omitempty"`
	CallFingerprint string `json:"call_fingerprint" doc:"Tool name and input fingerprint a jump checks, since some agents derive tool IDs from position"`
}

// FileActivity is one (project, file_path) group, newest call first.
type FileActivity struct {
	Project        string         `json:"project"`
	FilePath       string         `json:"file_path"`
	CallCount      int            `json:"call_count"`
	SessionCount   int            `json:"session_count"`
	LastActivityAt string         `json:"last_activity_at,omitempty"`
	LastSessionID  string         `json:"last_session_id"`
	Calls          []FileToolCall `json:"calls"`
	CallsTruncated bool           `json:"calls_truncated"`
}

// RecentFileActivityResult is one page of recent file activity.
type RecentFileActivityResult struct {
	Files   []FileActivity `json:"files"`
	HasMore bool           `json:"has_more"`
}

// NormalizeRecentFileActivityParams clamps paging parameters for all three backends.
func NormalizeRecentFileActivityParams(p RecentFileActivityParams) RecentFileActivityParams {
	p.Search = strings.TrimSpace(p.Search)
	if p.Limit <= 0 || p.Limit > 200 {
		p.Limit = 50
	}
	if p.Offset < 0 {
		p.Offset = 0
	}
	if p.MaxCallsPerFile <= 0 {
		p.MaxCallsPerFile = 20
	}
	return p
}

// RecentFileActivity groups matching calls by project and path, newest call
// first. It excludes trashed sessions and inlines up to MaxCallsPerFile calls.
func (db *DB) RecentFileActivity(
	ctx context.Context, p RecentFileActivityParams,
) (RecentFileActivityResult, error) {
	p = NormalizeRecentFileActivityParams(p)
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return RecentFileActivityResult{}, err
	}
	defer release()
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	query := BuildRecentFileActivityQuery(p, b, "m.id = tc.message_id", "tc.id", "input_tc.id = r.call_key")
	rows, err := db.getReader().QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return RecentFileActivityResult{}, fmt.Errorf("querying recent file activity: %w", err)
	}
	defer rows.Close()
	return ScanRecentFileActivity(rows, p)
}

// ScanRecentFileActivity groups the matching tool calls into files,
// preserving row order, and applies has_more and per-file truncation. Shared
// by all three backends. Rows must be selected in this exact order: project,
// file_path, call_count, session_count, last_activity_at, last_session_id, session_id, ordinal,
// tool_use_id, call_index, tool_name, category, timestamp, input_json.
func ScanRecentFileActivity(
	rows *sql.Rows, p RecentFileActivityParams,
) (RecentFileActivityResult, error) {
	p = NormalizeRecentFileActivityParams(p)
	type fileKey struct{ project, filePath string }
	// Non-nil from the start: the empty feed serializes as [] not null, and it
	// gives the analyzer a non-nil source for the files[i]/files[:Limit] ops.
	files := []FileActivity{}
	idx := map[fileKey]int{}
	for rows.Next() {
		var (
			project, filePath, lastSessionID     string
			callCount, sessionCount              int
			ordinal, callIndex                   int
			sessionID, toolName, cat             string
			toolUseID                            sql.NullString
			lastActivityAt, timestamp, inputJSON sql.NullString
		)
		if err := rows.Scan(&project, &filePath, &callCount, &sessionCount, &lastActivityAt,
			&lastSessionID, &sessionID, &ordinal, &toolUseID, &callIndex,
			&toolName, &cat, &timestamp, &inputJSON); err != nil {
			return RecentFileActivityResult{}, fmt.Errorf("scanning recent file activity: %w", err)
		}
		key := fileKey{project, filePath}
		i, ok := idx[key]
		if !ok {
			files = append(files, FileActivity{
				Project:        project,
				FilePath:       filePath,
				CallCount:      callCount,
				SessionCount:   sessionCount,
				LastActivityAt: lastActivityAt.String,
				LastSessionID:  lastSessionID,
				Calls:          []FileToolCall{},
				CallsTruncated: callCount > p.MaxCallsPerFile,
			})
			i = len(files) - 1
			idx[key] = i
		}
		files[i].Calls = append(files[i].Calls, FileToolCall{
			SessionID:       sessionID,
			Ordinal:         ordinal,
			ToolUseID:       toolUseID.String,
			CallIndex:       callIndex,
			ToolName:        toolName,
			Category:        cat,
			Timestamp:       timestamp.String,
			CallFingerprint: (signals.ToolCallRow{ToolName: toolName, InputJSON: inputJSON.String}).Fingerprint(),
		})
	}
	if err := rows.Err(); err != nil {
		return RecentFileActivityResult{}, fmt.Errorf("iterating recent file activity: %w", err)
	}
	// Files are appended in page order; the has_more probe file (limit+1) is
	// last, so truncating to Limit drops it and its inlined calls.
	hasMore := len(files) > p.Limit
	if hasMore {
		files = files[:p.Limit]
	}
	return RecentFileActivityResult{Files: files, HasMore: hasMore}, nil
}

// SQLite LIKE folds only ASCII. Even an ASCII search can match a non-ASCII
// variant when the fold cycle extends past the lowercase letter (K or ſ).
func needsUnicodePathFold(r rune) bool {
	return r >= utf8.RuneSelf || unicode.SimpleFold(unicode.ToLower(r)) >= utf8.RuneSelf
}

// foldFilePath maps each simple fold cycle to its smallest rune, which
// agrees with SQLite's upper() on ASCII paths.
func foldFilePath(path string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, path)
}

func filePathSearchClause(search string, b *QueryBuilder) string {
	if b.dialect.name == "sqlite" && strings.ContainsFunc(search, needsUnicodePathFold) {
		// Keep ASCII paths in SQLite to avoid a Go callback per tool call.
		return `AND instr(CASE
      WHEN length(tc.file_path) = octet_length(tc.file_path) THEN upper(tc.file_path)
      ELSE agentsview_fold_path(tc.file_path)
    END, ` + b.Add(foldFilePath(search)) + ") > 0"
	}
	if search != "" {
		return "AND " + strings.TrimSpace(b.ContainsPredicate("tc.file_path", search))
	}
	return ""
}

// BuildRecentFileActivityQuery renders normalized parameters with the backend-owned message join.
func BuildRecentFileActivityQuery(p RecentFileActivityParams, b *QueryBuilder, messageJoin, callKey, callJoin string) string {
	return buildRecentFileActivityQuery(p, b, messageJoin, callKey, callJoin, "")
}

func fileActivityFilters(p RecentFileActivityParams, b *QueryBuilder) string {
	categoryClause := "tc.category IN ('Edit','Write')"
	if p.Category != "" {
		categoryClause = "tc.category = " + b.Add(p.Category)
	}
	projectClause := ""
	if pred := b.ProjectPredicate("s.project", p.Project, true); pred != "" {
		projectClause = "AND " + pred
	}
	return `WHERE ` + categoryClause + `
    AND tc.file_path IS NOT NULL AND tc.file_path <> ''
    AND s.deleted_at IS NULL
    ` + projectClause
}

// ResolveActivityPaths supplies mirror queries with only the path pairs that
// need rewriting. Neither mirror can call the SQLite path function.
func ResolveActivityPaths(ctx context.Context, p RecentFileActivityParams, dialect QueryDialect,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	add func(cwd, recorded, resolved string) error,
) error {
	b := NewQueryBuilder(dialect, 0)
	rows, err := query(ctx, `SELECT DISTINCT COALESCE(s.cwd, ''), tc.file_path
	  FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id
	  `+fileActivityFilters(p, b), b.Args()...)
	if err != nil {
		return fmt.Errorf("querying recorded paths: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cwd, recorded string
		if err := rows.Scan(&cwd, &recorded); err != nil {
			return err
		}
		if resolved := ResolveRecordedPath(recorded, cwd); resolved != recorded {
			if err := add(cwd, recorded, resolved); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}

// MirrorFileActivityQuery joins the mirror's resolved paths before ranking.
func MirrorFileActivityQuery(p RecentFileActivityParams, b *QueryBuilder, paths string) string {
	return buildRecentFileActivityQuery(p, b, "m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal", "tc.session_id",
		"input_tc.session_id = r.session_id AND input_tc.message_ordinal = r.ordinal AND input_tc.call_index = r.call_index", paths)
}

func buildRecentFileActivityQuery(p RecentFileActivityParams, b *QueryBuilder, messageJoin, callKey, callJoin, paths string) string {
	filters := fileActivityFilters(p, b)
	searchClause := filePathSearchClause(p.Search, b)
	limitPH, offsetPH, capPH := b.Add(p.Limit+1), b.Add(p.Offset), b.Add(p.MaxCallsPerFile)
	rowNumber, rowSuffix := "ROW_NUMBER()", ""
	countExpr := "COUNT(*) OVER (PARTITION BY tc.project, tc.file_path)"
	sessionCountExpr := "COUNT(DISTINCT session_id)"
	lastActivity, timestamp := "fp.last_activity_at", "r.timestamp"
	if b.dialect.signedWindowCounts {
		rowNumber, rowSuffix = "toInt64(row_number()", ")"
		countExpr = "toInt64(count() OVER (PARTITION BY tc.project, tc.file_path))"
		sessionCountExpr = "toInt64(uniqExact(session_id))"
	}
	if b.dialect.fileActivityTimestamp != nil {
		lastActivity, timestamp = b.dialect.fileActivityTimestamp(lastActivity), b.dialect.fileActivityTimestamp(timestamp)
	}
	filePath, pathJoin := "tc.file_path", ""
	if b.dialect.name == "sqlite" {
		filePath = "agentsview_resolve_path(tc.file_path, s.cwd)"
	} else if paths != "" {
		pathJoin = "LEFT JOIN " + paths + " ON paths.cwd = COALESCE(s.cwd, '') AND paths.recorded = tc.file_path"
		filePath = "COALESCE(NULLIF(paths.resolved, ''), tc.file_path)"
	}
	query := `
WITH activity AS (
  SELECT s.project AS project, ` + filePath + ` AS file_path,
         tc.session_id AS session_id, tc.tool_name AS tool_name,
         tc.category AS category, tc.tool_use_id AS tool_use_id,
         tc.call_index AS call_index, m.ordinal AS ordinal,
         m.timestamp AS timestamp, ` + callKey + ` AS call_key
  FROM tool_calls tc
  JOIN messages m ON ` + messageJoin + `
  JOIN sessions s ON s.id = tc.session_id
  ` + pathJoin + `
  ` + filters + `
),
ranked AS (
  SELECT tc.*,
         ` + rowNumber + ` OVER (
           PARTITION BY tc.project, tc.file_path
           ORDER BY ` + b.dialect.instant("tc.timestamp") + ` DESC NULLS LAST, tc.session_id DESC,
                    tc.ordinal DESC, tc.call_index DESC)` + rowSuffix + ` AS rn,
         ` + countExpr + ` AS call_count
  FROM activity tc
  WHERE 1 = 1 ` + searchClause + `
),
session_counts AS (
  SELECT project, file_path, ` + sessionCountExpr + ` AS session_count
  FROM ranked
  GROUP BY project, file_path
),
file_page AS (
  SELECT latest.project AS project, latest.file_path AS file_path,
         latest.call_count AS call_count, sc.session_count AS session_count,
         latest.timestamp AS last_activity_at,
         latest.session_id AS last_session_id, latest.ordinal AS last_ordinal,
         latest.call_index AS last_call_index
  FROM ranked latest
  JOIN session_counts sc ON sc.project = latest.project AND sc.file_path = latest.file_path
  WHERE latest.rn = 1
  ORDER BY ` + b.dialect.instant("last_activity_at") + ` DESC NULLS LAST, last_session_id DESC,
           last_ordinal DESC, last_call_index DESC, file_path DESC
  LIMIT ` + limitPH + ` OFFSET ` + offsetPH + `
)
SELECT fp.project, fp.file_path, fp.call_count, fp.session_count, ` + lastActivity + `,
       fp.last_session_id, r.session_id, r.ordinal, r.tool_use_id,
       r.call_index, r.tool_name, r.category, ` + timestamp + `, input_tc.input_json
FROM file_page fp
JOIN ranked r ON r.project = fp.project AND r.file_path = fp.file_path
JOIN tool_calls input_tc ON ` + callJoin + `
WHERE r.rn <= ` + capPH + `
ORDER BY ` + b.dialect.instant("fp.last_activity_at") + ` DESC NULLS LAST, fp.last_session_id DESC,
         fp.last_ordinal DESC, fp.last_call_index DESC, fp.file_path DESC,
         r.rn`
	return query
}

func fileActivityRFC3339Expr(col string) string {
	return "if(" + col + " IS NULL, NULL, concat(replaceAll(toString(" + col + "), ' ', 'T'), 'Z'))"
}
