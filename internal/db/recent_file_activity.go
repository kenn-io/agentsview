package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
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
	Outcome         string `json:"outcome" enum:"completed,errored,unknown"`
	Timestamp       string `json:"timestamp,omitempty"`
	CallFingerprint string `json:"call_fingerprint" doc:"Tool name and input fingerprint a jump checks, since some agents derive tool IDs from position"`
}

// FileActivity is one (project, file_path) group, newest call first.
type FileActivity struct {
	Project                string         `json:"project"`
	FilePath               string         `json:"file_path"`
	CallCount              int            `json:"call_count"`
	SessionCount           int            `json:"session_count"`
	LastActivityAt         string         `json:"last_activity_at,omitempty"`
	LastSessionID          string         `json:"last_session_id"`
	LastOutcome            string         `json:"last_outcome" enum:"completed,errored,unknown"`
	LastCompletedAt        string         `json:"last_completed_at,omitempty"`
	LastCompletedSessionID string         `json:"last_completed_session_id,omitempty"`
	Calls                  []FileToolCall `json:"calls"`
	CallsTruncated         bool           `json:"calls_truncated"`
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
	var pairs [][5]string
	err = ResolveActivityPaths(ctx, p, SQLiteQueryDialect(), db.getReader().QueryContext, func(project, cwd, recorded, key, display string) error {
		pairs = append(pairs, [5]string{project, cwd, recorded, key, display})
		return nil
	})
	if err != nil {
		return RecentFileActivityResult{}, err
	}
	if len(pairs) == 0 {
		return RecentFileActivityResult{Files: []FileActivity{}}, nil
	}
	data, err := json.Marshal(pairs, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return RecentFileActivityResult{}, err
	}
	paths := b.Add(string(data))
	query := BuildRecentFileActivityQuery(p, b, paths)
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
// file_path, call_count, session_count, last_activity_at, last_session_id,
// last_outcome, last_completed_at, last_completed_session_id, session_id,
// ordinal, tool_use_id, call_index, tool_name, category, timestamp, outcome,
// input_json.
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
		var file FileActivity
		var call FileToolCall
		var lastActivityAt, lastCompletedAt, lastCompletedID, toolUseID, timestamp, inputJSON sql.NullString
		if err := rows.Scan(&file.Project, &file.FilePath, &file.CallCount, &file.SessionCount,
			&lastActivityAt, &file.LastSessionID, &file.LastOutcome, &lastCompletedAt, &lastCompletedID,
			&call.SessionID, &call.Ordinal, &toolUseID, &call.CallIndex, &call.ToolName, &call.Category,
			&timestamp, &call.Outcome, &inputJSON); err != nil {
			return RecentFileActivityResult{}, fmt.Errorf("scanning recent file activity: %w", err)
		}
		key := fileKey{file.Project, file.FilePath}
		i, ok := idx[key]
		if !ok {
			file.LastActivityAt = lastActivityAt.String
			file.LastCompletedAt = lastCompletedAt.String
			file.LastCompletedSessionID = lastCompletedID.String
			file.CallsTruncated = file.CallCount > p.MaxCallsPerFile
			files = append(files, file)
			i = len(files) - 1
			idx[key] = i
		}
		call.ToolUseID = toolUseID.String
		call.Timestamp = timestamp.String
		call.CallFingerprint = (signals.ToolCallRow{ToolName: call.ToolName, InputJSON: inputJSON.String}).Fingerprint()
		files[i].Calls = append(files[i].Calls, call)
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

func matchesActivityPath(display, recorded, search string) bool {
	if strings.Contains(foldFilePath(recorded), search) {
		return true
	}
	if IsWindowsAbsolutePath(display) {
		search = strings.ReplaceAll(search, `\`, "/")
	}
	return strings.Contains(foldFilePath(display), search)
}

// ResolveActivityPaths includes unchanged paths so the ranking join excludes
// new path pairs that arrived after discovery.
func ResolveActivityPaths(ctx context.Context, p RecentFileActivityParams, dialect QueryDialect,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	add func(project, cwd, recorded, resolved, display string) error,
) error {
	b := NewQueryBuilder(dialect, 0)
	rows, err := query(ctx, `SELECT DISTINCT s.project, COALESCE(s.cwd, ''), tc.file_path
	  FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id
	  `+fileActivityFilters(p, b), b.Args()...)
	if err != nil {
		return fmt.Errorf("querying recorded paths: %w", err)
	}
	defer rows.Close()
	type pair struct{ project, cwd, recorded, key, display string }
	var pairs []pair
	type fileKey struct{ project, path string }
	matched := make(map[fileKey]bool)
	search := foldFilePath(p.Search)
	for rows.Next() {
		var project, cwd, recorded string
		if err := rows.Scan(&project, &cwd, &recorded); err != nil {
			return err
		}
		key, display := recordedPathKey(recorded, cwd)
		pairs = append(pairs, pair{project, cwd, recorded, key, display})
		if matchesActivityPath(display, recorded, search) {
			matched[fileKey{project, key}] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Include every spelling of a matching file in counts and expanded calls.
	for _, path := range pairs {
		if matched[fileKey{path.project, path.key}] {
			if err := add(path.project, path.cwd, path.recorded, path.key, path.display); err != nil {
				return err
			}
		}
	}
	return nil
}

// BuildRecentFileActivityQuery ranks calls by resolved key.
func BuildRecentFileActivityQuery(p RecentFileActivityParams, b *QueryBuilder, paths string) string {
	filters := fileActivityFilters(p, b)

	// A result without a status is a normal completion for providers such
	// as Claude. An absent event must stay unknown even on ClickHouse, where
	// a LEFT JOIN can fill the missing status with an empty string.
	limitPH, offsetPH := b.Add(p.Limit+1), b.Add(p.Offset)
	failed := inPredicate("e.status", signals.FailureEventStatuses(), b)
	completed := inPredicate("e.status", append(signals.CompletedToolStatuses(), ""), b)
	patchPrefixes := []string{"apply_patch verification failed: "} // Keep in sync with friction.codexPatchFailed.
	for digit := '1'; digit <= '9'; digit++ {
		patchPrefixes = append(patchPrefixes, "Exit code: "+string(digit))
	}
	prefixTests := make([]string, 0, len(patchPrefixes))
	for _, prefix := range patchPrefixes {
		prefixTests = append(prefixTests, fmt.Sprintf("substr(e.content, 1, %d) = %s", len(prefix), b.Add(prefix)))
	}
	capPH := b.Add(p.MaxCallsPerFile)
	sessionCountExpr := "COUNT(DISTINCT session_id)"
	if b.dialect.signedWindowCounts {
		sessionCountExpr = "uniqExact(session_id)"
	}
	formatTime := func(col string) string {
		if b.dialect.fileActivityTimestamp != nil {
			return b.dialect.fileActivityTimestamp(col)
		}
		return col
	}
	messageJoin, callKey, callJoin := "m.id = tc.message_id", "tc.id", "input_tc.id = r.call_key"
	prefix, filePath := "WITH ", "tc.file_path"
	if b.dialect.name == "sqlite" {
		// Use unary + to prevent SQLite from probing tool_calls by filename alone.
		prefix = `WITH paths(project, cwd, recorded, resolved, display) AS MATERIALIZED (
  SELECT value ->> 0, value ->> 1, CAST(value ->> 2 AS TEXT), value ->> 3, value ->> 4 FROM json_each(` + paths + `)
), `
		paths, filePath = "paths", "+tc.file_path"
	} else {
		messageJoin, callKey = "m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal", "tc.session_id"
		callJoin = "input_tc.session_id = r.session_id AND input_tc.message_ordinal = r.ordinal AND input_tc.call_index = r.call_index"
	}
	// Codex can project one patch into multiple calls sharing the index-zero result.
	// Other patches have distinct IDs and results at each call index.
	// Only the first completed call has both outcome = completed and
	// completed_count = 1. Rank events only after selecting the file page.
	const byFile = "PARTITION BY project, path_key"
	newest := byFile + " ORDER BY " + b.dialect.instant("timestamp") + " DESC NULLS LAST, session_id DESC, ordinal DESC, call_index DESC"
	query := prefix + `activity AS (
  SELECT s.project AS project, paths.resolved AS path_key, paths.display AS file_path,
         tc.session_id AS session_id, s.agent AS agent, tc.tool_name AS tool_name,
         tc.category AS category, tc.tool_use_id AS tool_use_id,
         tc.call_index AS call_index, m.ordinal AS ordinal,
         m.timestamp AS timestamp, ` + callKey + ` AS call_key
  FROM tool_calls tc
  JOIN messages m ON ` + messageJoin + `
  JOIN sessions s ON s.id = tc.session_id
  INNER JOIN ` + paths + ` ON paths.project = s.project AND paths.cwd = COALESCE(s.cwd, '') AND paths.recorded = ` + filePath + `
  ` + filters + `
),
calls AS (
  SELECT tc.*,
         ` + b.dialect.SignedAggregate(`row_number() OVER (
           PARTITION BY tc.project, tc.path_key
           ORDER BY `+b.dialect.instant("tc.timestamp")+` DESC NULLS LAST, tc.session_id DESC,
                    tc.ordinal DESC, tc.call_index DESC)`) + ` AS rn,
         ` + b.dialect.SignedAggregate("COUNT(*) OVER (PARTITION BY tc.project, tc.path_key)") + ` AS call_count
  FROM activity tc
),
file_page AS (
  SELECT project, path_key, file_path, timestamp AS last_activity_at,
         session_id AS last_session_id, ordinal AS last_ordinal,
         call_index AS last_call_index
  FROM calls
  WHERE rn = 1
  ORDER BY ` + b.dialect.instant("last_activity_at") + ` DESC NULLS LAST, last_session_id DESC,
           last_ordinal DESC, last_call_index DESC, file_path DESC
  LIMIT ` + limitPH + ` OFFSET ` + offsetPH + `
),
terminal AS (
  SELECT c.project AS project, c.path_key AS path_key,
         c.session_id AS session_id, c.tool_name AS tool_name,
         c.category AS category, c.tool_use_id AS tool_use_id,
         c.call_index AS call_index, c.ordinal AS ordinal, c.timestamp AS timestamp,
         c.call_key AS call_key, c.rn AS rn, c.call_count AS call_count,
         CASE WHEN e.session_id IS NULL OR e.session_id = '' THEN 'unknown'
              WHEN ` + failed + ` THEN 'errored'
              WHEN c.agent = 'codex' AND c.tool_name = 'apply_patch' AND e.source = 'custom_tool_call_output' AND (e.status = 'completed' OR e.status = '') AND e.patch_state IN (1, 2) THEN CASE WHEN e.patch_state = 1 THEN 'errored' ELSE 'unknown' END
              WHEN ` + completed + ` THEN 'completed'
              ELSE 'unknown' END AS outcome,
         row_number() OVER (
           PARTITION BY c.session_id, c.ordinal, c.call_index
           ORDER BY CASE WHEN e.call_index = c.call_index THEN 0 ELSE 1 END, e.event_index DESC) AS event_rank
  FROM calls c
  JOIN file_page fp ON fp.project = c.project AND fp.path_key = c.path_key
  LEFT JOIN (
    SELECT e.session_id, e.tool_call_message_ordinal, e.call_index, e.tool_use_id,
           e.event_index, e.status, e.source,
           CASE WHEN e.source = 'custom_tool_call_output' THEN CASE WHEN (` + strings.Join(prefixTests, " OR ") + `) THEN 1 WHEN e.content = '' THEN 2 ELSE 0 END ELSE 0 END AS patch_state
    FROM tool_result_events e
    WHERE (e.session_id, e.tool_call_message_ordinal) IN
      (SELECT DISTINCT c.session_id, c.ordinal FROM calls c JOIN file_page fp ON fp.project = c.project AND fp.path_key = c.path_key)
  ) e ON e.session_id = c.session_id AND e.tool_call_message_ordinal = c.ordinal
    AND (e.call_index = c.call_index OR (e.call_index = 0 AND c.agent = 'codex'
      AND c.tool_name = 'apply_patch' AND c.tool_use_id <> '' AND e.tool_use_id = c.tool_use_id))
),
ranked AS (
  SELECT terminal.*,
         COUNT(CASE WHEN outcome = 'completed' THEN 1 END) OVER (` + newest + `) AS completed_count
  FROM terminal
  WHERE event_rank = 1
),
file_stats AS (
  SELECT project, path_key,
         MAX(CASE WHEN outcome = 'completed' AND completed_count = 1 THEN timestamp END) AS last_completed_at,
         MAX(CASE WHEN outcome = 'completed' AND completed_count = 1 THEN session_id END) AS last_completed_session_id,
         ` + b.dialect.SignedAggregate(sessionCountExpr) + ` AS session_count
  FROM ranked
  GROUP BY project, path_key
)
SELECT fp.project, fp.file_path, r.call_count, sc.session_count, ` + formatTime("fp.last_activity_at") + `,
       fp.last_session_id, latest.outcome, ` + formatTime("sc.last_completed_at") + `, sc.last_completed_session_id,
       r.session_id, r.ordinal, r.tool_use_id,
       r.call_index, r.tool_name, r.category, ` + formatTime("r.timestamp") + `, r.outcome, input_tc.input_json
FROM file_page fp
JOIN file_stats sc ON sc.project = fp.project AND sc.path_key = fp.path_key
JOIN ranked latest ON latest.project = fp.project AND latest.path_key = fp.path_key AND latest.rn = 1
JOIN ranked r ON r.project = fp.project AND r.path_key = fp.path_key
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
