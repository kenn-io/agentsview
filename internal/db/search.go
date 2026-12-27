package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/textcut"

	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/searchtext"
)

const (
	DefaultSearchLimit = 50
	MaxSearchLimit     = 500
	snippetMaxBytes    = 512
)

// recencySearchSessionLimit is a variable so tests can fill it with a few sessions.
var recencySearchSessionLimit = MaxSearchLimit + 1

// recencyWalkSessions and recencyWalkMaxMessages cap the sessions and messages
// a newest-first search reads before it ranks every match in the archive. A
// word in 1 of 24 sessions needs about 750 sessions to fill a page. Message ids
// interleave across sessions, so each attempt may also step through every match
// id between its oldest and newest message, without reading the other sessions'
// messages. They are variables so tests can shrink them.
var (
	recencyWalkSessions    = 8 * (MaxSearchLimit + 1)
	recencyWalkMaxMessages = 200_000
)

// SystemMsgPrefixes lists non-goal content prefixes that identify
// system-injected user messages. These are excluded from search results even
// when the is_system column has not been backfilled (e.g. Claude sessions
// parsed before schema version 2). Keep in sync with the frontend list in
// frontend/src/lib/utils/messages.ts.
var SystemMsgPrefixes = []string{
	"This session is being continued",
	"[Request interrupted",
	"<task-notification>",
	"<command-message>",
	"<command-name>",
	"<local-command-",
	"Stop hook feedback:",
}

const (
	systemReminderOpenTag  = "<system-reminder>"
	systemReminderCloseTag = "</system-reminder>"
)

const (
	legacyGoalContextPrefix        = "<goal_context>"
	codexInternalContextTagPrefix  = "<codex_internal_context"
	goalContextSourceAttr          = `source="goal"`
	goalContextSourceAttrSQLPrefix = ` source="goal"`
)

var goalContextSourceAttrRe = regexp.MustCompile(`(?:^|\s)` +
	regexp.QuoteMeta(goalContextSourceAttr) + `(?:\s|/|$)`)

var goalContextWhitespace = strings.NewReplacer("\t", " ", "\n", " ", "\v", " ", "\f", " ", "\r", " ")

// IsGoalContextPrefixed reports whether a user-role message is a legacy
// Codex /goal continuation wrapper that may already be stored in older
// archives or read-only stores.
func IsGoalContextPrefixed(content, role string) bool {
	return goalContextPrefixed(content, role, goalContextSourceAttrRe.MatchString)
}

func goalContextPrefixed(content, role string, attrMatch func(string) bool) bool {
	if role != "user" {
		return false
	}
	trimmed := strings.TrimLeft(content, systemPrefixTrimCutset)
	if strings.HasPrefix(trimmed, legacyGoalContextPrefix) {
		return true
	}
	if strings.HasPrefix(trimmed, codexInternalContextTagPrefix) {
		openTag, _, ok := strings.Cut(trimmed, ">")
		return ok && attrMatch(openTag)
	}
	return false
}

// sqlGoalContextPrefixed is the goal-tag rule the SQL classifiers apply: the
// open tag must contain source="goal" followed by whitespace, ">", or "/>".
func sqlGoalContextPrefixed(content, role string) bool {
	return goalContextPrefixed(content, role, func(openTag string) bool {
		openTag = goalContextWhitespace.Replace(openTag + ">")
		return strings.Contains(openTag, goalContextSourceAttrSQLPrefix+" ") ||
			strings.Contains(openTag, goalContextSourceAttrSQLPrefix+">") ||
			strings.Contains(openTag, goalContextSourceAttrSQLPrefix+"/>")
	})
}

type systemPrefixSQLDialect int

const (
	systemPrefixSQLite systemPrefixSQLDialect = iota
	systemPrefixPostgres
)

// SystemPrefixSQL returns a SQL clause that excludes user messages
// matching any system prefix. The column alias for content must be passed
// (e.g. "m.content" or "m2.content"). Uses case-sensitive substr and
// position checks instead of LIKE, which is case-insensitive on SQLite.
func SystemPrefixSQL(contentCol, roleCol string) string {
	return systemPrefixSQL(contentCol, roleCol, systemPrefixSQLite, true)
}

// PostgresSystemPrefixSQL is the PostgreSQL form of SystemPrefixSQL.
func PostgresSystemPrefixSQL(contentCol, roleCol string) string {
	return systemPrefixSQL(contentCol, roleCol, systemPrefixPostgres, true)
}

// PostgresLatin1SearchSQL removes trim characters a LATIN1 database cannot store.
func PostgresLatin1SearchSQL(query string) string {
	return strings.ReplaceAll(query, "'"+systemPrefixTrimCutset+"'", "' \t\n\v\f\r\u0085\u00a0'")
}

// PostgresSystemPrefixSQLWithoutGuard avoids guard overhead on small candidate sets.
func PostgresSystemPrefixSQLWithoutGuard(contentCol, roleCol string) string {
	return systemPrefixSQL(contentCol, roleCol, systemPrefixPostgres, false)
}

func systemPrefixSQL(
	contentCol, roleCol string, dialect systemPrefixSQLDialect, firstCharGuard bool,
) string {
	// LTRIM strips the same whitespace as Go's strings.TrimSpace,
	// JS .trim(), and the parser's isSystem helpers: ASCII whitespace,
	// BOM (U+FEFF), and Unicode
	// spaces (U+0085, U+00A0, U+1680, U+2000–U+200A, U+2028,
	// U+2029, U+202F, U+205F, U+3000). SQLite and PostgreSQL
	// handle multi-byte UTF-8 characters in the trim set correctly.
	trimmed := systemPrefixSQLTrimmed(contentCol)
	parts := make([]string, 0, len(SystemMsgPrefixes)+1)
	for _, p := range SystemMsgPrefixes {
		parts = append(parts, fmt.Sprintf(
			"substr(%s, 1, %d) = '%s'", trimmed, len(p), p,
		))
	}
	parts = append(parts, systemReminderTerminalSQL(trimmed, dialect))
	parts = append(parts, goalContextPrefixSQL(trimmed, dialect))
	guard := ""
	if firstCharGuard {
		guard = systemPrefixFirstCPGuardSQL(contentCol, dialect) + " AND "
	}
	return "NOT (" + roleCol + " = 'user' AND " + guard + "(" +
		strings.Join(parts, " OR ") + "))"
}

