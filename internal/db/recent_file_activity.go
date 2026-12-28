package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/signals"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/search/textmatch"
)

// RecentFileActivityParams controls the cross-session file activity query.
type RecentFileActivityParams struct {
	Project         string // optional project filter ("" = all)
	Search          string // optional file_path substring ("" = all)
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
func (db *DB) RecentFileActivity(ctx context.Context, p RecentFileActivityParams) (RecentFileActivityResult, error) {
	return db.recentFileActivity(ctx, p, nil)
}

func (db *DB) recentFileActivity(ctx context.Context, p RecentFileActivityParams, afterDiscover func()) (RecentFileActivityResult, error) {
	p = NormalizeRecentFileActivityParams(p)
	release, err := db.acquireBulkRead(ctx)
	if err != nil {
		return RecentFileActivityResult{}, err
	}
	defer release()
	tx, err := db.BeginReadTx(ctx)
	if err != nil {
		return RecentFileActivityResult{}, fmt.Errorf("starting file activity read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	dialect := SQLiteQueryDialect()
	readySQL := toolCallFilesReady
	if strings.TrimSpace(p.Project) != "" {
		readySQL = toolCallFilesProjectReady
	}
	if err := tx.QueryRowContext(ctx, "SELECT "+readySQL).Scan(&dialect.fileActivityCopy); err != nil {
		return RecentFileActivityResult{}, fmt.Errorf("checking file activity copy: %w", err)
	}
	b := NewQueryBuilder(dialect, 0)
	var pairs [][5]string
	offset, hasMore, err := ResolveActivityPaths(ctx, p, dialect, tx.QueryContext, func(project, cwd, recorded, key, display string) error {
		pairs = append(pairs, [5]string{project, cwd, recorded, key, display})
		return nil
	})
	if err != nil {
		return RecentFileActivityResult{}, err
	}
	p.Offset = offset
	if afterDiscover != nil {
		afterDiscover()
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
	rows, err := queryFileActivity(ctx, tx, query, b.Args())
	if err != nil {
		return RecentFileActivityResult{}, fmt.Errorf("querying recent file activity: %w", err)
	}
	defer rows.Close()
	return ScanRecentFileActivity(rows, p, hasMore)
}

// Older five-column metadata indexes cover file activity, which reads ordinal
// but not source_subtype.
const metadataIndexHasOrdinalSQL = `SELECT EXISTS (
	SELECT 1 FROM pragma_index_info('idx_messages_analytics_metadata') WHERE name = 'ordinal')`

// queryFileActivity forces the metadata index only when it covers the query.
func queryFileActivity(ctx context.Context, querier sessionExportQuerier, q string, args []any) (*sql.Rows, error) {
	var covered bool
	if err := querier.QueryRowContext(ctx, metadataIndexHasOrdinalSQL).Scan(&covered); err != nil {
		return nil, err
	}
	if !covered {
		q = strings.Replace(q, analyticsMetadataHint, "", 1)
	}
	return queryAnalyticsTools(ctx, querier, q, args)
}

// ScanRecentFileActivity groups the matching tool calls into files,
// preserving row order, and applies has_more and per-file truncation. Shared
// by all three backends. Rows must be selected in this exact order: project,
// file_path, call_count, session_count, last_activity_at, last_session_id, session_id, ordinal,
// tool_use_id, call_index, tool_name, category, timestamp, input_json.
func ScanRecentFileActivity(
	rows *sql.Rows, p RecentFileActivityParams, hasMore bool,
) (RecentFileActivityResult, error) {
	p = NormalizeRecentFileActivityParams(p)
	type fileKey struct{ project, filePath string }
	// Serialize the empty feed as [] instead of null.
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
	return strings.Map(stringutil.FoldRune, path)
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

func fileActivityCategoryClause(alias string, p RecentFileActivityParams, b *QueryBuilder) string {
	if p.Category != "" {
		return alias + ".category = " + b.Add(p.Category)
	}
	return alias + ".category IN ('Edit','Write')"
}

func fileActivityFilters(p RecentFileActivityParams, b *QueryBuilder) string {
	categoryClause := fileActivityCategoryClause("tc", p, b)
	projectClause := ""
	if pred := b.ProjectPredicate("s.project", p.Project, true); pred != "" {
		projectClause = "AND " + pred
	}
	return `WHERE ` + categoryClause + `
    AND tc.file_path <> ''
    AND s.deleted_at IS NULL
    ` + projectClause
}

func matchesActivityPath(display, recorded, search string, fold func(string) string) bool {
	if strings.Contains(fold(recorded), search) {
		return true
	}
	if IsWindowsAbsolutePath(display) {
		search = strings.ReplaceAll(search, `\`, "/")
	}
	return strings.Contains(fold(display), search)
}

// Keep the category scan outside the session and path lookups.
const fileActivityCopyFrom = `tool_call_files tc CROSS JOIN sessions s INDEXED BY idx_sessions_file_activity ON s.id = tc.session_id`

const toolCallFilesProjectReady = `(` + toolCallFilesReady + `
    AND EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_tool_calls_session_category'))`

func fileActivityCopyFromAndFilters(p RecentFileActivityParams, b *QueryBuilder) (from, filters string) {
	if strings.TrimSpace(p.Project) != "" {
		from = `sessions s
  CROSS JOIN tool_calls tc_idx INDEXED BY idx_tool_calls_session_category
    ON tc_idx.session_id = s.id AND ` + fileActivityCategoryClause("tc_idx", p, b) + `
  CROSS JOIN tool_call_files tc
    ON tc.tool_call_id = tc_idx.id`
		projectClause := ""
		if pred := b.ProjectPredicate("s.project", p.Project, true); pred != "" {
			projectClause = "AND " + pred
		}
		filters = `WHERE tc.file_path <> ''
    AND s.deleted_at IS NULL
    ` + projectClause
		return from, filters
	}
	return fileActivityCopyFrom, fileActivityFilters(p, b)
}

const fileActivityServerJoins = ` tc
  JOIN messages m ON m.session_id = tc.session_id AND m.ordinal = tc.message_ordinal
  JOIN sessions s ON s.id = tc.session_id`

// ResolveActivityPaths emits all spellings of each matching file that can
// appear on the requested page. It returns the offset within those files and
// whether more files matched, even if a session disappears before ranking.
func ResolveActivityPaths(ctx context.Context, p RecentFileActivityParams, dialect QueryDialect,
	query func(context.Context, string, ...any) (*sql.Rows, error),
	add func(project, cwd, recorded, resolved, display string) error,
) (int, bool, error) {
	b := NewQueryBuilder(dialect, 0)
	var sqlText string
	switch {
	case dialect.fileActivityCopy:
		from, filters := fileActivityCopyFromAndFilters(p, b)
		sqlText = "SELECT s.project, COALESCE(s.cwd, ''), tc.file_path, COALESCE(MAX(" + dialect.instant("tc.timestamp") + "), '') FROM " + from + " " + filters + " GROUP BY 1, 2, 3"
	case dialect.name == "sqlite":
		sqlText = "SELECT DISTINCT s.project, COALESCE(s.cwd, ''), tc.file_path FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id " + fileActivityFilters(p, b)
	case dialect.name == "clickhouse":
		sqlText = "SELECT s.project, COALESCE(s.cwd, ''), tc.file_path, row_number() OVER (ORDER BY max(tuple(isNotNull(m.timestamp), m.timestamp, tc.session_id, m.ordinal, tc.call_index))) FROM tool_calls" + fileActivityServerJoins + " " + fileActivityFilters(p, b) + " GROUP BY 1, 2, 3"
	default:
		// Use the server's session ordering even when every timestamp is missing.
		sqlText = `SELECT project, cwd, file_path, MAX(position) FROM (
		  SELECT s.project AS project, COALESCE(s.cwd, '') AS cwd, tc.file_path AS file_path,
		         ROW_NUMBER() OVER (ORDER BY m.timestamp ASC NULLS FIRST, tc.session_id, m.ordinal, tc.call_index) AS position
		  FROM tool_calls` + fileActivityServerJoins + " " + fileActivityFilters(p, b) + `
		) calls GROUP BY 1, 2, 3`
	}
	rows, err := query(ctx, sqlText, b.Args()...)
	if err != nil {
		return 0, false, fmt.Errorf("querying recorded paths: %w", err)
	}
	defer rows.Close()
	type pair struct{ project, cwd, recorded, key, display string }
	var pairs []pair
	type fileKey struct{ project, path string }
	matched, fileNewest := make(map[fileKey]bool), make(map[fileKey]string)
	// Local archives follow textmatch's rule; the mirrors ignore letter case only.
	fold := foldFilePath
	if dialect.name == "sqlite" {
		fold = textmatch.Fold
	}
	search := fold(p.Search)
	for rows.Next() {
		var project, cwd, recorded, newest string
		if dialect.fileActivityCopy {
			err = rows.Scan(&project, &cwd, &recorded, &newest)
		} else if dialect.name != "sqlite" {
			var position int64
			err = rows.Scan(&project, &cwd, &recorded, &position)
			newest = fmt.Sprintf("%019d", position)
		} else {
			err = rows.Scan(&project, &cwd, &recorded)
		}
		if err != nil {
			return 0, false, err
		}
		key, display := recordedPathKey(recorded, cwd)
		fk := fileKey{project, key}
		pairs = append(pairs, pair{project, cwd, recorded, key, display})
		fileNewest[fk] = max(fileNewest[fk], newest)
		if matchesActivityPath(display, recorded, search, fold) {
			matched[fk] = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	if p.Offset >= len(matched) {
		return 0, false, nil
	}
	times := make([]string, 0, len(matched))
	for fk := range matched {
		times = append(times, fileNewest[fk])
	}
	slices.Sort(times)
	slices.Reverse(times)
	newest := times[p.Offset]
	oldest := times[min(p.Offset+p.Limit, len(times))-1]
	hasMore := p.Offset < len(matched)-p.Limit
	// Leave ties at the start of the page for SQL to order.
	offset := p.Offset - slices.Index(times, newest)
	// Include every spelling of a matching file in counts and expanded calls.
	for _, path := range pairs {
		if fk := (fileKey{path.project, path.key}); matched[fk] && fileNewest[fk] >= oldest && fileNewest[fk] <= newest {
			if err := add(path.project, path.cwd, path.recorded, path.key, path.display); err != nil {
				return 0, false, err
			}
		}
	}
	return offset, hasMore, nil
}

// BuildRecentFileActivityQuery ranks calls by resolved key.
func BuildRecentFileActivityQuery(p RecentFileActivityParams, b *QueryBuilder, paths string) string {
	rowNumber, rowSuffix := "ROW_NUMBER()", ""
	countExpr, sessionCountExpr := "COUNT(*)", "COUNT(DISTINCT session_id)"
	lastActivity, timestamp := "fp.last_activity_at", "r.timestamp"
	if b.dialect.signedWindowCounts {
		rowNumber, rowSuffix = "toInt64(row_number()", ")"
		countExpr, sessionCountExpr = "toInt64(count())", "toInt64(uniqExact(session_id))"
	}
	if b.dialect.fileActivityTimestamp != nil {
		lastActivity, timestamp = b.dialect.fileActivityTimestamp(lastActivity), b.dialect.fileActivityTimestamp(timestamp)
	}
	from := "tool_calls tc JOIN sessions s ON s.id = tc.session_id"
	var filters string
	message, pathJoin, afterPaths := "m", "INNER JOIN", ""
	inputs, callKey, callJoin := "tool_calls", "tc.id", "input_tc.id = r.call_key"
	prefix, filePath := "WITH ", "tc.file_path"
	if b.dialect.name == "sqlite" {
		// Use unary + to prevent SQLite from probing tool_calls by filename alone.
		prefix = `WITH paths(project, cwd, recorded, resolved, display) AS MATERIALIZED (
  SELECT CAST(value ->> 0 AS TEXT), value ->> 1, CAST(value ->> 2 AS TEXT), value ->> 3, value ->> 4 FROM json_each(` + paths + `)
), `
		paths, filePath = "paths", "+tc.file_path"
		if b.dialect.fileActivityCopy {
			from, filters = fileActivityCopyFromAndFilters(p, b)
			message, callKey, pathJoin = "tc", "tc.tool_call_id", "CROSS JOIN"
		} else {
			filters = fileActivityFilters(p, b)
			// Probe message metadata only after filtering paths.
			afterPaths = "\n  CROSS JOIN messages m" + analyticsMetadataHint + " ON m.session_id = tc.session_id AND m.id = tc.message_id"
		}
	} else {
		calls := "tool_calls"
		if b.dialect.name == "postgres" {
			// OFFSET 0 stops PostgreSQL from pairing every session with every listed file.
			calls = "(SELECT * FROM tool_calls WHERE file_path IN (SELECT recorded FROM " + paths + ") OFFSET 0)"
		}
		from = calls + fileActivityServerJoins
		filters = fileActivityFilters(p, b)
		callKey = "tc.session_id"
		callJoin = "input_tc.session_id = r.session_id AND input_tc.message_ordinal = r.ordinal AND input_tc.call_index = r.call_index"
	}
	limitPH, offsetPH := b.Add(p.Limit), b.Add(p.Offset)
	if b.dialect.name == "clickhouse" {
		inputs = "(SELECT * FROM tool_calls WHERE (session_id, message_ordinal, call_index) IN (SELECT session_id, ordinal, call_index FROM ranked WHERE rn <= " + b.Add(p.MaxCallsPerFile) + "))"
	}
	return prefix + `activity AS (
  SELECT s.project AS project, paths.resolved AS path_key, paths.display AS file_path,
         tc.session_id AS session_id, tc.tool_name AS tool_name,
         tc.category AS category, tc.tool_use_id AS tool_use_id,
         tc.call_index AS call_index, ` + message + `.ordinal AS ordinal,
         ` + message + `.timestamp AS timestamp, ` + callKey + ` AS call_key
  FROM ` + from + `
  ` + pathJoin + " " + paths + ` ON paths.project = s.project AND paths.cwd = COALESCE(s.cwd, '') AND paths.recorded = ` + filePath + afterPaths + `
  ` + filters + `
),
ranked AS (
  SELECT tc.*,
         ` + rowNumber + ` OVER (
           PARTITION BY tc.project, tc.path_key
           ORDER BY ` + b.dialect.instant("tc.timestamp") + ` DESC NULLS LAST, tc.session_id DESC,
                    tc.ordinal DESC, tc.call_index DESC)` + rowSuffix + ` AS rn
  FROM activity tc
),
file_page AS (
  SELECT project, path_key,
         MAX(CASE WHEN rn = 1 THEN file_path ELSE '' END) AS file_path,
         MAX(CASE WHEN rn = 1 THEN timestamp END) AS last_activity_at,
         MAX(CASE WHEN rn = 1 THEN session_id ELSE '' END) AS last_session_id,
         MAX(CASE WHEN rn = 1 THEN ordinal ELSE 0 END) AS last_ordinal,
         MAX(CASE WHEN rn = 1 THEN call_index ELSE 0 END) AS last_call_index,
         ` + countExpr + ` AS call_count, ` + sessionCountExpr + ` AS session_count
  FROM ranked
  GROUP BY project, path_key
  ORDER BY ` + b.dialect.instant("last_activity_at") + ` DESC NULLS LAST, last_session_id DESC,
           last_ordinal DESC, last_call_index DESC, file_path DESC
  LIMIT ` + limitPH + ` OFFSET ` + offsetPH + `
)
SELECT fp.project, fp.file_path, fp.call_count, fp.session_count, ` + lastActivity + `,
       fp.last_session_id, r.session_id, r.ordinal, r.tool_use_id,
       r.call_index, r.tool_name, r.category, ` + timestamp + `, input_tc.input_json
FROM file_page fp
JOIN ranked r ON r.project = fp.project AND r.path_key = fp.path_key
JOIN ` + inputs + ` input_tc ON ` + callJoin + `
WHERE r.rn <= ` + b.Add(p.MaxCallsPerFile) + `
ORDER BY ` + b.dialect.instant("fp.last_activity_at") + ` DESC NULLS LAST, fp.last_session_id DESC,
         fp.last_ordinal DESC, fp.last_call_index DESC, fp.file_path DESC,
         r.rn`
}

func fileActivityRFC3339Expr(col string) string {
	return "if(" + col + " IS NULL, NULL, concat(replaceAll(toString(" + col + "), ' ', 'T'), 'Z'))"
}
