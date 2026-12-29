package db

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/kit/search/lexical"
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
	SystemReminderOpenTag  = "<system-reminder>"
	SystemReminderCloseTag = "</system-reminder>"
)

const (
	LegacyGoalContextPrefix        = "<goal_context>"
	CodexInternalContextTagPrefix  = "<codex_internal_context"
	goalContextSourceAttr          = `source="goal"`
	GoalContextSourceAttrSQLPrefix = ` source="goal"`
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
	trimmed := strings.TrimLeft(content, SystemPrefixTrimCutset)
	if strings.HasPrefix(trimmed, LegacyGoalContextPrefix) {
		return true
	}
	if strings.HasPrefix(trimmed, CodexInternalContextTagPrefix) {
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
		return strings.Contains(openTag, GoalContextSourceAttrSQLPrefix+" ") ||
			strings.Contains(openTag, GoalContextSourceAttrSQLPrefix+">") ||
			strings.Contains(openTag, GoalContextSourceAttrSQLPrefix+"/>")
	})
}

type systemPrefixSQLDialect int

const (
	systemPrefixSQLite systemPrefixSQLDialect = iota
	SystemPrefixPostgres
)

// SystemPrefixSQL returns a SQL clause that excludes user messages
// matching any system prefix. The column alias for content must be passed
// (e.g. "m.content" or "m2.content"). Uses case-sensitive substr and
// position checks instead of LIKE, which is case-insensitive on SQLite.
func SystemPrefixSQL(contentCol, roleCol string) string {
	return SystemPrefixSQLFor(contentCol, roleCol, systemPrefixSQLite, true)
}

func SystemPrefixSQLFor(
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
// prefix branch of SystemPrefixSQLFor: for any branch to match, the raw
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
	add([]rune(LegacyGoalContextPrefix)[0])
	add([]rune(CodexInternalContextTagPrefix)[0])
	for _, r := range SystemPrefixTrimCutset {
		add(r)
	}
	if dialect == SystemPrefixPostgres {
		for _, b := range []byte(SystemPrefixTrimCutset) {
			add(rune(b))
		}
	}
	sort.Ints(cps)
	items := make([]string, len(cps))
	for i, cp := range cps {
		items[i] = strconv.Itoa(cp)
	}
	first := "unicode(" + contentCol + ")"
	if dialect == SystemPrefixPostgres {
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
	closePos := sqlPosition(dialect, SystemReminderCloseTag, "rest")
	next := systemPrefixSQLTrimmed(fmt.Sprintf(
		"substr(rest, (%s) + %d)", closePos, len(SystemReminderCloseTag),
	))
	terminal := fmt.Sprintf(
		"(substr(rest, 1, %d) <> '%s' OR %s = 0)",
		len(SystemReminderOpenTag), SystemReminderOpenTag, closePos,
	)
	classification := terminalRemainderSQL("rest", dialect)
	seedReminder := fmt.Sprintf(
		"substr(%s, 1, %d) = '%s'",
		trimmed, len(SystemReminderOpenTag), SystemReminderOpenTag,
	)
	prefix := "(" + seedReminder + " AND "
	suffix := ")"
	if dialect == SystemPrefixPostgres {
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
		len(SystemReminderOpenTag), SystemReminderOpenTag, closePos,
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
		trimmed, len(LegacyGoalContextPrefix), LegacyGoalContextPrefix)
	current := fmt.Sprintf(
		"(substr(%[1]s, 1, %[2]d) = '%[3]s' AND %[4]s)",
		trimmed, len(CodexInternalContextTagPrefix),
		CodexInternalContextTagPrefix,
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
		sqlContains(dialect, normalized, GoalContextSourceAttrSQLPrefix+" "),
		sqlContains(dialect, normalized, GoalContextSourceAttrSQLPrefix+">"),
		sqlContains(dialect, normalized, GoalContextSourceAttrSQLPrefix+"/>"),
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
	if dialect == SystemPrefixPostgres {
		return fmt.Sprintf("POSITION(%s IN %s)", quotedNeedle, haystack)
	}
	return fmt.Sprintf("instr(%s, %s)", haystack, quotedNeedle)
}

// SystemPrefixTrimCutset is the leading-whitespace set SystemPrefixSQL's
// LTRIM strips: ASCII whitespace, BOM, and the Unicode spaces. Kept
// identical so the Go and SQL system-prefix checks agree.
const SystemPrefixTrimCutset = " \t\n\v\f\r" +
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
	trimmed := strings.TrimLeft(content, SystemPrefixTrimCutset)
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
	rest := strings.TrimLeft(content, SystemPrefixTrimCutset)
	stripped := false
	for strings.HasPrefix(rest, SystemReminderOpenTag) {
		closeIdx := strings.Index(rest, SystemReminderCloseTag)
		if closeIdx < 0 {
			return "", false
		}
		rest = strings.TrimLeft(
			rest[closeIdx+len(SystemReminderCloseTag):],
			SystemPrefixTrimCutset,
		)
		stripped = true
	}
	return rest, stripped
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

// SearchPhrase matches a phrase in " ", “ ”, or « ». The first opening mark that
// has a closer wins, so other marks inside the phrase are literal.
var (
	SearchPhrase  = regexp.MustCompile(`"((?:[^"]|"")*)"|[“„]([^“”„]*)[”“]|«[\s\p{Z}]*([^«»]*?)[\s\p{Z}]*»`)
	leadingPhrase = regexp.MustCompile(`^(?:` + SearchPhrase.String() + `)(?:[\s\p{Z}\v\x85]|$)`)
	rewritePhrase = regexp.MustCompile(SearchPhrase.String() + `|"[^"]*$`)
)

// SearchPhraseText returns the text inside raw when raw is one quoted phrase.
func SearchPhraseText(raw string) (string, bool) {
	m := SearchPhrase.FindStringSubmatch(raw)
	if m == nil || m[0] != raw {
		return "", false
	}
	return strings.ReplaceAll(m[1], `""`, `"`) + m[2] + m[3], true
}

// StraightSearchQuotes rewrites each phrase as "…" when the first term is a phrase.
func StraightSearchQuotes(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !leadingPhrase.MatchString(trimmed) {
		return raw
	}
	return rewritePhrase.ReplaceAllStringFunc(trimmed, func(phrase string) string {
		if phrase[0] == '"' {
			return phrase
		}
		text, _ := SearchPhraseText(phrase)
		return `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
	})
}

// PrepareFTSQuery quotes ordinary search terms for FTS5's implicit AND.
// A leading quote also allows phrases and explicit Boolean operators.
func PrepareFTSQuery(raw string) string {
	raw = StraightSearchQuotes(strings.TrimSpace(raw))
	if raw == "" {
		return raw
	}
	if strings.HasPrefix(raw, `"`) {
		return prepareQuotedFTS(raw)
	}
	prepared, err := LiteralFTSAnalyzer.PrepareLiteral(raw)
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
var FTSSyntaxDB = sync.OnceValue(func() *sql.DB {
	conn, err := sql.Open(SQLiteArchiveDriverName, ":memory:")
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
	conn := FTSSyntaxDB()
	if conn == nil {
		return true
	}
	var n int
	err := conn.QueryRowContext(context.Background(), "SELECT 1 FROM f WHERE f MATCH ?", raw).Scan(&n)
	return err == nil || err == sql.ErrNoRows
}

// LiteralFTSAnalyzer quotes each whitespace-separated term, doubling embedded
// quotes, and joins the terms with FTS5's implicit AND.
var LiteralFTSAnalyzer = lexical.Literal()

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