// systemPrefixFirstCPGuardSQL builds a cheap prefilter implied by every
// prefix branch of systemPrefixSQL: for any branch to match, the raw
// content's first code point must be a trimmable whitespace character or the
// first character of one of the known prefixes. unicode() returns the first
// code point as an integer (NULL for empty content, COALESCEd to 0, which is
// never in the set), so rows with ordinary content skip the repeated
// LTRIM/prefix chain after one integer IN test. The guard is AND'ed inside
// the NOT(...), so a false guard reproduces exactly the all-branches-false
// result. PostgreSQL in SQL_ASCII treats the trim set as bytes, so its guard
// also includes every byte of the UTF-8 trim set.
func systemPrefixFirstCPGuardSQL(contentCol string, dialect systemPrefixSQLDialect) string {
	seen := make(map[rune]bool)
	var cps []int
	add := func(r rune) {
		if !seen[r] {
			seen[r] = true
			cps = append(cps, int(r))
		}
	}
	for _, p := range SystemMsgPrefixes {
		add([]rune(p)[0])
	}
	add([]rune(legacyGoalContextPrefix)[0])
	add([]rune(codexInternalContextTagPrefix)[0])
	for _, r := range systemPrefixTrimCutset {
		add(r)
	}
	if dialect == systemPrefixPostgres {
		for _, b := range []byte(systemPrefixTrimCutset) {
			add(rune(b))
		}
	}
	sort.Ints(cps)
	items := make([]string, len(cps))
	for i, cp := range cps {
		items[i] = strconv.Itoa(cp)
	}
	first := "unicode(" + contentCol + ")"
	if dialect == systemPrefixPostgres {
		first = "ascii(NULLIF(substr(" + contentCol + ", 1, 1), ''))"
	}
	return "COALESCE(" + first + ", 0) IN (" +
		strings.Join(items, ", ") + ")"
}

func systemPrefixSQLTrimmed(contentCol string) string {
	return "LTRIM(" + contentCol + ", ' \t\n\v\f\r" +
		"\u0085\u00A0\u1680" +
		"\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A" +
		"\u2028\u2029\u202F\u205F\u3000\uFEFF')"
}

func systemReminderTerminalSQL(
	trimmed string, dialect systemPrefixSQLDialect,
) string {
	closePos := sqlPosition(dialect, systemReminderCloseTag, "rest")
	next := systemPrefixSQLTrimmed(fmt.Sprintf(
		"substr(rest, (%s) + %d)", closePos, len(systemReminderCloseTag),
	))
	terminal := fmt.Sprintf(
		"(substr(rest, 1, %d) <> '%s' OR %s = 0)",
		len(systemReminderOpenTag), systemReminderOpenTag, closePos,
	)
	classification := terminalRemainderSQL("rest", dialect)
	seedReminder := fmt.Sprintf(
		"substr(%s, 1, %d) = '%s'",
		trimmed, len(systemReminderOpenTag), systemReminderOpenTag,
	)
	prefix := "(" + seedReminder + " AND "
	suffix := ")"
	if dialect == systemPrefixPostgres {
		prefix = "(CASE WHEN " + seedReminder + " THEN "
		suffix = " ELSE FALSE END)"
	}
	return fmt.Sprintf(`%sEXISTS (WITH RECURSIVE reminder_remainder(rest) AS (
SELECT %s
UNION ALL
SELECT %s FROM reminder_remainder
WHERE substr(rest, 1, %d) = '%s' AND %s > 0
)
SELECT 1 FROM reminder_remainder
WHERE %s AND (rest = '' OR %s)
LIMIT 1)%s`, prefix, trimmed, next,
		len(systemReminderOpenTag), systemReminderOpenTag, closePos,
		terminal, classification, suffix)
}

func terminalRemainderSQL(content string, dialect systemPrefixSQLDialect) string {
	parts := make([]string, 0, len(SystemMsgPrefixes)+1)
	for _, p := range SystemMsgPrefixes {
		parts = append(parts, fmt.Sprintf(
			"substr(%s, 1, %d) = '%s'", content, len(p), p,
		))
	}
	parts = append(parts, goalContextPrefixSQL(content, dialect))
	return strings.Join(parts, " OR ")
}

func goalContextPrefixSQL(trimmed string, dialect systemPrefixSQLDialect) string {
	legacy := fmt.Sprintf("substr(%s, 1, %d) = '%s'",
		trimmed, len(legacyGoalContextPrefix), legacyGoalContextPrefix)
	current := fmt.Sprintf(
		"(substr(%[1]s, 1, %[2]d) = '%[3]s' AND %[4]s)",
		trimmed, len(codexInternalContextTagPrefix),
		codexInternalContextTagPrefix,
		goalContextSourceAttrSQL(openingTagSQL(trimmed, dialect), dialect),
	)
	return "(" + legacy + " OR " + current + ")"
}

func openingTagSQL(trimmed string, dialect systemPrefixSQLDialect) string {
	return fmt.Sprintf("substr(%s, 1, %s)",
		trimmed, sqlPosition(dialect, ">", trimmed))
}

func goalContextSourceAttrSQL(
	openTag string, dialect systemPrefixSQLDialect,
) string {
	normalized := openTag
	for _, ws := range []string{"\t", "\n", "\v", "\f", "\r"} {
		normalized = fmt.Sprintf("replace(%s, '%s', ' ')", normalized, ws)
	}
	checks := []string{
		sqlContains(dialect, normalized, goalContextSourceAttrSQLPrefix+" "),
		sqlContains(dialect, normalized, goalContextSourceAttrSQLPrefix+">"),
		sqlContains(dialect, normalized, goalContextSourceAttrSQLPrefix+"/>"),
	}
	return "(" + strings.Join(checks, " OR ") + ")"
}

func sqlContains(
	dialect systemPrefixSQLDialect, haystack, needle string,
) string {
	return sqlPosition(dialect, needle, haystack) + " > 0"
}

func sqlPosition(
	dialect systemPrefixSQLDialect, needle, haystack string,
) string {
	quotedNeedle := "'" + needle + "'"
	if dialect == systemPrefixPostgres {
		return fmt.Sprintf("POSITION(%s IN %s)", quotedNeedle, haystack)
	}
	return fmt.Sprintf("instr(%s, %s)", haystack, quotedNeedle)
}

// systemPrefixTrimCutset is the leading-whitespace set SystemPrefixSQL's
// LTRIM strips: ASCII whitespace, BOM, and the Unicode spaces. Kept
// identical so the Go and SQL system-prefix checks agree.
const systemPrefixTrimCutset = " \t\n\v\f\r" +
	"\u0085\u00A0\u1680" +
	"\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A" +
	"\u2028\u2029\u202F\u205F\u3000\uFEFF"

// IsSystemPrefixed reports whether a user-role message is a system-injected
// message identified by a SystemMsgPrefixes prefix. It is the Go equivalent
// of SystemPrefixSQL for callers that filter in Go rather than SQL: only
// user-role messages match, and leading whitespace is trimmed with the same
// cutset before the case-sensitive prefix comparison.
func IsSystemPrefixed(content, role string) bool {
	return systemPrefixed(content, role, IsGoalContextPrefixed)
}

// sqlSystemPrefixed is IsSystemPrefixed with the SQL classifiers' goal-tag
// rule. SystemPrefixRulesVersion fingerprints it.
func sqlSystemPrefixed(content, role string) bool {
	return systemPrefixed(content, role, sqlGoalContextPrefixed)
}

