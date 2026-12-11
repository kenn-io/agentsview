package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RecentEditsParams controls the cross-session recent-edits query.
type RecentEditsParams struct {
	Project         string // optional project filter ("" = all)
	Search          string // optional case-insensitive file_path substring ("" = all)
	Category        string // exact tool category ("" = Edit and Write)
	Limit           int    // max file groups per page
	Offset          int    // file groups to skip
	MaxEditsPerFile int    // K: inline cap of recent edits per file
}

// RecentEdit is one matching tool call inlined under its file.
type RecentEdit struct {
	SessionID string `json:"session_id"`
	Ordinal   int    `json:"ordinal"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	CallIndex int    `json:"call_index"`
	ToolName  string `json:"tool_name"`
	Category  string `json:"category"`
	Timestamp string `json:"timestamp,omitempty"`
}

// RecentEditFile is one (project, file_path) group, newest edit first.
type RecentEditFile struct {
	Project        string       `json:"project"`
	FilePath       string       `json:"file_path"`
	EditCount      int          `json:"edit_count"`
	SessionCount   int          `json:"session_count,omitzero"` // Zero means the count is unavailable.
	LastEditedAt   string       `json:"last_edited_at,omitempty"`
	LastSessionID  string       `json:"last_session_id"`
	Edits          []RecentEdit `json:"edits"`
	EditsTruncated bool         `json:"edits_truncated"`
}

// RecentEditsResult is one page of the recent-edits feed.
type RecentEditsResult struct {
	Files   []RecentEditFile `json:"files"`
	HasMore bool             `json:"has_more"`
}

// NormalizeRecentEditsParams clamps paging params; exported so PostgreSQL and
// ClickHouse share identical clamping.
func NormalizeRecentEditsParams(p RecentEditsParams) RecentEditsParams {
	p.Search = strings.TrimSpace(p.Search)
	if p.Limit <= 0 || p.Limit > 200 {
		p.Limit = 50
	}
	if p.Offset < 0 {
		p.Offset = 0
	}
	if p.MaxEditsPerFile <= 0 {
		p.MaxEditsPerFile = 20
	}
	return p
}

// RecentEdits returns files ordered by most-recent edit across all sessions,
// grouped by (project, file_path), with up to MaxEditsPerFile recent edits
// inlined per file. Trashed sessions are excluded.
func (db *DB) RecentEdits(
	ctx context.Context, p RecentEditsParams,
) (RecentEditsResult, error) {
	p = NormalizeRecentEditsParams(p)
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return RecentEditsResult{}, err
	}
	defer release()
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	query := BuildRecentEditsQuery(p, b, "m.id = tc.message_id")
	rows, err := db.getReader().QueryContext(ctx, query, b.Args()...)
	if err != nil {
		return RecentEditsResult{}, fmt.Errorf("querying recent edits: %w", err)
	}
	defer rows.Close()
	return ScanRecentEdits(rows, p)
}

// ScanRecentEdits groups the flat (file × edit) result rows into files,
// preserving row order, and applies has_more and per-file truncation. Shared
// by all three backends. Rows must be selected in this exact order: project,
// file_path, edit_count, session_count, last_edited_at, last_session_id, session_id, ordinal,
// tool_use_id, call_index, tool_name, category, timestamp.
func ScanRecentEdits(
	rows *sql.Rows, p RecentEditsParams,
) (RecentEditsResult, error) {
	p = NormalizeRecentEditsParams(p)
	type fileKey struct{ project, filePath string }
	// Non-nil from the start: the empty feed serializes as [] not null, and it
	// gives the analyzer a non-nil source for the files[i]/files[:Limit] ops.
	files := []RecentEditFile{}
	idx := map[fileKey]int{}
	for rows.Next() {
		var (
			project, filePath, lastSessionID string
			editCount, sessionCount          int
			ordinal, callIndex               int
			sessionID, toolName, cat         string
			toolUseID                        sql.NullString
			lastEditedAt, timestamp          sql.NullString
		)
		if err := rows.Scan(&project, &filePath, &editCount, &sessionCount, &lastEditedAt,
			&lastSessionID, &sessionID, &ordinal, &toolUseID, &callIndex,
			&toolName, &cat, &timestamp); err != nil {
			return RecentEditsResult{}, fmt.Errorf("scanning recent edit: %w", err)
		}
		key := fileKey{project, filePath}
		i, ok := idx[key]
		if !ok {
			files = append(files, RecentEditFile{
				Project:        project,
				FilePath:       filePath,
				EditCount:      editCount,
				SessionCount:   sessionCount,
				LastEditedAt:   lastEditedAt.String,
				LastSessionID:  lastSessionID,
				Edits:          []RecentEdit{},
				EditsTruncated: editCount > p.MaxEditsPerFile,
			})
			i = len(files) - 1
			idx[key] = i
		}
		files[i].Edits = append(files[i].Edits, RecentEdit{
			SessionID: sessionID,
			Ordinal:   ordinal,
			ToolUseID: toolUseID.String,
			CallIndex: callIndex,
			ToolName:  toolName,
			Category:  cat,
			Timestamp: timestamp.String,
		})
	}
	if err := rows.Err(); err != nil {
		return RecentEditsResult{}, fmt.Errorf("iterating recent edits: %w", err)
	}
	// Files are appended in page order; the has_more probe file (limit+1) is
	// last, so truncating to Limit drops it and its inlined edits.
	hasMore := len(files) > p.Limit
	if hasMore {
		files = files[:p.Limit]
	}
	return RecentEditsResult{Files: files, HasMore: hasMore}, nil
}

// BuildRecentEditsQuery renders normalized parameters with the backend-owned message join.
func BuildRecentEditsQuery(p RecentEditsParams, b *QueryBuilder, messageJoin string) string {
	categoryClause := "tc.category IN ('Edit','Write')"
	if p.Category != "" {
		categoryClause = "tc.category = " + b.Add(p.Category)
	}
	projectClause, searchClause := "", ""
	if p.Project != "" {
		projectClause = "AND s.project = " + b.Add(p.Project)
	}
	if p.Search != "" {
		searchClause = "AND " + strings.TrimSpace(b.ContainsPredicate("tc.file_path", p.Search))
	}
	limitPH, offsetPH, capPH := b.Add(p.Limit+1), b.Add(p.Offset), b.Add(p.MaxEditsPerFile)
	rowNumber, rowSuffix := "ROW_NUMBER()", ""
	countExpr := "COUNT(*) OVER (PARTITION BY s.project, tc.file_path)"
	sessionCountExpr := "COUNT(DISTINCT session_id)"
	lastEdited, timestamp := "fp.last_edited_at", "r.timestamp"
	if b.dialect.signedWindowCounts {
		rowNumber, rowSuffix = "toInt64(row_number()", ")"
		countExpr = "toInt64(count() OVER (PARTITION BY s.project, tc.file_path))"
		sessionCountExpr = "toInt64(uniqExact(session_id))"
	}
	if b.dialect.recentEditTimestamp != nil {
		lastEdited, timestamp = b.dialect.recentEditTimestamp(lastEdited), b.dialect.recentEditTimestamp(timestamp)
	}
	query := `
WITH ranked AS (
  SELECT s.project AS project, tc.file_path AS file_path,
         tc.session_id AS session_id, tc.tool_name AS tool_name,
         tc.category AS category, tc.tool_use_id AS tool_use_id,
         tc.call_index AS call_index, m.ordinal AS ordinal,
         m.timestamp AS timestamp,
         ` + rowNumber + ` OVER (
           PARTITION BY s.project, tc.file_path
           ORDER BY m.timestamp DESC NULLS LAST, tc.session_id DESC,
                    m.ordinal DESC, tc.call_index DESC)` + rowSuffix + ` AS rn,
         ` + countExpr + ` AS edit_count
  FROM tool_calls tc
  JOIN messages m ON ` + messageJoin + `
  JOIN sessions s ON s.id = tc.session_id
  WHERE ` + categoryClause + `
    AND tc.file_path IS NOT NULL AND tc.file_path <> ''
    AND s.deleted_at IS NULL
    ` + projectClause + `
    ` + searchClause + `
),
session_counts AS (
  SELECT project, file_path, ` + sessionCountExpr + ` AS session_count
  FROM ranked
  GROUP BY project, file_path
),
file_page AS (
  SELECT latest.project AS project, latest.file_path AS file_path,
         latest.edit_count AS edit_count, sc.session_count AS session_count,
         latest.timestamp AS last_edited_at,
         latest.session_id AS last_session_id, latest.ordinal AS last_ordinal,
         latest.call_index AS last_call_index
  FROM ranked latest
  JOIN session_counts sc ON sc.project = latest.project AND sc.file_path = latest.file_path
  WHERE latest.rn = 1
  ORDER BY last_edited_at DESC NULLS LAST, last_session_id DESC,
           last_ordinal DESC, last_call_index DESC, file_path DESC
  LIMIT ` + limitPH + ` OFFSET ` + offsetPH + `
)
SELECT fp.project, fp.file_path, fp.edit_count, fp.session_count, ` + lastEdited + `,
       fp.last_session_id, r.session_id, r.ordinal, r.tool_use_id,
       r.call_index, r.tool_name, r.category, ` + timestamp + `
FROM file_page fp
JOIN ranked r ON r.project = fp.project AND r.file_path = fp.file_path
WHERE r.rn <= ` + capPH + `
ORDER BY fp.last_edited_at DESC NULLS LAST, fp.last_session_id DESC,
         fp.last_ordinal DESC, fp.last_call_index DESC, fp.file_path DESC,
         r.rn`
	return query
}

func recentEditsRFC3339Expr(col string) string {
	return "if(" + col + " IS NULL, NULL, concat(replaceAll(toString(" + col + "), ' ', 'T'), 'Z'))"
}