func systemPrefixed(content, role string, goal func(string, string) bool) bool {
	if role != "user" {
		return false
	}
	trimmed := strings.TrimLeft(content, systemPrefixTrimCutset)
	remainder, stripped := stripLeadingSystemReminderBlocks(trimmed)
	if stripped {
		if remainder == "" {
			return true
		}
		trimmed = remainder
	}
	if goal(trimmed, role) {
		return true
	}
	for _, p := range SystemMsgPrefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

func stripLeadingSystemReminderBlocks(content string) (string, bool) {
	rest := strings.TrimLeft(content, systemPrefixTrimCutset)
	stripped := false
	for strings.HasPrefix(rest, systemReminderOpenTag) {
		closeIdx := strings.Index(rest, systemReminderCloseTag)
		if closeIdx < 0 {
			return "", false
		}
		rest = strings.TrimLeft(
			rest[closeIdx+len(systemReminderCloseTag):],
			systemPrefixTrimCutset,
		)
		stripped = true
	}
	return rest, stripped
}

// SearchResult holds a session-level match with the best-ranked snippet.
type SearchResult struct {
	// WebURL is a client-derived browser link, never persisted.
	WebURL         string   `json:"web_url,omitempty"`
	SessionID      string   `json:"session_id"`
	Project        string   `json:"project"`
	Agent          string   `json:"agent"`
	Machine        string   `json:"machine"`
	SourceMachines []string `json:"source_machines,omitempty" doc:"Contributing hosted device machine IDs; omitted for sessions without hosted provenance."`
	Name           string   `json:"name"`
	Ordinal        int      `json:"ordinal"`
	SessionEndedAt string   `json:"session_ended_at"`
	Snippet        string   `json:"snippet"`
	Rank           float64  `json:"rank"`
}

// SearchFilter specifies search parameters.
type SearchFilter struct {
	DateFrom string
	DateTo   string
	Timezone string
	Query    string
	Project  string
	Sort     string // "relevance" (default) or "recency"
	Cursor   int    // offset for pagination
	Limit    int
}

// SearchSessionPredicates scopes message, image, and session name matches.
func (b *QueryBuilder) SearchSessionPredicates(f SearchFilter, prefix string) []string {
	var preds []string
	if pred := b.ProjectPredicate(prefix+"project", f.Project, true); pred != "" {
		preds = append(preds, pred)
	}
	return append(preds, b.SessionDateRangePredicates(f.DateFrom, f.DateTo, f.Timezone, func(col string) string { return prefix + col })...)
}

// Slot identifies an exact search selection.
func (f SearchFilter) Slot() string { return fmt.Sprintf("%#v", f) }

// SearchPage holds paginated search results.
type SearchPage struct {
	Results    []SearchResult `json:"results"`
	NextCursor int            `json:"next_cursor,omitempty"`
}

// hasFTSColumnFilter reports whether query contains a colon outside FTS quotes.
func hasFTSColumnFilter(query string) bool {
	quoted := false
	for i := 0; i < len(query); i++ {
		switch query[i] {
		case '"':
			if quoted && i+1 < len(query) && query[i+1] == '"' {
				i++
				continue
			}
			quoted = !quoted
		case ':':
			if !quoted {
				return true
			}
		}
	}
	return false
}

// Search performs FTS5 full-text search across messages, grouped by session,
// plus a LIKE-based search on session display names and first messages.
//
// Results come from three branches joined with UNION ALL:
//
//  1. FTS branch — message content matches. ROW_NUMBER() picks the single
//     best-ranked message per session (rank ASC, ordinal ASC, rowid ASC),
//     within the first tier when a broad relevance search sets one.
//     After pagination, a rowid lookup with MATCH builds each snippet without
//     segment duplicates. Ordinal is the matched message's ordinal (≥ 0).
//
//  2. Image branch — OCR text matches; a session keeps whichever of its best
//     message and best image ranks better (message wins ties).
//
//  3. Name branch — display_name / first_message LIKE matches that are NOT
//     already covered by the FTS or image branches. Ordinal is -1 (no
//     specific message to navigate to).
func (db *DB) Search(
	ctx context.Context, f SearchFilter,
) (SearchPage, error) {
	if f.Limit <= 0 || f.Limit > MaxSearchLimit {
		f.Limit = DefaultSearchLimit
	}
	cjk := containsCJK(f.Query) && db.HasCJKFTS(ctx)
	if db.readOnly || (!cjk && db.searchIndexRepairPending.Load() && containsCJK(f.Query)) {
		return db.search(ctx, f, cjk)
	}
	key := fmt.Sprintf("%s|%t", f.Slot(), cjk)
	if !cjk && lexical.ContainsUnspaced(f.Query) {
		key += "|literal"
	}
	version := db.searchVersion(ctx, cjk)
	if version == "" {
		return db.search(ctx, f, cjk)
	}
	db.trendsPartsDisk()
	return db.searchKept.DoChecked(ctx, key, version, func(ctx context.Context) (SearchPage, bool, error) {
		return kept.LoadJSON(&db.trendsDisk, "search|"+key, version, func() bool {
			return db.searchVersion(ctx, cjk) == version
		}, func() (SearchPage, error) {
			if db.afterSearchRead != nil {
				db.afterSearchRead()
			}
			return db.search(ctx, f, cjk)
		})
	})
}

func searchRecencyCandidates(
	ctx context.Context, tx *sql.Tx, f SearchFilter, required, size int,
) (ids []string, messageCounts []int, err error) {
	if required <= 0 || required > recencySearchSessionLimit {
		return nil, nil, nil
	}
	sessionWhere := []string{"s.deleted_at IS NULL"}
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	sessionWhere = append(sessionWhere, b.SearchSessionPredicates(f, "s.")...)
	sessionArgs := b.Args()
	querySQL := fmt.Sprintf(`SELECT s.id, s.message_count FROM sessions s WHERE %s ORDER BY julianday(COALESCE(s.ended_at, s.started_at)) DESC, s.id ASC LIMIT %d`, strings.Join(sessionWhere, " AND "), size)
	rows, err := tx.QueryContext(ctx, querySQL, sessionArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("finding recent search candidates: %w", err)
	}
	defer rows.Close()
	ids = make([]string, 0, required)
	messageCounts = make([]int, 0, required)
	for rows.Next() {
		var id string
		var messages int
		if err := rows.Scan(&id, &messages); err != nil {
			return nil, nil, fmt.Errorf("scanning recent search candidate: %w", err)
		}
		ids = append(ids, id)
		messageCounts = append(messageCounts, messages)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading recent search candidates: %w", err)
	}
	return ids, messageCounts, nil
}

func (db *DB) searchVersion(ctx context.Context, cjk bool) string {
	var id, token string
	err := db.getReader().QueryRowContext(ctx, `SELECT
		(SELECT value FROM archive_metadata WHERE key = ?),
		(SELECT value FROM archive_metadata WHERE key = 'search_history_token')`,
		archiveMetadataDatabaseIDKey,
	).Scan(&id, &token)
	if err != nil || strings.TrimSpace(id) == "" || token == "" {
		return ""
	}
	fingerprint := ""
	if cjk {
		fingerprint = simpleFTSRuntimeConfig.fingerprint
	}
	return fmt.Sprintf("rank-v4|%s|%s|%s", id, token, fingerprint)
}

// Private FTS delimiters have the same byte lengths as their rendered tags.
const snippetOpen, snippetClose = "\xffmark>", "\xff/mark>"

var snippetMarkup = strings.NewReplacer(snippetOpen, "<mark>", snippetClose, "</mark>")

// snippetPassage is the text a snippet shows after its anchoring mark.
const snippetPassage = snippetMaxBytes - 2*ContentSnippetRadius

// markSnippet wraps every match of query's terms in body with the snippet
// delimiters and returns the offset of the mark to center on. indexed returns
// the text FTS5 matches in body for one operand, which find locates.
func markSnippet(body, phrase, query string, find func(string, string) (int, int, bool), indexed func(operand string) []string) (string, int) {
	expr, err := parsePreparedFTS(query)
	probeable := err == nil && expr != nil && expr.sqliteProbeable()
	var terms []string
	if !probeable || expr.hasOrNot() {
		terms = indexed(query)
	}
	if len(terms) == 0 && probeable {
		operands := expr.positiveTerms()
		for _, t := range operands {
			terms = append(terms, t.Term)
		}
		return searchtext.Mark(body, phrase, terms, func(i int) []string { return indexed(operands[i].Raw) }, find, snippetPassage, snippetOpen, snippetClose)
	}
	if len(terms) == 0 {
		return searchtext.Mark(body, phrase, strings.Fields(phrase), func(int) []string { return nil }, find, snippetPassage, snippetOpen, snippetClose)
	}
	return searchtext.Mark(body, phrase, terms, func(i int) []string { return terms[i : i+1] }, find, snippetPassage, snippetOpen, snippetClose)
}

// boundSnippet preserves the highlight at offset mark while bounding the complete
// markup. It never begins partway through a highlight or its tags.
func boundSnippet(s string, mark int) string {
	rendered := snippetMarkup.Replace(s)
	if len(s) <= snippetMaxBytes {
		return rendered
	}
	start, head := 0, "..."
	if mark >= 0 {
		start, _ = SnippetBounds(rendered, mark, mark, ContentSnippetRadius)
	}
	if i := strings.LastIndex(s[:start+len(snippetOpen)-1], snippetOpen); i >= 0 && !strings.Contains(s[i:start], snippetClose) {
		start = i
	}
	if start < len("...") {
		start, head = 0, ""
	}
	// Rendered markup is valid UTF-8 and has the same byte lengths as the delimiters.
	w := s[start : start+len(textcut.PrefixBytes(rendered[start:], snippetMaxBytes-len(head)-len("...")-len(snippetClose)))]
	if i := strings.LastIndexByte(w, 0xff); i >= 0 && (w[i:] == snippetOpen || (!strings.HasPrefix(w[i:], snippetOpen) && !strings.HasPrefix(w[i:], snippetClose))) {
		w = w[:i]
	}
	dropped := len(w) < len(s)-start
	if strings.Count(w, snippetOpen) > strings.Count(w, snippetClose) {
		w += snippetClose
	}
	if dropped {
		w = strings.TrimSuffix(w, "...") + "..."
	}
	return snippetMarkup.Replace(head + w)
}

func (db *DB) search(ctx context.Context, f SearchFilter, cjk bool) (SearchPage, error) {
	page, retry, walked, err := db.searchAttempt(ctx, f, cjk, recencySearchSessionLimit)
	if retry && walked {
		page, retry, _, err = db.searchAttempt(ctx, f, cjk, recencyWalkSessions)
	}
	if retry {
		page, _, _, err = db.searchAttempt(ctx, f, cjk, 0)
	}
	// A query that starts with a quote reaches FTS5 unchanged, so an unclosed
	// quote or a dangling operator fails in whichever statement first reads
	// the index. The service checks HasFTS first, as content search does.
	return page, classifyFTSError(err)
}

// searchNameSelect is one UNION ALL select of display_name, session_name,
// first_message, and project matches that the FTS branch didn't return.
func searchNameSelect(
	from, where, tier, filterClause, excludeSQL, plainQuery string,
	filterArgs []any, projects string,
) (string, []any) {
	// The snippet CASE and the WHERE each match the name and opening message.
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	name := func() string {
		return searchtext.ContainsPredicate(b, "COALESCE(s.display_name, s.session_name)", plainQuery)
	}
	opening := func() string { return searchtext.ContainsPredicate(b, "s.first_message", plainQuery) }
	nameCase, openingCase, nameMatch, openingMatch := name(), opening(), name(), opening()
	projectMatch, projectArgs := "", []any{}
	if projects != "" {
		projectMatch, projectArgs = "OR s.project IN (SELECT value FROM json_each(?))", []any{projects}
	}
	args := slices.Concat(b.Args(), projectArgs, filterArgs)
	return fmt.Sprintf(`
			UNION ALL

			-- Name branch: title, opening message, and project matches not in FTS branch
			SELECT s.id, s.project, s.agent, s.machine,
				COALESCE(s.display_name, s.session_name, s.first_message, '') AS name,
				COALESCE(s.ended_at, s.started_at, '') AS session_ended_at,
				-1 AS ordinal, NULL AS best_rowid, NULL AS image_rowid,
				CASE
					WHEN %s
						THEN COALESCE(s.display_name, s.session_name, '')
					WHEN %s
						THEN COALESCE(s.first_message, '')
					ELSE COALESCE(s.display_name, s.session_name, s.first_message, '')
				END AS snippet,
				0.0 AS rank,
				0 AS match_pos,
				%s AS tier
			FROM %s
			WHERE %s (%s
				OR %s
				%s)
				AND s.deleted_at IS NULL
				AND EXISTS (
					SELECT 1 FROM messages mx
					WHERE mx.session_id = s.id
					  AND mx.is_system = 0
					  AND `+SystemPrefixSQL("mx.content", "mx.role")+`
				)
				%s
				AND s.id NOT IN (
					%s
				)`, nameCase, openingCase, tier, from, where, nameMatch, openingMatch,
		projectMatch, filterClause, excludeSQL), args
}

// matchingProjects returns the project names holding query as a JSON array,
// or "" when none does.
func matchingProjects(ctx context.Context, tx *sql.Tx, query string) (string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT project FROM sessions")
	if err != nil {
		return "", fmt.Errorf("reading project names: %w", err)
	}
	defer rows.Close()
	folded := textmatch.Fold(query)
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", fmt.Errorf("scanning project name: %w", err)
		}
		if strings.Contains(textmatch.Fold(name), folded) {
			names = append(names, name)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("reading project names: %w", err)
	}
	if len(names) == 0 {
		return "", nil
	}
	list, err := json.Marshal(names, jsontext.AllowInvalidUTF8(true))
	return string(list), err
}

// searchAttempt reads one page. A newest-first attempt with a shortlist
// considers only that many of the newest sessions and asks for a retry when
// they don't fill the page; 0 considers the whole archive. walked reports
// that it read only the shortlisted sessions' messages.
func (db *DB) searchAttempt(
	ctx context.Context, f SearchFilter, cjk bool, shortlist int,
) (page SearchPage, retry, walked bool, err error) {
	if StripFTSQuotes(PrepareFTSQuery(f.Query)) == "" {
		return SearchPage{}, false, false, nil
	}
	// Hold an FTS lane slot for the rank walk so session search bursts leave readers for pages.
	release, err := db.acquireFTSLane(ctx)
	if err != nil {
		return SearchPage{}, false, false, err
	}
	defer release()
	ftsQuery, err := db.prepareMessageFTSQueryWithCJK(ctx, f.Query, cjk)
	if err != nil {
		return SearchPage{}, false, false, err
	}
	literal := len(ftsQuery.literals) != 0
	f.Query = ftsQuery.match

	// ORDER BY for the outer query. FTS5 ranks are negative (lower = better),
	// so rank ASC places message matches (negative rank) before name-only rows
	// (rank=0.0). On rank ties, exact phrases precede missing phrases, then earlier positions win.
	// julianday() normalises RFC3339Nano text to a numeric value, avoiding
	// lexicographic misorderings from variable fractional-second precision
	// (e.g. "…T12:00:00Z" vs "…T12:00:00.123Z"). SQLite NULLs sort smaller
	// than any value, so julianday(NULL) DESC naturally places NULLs last.
	orderBy := "rank ASC, (match_pos = 0) ASC, match_pos ASC, julianday(session_ended_at) DESC, session_id ASC"
	// best_query is folded, so positions are read from folded content.
	matchPosSQL := "instr(agentsview_fold_text(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END), best.best_query)"
	if f.Sort == "recency" {
		orderBy = "julianday(session_ended_at) DESC, session_id ASC"
		matchPosSQL = "0"
	}

	// innerWhere selects the message matches used by both search branches.
	matchSQL := "messages_fts.rendered MATCH ?"
	if hasFTSColumnFilter(f.Query) {
		matchSQL = "messages_fts MATCH ?"
	}
	ftsArgs := []any{f.Query}
	wordRows := "SELECT rowid FROM messages_fts WHERE " + matchSQL
	if literal {
		matchSQL, ftsArgs = ftsQuery.where("CASE WHEN m2.role = 'user' THEN COALESCE(m2.dialogue_text, m2.content) ELSE m2.content END", "m2.id", wordRows)
	}
	innerWhere := []string{
		matchSQL,
		"s2.deleted_at IS NULL",
		"m2.is_system = 0",
		SystemPrefixSQL("m2.content", "m2.role"),
	}

	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	innerWhere = append(innerWhere, b.SearchSessionPredicates(f, "s2.")...)
	ftsArgs = append(ftsArgs, b.Args()...)
	nameBuilder := NewQueryBuilder(SQLiteQueryDialect(), 0)
	nameProjectClause := ""
	if predicates := nameBuilder.SearchSessionPredicates(f, "s."); len(predicates) > 0 {
		nameProjectClause = " AND " + strings.Join(predicates, " AND ")
	}
	nameProjectArgs := nameBuilder.Args()

	innerWhereSQL := strings.Join(innerWhere, " AND ")
	// Strip FTS quoting before substring operations. PrepareFTSQuery wraps
	// each term in double quotes for FTS (e.g. "fix bug" → `"fix" "bug"`).
	// LIKE and instr() must use the plain text form so name/content substring
	// searches work correctly.
	plainQuery := ftsQuery.plain
	if plainQuery == "" {
		return SearchPage{}, false, false, nil
	}
	foldedQuery := textmatch.Fold(plainQuery)

	// Relevance pages come from a walk over the matches in rank order when
	// it can stop early; see walkSearchRanks. Recency pages rank every match
	// inside the query.
	// The walk and the page query share one snapshot: a sync that edits a
	// walked message between them would leave its snippet NULL.
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SearchPage{}, false, false, fmt.Errorf("starting search read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var recentIDs []string
	var recentMessages []int
	// SQLite reads a negative OFFSET as zero; count the required rows the same way.
	f.Cursor = max(f.Cursor, 0)
	required := f.Cursor + f.Limit + 1
	if shortlist > 0 && f.Sort == "recency" && !cjk && !hasFTSColumnFilter(f.Query) {
		if literal {
			shortlist = min(shortlist, 4*required)
		}
		candidates, messageCounts, err := searchRecencyCandidates(ctx, tx, f, required, shortlist)
		if err != nil {
			return SearchPage{}, false, false, err
		}
		if len(candidates) > 0 {
			recentIDs, recentMessages = candidates, messageCounts
		}
	}
	// A shortlist shorter than asked for holds every eligible session.
	exhausted := len(recentIDs) < shortlist
	// Rare words are cheaper to read straight from the index.
	if !literal && len(recentIDs) > 0 {
		_, rare, err := ftsProbeMatch(ctx, tx, "rendered", f.Query, wordRareProbeLimit)
		if err != nil {
			return SearchPage{}, false, false, err
		}
		walked = !rare
	}
	if walked {
		messages := 0
		for i, n := range recentMessages {
			if messages+n > recencyWalkMaxMessages {
				// The first shortlist stays whole: over budget, it is
				// searched without the walk.
				keep := i
				if i < recencySearchSessionLimit {
					walked = false
					keep = min(len(recentIDs), recencySearchSessionLimit)
				}
				exhausted = exhausted && keep == len(recentIDs)
				recentIDs = recentIDs[:keep]
				break
			}
			messages += n
		}
	}
	if walked {
		// The walk reads only the message ids, so it skips the intervals.
		if _, err := populateBatchTemp(ctx, tx, recentIDs, 0, false, -1); err != nil {
			return SearchPage{}, false, false, err
		}
	}
	warmed := false
	warmPostings := func() {
		if warmed {
			return
		}
		warmed = true
		query := strings.ReplaceAll(`SELECT rowid FROM messages_fts WHERE `+matchSQL+` ORDER BY rowid DESC LIMIT ?`, "messages_fts", ftsQuery.table)
		db.readAhead(ctx, tx, query, f.Query, searchTierMatches+1)
	}
	var walk *searchRankWalk
	var tierOnly bool
	floor := int64(math.MinInt64)
	if !literal && f.Sort != "recency" {
		floor, err = searchTierFloor(ctx, tx, ftsQuery.table, matchSQL, f.Query, innerWhereSQL, ftsArgs, warmPostings)
		if err != nil {
			return SearchPage{}, false, false, err
		}
		walk, tierOnly, err = walkSearchRanks(ctx, tx, ftsQuery.table, innerWhereSQL, ftsArgs, plainQuery, f.Cursor+f.Limit+1, floor)
		if err != nil {
			return SearchPage{}, false, false, err
		}
	}
	if !literal && walk == nil && !walked && len(recentIDs) == 0 && floor == math.MinInt64 {
		warmPostings()
	}
	bestTier, rowTier, imageTier, nameTier := "0", "0", "0", "0"
	if floor != math.MinInt64 {
		tier := fmt.Sprintf("CASE WHEN %%s >= %d THEN 0 ELSE 1 END", floor)
		bestTier, rowTier = fmt.Sprintf(tier, "messages_fts.rowid"), fmt.Sprintf(tier, "best.best_rowid")
		imageTier, nameTier = "1", "2"
		orderBy = "tier ASC, " + orderBy
	}

	recentPageCTE := ""
	var recentPageArgs []any
	if len(recentIDs) > 0 {
		values := make([]string, len(recentIDs))
		recentPageArgs = make([]any, len(recentIDs))
		for i, id := range recentIDs {
			values[i] = "(?)"
			recentPageArgs[i] = id
		}
		recentPageCTE = "recent_page(id) AS MATERIALIZED (VALUES " + strings.Join(values, ",") + "), "
	}
	bestRowsFrom := `FROM messages_fts
					JOIN messages m2 ON messages_fts.rowid = m2.id
					JOIN sessions s2 ON m2.session_id = s2.id`
	bestRowsWhere := innerWhereSQL
	bestRank := "rank"
	if literal {
		bestRowsFrom = "FROM messages m2 JOIN sessions s2 ON m2.session_id = s2.id"
		bestRank = "-1.0"
		if match := ftsQuery.trigramQuery(); len(recentIDs) == 0 && match != "" && db.hasSubstringIndex(ctx, tx) {
			// The index omits rendered tool and thinking text. Check non-user
			// messages with separate dialogue directly so those hits survive.
			bestRowsWhere += ` AND m2.id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH ?
				UNION ALL SELECT id FROM messages WHERE dialogue_text IS NOT NULL AND role <> 'user'
				UNION ALL ` + wordRows + `)`
			ftsArgs = append(ftsArgs, match, f.Query)
		}
	}
	switch {
	case walked:
		// CROSS JOIN keeps one text search outermost and drops other sessions'
		// matches before reading their messages.
		bestRowsFrom = `FROM messages_fts
					CROSS JOIN content_word_batch b ON b.id = messages_fts.rowid
					CROSS JOIN messages m2 ON m2.id = b.id
					CROSS JOIN sessions s2 ON s2.id = m2.session_id`
		bestRowsWhere += ` AND messages_fts.rowid BETWEEN
			(SELECT min(id) FROM content_word_batch) AND (SELECT max(id) FROM content_word_batch)`
	case literal && len(recentIDs) > 0:
		bestRowsFrom = "FROM recent_page CROSS JOIN messages m2 ON m2.session_id = recent_page.id JOIN sessions s2 ON s2.id = m2.session_id"
	case len(recentIDs) > 0:
		bestRowsWhere += ` AND m2.session_id IN (SELECT id FROM recent_page)`
	case tierOnly:
		bestRowsWhere += ` AND messages_fts.rowid >= ?`
	}
	args := slices.Clone(recentPageArgs)
	args = append(args, ftsArgs...)
	if tierOnly {
		args = append(args, floor)
	}
	bestPhraseOrder := "0"
	if f.Sort != "recency" && len(ftsQuery.literals) != 1 {
		bestPhraseOrder = "(agentsview_text_contains(CASE WHEN m2.role = 'user' THEN COALESCE(m2.dialogue_text, m2.content) ELSE m2.content END, ?) = 0)"
		args = append(args, foldedQuery)
	}
	withSQL := `WITH ` + recentPageCTE + `ranked_rows AS MATERIALIZED (
				SELECT m2.session_id, m2.id AS best_rowid, m2.ordinal AS best_ordinal,
					` + bestRank + ` AS best_rank,
					RANK() OVER (PARTITION BY m2.session_id ORDER BY ` + bestTier + ` ASC, ` + bestRank + ` ASC) AS rank_order
				` + bestRowsFrom + ` WHERE ` + bestRowsWhere + `
			), best_rows AS MATERIALIZED (
				SELECT session_id, best_rowid, best_ordinal, best_rank FROM (
					SELECT r.session_id, r.best_rowid, r.best_ordinal, r.best_rank,
						ROW_NUMBER() OVER (PARTITION BY r.session_id ORDER BY ` + bestPhraseOrder + ` ASC, r.best_ordinal ASC, r.best_rowid ASC) AS rn
					FROM ranked_rows r JOIN messages m2 ON m2.id = r.best_rowid
					WHERE r.rank_order = 1
				) WHERE rn = 1), `
	bestSQL := "SELECT session_id, best_rowid, best_ordinal, best_rank, ? AS best_query FROM best_rows"
	bestArgs := []any{foldedQuery}
	ftsSessionsSQL := "SELECT session_id FROM best_rows"
	var ftsSessionsArgs []any
	includeNames := !tierOnly
	if walk != nil {
		withSQL, args = walk.bestRowsSQL()
		// Name rows rank after every message and image match.
		includeNames = walk.complete
	}
	imageOccurrenceSQL := ` JOIN image_text_occurrences o ON o.image_hash=c.image_hash
		 LEFT JOIN tool_result_events e ON e.id=o.event_id
		 LEFT JOIN tool_calls tc ON tc.id=o.call_id
		 LEFT JOIN messages cm ON cm.id=tc.message_id
		 JOIN messages im ON im.session_id=o.session_id AND im.ordinal=COALESCE(e.tool_call_message_ordinal,cm.ordinal,(SELECT ordinal FROM messages WHERE id=o.message_id))`
	imageVisibilitySQL := `im.is_system = 0 AND ` + SystemPrefixSQL("im.content", "im.role")
	imageCandidateClause := ""
	nameSource := "sessions s"
	if len(recentIDs) > 0 {
		imageCandidateClause = "AND o.session_id IN (SELECT id FROM recent_page)"
		// CROSS JOIN looks up only the candidates, whatever index exists.
		nameSource = "recent_page CROSS JOIN sessions s ON s.id = recent_page.id"
	}
	imageRank, imageFrom, imageWhere := "messages_fts.rank", "messages_fts JOIN image_text_cache c ON c.rowid=messages_fts.rowid", "messages_fts MATCH ?"
	imageArgs := []any{f.Query}
	if literal {
		imageRank, imageFrom = "-1.0", "image_text_cache c"
		imageWhere, imageArgs = ftsQuery.where("c.text", "c.rowid", wordRows)
	}
	imageSelectSQL := fmt.Sprintf(`
			SELECT s.id,s.project,s.agent,s.machine,
			 COALESCE(s.display_name,s.session_name,s.first_message,'') AS name,
			 COALESCE(s.ended_at,s.started_at,'') AS session_ended_at,
			 im.ordinal,NULL,c.rowid,NULL,%s,0,%s AS tier
			 FROM %s
			 %s
			 JOIN sessions s ON s.id=o.session_id
			 WHERE c.succeeded=1 AND %s AND s.deleted_at IS NULL AND %s %s %s`, imageRank, imageTier, imageFrom, imageOccurrenceSQL, imageWhere, imageVisibilitySQL, nameProjectClause, imageCandidateClause)
	imageArgs = append(imageArgs, nameProjectArgs...)
	imageBranchSQL := `
			UNION ALL` + imageSelectSQL
	if tierOnly {
		imageBranchSQL = ""
		imageArgs = nil
	}
	// Sessions whose title or opening message can match, when the title index
	// narrows them enough; empty reads every one.
	nameQuery, projects := "", ""
	if includeNames {
		projects, err = matchingProjects(ctx, tx, plainQuery)
		if err != nil {
			return SearchPage{}, false, false, err
		}
		nameQuery, err = db.sessionNameCandidates(ctx, tx, plainQuery)
		if err != nil {
			return SearchPage{}, false, false, err
		}
	}
	// A newest-first page only needs names at least as new as its required-th
	// message or image match; older name matches rank below all of those. A
	// NULL day (too few matches, or an undated one) sets no cutoff. Only
	// relevance order walks ranks, so walk is nil whenever this applies.
	// A project-filtered search of the whole archive skips the cutoff: with no
	// (project, recency) index, idx_sessions_search_recency reads other projects.
	boundNames := f.Sort == "recency" && (f.Project == "" || len(recentIDs) > 0)
	if boundNames {
		withSQL += `image_matches AS MATERIALIZED (` + imageSelectSQL + `),
		name_floor(day) AS MATERIALIZED (SELECT (
				SELECT julianday(COALESCE(x.ended_at, x.started_at)) AS d
				FROM (SELECT session_id FROM best_rows
					UNION SELECT id FROM image_matches) b
				CROSS JOIN sessions x ON x.id = b.session_id
				ORDER BY d DESC LIMIT 1 OFFSET ?)), `
		args = append(args, imageArgs...)
		args = append(args, required-1)
		imageBranchSQL = `
			UNION ALL SELECT * FROM image_matches`
	}
	args = append(args, bestArgs...)
	if !boundNames {
		args = append(args, imageArgs...)
	}
	nameBranchSQL := ""
	if includeNames {
		from, where, cutoff := "sessions s", "", ""
		if boundNames {
			// A rowid list lets SQLite read sessions in storage order. CROSS
			// JOIN keeps the one-row floor as the outer loop, so the select
			// that doesn't apply reads no sessions.
			cutoff = `SELECT s.rowid FROM name_floor CROSS JOIN ` + nameSource + `
				WHERE julianday(COALESCE(s.ended_at, s.started_at)) >= name_floor.day`
			if nameQuery == "" {
				where = `s.rowid IN (` + cutoff + `) AND `
			}
		}
		// optional name branch project and dates, then NOT IN
		add := func(from, where, cutoff string) {
			nameClause := nameProjectClause
			filterArgs := slices.Concat(nameProjectArgs, ftsSessionsArgs)
			if nameQuery != "" {
				if cutoff != "" {
					// SQLite tests a subquery term after LIKE, so the cutoff
					// narrows the list to leave old openings unread.
					cutoff = " AND +rowid IN (" + cutoff + ")"
				}
				list := "SELECT rowid FROM " + sessionNameIndexTable +
					" WHERE " + sessionNameIndexTable + " MATCH ?" + cutoff
				listArgs := []any{nameQuery}
				// The title index doesn't list project names.
				if projects != "" {
					list += " UNION ALL SELECT rowid FROM sessions WHERE project IN (SELECT value FROM json_each(?))" + cutoff
					listArgs = append(listArgs, projects)
				}
				nameClause += " AND s.rowid IN (" + list + ")"
				filterArgs = slices.Concat(nameProjectArgs, listArgs, ftsSessionsArgs)
				// The project index rejects listed sessions of other
				// projects without reading them.
				if f.Project != "" && strings.HasSuffix(from, "sessions s") {
					from += " INDEXED BY idx_sessions_project"
				}
			}
			part, selectArgs := searchNameSelect(from, where, nameTier,
				nameClause, ftsSessionsSQL, plainQuery, filterArgs, projects)
			nameBranchSQL += part
			args = append(args, selectArgs...)
		}
		add(from, where, cutoff)
		if boundNames {
			// Without a cutoff, one scan of the source and no rowid list.
			add("name_floor CROSS JOIN "+nameSource, "name_floor.day IS NULL AND ", "")
		}
	}
	args = append(args, f.Limit+1, f.Cursor) // LIMIT / OFFSET
	// The page selects whole bodies and Go marks them: FTS5's snippet() would
	// apply token positions from the folded index to the original text.
	const (
		imageSnippet   = "SELECT text FROM image_text_cache WHERE rowid=page.image_rowid"
		messageSnippet = "SELECT CASE WHEN role = 'user' THEN COALESCE(dialogue_text, content) ELSE content END FROM messages WHERE id = page.best_rowid"
	)

	// Relevance ordering needs match_pos before pagination. Recency ordering
	// does not, so it avoids scanning every matching message for the position.
	// Materialize the ordered page before evaluating snippet().
	query := fmt.Sprintf(`
		%spage AS MATERIALIZED (
		SELECT session_id, project, agent, machine, name,
			session_ended_at, ordinal, best_rowid, image_rowid, snippet, rank, match_pos, tier
		FROM (SELECT *, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY tier, rank, image_rowid IS NOT NULL, ordinal, image_rowid) AS rn FROM (
			-- FTS branch: message content matches
			SELECT m.session_id, s.project, s.agent, s.machine,
				COALESCE(s.display_name, s.session_name, s.first_message, '') AS name,
				COALESCE(s.ended_at, s.started_at, '') AS session_ended_at,
				best.best_ordinal AS ordinal, best.best_rowid, NULL AS image_rowid,
				NULL AS snippet,
				best.best_rank AS rank,
				%s AS match_pos,
				%s AS tier
			FROM (
				%s
			) AS best
			JOIN messages m ON m.id = best.best_rowid
			JOIN sessions s ON m.session_id = s.id
			%s
			%s
		)) WHERE rn = 1
		ORDER BY %s
		LIMIT ? OFFSET ?
		)
		SELECT session_id, project, agent, machine, name,
			session_ended_at, ordinal,
			CASE WHEN image_rowid IS NOT NULL THEN (%s) WHEN best_rowid IS NULL THEN snippet ELSE (%s) END AS snippet,
			rank, match_pos
		FROM page
		ORDER BY %s`,
		withSQL,
		matchPosSQL,
		rowTier,
		bestSQL,
		imageBranchSQL,
		nameBranchSQL,
		orderBy, // ORDER BY (%s)
		imageSnippet,
		messageSnippet,
		orderBy,
	)
	query = strings.ReplaceAll(query, "messages_fts", ftsQuery.table)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return SearchPage{}, false, false, fmt.Errorf("searching: %w", err)
	}
	defer rows.Close()

	var results []SearchResult
	for rows.Next() {
		var r SearchResult
		var matchPos int
		if err := rows.Scan(
			&r.SessionID, &r.Project, &r.Agent, &r.Machine, &r.Name,
			&r.SessionEndedAt, &r.Ordinal,
			&r.Snippet, &r.Rank, &matchPos,
		); err != nil {
			return SearchPage{}, false, false,
				fmt.Errorf("scanning result: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return SearchPage{}, false, false, err
	}
	if err := rows.Close(); err != nil {
		return SearchPage{}, false, false, fmt.Errorf("closing search results: %w", err)
	}
	// Literal and CJK matches are substrings, which the stored text holds.
	stems := !literal && ftsQuery.table == "messages_fts"
	for i := range results {
		r := &results[i]
		// Name matches have no highlight to center a window around.
		if r.Ordinal == -1 {
			continue
		}
		var matchErr error
		lookup := searchtext.PorterMatcher(ctx, tx, messageFTSFold(ctx, tx.QueryRowContext), r.Snippet, snippetOpen, snippetClose)
		marked, mark := markSnippet(r.Snippet, plainQuery, ftsQuery.match, messageFTSSpan(messageFTSFold(ctx, tx.QueryRowContext)), func(operand string) []string {
			if !stems || matchErr != nil {
				return nil
			}
			var matches []string
			matches, matchErr = lookup(operand)
			return matches
		})
		if matchErr != nil {
			return SearchPage{}, false, false, matchErr
		}
		r.Snippet = boundSnippet(marked, mark)
	}

	if len(recentIDs) > 0 && !exhausted && len(results) <= f.Limit {
		return SearchPage{}, true, walked, nil
	}
	page = SearchPage{Results: results}
	if len(results) > f.Limit {
		page.Results = results[:f.Limit]
		page.NextCursor = f.Cursor + f.Limit
	}
	return page, false, walked, nil
}

// SearchSession performs a case-insensitive substring search within a single
// session's messages, returning matching ordinals in document order.
// This is used by the in-session find bar (analogous to browser Cmd+F).
// Both message content and tool-call result_content are searched so that
// matches inside tool output blocks are reachable. Only fields that the
// frontend renders and highlights are included to avoid phantom matches.
func (db *DB) SearchSession(
	ctx context.Context, sessionID, query string,
) ([]int, error) {
	if query == "" {
		return nil, nil
	}
	// Use LIKE for substring semantics consistent with browser find-bar UX.
	// SQLite LIKE is case-insensitive for ASCII by default.
	// LEFT JOIN tool_calls so that a hit in result_content also surfaces
	// the parent message ordinal; DISTINCT collapses multiple tool calls
	// on the same message into a single result. tool_result_events joins in
	// alongside it because a summary its single event repeats is not stored
	// on the call, and the frontend renders the event content either way.
	like := "%" + escapeLike(query) + "%"
	rows, err := db.getReader().QueryContext(ctx,
		`SELECT DISTINCT m.ordinal
		 FROM messages m
		 LEFT JOIN tool_calls tc ON tc.message_id = m.id
		 LEFT JOIN tool_result_events tre
		   ON tre.session_id = tc.session_id
		   AND tre.tool_call_message_ordinal = m.ordinal
		   AND tre.call_index = COALESCE(tc.call_index, 0)
		 WHERE m.session_id = ?
		   AND m.is_system = 0
		   AND `+SystemPrefixSQL("m.content", "m.role")+`
		   AND ((CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END) LIKE ? ESCAPE '\'
		        OR tc.result_content LIKE ? ESCAPE '\'
		        OR tre.content LIKE ? ESCAPE '\')
		 ORDER BY m.ordinal ASC`,
		sessionID, like, like, like,
	)
	if err != nil {
		return nil, fmt.Errorf("session search: %w", err)
	}
	defer rows.Close()

	var ordinals []int
	for rows.Next() {
		var ord int
		if err := rows.Scan(&ord); err != nil {
			return nil, fmt.Errorf("scanning ordinal: %w", err)
		}
		ordinals = append(ordinals, ord)
	}
	return ordinals, rows.Err()
}

// PrepareFTSQuery quotes ordinary search terms for FTS5's implicit AND.
// A leading quote also allows phrases and explicit Boolean operators.
func PrepareFTSQuery(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return raw
	}
	if strings.HasPrefix(raw, `"`) {
		return prepareQuotedFTS(raw)
	}
	prepared, err := literalFTSAnalyzer.PrepareLiteral(raw)
	if err != nil {
		// Only blank input fails, and it returned above.
		return raw
	}
	return prepared.Match
}

var ftsWords = regexp.MustCompile(`"(?:[^"]|"")*"|[^\s"]+`)

func prepareQuotedFTS(raw string) string {
	if ftsReadable(raw) {
		return raw
	}
	if strings.Count(raw, `"`)%2 == 1 { // phrase still being typed
		if strings.HasSuffix(raw, `"`) && len(raw) > 1 {
			raw = strings.TrimSpace(raw[:len(raw)-1])
		} else {
			raw += `"`
		}
	}
	words := ftsWords.FindAllString(raw, -1)
	for i, w := range words {
		if w != "AND" && w != "OR" && w != "NOT" && !strings.HasPrefix(w, `"`) {
			words[i] = `"` + w + `"`
		}
	}
	return strings.Join(words, " ")
}

// Let SQLite check the expression against an empty index with the same columns.
var ftsSyntaxDB = sync.OnceValue(func() *sql.DB {
	conn, err := sql.Open(sqliteArchiveDriverName, ":memory:")
	if err != nil {
		return nil
	}
	conn.SetMaxOpenConns(1)
	if _, err := conn.Exec("CREATE VIRTUAL TABLE f USING fts5(content, rendered)"); err != nil {
		conn.Close()
		return nil
	}
	return conn
})

func ftsReadable(raw string) bool {
	conn := ftsSyntaxDB()
	if conn == nil {
		return true
	}
	var n int
	err := conn.QueryRowContext(context.Background(), "SELECT 1 FROM f WHERE f MATCH ?", raw).Scan(&n)
	return err == nil || err == sql.ErrNoRows
}

// literalFTSAnalyzer quotes each whitespace-separated term, doubling embedded
// quotes, and joins the terms with FTS5's implicit AND.
var literalFTSAnalyzer = lexical.Literal()

// FTSTerms decomposes a PrepareFTSQuery output back into its individual terms,
// un-doubling escaped quotes inside quoted terms and collecting bare tokens. A
// multi-term AND query like `"error" "401"` yields ["error", "401"], a single
// quoted operator token `"error-401"` yields ["error-401"], and an explicit
// exact phrase `"fix bug"` yields a single ["fix bug"] term. This lets the
// substring backends (SQLite name-branch LIKE/instr, PostgreSQL ILIKE)
// reconstruct the same AND-of-terms vs. exact-phrase semantics the FTS engine
// applies, keeping behavior identical across backends.
func FTSTerms(v string) []string {
	if !strings.Contains(v, `"`) {
		if v = strings.TrimSpace(v); v == "" {
			return nil
		}
		return strings.Fields(v)
	}
	var terms []string
	var cur strings.Builder
	inQuote := false
	hasTerm := false
	flush := func() {
		if hasTerm {
			terms = append(terms, cur.String())
			cur.Reset()
			hasTerm = false
		}
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '"':
			if inQuote && i+1 < len(v) && v[i+1] == '"' {
				// Doubled quote inside a quoted term is a literal quote.
				cur.WriteByte('"')
				hasTerm = true
				i++
				continue
			}
			inQuote = !inQuote
			hasTerm = true
		case !inQuote && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			flush()
		default:
			cur.WriteByte(c)
			hasTerm = true
		}
	}
	flush()
	return terms
}

// StripFTSQuotes reverses PrepareFTSQuery into a plain substring suitable for
// LIKE and instr() operations (name-branch matching, snippet centering). It
// rejoins the parsed FTS terms with single spaces. So `"unique" "phrase"`
// becomes "unique phrase", a single quoted token like `"error-401"` becomes
// "error-401", and an explicit phrase `"fix bug"` becomes "fix bug". Input with
// no quotes is returned unchanged.
func StripFTSQuotes(v string) string {
	if !strings.Contains(v, `"`) {
		return v
	}
	return strings.Join(FTSTerms(v), " ")
}
