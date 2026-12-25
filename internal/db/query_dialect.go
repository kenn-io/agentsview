package db

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/search/textmatch"

	"go.kenn.io/agentsview/internal/timeutil"
)

type placeholderStyle int

const (
	placeholderQuestion placeholderStyle = iota
	placeholderDollar
)

type timestampKind int

const (
	timestampText timestampKind = iota
	timestampUnixSeconds
	timestampTimestamptz
	timestampCast
)

// QueryDialect captures the small set of SQL syntax differences needed by
// shared session-filter and pagination builders. It is intentionally not an
// ORM: callers still own SELECTs, JOINs, backend-specific search paths, and
// table schemas.
type QueryDialect struct {
	position           func(haystack, needle string) string
	sidebarParentEdges string
	parentRelation     func(childAlias, parentAlias string) string
	machinePredicate   func(sessionIDExpr, machineExpr string, placeholders []string) string
	name               string
	placeholderStyle   placeholderStyle
	trueLiteral        string
	falseLiteral       string
	dateStartExpr      func(func(string) string) string
	dateEndExpr        func(func(string) string) string
	rawActivityExpr    func(func(string) string) string
	instantExpr        func(string) string
	dateParam          func(string) string
	activityParam      func(string) string
	cursorActivityExpr string
	cursorParam        func(string) string
	// castCursor wraps a placeholder with the type cast a keyset cursor value of
	// the given kind needs in this dialect.
	castCursor func(string, valueKind) string
	// emptyStringIsNull is true for backends (SQLite) that store unset
	// timestamps as empty strings rather than SQL NULL.
	emptyStringIsNull     bool
	terminationExpr       string
	terminationKind       timestampKind
	messageMembership     func(string, string) string
	signedWindowCounts    bool
	fileActivityCopy      bool
	fileActivityTimestamp func(string) string
	// foldText wraps a mirror's text expression in its form of textmatch.Fold.
	// Nil leaves ordinary text ignoring case only.
	foldText                    func(expr string) string
	caseInsensitiveLike         string
	caseInsensitiveLikeEsc      string
	regexPredicate              func(string, string) string
	sidebarChildRelationships   []string
	canonicalChildRelationships []string
	nullsLast                   bool
	// recursiveUnion is the set operator joining the anchor and recursive
	// members of the IncludeChildren tree CTE. Empty means "UNION"; ClickHouse
	// accepts only "UNION ALL" inside a recursive CTE.
	recursiveUnion string
	// recursiveChildJoin puts the tree first on SQLite so startup statistics
	// cannot move a sessions scan outside the per-node child lookup.
	recursiveChildJoin string
	// starredPredicate renders the Starred filter for the given session id
	// expression. Nil renders the correlated EXISTS the row stores use;
	// ClickHouse needs an uncorrelated IN subquery.
	starredPredicate func(idExpr string) string
	// labelPredicate renders "the session carries this label". Nil reads
	// the SQLite session_labels table; mirrors store labels as an array
	// column on the session row.
	labelPredicate func(q func(string) string, ph string) string
	// prLinkPredicate renders "a stored pull request link matches this
	// repository, number, and host when their placeholders are non-empty"
	// over the JSON text column col. Nil renders the SQLite
	// json_each form.
	prLinkPredicate func(col, repoPh, numPh, hostPh string) string
	// orphanPredicate renders the "parent row is missing" test used by
	// BuildCanonicalRootWhere. Nil uses the configured parent relation.
	orphanPredicate func(sessionAlias, parentAlias string) string
	// nonEmptyPredicate overrides the default "message_count > 0" check when a
	// caller wants to prevent SQLite's planner from driving a broad scan off
	// idx_sessions_message_count.
	nonEmptyPredicate func(col string) string
	// dateEndGTE overrides "dateEndExpr(q) >= dateParam(ts)" so callers can
	// emit an index-friendly equivalent on SQLite without changing other
	// dialects or existing query shapes.
	dateEndGTE func(q func(string) string, b *QueryBuilder, ts string) string
}

// Position renders substring position syntax and panics for unsupported dialects.
func (d QueryDialect) Position(haystack, needle string) string {
	if d.position == nil {
		panic("SQL position is unsupported for dialect " + d.name)
	}
	return d.position(haystack, needle)
}

// SignedAggregate keeps ClickHouse aggregate counts scannable as Go integers.
func (d QueryDialect) SignedAggregate(expr string) string {
	if d.signedWindowCounts {
		return "toInt64(" + expr + ")"
	}
	return expr
}

func (d QueryDialect) TrueLiteral() string {
	return d.trueLiteral
}

func (d QueryDialect) FalseLiteral() string {
	return d.falseLiteral
}

// RecursiveUnionSQL returns the union operator supported by recursive CTEs.
func (d QueryDialect) RecursiveUnionSQL() string {
	if d.recursiveUnion == "" {
		return "UNION"
	}
	return d.recursiveUnion
}

func (d QueryDialect) recursiveChildJoinSQL() string {
	if d.recursiveChildJoin == "" {
		return "FROM sessions s JOIN tree t ON "
	}
	return d.recursiveChildJoin
}

func (d QueryDialect) starredPredicateSQL(idExpr string) string {
	if d.starredPredicate != nil {
		return d.starredPredicate(idExpr)
	}
	return "EXISTS (SELECT 1 FROM starred_sessions ss WHERE ss.session_id = " +
		idExpr + ")"
}

func (d QueryDialect) labelPredicateSQL(
	q func(string) string, ph string,
) string {
	if d.labelPredicate != nil {
		return d.labelPredicate(q, ph)
	}
	return "EXISTS (SELECT 1 FROM session_labels sl WHERE sl.session_id = " +
		q("id") + " AND sl.label = " + ph + ")"
}

func (d QueryDialect) prLinkPredicateSQL(id, col, repoPh, numPh, hostPh string) string {
	if d.prLinkPredicate != nil {
		return d.prLinkPredicate(col, repoPh, numPh, hostPh)
	}
	pred := id + " IN (SELECT session_id FROM session_pr_links WHERE 1=1"
	if repoPh != "" {
		pred += " AND repository = " + repoPh
	}
	if numPh != "" {
		pred += " AND number = " + numPh
	}
	if hostPh != "" {
		pred += " AND host = " + hostPh
	}
	return pred + ")"
}

func (d QueryDialect) orphanPredicateSQL(sessionAlias, parentAlias string) string {
	if d.orphanPredicate != nil {
		return d.orphanPredicate(sessionAlias, parentAlias)
	}
	if d.parentRelation != nil {
		return "NOT EXISTS (SELECT 1 FROM sessions " + parentAlias + " WHERE " +
			d.ParentRelation(sessionAlias, parentAlias) + ")"
	}
	return SidebarOrphanPredicate(sessionAlias, parentAlias)
}

func outerSessionID(q func(string) string) string {
	id := q("id")
	if id == "id" {
		return "sessions.id"
	}
	return id
}

func sqliteInstant(expr string) string {
	// Trim the UTC suffix and trailing zeros so equivalent instants tie.
	return "rtrim(" + expr + ", 'Z0.')"
}

func sqliteLastActivity(q func(string) string) string {
	return "COALESCE(NULLIF(" + q("ended_at") +
		", ''), (SELECT m.timestamp FROM messages m" +
		" WHERE m.session_id = " + outerSessionID(q) +
		" AND m.timestamp != '' ORDER BY " + sqliteInstant("m.timestamp") +
		" DESC, m.timestamp DESC LIMIT 1), NULLIF(" + q("started_at") +
		", ''), " + q("created_at") + ")"
}

func (d QueryDialect) lastActivity() string {
	q := func(col string) string { return col }
	if d.rawActivityExpr != nil {
		return d.rawActivityExpr(q)
	}
	return d.dateEndExpr(q)
}

func (d QueryDialect) instant(expr string) string {
	if d.instantExpr != nil {
		return d.instantExpr(expr)
	}
	return expr
}

// SQLiteQueryDialect returns the SQLite SQL fragments used by the local store.
func SQLiteQueryDialect() QueryDialect {
	return QueryDialect{
		name:               "sqlite",
		placeholderStyle:   placeholderQuestion,
		trueLiteral:        "1",
		falseLiteral:       "0",
		recursiveChildJoin: "FROM tree t CROSS JOIN sessions s ON ",
		dateStartExpr: func(q func(string) string) string {
			return "julianday(COALESCE(NULLIF(" + q("started_at") +
				", ''), " + q("created_at") + "))"
		},
		rawActivityExpr: sqliteLastActivity,
		instantExpr:     sqliteInstant,
		dateEndExpr: func(q func(string) string) string {
			return "julianday(" + sqliteLastActivity(q) + ")"
		},
		dateEndGTE: func(q func(string) string, b *QueryBuilder, ts string) string {
			if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				ts = t.UTC().Format(time.RFC3339Nano)
			}
			return sqliteInstant(sqliteLastActivity(q)) + " >= " + sqliteInstant(b.Add(ts))
		},
		dateParam:          func(ph string) string { return "julianday(" + ph + ")" },
		activityParam:      func(ph string) string { return ph },
		cursorActivityExpr: activityCoalesceSQLite,
		cursorParam:        func(ph string) string { return ph },
		castCursor: func(ph string, kind valueKind) string {
			if kind == kindTimestamp {
				return sqliteInstant(ph)
			}
			return ph
		},
		emptyStringIsNull:      true,
		terminationExpr:        activityExprSQLite,
		terminationKind:        timestampUnixSeconds,
		caseInsensitiveLike:    "LIKE",
		caseInsensitiveLikeEsc: `ESCAPE '\'`,
		regexPredicate: func(col, ph string) string {
			return col + " REGEXP " + ph
		},
		sidebarChildRelationships:   []string{"subagent", "fork"},
		canonicalChildRelationships: []string{"subagent", "fork", "continuation"},
	}
}

// PostgresQueryDialect returns the PostgreSQL SQL fragments used by the
// read-only shared store.
func PostgresQueryDialect() QueryDialect {
	return QueryDialect{
		name:             "postgres",
		position:         func(haystack, needle string) string { return "position(" + needle + " in " + haystack + ")" },
		placeholderStyle: placeholderDollar,
		trueLiteral:      "TRUE",
		falseLiteral:     "FALSE",
		dateStartExpr: func(q func(string) string) string {
			return "COALESCE(" + q("started_at") + ", " +
				q("created_at") + ")"
		},
		dateEndExpr: func(q func(string) string) string {
			return "COALESCE(" + q("ended_at") +
				", (SELECT MAX(m.timestamp) FROM messages m" +
				" WHERE m.session_id = " + outerSessionID(q) +
				" AND m.timestamp IS NOT NULL), " + q("started_at") +
				", " + q("created_at") + ")"
		},
		dateParam: func(ph string) string { return ph + "::timestamptz" },
		activityParam: func(ph string) string {
			return ph + "::timestamptz"
		},
		cursorActivityExpr: "COALESCE(ended_at, started_at, created_at)",
		cursorParam: func(ph string) string {
			return ph + "::timestamptz"
		},
		castCursor:             pgCastCursor,
		terminationExpr:        "COALESCE(ended_at, started_at, created_at)",
		terminationKind:        timestampTimestamptz,
		foldText:               postgresFoldSQL,
		caseInsensitiveLike:    "ILIKE",
		caseInsensitiveLikeEsc: `ESCAPE E'\\'`,
		regexPredicate: func(col, ph string) string {
			return col + " ~* " + ph
		},
		sidebarChildRelationships:   []string{"subagent", "fork"},
		canonicalChildRelationships: []string{"subagent", "fork", "continuation"},
		nullsLast:                   true,
		labelPredicate: func(q func(string) string, ph string) string {
			// Containment can use the GIN index on labels.
			return q("labels") + " @> ARRAY[" + ph + "::text]"
		},
		prLinkPredicate: func(col, repoPh, numPh, hostPh string) string {
			pred := "EXISTS (SELECT 1 FROM jsonb_array_elements(NULLIF(" +
				col + ", '')::jsonb) pl WHERE TRUE"
			if repoPh != "" {
				pred += " AND lower(pl->>'repository') = " + repoPh
			}
			if numPh != "" {
				pred += " AND (pl->>'number')::bigint = " + numPh
			}
			if hostPh != "" {
				pred += " AND lower(pl->>'host') = " + hostPh
			}
			return pred + ")"
		},
	}
}

// ClickHouseQueryDialect returns the ClickHouse SQL fragments used by the
// read-only ClickHouse mirror store. It does not couple to
// internal/clickhouse. ClickHouse differences from the row stores: recursive
// CTEs accept only UNION ALL, correlated subqueries are not relied on (the
// starred and orphan predicates use IN subqueries and the date-end expression
// reads the push-time last_message_at column), LIKE escapes with a backslash
// and has no ESCAPE clause, and regex matching goes through match() with an
// inline case-insensitive flag.
func ClickHouseQueryDialect() QueryDialect {
	return QueryDialect{
		name:             "clickhouse",
		position:         func(haystack, needle string) string { return "position(" + haystack + ", " + needle + ")" },
		placeholderStyle: placeholderQuestion,
		trueLiteral:      "true",
		falseLiteral:     "false",
		messageMembership: func(sessionID, pred string) string {
			return sessionID + " IN (SELECT m.session_id FROM messages m WHERE " + pred + ")"
		},
		signedWindowCounts:    true,
		fileActivityTimestamp: fileActivityRFC3339Expr,
		dateStartExpr: func(q func(string) string) string {
			return "COALESCE(" + q("started_at") + ", " + q("created_at") + ")"
		},
		dateEndExpr: func(q func(string) string) string {
			return "COALESCE(" + q("ended_at") + ", " + q("last_message_at") +
				", " + q("started_at") + ", " + q("created_at") + ")"
		},
		dateParam:           clickhouseTimestampParam,
		activityParam:       clickhouseTimestampParam,
		cursorActivityExpr:  "COALESCE(ended_at, started_at, created_at)",
		cursorParam:         clickhouseTimestampParam,
		castCursor:          clickhouseCastCursor,
		terminationExpr:     "COALESCE(ended_at, started_at, created_at)",
		terminationKind:     timestampCast,
		foldText:            ClickHouseFoldSQL,
		caseInsensitiveLike: "ILIKE",
		regexPredicate: func(col, ph string) string {
			return "match(" + col + ", concat('(?i)', " + ph + "))"
		},
		sidebarChildRelationships:   []string{"subagent", "fork"},
		canonicalChildRelationships: []string{"subagent", "fork", "continuation"},
		nullsLast:                   true,
		recursiveUnion:              "UNION ALL",
		starredPredicate: func(idExpr string) string {
			return idExpr + " IN (SELECT session_id FROM starred_sessions)"
		},
		labelPredicate: func(q func(string) string, ph string) string {
			return "has(" + q("labels") + ", " + ph + ")"
		},
		prLinkPredicate: func(col, repoPh, numPh, hostPh string) string {
			cond := "true"
			if repoPh != "" {
				cond += " AND lower(JSONExtractString(pl, 'repository')) = " + repoPh
			}
			if numPh != "" {
				cond += " AND JSONExtractInt(pl, 'number') = " + numPh
			}
			if hostPh != "" {
				cond += " AND lower(JSONExtractString(pl, 'host')) = " + hostPh
			}
			return "arrayExists(pl -> " + cond +
				", JSONExtractArrayRaw(" + col + "))"
		},
		orphanPredicate: func(sessionAlias, _ string) string {
			// NULL NOT IN (...) is unknown in SQL, so a child whose parent
			// id is NULL would drop out of the sidebar. NOT EXISTS treats
			// that row as an orphan; the IS NULL arm matches that.
			return "(" + sessionAlias + ".parent_session_id IS NULL OR " +
				sessionAlias + ".parent_session_id NOT IN (SELECT id FROM sessions))"
		},
	}
}

func clickhouseTimestampParam(ph string) string {
	return "parseDateTime64BestEffort(" + ph + ", 6, 'UTC')"
}

func clickhouseCastCursor(ph string, kind valueKind) string {
	switch kind {
	case kindTimestamp:
		return clickhouseTimestampParam(ph)
	case kindInt:
		return "toInt64(" + ph + ")"
	case kindReal:
		return "toFloat64(" + ph + ")"
	default:
		return ph
	}
}

func (d QueryDialect) placeholder(n int) string {
	if d.placeholderStyle == placeholderDollar {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}

// Qualify renders a safely quoted identifier path. Empty catalog/schema parts
// are skipped. Invalid identifiers panic because callers should only pass
// static backend-owned names, never user input.
func (d QueryDialect) Qualify(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		if !safeIdentifierRE.MatchString(p) {
			panic("unsafe SQL identifier: " + p)
		}
		out = append(out, `"`+p+`"`)
	}
	return strings.Join(out, ".")
}

var safeIdentifierRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// NormalizeSessionTimezone validates an IANA timezone name and returns the
// canonical UTC default used when callers omit it. "Local" is intentionally
// rejected because it depends on the server environment rather than naming a
// browser-selected zone.
func NormalizeSessionTimezone(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "UTC", nil
	}
	if name == "Local" {
		return "", fmt.Errorf("invalid timezone: %s", name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return "", fmt.Errorf("invalid timezone: %s", name)
	}
	return loc.String(), nil
}

func sessionDateBoundary(date, timezone string, nextDay bool) string {
	name, err := NormalizeSessionTimezone(timezone)
	if err != nil {
		// Public HTTP and service inputs validate before reaching the store.
		// Keep internal store callers deterministic if they violate that
		// contract rather than making SQL construction panic.
		name = "UTC"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.UTC
	}
	start, end, err := timeutil.DateBounds(date, loc)
	if err != nil {
		// Dates are likewise validated at public boundaries. Returning the
		// original value preserves the historical behavior for invalid
		// internal filters.
		return date
	}
	if nextDay {
		return end.UTC().Format(time.RFC3339)
	}
	return start.UTC().Format(time.RFC3339)
}

// QueryBuilder allocates dialect placeholders and collects bind parameters.
type QueryBuilder struct {
	dialect QueryDialect
	n       int
	args    []any
}

// NewQueryBuilder creates a builder whose first placeholder follows startIndex.
// For PostgreSQL, startIndex is the number of existing parameters.
func NewQueryBuilder(dialect QueryDialect, startIndex int) *QueryBuilder {
	return &QueryBuilder{dialect: dialect, n: startIndex}
}

func (b *QueryBuilder) Add(v any) string {
	b.n++
	b.args = append(b.args, v)
	return b.dialect.placeholder(b.n)
}

func (b *QueryBuilder) Args() []any {
	return append([]any{}, b.args...)
}

// WithoutTextFold returns the dialect for a server that can't run the fold.
func (d QueryDialect) WithoutTextFold() QueryDialect {
	d.foldText = nil
	return d
}

// FoldsText reports whether ordinary text is compared folded.
func (b *QueryBuilder) FoldsText() bool { return b.dialect.foldText != nil }

// TextMatchSQL matches ordinary text in col against param, a placeholder bound
// to an escaped LIKE pattern body.
func (b *QueryBuilder) TextMatchSQL(col, param string) string {
	if b.dialect.foldText == nil {
		return col + " " + b.dialect.caseInsensitiveLike + " '%'||" + param + "||'%'" + b.likeEscape()
	}
	if b.dialect.name == "postgres" {
		param += "::text"
	}
	return b.dialect.foldText(col) + " LIKE '%'||" + b.dialect.foldText(param) + "||'%'" + b.likeEscape()
}

// FoldText returns the SQL form of textmatch.Fold over expr, or expr itself
// when the dialect compares ordinary text by case only.
func (b *QueryBuilder) FoldText(expr string) string {
	if b.dialect.foldText == nil {
		return expr
	}
	return b.dialect.foldText(expr)
}

// foldWord folds a query word the way FoldText folds the column it is compared to.
func (b *QueryBuilder) foldWord(word string) string {
	if b.dialect.foldText == nil {
		return word
	}
	return textmatch.Fold(word)
}

// ContainsPredicate renders a parameterized substring match of ordinary text:
// message and thinking text, names, and paths.
func (b *QueryBuilder) ContainsPredicate(col, pattern string) string {
	if b.dialect.name == "sqlite" {
		return b.sqliteContainsPredicate("agentsview_text_contains", col, textmatch.Fold(pattern))
	}
	if b.dialect.foldText == nil {
		return b.CaseContainsPredicate(col, pattern)
	}
	like := "%" + EscapeLikePattern(pattern) + "%"
	ph := b.Add(like)
	if b.dialect.name == "postgres" {
		ph += "::text"
	}
	folded := b.dialect.foldText(col) + " LIKE " + b.dialect.foldText(ph) +
		b.likeEscape()
	if b.dialect.name != "clickhouse" {
		return folded
	}
	// ASCII text folds to its lowercase, which ILIKE matches far faster.
	return "if(length(" + col + ") = lengthUTF8(" + col + "), " +
		col + " ILIKE " + b.dialect.foldText(b.Add(like)) + ", " + folded + ")"
}

// sqliteContainsPredicate matches term in col with the Go function match. An
// ASCII term uses native LIKE, which already matches ASCII rows, so those never
// call Go.
func (b *QueryBuilder) sqliteContainsPredicate(match, col, term string) string {
	if !isASCIITerm(term) {
		return match + "(COALESCE(" + col + ", ''), " + b.Add(term) + ")"
	}
	like := b.CaseContainsPredicate(col, term)
	return "(" + like + " OR (length(" + col + ") <> octet_length(" + col + ")" +
		" AND " + match + "(" + col + ", " + b.Add(term) + ")))"
}

// CaseContainsPredicate renders a parameterized case-insensitive substring
// match, the rule for tool input and output.
func (b *QueryBuilder) CaseContainsPredicate(col, pattern string) string {
	ph := b.Add("%" + EscapeLikePattern(pattern) + "%")
	return col + " " + b.dialect.caseInsensitiveLike + " " + ph + b.likeEscape()
}

func (b *QueryBuilder) likeEscape() string {
	if b.dialect.caseInsensitiveLikeEsc == "" {
		return ""
	}
	return " " + b.dialect.caseInsensitiveLikeEsc
}

// RegexLiteralFilter adds substring prefilters for required regex text. In
// ordinary columns they read the fold, which the mirrors index.
func (b *QueryBuilder) RegexLiteralFilter(col string, texts []RegexText, ordinary bool) string {
	contains := b.CaseContainsPredicate
	if ordinary && b.dialect.foldText != nil {
		contains = func(col, text string) string {
			return b.ContainsPredicate(col, TrimmedLiteral(text))
		}
	}
	var filter strings.Builder
	for _, text := range texts {
		filter.WriteString(" AND ")
		if text.Decoded {
			filter.WriteString("(")
		}
		filter.WriteString(contains(col, text.Text))
		if text.Decoded {
			for _, alt := range LiteralEscapedText {
				filter.WriteString(" OR ")
				filter.WriteString(contains(col, alt))
			}
			filter.WriteString(")")
		}
	}
	return filter.String()
}

// RegexPredicate renders a parameterized regex predicate in the dialect's
// native syntax. Backends may still choose to evaluate regexes in Go.
func (b *QueryBuilder) RegexPredicate(col, pattern string) string {
	return b.dialect.regexPredicate(col, b.Add(pattern))
}

// CursorTimestamp binds an activity timestamp with the dialect's cursor cast.
func (b *QueryBuilder) CursorTimestamp(value string) string {
	return b.dialect.cursorParam(b.Add(value))
}

// CursorBeforePredicate renders the keyset pagination predicate used by
// session list queries ordered by recent activity DESC, id DESC.
func (b *QueryBuilder) CursorBeforePredicate(cur SessionCursor) string {
	ea := b.CursorTimestamp(cur.EndedAt)
	id := b.Add(cur.ID)
	return "(" + b.dialect.cursorActivityExpr + ", id) < (" + ea + ", " + id + ")"
}

func pgCastCursor(ph string, kind valueKind) string {
	switch kind {
	case kindTimestamp:
		return ph + "::timestamptz"
	case kindInt:
		return ph + "::bigint"
	case kindReal:
		return ph + "::double precision"
	default:
		return ph
	}
}

// timestampExpr returns a column reference that treats unset timestamps as NULL.
// SQLite stores empty strings for missing timestamps; other backends use real
// NULLs, so the column reference passes through unchanged.
func (d QueryDialect) timestampExpr(col string) string {
	if d.emptyStringIsNull {
		return "NULLIF(" + col + ", '')"
	}
	return col
}

// OrderByClause renders the session-list ordering for the resolved sort terms,
// each in its own direction, with id appended as a unique same-direction
// tie-breaker (unless id is already a sort term) so keyset pagination is
// deterministic. Sort expressions may add bind parameters (the secrets sort), so
// callers must render this at its textual position.
func (b *QueryBuilder) OrderByClause(rs []ResolvedSort, f SessionFilter) string {
	cols := appendIDTiebreaker(rs)
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = c.Sort.orderExpr(b, c.Desc, f) + " " + orderDirSQL(c.Desc)
	}
	return "ORDER BY " + strings.Join(parts, ", ")
}

// CursorPredicate renders the keyset pagination predicate matching an
// OrderByClause built from the same sort terms. Because per-key directions may
// differ, the predicate is the lexicographic expansion
//
//	(c1 OP1 v1) OR (c1 = v1 AND c2 OP2 v2) OR ...
//
// rather than a single row-value comparison (which is only valid when every
// column shares one direction). Each value is bound and cast per dialect for its
// column kind, and must already be the Go type produced by CursorPredicateValues
// (one value per resolved term, in order). Sort expressions are re-rendered for
// each clause they appear in so any bind parameters they add (the secrets sort)
// stay positionally aligned across dialects.
func (b *QueryBuilder) CursorPredicate(
	rs []ResolvedSort, f SessionFilter, values []any, id string,
) string {
	cols := appendIDTiebreaker(rs)
	vals := values
	if len(cols) > len(rs) {
		vals = append(append(make([]any, 0, len(cols)), values...), id)
	}
	clauses := make([]string, 0, len(cols))
	for j := range cols {
		parts := make([]string, 0, j+1)
		for i := range j {
			e := cols[i].Sort.orderExpr(b, cols[i].Desc, f)
			vp := b.dialect.castCursor(b.Add(vals[i]), cols[i].Sort.kind)
			parts = append(parts, e+" = "+vp)
		}
		op := ">"
		if cols[j].Desc {
			op = "<"
		}
		e := cols[j].Sort.orderExpr(b, cols[j].Desc, f)
		vp := b.dialect.castCursor(b.Add(vals[j]), cols[j].Sort.kind)
		parts = append(parts, e+" "+op+" "+vp)
		clauses = append(clauses, "("+strings.Join(parts, " AND ")+")")
	}
	return "(" + strings.Join(clauses, " OR ") + ")"
}

func orderDirSQL(desc bool) string {
	if desc {
		return "DESC"
	}
	return "ASC"
}

// LimitOffset renders a parameterized LIMIT/OFFSET clause.
func (b *QueryBuilder) LimitOffset(limit, offset int) string {
	limitPH := b.Add(limit)
	offsetPH := b.Add(offset)
	return "LIMIT " + limitPH + " OFFSET " + offsetPH
}

// Limit renders a parameterized LIMIT clause.
func (b *QueryBuilder) Limit(limit int) string {
	return "LIMIT " + b.Add(limit)
}

// EscapeLikePattern escapes SQL LIKE wildcard characters so a bind parameter
// is treated as literal user text.
func EscapeLikePattern(s string) string {
	r := strings.NewReplacer(
		`\`, `\\`, `%`, `\%`, `_`, `\_`,
	)
	return r.Replace(s)
}

// BuildSessionFilterSQL returns a WHERE clause and args for SessionFilter.
func BuildSessionFilterSQL(
	f SessionFilter, dialect QueryDialect,
) (string, []any) {
	b := NewQueryBuilder(dialect, 0)
	where := buildSessionFilterWithBuilder(f, b, "")
	return where, b.Args()
}

// BuildSessionBaseFilterSQL returns the base sidebar/list predicates without the
// child-relationship exclusion. Callers that handle root-vs-child selection
// separately should use this to avoid diverging filter logic across backends.
func BuildSessionBaseFilterSQL(
	f SessionFilter, dialect QueryDialect,
) (string, []any) {
	f = f.withSelectionDefaults(f.HasAnnotationFilter())
	b := NewQueryBuilder(dialect, 0)
	return sessionBaseMatch(f, b, "", true), b.Args()
}

func sessionBaseMatch(f SessionFilter, b *QueryBuilder, prefix string, annotations bool) string {
	q := func(col string) string { return prefix + col }
	preds := []string{
		b.dialect.nonEmptyPredicateSQL(q("message_count")),
		q("deleted_at") + " IS NULL",
	}
	if f.IncludeEmpty {
		preds = preds[1:]
	}
	filterPreds, oneShotPred := sessionFilterPredicates(f, b, q)
	preds = append(preds, filterPreds...)
	if oneShotPred != "" {
		preds = append(preds, oneShotPred)
	}
	// Callers select roots themselves, so label and pull request filters
	// keep a root whose tree holds a match.
	if annotations {
		if pred := annotationTreePredicate(f, b, q("id")); pred != "" {
			preds = append(preds, pred)
		}
	}
	return strings.Join(preds, " AND ")
}

// BuildSidebarRootSQL selects the sessions that start visible groups.
func BuildSidebarRootSQL(f SessionFilter, dialect QueryDialect) (string, []any) {
	f = f.withSelectionDefaults(f.HasAnnotationFilter())
	b := NewQueryBuilder(dialect, 0)
	return sidebarRootPredicate(f, b, "sessions", sessionBaseMatch(f, b, "", true)), b.Args()
}

// A nested parent can carry a continuation even when the parent itself
// fails a row filter. Only group starts need to match that filter.
func sidebarRootPredicate(f SessionFilter, b *QueryBuilder, alias, match string) string {
	d := b.dialect
	canonical := BuildCanonicalRootWhere(d, alias, f.IncludeOrphans)
	if !f.IncludeOrphans {
		return match + " AND " + canonical
	}
	// A matching descendant already supplies the parent's annotation.
	member := SessionTreeMemberPredicate(f, d, "p")
	nested := "NOT " + BuildCanonicalRootWhere(d, "p", false) + " AND " + hasParent(d, "p", "g", "g.deleted_at IS NULL")
	visible := member + " AND (" + nested + " OR (" + sessionBaseMatch(f, b, "p.", false) + "))"
	return match + " AND (" + canonical + " OR (" + alias + ".relationship_type = 'continuation' AND NOT " + hasParent(d, alias, "p", visible) + "))"
}

// hasParent is true when child has a parent, aliased parent, passing where.
func hasParent(d QueryDialect, child, parent, where string) string {
	sessions := "sessions " + parent
	switch {
	case d.name == "sqlite":
		return "EXISTS (SELECT 1 FROM " + sessions + " WHERE " + d.ParentRelation(child, parent) + " AND " + where + ")"
	case d.sidebarParentEdges != "":
		return child + ".id IN (SELECT edge.child_id FROM " + d.sidebarParentEdges + " edge JOIN " + sessions + " ON " + parent + ".id=edge.parent_id WHERE " + where + ")"
	}
	return child + ".parent_session_id IN (SELECT " + parent + ".id FROM " + sessions + " WHERE " + where + ")"
}

// StatsRootCountSQL counts the same canonical roots as an unfiltered sidebar.
func StatsRootCountSQL(dialect QueryDialect, excludeOneShot, excludeAutomated bool) (string, []any) {
	where, args := BuildSidebarRootSQL(SessionFilter{
		SidebarTree:    true,
		IncludeOrphans: true,
		ExcludeOneShot: excludeOneShot, ExcludeAutomated: excludeAutomated,
	}, dialect)
	return "(SELECT " + dialect.SignedAggregate("COUNT(*)") + " FROM sessions WHERE " + where + ")", args
}

// StatsTotalsRootWhere includes canonical roots and continuation segments in totals.
func StatsTotalsRootWhere(dialect QueryDialect) string {
	return "(relationship_type NOT IN (" + dialect.SidebarChildRelationshipsSQL() + ") OR " + BuildCanonicalRootWhere(dialect, "sessions", true) + ")"
}

func (d QueryDialect) SidebarChildRelationshipsSQL() string {
	quoted := make([]string, 0, len(d.sidebarChildRelationships))
	for _, rel := range d.sidebarChildRelationships {
		quoted = append(quoted, "'"+rel+"'")
	}
	return strings.Join(quoted, ", ")
}

func (d QueryDialect) CanonicalChildRelationshipsSQL() string {
	quoted := make([]string, 0, len(d.canonicalChildRelationships))
	for _, rel := range d.canonicalChildRelationships {
		quoted = append(quoted, "'"+rel+"'")
	}
	return strings.Join(quoted, ", ")
}

func CanonicalChildRelationshipPredicate(dialect QueryDialect, sessionAlias string) string {
	return sessionAlias + ".relationship_type IN (" + dialect.CanonicalChildRelationshipsSQL() + ")"
}

func SidebarOrphanPredicate(sessionAlias, parentAlias string) string {
	return `NOT EXISTS (
			SELECT 1
			FROM sessions ` + parentAlias + `
			WHERE ` + parentAlias + `.id = ` + sessionAlias + `.parent_session_id
		)`
}

// WithSidebarParentEdges uses the hosted parent links for sidebar traversal.
func (d QueryDialect) WithSidebarParentEdges(table string) QueryDialect {
	d.sidebarParentEdges = table
	return d
}

func (d QueryDialect) WithParentRelation(relation func(string, string) string) QueryDialect {
	d.parentRelation = relation
	return d
}

// WithOrphanPredicate overrides the missing-parent test when a query already
// provides resolved parent edges.
func (d QueryDialect) WithOrphanPredicate(predicate func(string, string) string) QueryDialect {
	d.orphanPredicate = predicate
	return d
}

// WithMachinePredicate overrides machine membership without multiplying session
// rows. Ordinary archives and replicas compare the scalar machine column.
func (d QueryDialect) WithMachinePredicate(predicate func(string, string, []string) string) QueryDialect {
	d.machinePredicate = predicate
	return d
}

// MachinePredicate renders a machine filter for one session. The session ID
// expression lets a backend match several contributing sources with EXISTS.
func (b *QueryBuilder) MachinePredicate(sessionIDExpr, machineExpr string, values []string) string {
	if b.dialect.machinePredicate == nil {
		return inPredicate(machineExpr, values, b)
	}
	if len(values) == 0 {
		return "1 = 0"
	}
	placeholders := make([]string, len(values))
	for i, value := range values {
		placeholders[i] = b.Add(value)
	}
	return b.dialect.machinePredicate(sessionIDExpr, machineExpr, placeholders)
}

func (d QueryDialect) ParentRelation(child, parent string) string {
	if d.parentRelation != nil {
		return d.parentRelation(child, parent)
	}
	return child + ".parent_session_id = " + parent + ".id"
}

func BuildCanonicalRootWhere(dialect QueryDialect, sessionAlias string, includeOrphans bool) string {
	base := `(NOT (` + CanonicalChildRelationshipPredicate(dialect, sessionAlias) + `) OR COALESCE(` + sessionAlias + `.parent_session_id, '') = '')`
	if !includeOrphans {
		return base
	}
	return `(` + base + ` OR (` +
		CanonicalChildRelationshipPredicate(dialect, sessionAlias) + ` AND ` +
		dialect.orphanPredicateSQL(sessionAlias, "parent") + `))`
}

func (d QueryDialect) nonEmptyPredicateSQL(col string) string {
	if d.nonEmptyPredicate != nil {
		return d.nonEmptyPredicate(col)
	}
	return col + " > 0"
}

func (b *QueryBuilder) dateEndGTEPredicate(q func(string) string, ts string) string {
	if b.dialect.dateEndGTE != nil {
		return b.dialect.dateEndGTE(q, b, ts)
	}
	return b.dialect.dateEndExpr(q) + " >= " + b.dialect.dateParam(b.Add(ts))
}

func buildSessionFilterWithBuilder(
	f SessionFilter, b *QueryBuilder, qualifier string,
) string {
	q := func(col string) string {
		if qualifier == "" {
			return col
		}
		return qualifier + "." + col
	}
	f = f.withSelectionDefaults(f.IDs != nil || f.HasAnnotationFilter())

	if f.IDs != nil {
		// Explicit hydration selects the requested rows rather than sidebar
		// roots and their descendants. Keep caller-supplied row filters.
		preds, oneShot := sessionFilterPredicates(f, b, q)
		if oneShot != "" {
			preds = append(preds, oneShot)
		}
		preds = append(preds, annotationPredicates(f, b, q)...)
		return strings.Join(append([]string{q("deleted_at") + " IS NULL"}, preds...), " AND ")
	}

	basePreds := []string{
		b.dialect.nonEmptyPredicateSQL(q("message_count")),
		q("deleted_at") + " IS NULL",
	}
	if f.IncludeEmpty {
		basePreds = basePreds[1:]
	}
	// Match each row when the caller requests a flat list or has resolved
	// opaque project keys to exact labels.
	if f.ProjectLabels != nil || f.IncludeChildren && f.Flat {
		filterPreds, oneShotPred := sessionFilterPredicates(f, b, q)
		allPreds := slices.Concat(basePreds, filterPreds)
		if oneShotPred != "" {
			allPreds = append(allPreds, oneShotPred)
		}
		allPreds = append(allPreds, annotationPredicates(f, b, q)...)
		return strings.Join(allPreds, " AND ")
	}
	// A flat list filtered by label or pull request matches each session
	// directly, so a launched worker appears even though it is a child.
	if !f.IncludeChildren && !f.HasAnnotationFilter() {
		basePreds = append(basePreds,
			q("relationship_type")+" NOT IN ("+b.dialect.SidebarChildRelationshipsSQL()+")")
	}

	if !f.IncludeChildren {
		filterPreds, oneShotPred := sessionFilterPredicates(f, b, q)
		allPreds := slices.Concat(basePreds, filterPreds)
		if oneShotPred != "" {
			allPreds = append(allPreds, oneShotPred)
		}
		allPreds = append(allPreds, annotationPredicates(f, b, q)...)
		return strings.Join(allPreds, " AND ")
	}

	baseWhere := strings.Join(basePreds, " AND ")
	// The model applies to each returned session, not to the tree root.
	rootF := f
	rootF.Model = ""
	rootF.IncludeEmpty = false
	// buildTree renders the tree CTE. It runs once per use because ClickHouse
	// placeholders are positional, so each copy needs its own arguments.
	buildTree := func() string {
		rootMatch := sidebarRootPredicate(rootF, b, "root_session", sessionBaseMatch(rootF, b, "root_session.", true))
		return "WITH RECURSIVE tree(id) AS (" +
			"SELECT root_session.id FROM sessions root_session" +
			" WHERE " + rootMatch +
			" " + b.dialect.RecursiveUnionSQL() + " " +
			"SELECT s.id " + b.dialect.recursiveChildJoinSQL() + b.dialect.ParentRelation("s", "t") +
			" WHERE " + SessionTreeMemberPredicate(f, b.dialect, "s") +
			") SELECT id FROM tree"
	}

	where := baseWhere + " AND " + q("id") + " IN (" + buildTree() + ")"
	if pred := sessionModelPredicate(f, b, q, buildTree); pred != "" {
		where += " AND " + pred
	}
	return where
}

// sessionModelPredicate matches a session by its own messages or usage
// events recorded under the model, correlated to the session row so the
// lookup stays bounded by the sessions the other filters select.
//
// On ClickHouse the message and usage tables are ordered by session, not
// model, so candidates (when given) narrows the read to the selected sessions.
func sessionModelPredicate(
	f SessionFilter, b *QueryBuilder, q func(string) string,
	candidates func() string,
) string {
	if f.Model == "" {
		return ""
	}
	id := q("id")
	if b.dialect.name == "clickhouse" {
		scope := func() string {
			if candidates == nil {
				return ""
			}
			return "session_id IN (" + candidates() + ") AND "
		}
		msgScope := scope()
		msgModel := b.Add(f.Model)
		useScope := scope()
		return "(" + id + " IN (SELECT session_id FROM messages m WHERE " + msgScope +
			"model = " + msgModel + " AND " + messageModelEvidence +
			") OR " + id + " IN (SELECT session_id FROM usage_events ue WHERE " + useScope +
			"model = " + b.Add(f.Model) + " AND " + usageModelEvidence + "))"
	}
	// The derived tables expose only sid, so an unqualified id resolves to
	// the outer session row instead of messages.id or usage_events.id.
	model := b.Add(f.Model)
	return "(EXISTS (SELECT 1 FROM (SELECT session_id AS sid FROM messages m WHERE model = " +
		model + " AND " + messageModelEvidence + ") m WHERE m.sid = " + id + ")" +
		" OR EXISTS (SELECT 1 FROM (SELECT session_id AS sid FROM usage_events ue WHERE model = " +
		b.Add(f.Model) + " AND " + usageModelEvidence + ") u WHERE u.sid = " + id + "))"
}

// SessionTreeMemberPredicate is the visibility every descendant in a session
// tree view must pass: not trashed, not empty, and inside the automation
// scope. The tree CTEs and the label and pull request ancestor walk share it
// so both reach the same sessions.
func SessionTreeMemberPredicate(
	f SessionFilter, dialect QueryDialect, sessionAlias string,
) string {
	f = f.withSelectionDefaults(f.HasAnnotationFilter())
	pred := sessionAlias + ".message_count > 0 AND " + sessionAlias + ".deleted_at IS NULL"
	if scope := dialect.AutomatedScopePredicate(NormalizeAutomatedScope(f.AutomatedScope, f.ExcludeAutomated), sessionAlias+".is_automated"); scope != "" {
		if f.SidebarTree && f.ExcludeAutomated && !f.AutomatedFilterSet && f.AutomatedScope == "" && dialect.name != "clickhouse" {
			linked := sessionAlias + ".relationship_type = 'subagent' AND "
			if dialect.name != "sqlite" {
				linked += "COALESCE(" + sessionAlias + ".parent_session_id, '') <> '' AND "
			}
			linked += "COALESCE(" + sessionAlias + ".parser_parent_session_id, '') = '' AND NOT " + SpawnEdgeExistsDialectSQL(sessionAlias, dialect)
			if dialect.name == "sqlite" {
				linked += " AND EXISTS (SELECT 1 FROM session_external_parents ep WHERE ep.session_id = " + sessionAlias + ".id AND ep.parent_session_id = " + sessionAlias + ".parent_session_id)"
			}
			scope = "(" + scope + " OR (" + linked + "))"
		}
		pred += " AND " + scope
	}
	if f.OneShotFilterSet && f.ExcludeOneShot && f.HasAnnotationFilter() {
		pred += " AND " + sessionAlias + ".user_message_count > 1"
	}
	return pred
}

// AutomatedScopePredicate renders a normalized scope against a boolean column.
func (d QueryDialect) AutomatedScopePredicate(scope, col string) string {
	switch scope {
	case "human":
		return col + " = " + d.falseLiteral
	case "automated":
		return col + " = " + d.trueLiteral
	default:
		return ""
	}
}

func sessionFilterPredicates(
	f SessionFilter, b *QueryBuilder, q func(string) string,
) ([]string, string) {
	var preds []string
	if f.IDs != nil {
		preds = append(preds, sessionIDsPredicate(f, b, q("id")))
	}
	if f.SessionID != "" {
		preds = append(preds, q("id")+" = "+b.Add(f.SessionID))
	}
	if f.ProjectLabels != nil {
		preds = append(preds,
			inPredicate(q("project"), f.ProjectLabels, b))
	} else if pred := b.ProjectPredicate(q("project"), f.Project, true); pred != "" {
		preds = append(preds, pred)
	}
	if pred := b.ProjectPredicate(q("project"), f.ExcludeProject, false); pred != "" {
		preds = append(preds, pred)
	}
	if f.Machine != "" {
		preds = append(preds,
			b.MachinePredicate(q("id"), q("machine"), splitCSV(f.Machine)))
	}
	if len(f.StartFolders) > 0 {
		preds = append(preds, inPredicate(q("start_cwd"), f.StartFolders, b))
		if len(f.StartFolderMachines) == 0 {
			preds = append(preds, "1 = 0")
		} else {
			preds = append(preds, inPredicate(q("machine"), f.StartFolderMachines, b))
		}
	}
	if f.GitBranch != "" {
		preds = append(preds, BranchPairPredicate(
			q("project"), q("git_branch"), f.GitBranch,
			func(s string) string { return b.Add(s) }))
	}
	if f.GitBranchExact != "" {
		preds = append(preds,
			q("git_branch")+" = "+b.Add(f.GitBranchExact))
	}
	if f.Agent != "" {
		preds = append(preds,
			inPredicate(q("agent"), splitCSV(f.Agent), b))
	}
	if f.Date != "" {
		start, end := sessionDateBoundary(f.Date, f.Timezone, false), sessionDateBoundary(f.Date, f.Timezone, true)
		if start == end {
			// A session spanning a skipped date still cannot overlap that empty interval.
			preds = append(preds, b.dialect.FalseLiteral())
		} else {
			preds = append(preds, "("+b.dateEndGTEPredicate(q, start)+" AND "+
				b.dialect.dateStartExpr(q)+" < "+b.dialect.dateParam(b.Add(end))+")")
		}
	}
	preds = append(preds, b.SessionDateRangePredicates(f.DateFrom, f.DateTo, f.Timezone, q)...)
	if f.ActiveSince != "" {
		preds = append(preds, b.dateEndGTEPredicate(q, f.ActiveSince))
	}
	if !f.ExcludeActiveSince.IsZero() {
		preds = append(preds, excludeActiveSincePredicate(f.ExcludeActiveSince, b, q))
	}
	if f.MinMessages > 0 {
		preds = append(preds,
			q("message_count")+" >= "+b.Add(f.MinMessages))
	}
	if f.MaxMessages > 0 {
		preds = append(preds,
			q("message_count")+" <= "+b.Add(f.MaxMessages))
	}
	if f.MinUserMessages > 0 {
		preds = append(preds,
			q("user_message_count")+" >= "+b.Add(f.MinUserMessages))
	}
	if pred := terminationPredicate(f, b, q); pred != "" {
		preds = append(preds, pred)
	}

	preds, oneShotPred := appendSessionVisibilityPredicates(
		preds, f, b, q,
	)
	if len(f.Outcome) > 0 {
		preds = append(preds,
			inPredicate(q("outcome"), f.Outcome, b))
	}
	if len(f.HealthGrade) > 0 {
		preds = append(preds,
			inPredicate(q("health_grade"), f.HealthGrade, b))
	}
	if f.MinToolFailures != nil {
		preds = append(preds,
			q("tool_failure_signal_count")+" >= "+
				b.Add(*f.MinToolFailures))
	}
	if f.HasSecret {
		pred := q("secret_leak_count") + " > 0"
		versions := nonEmpty(f.SecretsRulesVersions)
		if len(versions) > 0 {
			pred += " AND " + inPredicate(
				q("secrets_rules_version"), versions, b)
		}
		preds = append(preds, pred)
	}
	if f.Starred {
		preds = append(preds, b.dialect.starredPredicateSQL(q("id")))
	}
	// Last, so ClickHouse can restrict the model lookup to the sessions the
	// other filters already select.
	candidates := func() string {
		nf := f
		nf.Model = ""
		candQ := func(col string) string { return "cand." + col }
		cp, _ := sessionFilterPredicates(nf, b, candQ)
		// Label and pull request filters select sessions on the outer
		// query, so narrow the model lookup by them too.
		cp = append(cp, annotationPredicates(nf, b, candQ)...)
		return "SELECT cand.id FROM sessions cand WHERE " +
			strings.Join(append([]string{"1 = 1"}, cp...), " AND ")
	}
	if pred := sessionModelPredicate(f, b, q, candidates); pred != "" {
		preds = append(preds, pred)
	}
	return preds, oneShotPred
}

// HasAnnotationFilter reports whether the filter selects sessions by label
// or pull request link.
func (f SessionFilter) HasAnnotationFilter() bool {
	return len(f.Labels) > 0 || !f.PR.IsZero()
}

// withSelectionDefaults lifts implicit exclusions for an explicit selection.
// Caller-supplied one-shot and automation filters still apply.
func (f SessionFilter) withSelectionDefaults(explicitSelection bool) SessionFilter {
	if explicitSelection {
		if !f.OneShotFilterSet {
			f.ExcludeOneShot = false
		}
		if !f.AutomatedFilterSet {
			f.ExcludeAutomated = false
		}
	}
	return f
}

// annotationPredicates renders the label and pull request filters against
// one session row.
func annotationPredicates(
	f SessionFilter, b *QueryBuilder, q func(string) string,
) []string {
	var preds []string
	for _, label := range f.Labels {
		preds = append(preds, b.dialect.labelPredicateSQL(q, b.Add(label)))
	}
	if !f.PR.IsZero() {
		repoPh := ""
		if f.PR.Repository != "" {
			repoPh = b.Add(strings.ToLower(f.PR.Repository))
		}
		numPh := ""
		if f.PR.Number > 0 {
			numPh = b.Add(f.PR.Number)
		}
		hostPh := ""
		if f.PR.Host != "" {
			hostPh = b.Add(strings.ToLower(f.PR.Host))
		}
		preds = append(preds,
			b.dialect.prLinkPredicateSQL(q("id"), q("pr_links"), repoPh, numPh, hostPh))
	}
	return preds
}

// annotationTreePredicate keeps idExpr when it names a session that matches
// the label and pull request filters or an ancestor of one. Tree views use
// it on their roots, so a launcher's tree appears when only one of its
// workers carries the label or pull request. The walk passes only sessions
// the tree views would show, so a match hidden behind a trashed, empty, or
// out-of-scope session keeps no root.
func annotationTreePredicate(
	f SessionFilter, b *QueryBuilder, idExpr string,
) string {
	preds := annotationPredicates(f, b, func(col string) string {
		return "annotated_session." + col
	})
	if len(preds) == 0 {
		return ""
	}
	return matchingAncestorPredicate(f, b, idExpr, strings.Join(preds, " AND "))
}

func matchingAncestorPredicate(f SessionFilter, b *QueryBuilder, idExpr, match string) string {
	return idExpr + " IN (WITH RECURSIVE annotated(id) AS (" +
		"SELECT annotated_session.id FROM sessions annotated_session" +
		" WHERE " + SessionTreeMemberPredicate(f, b.dialect, "annotated_session") +
		" AND " + match +
		" " + b.dialect.RecursiveUnionSQL() + " " +
		"SELECT annotated_parent.id FROM sessions annotated_parent" +
		" JOIN sessions annotated_child ON " +
		b.dialect.ParentRelation("annotated_child", "annotated_parent") +
		" JOIN annotated ON annotated_child.id = annotated.id" +
		" WHERE " + SessionTreeMemberPredicate(f, b.dialect, "annotated_parent") +
		") SELECT id FROM annotated)"
}

// ExcludeActiveSincePredicate returns a boolean expression that is true when
// a session's last activity is at or before cutoff, or unknown.
func (b *QueryBuilder) ExcludeActiveSincePredicate(cutoff time.Time) string {
	return excludeActiveSincePredicate(cutoff, b, func(col string) string { return col })
}

func excludeActiveSincePredicate(cutoff time.Time, b *QueryBuilder, q func(string) string) string {
	activity := b.activityExpr(q(""))
	if b.dialect.name == "sqlite" {
		activity = b.dialect.dateParam(activity)
	}
	param := b.dialect.dateParam(b.Add(cutoff.UTC().Format(time.RFC3339Nano)))
	return "COALESCE(" + activity + " <= " + param + ", " + b.dialect.trueLiteral + ")"
}

func appendSessionVisibilityPredicates(
	preds []string,
	f SessionFilter,
	b *QueryBuilder,
	q func(string) string,
) ([]string, string) {
	scope := NormalizeAutomatedScope(f.AutomatedScope, f.ExcludeAutomated)
	oneShotPred := ""
	if f.ExcludeOneShot {
		pred := oneShotPredicate(f, b, q, scope)
		if f.IncludeChildren {
			oneShotPred = pred
		} else {
			preds = append(preds, pred)
		}
	}
	if pred := b.dialect.AutomatedScopePredicate(scope, q("is_automated")); pred != "" {
		preds = append(preds, pred)
	}
	return preds, oneShotPred
}

// oneShotPredicate builds the ExcludeOneShot predicate: sessions with a
// single user message are dropped unless automated (outside "human" scope)
// or, when ChildExemptOneShot is set (semantic/hybrid content-search scope
// only), the session is a child — nearly all non-automated subagent
// transcripts carry exactly one user message, so without the carve-out the
// one-shot gate would hide the subordinate units the Scope filter governs.
// With ChildExemptOneShot false the emitted SQL is byte-identical to the
// historical predicate.
func oneShotPredicate(
	f SessionFilter, b *QueryBuilder, q func(string) string, scope string,
) string {
	conds := []string{q("user_message_count") + " > 1"}
	if scope != "human" && (!f.OneShotFilterSet || !f.HasAnnotationFilter()) {
		conds = append(conds,
			q("is_automated")+" = "+b.dialect.trueLiteral)
	}
	if f.ChildExemptOneShot {
		conds = append(conds,
			q("relationship_type")+" IN ("+
				b.dialect.SidebarChildRelationshipsSQL()+")",
			q("parent_session_id")+" <> ''")
	}
	if len(conds) == 1 {
		return conds[0]
	}
	return "(" + strings.Join(conds, " OR ") + ")"
}

// buildSessionBaseFilter returns a WHERE clause and args containing the base
// predicates (message_count > 0, deleted_at IS NULL) plus user-facing filter
// predicates (project, machine, agent, date, etc.) WITHOUT the relationship_type
// exclusion. Callers that handle root-vs-child discrimination externally (e.g.
// via BuildCanonicalRootWhere) should use this instead of buildSessionFilter.
func buildSessionBaseFilter(f SessionFilter) (string, []any) {
	return BuildSessionBaseFilterSQL(f, SQLiteQueryDialect())
}

func inPredicate(col string, values []string, b *QueryBuilder) string {
	if len(values) == 0 {
		return "1 = 0"
	}
	return b.ValuesPredicate(col, values, true)
}

// ProjectPredicate prefers an existing project name to a comma-separated list.
func (b *QueryBuilder) ProjectPredicate(col, raw string, include bool) string {
	if !strings.Contains(raw, ",") {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		return b.ValuesPredicate(col, []string{raw}, include)
	}
	values := CSVFilterValues(raw)
	exact := col + " = " + b.Add(raw)
	members := inPredicate(col, values, b)
	pred := "(" + exact + " OR (" + members + " AND NOT EXISTS (SELECT 1 FROM sessions WHERE project = " + b.Add(raw) + " AND deleted_at IS NULL)))"
	if !include {
		return "NOT " + pred
	}
	return pred
}

// ValuesPredicate renders membership and ignores empty optional filters.
func (b *QueryBuilder) ValuesPredicate(col string, values []string, include bool) string {
	if len(values) == 0 {
		return ""
	}
	equalOp, listOp := " = ", " IN "
	if !include {
		equalOp, listOp = " != ", " NOT IN "
	}
	if len(values) == 1 {
		return col + equalOp + b.Add(values[0])
	}
	placeholders := make([]string, len(values))
	for i, v := range values {
		placeholders[i] = b.Add(v)
	}
	return col + listOp + "(" + strings.Join(placeholders, ",") + ")"
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// The separators are unit/record separators so comma-delimited filters can
// carry project or branch names containing commas.
const (
	branchFilterSep = "\x1f"
	branchListSep   = "\x1e"

	// NoBranchFilterToken is the plain branch-name filter value for sessions
	// whose branch is empty. Empty itself means no active filter in URLs/stores.
	NoBranchFilterToken = "\x1dno_branch"
	// NoBranchMatchToken is the explicit fail-closed value used when two active
	// inclusion filters have no overlap.
	NoBranchMatchToken = "\x1dno_branch_match"
)

// EncodeBranchFilterToken builds the opaque (project, branch) filter token.
// Keying by (project, branch) keeps same-named branches across repos distinct;
// the frontend passes the token back verbatim.
func EncodeBranchFilterToken(project, branch string) string {
	return project + branchFilterSep + branch
}

// ErrBranchWithoutProject flags a branch filter with no project to scope it.
// Surfaces translate it into their own parameter wording.
var ErrBranchWithoutProject = errors.New("branch filter requires a project")

// BranchFilterToken encodes a plain (project, branch) pair into a filter
// token, or "" (no error) if branch is empty. Errors with
// ErrBranchWithoutProject if branch is set but project is not.
func BranchFilterToken(project, branch string) (string, error) {
	if branch == "" {
		return "", nil
	}
	if project == "" {
		return "", ErrBranchWithoutProject
	}
	return EncodeBranchFilterToken(project, branch), nil
}

// SplitBranchFilterTokens decodes a branchListSep-joined list of
// EncodeBranchFilterToken values into (project, branch) pairs, dropping blank or
// separator-less tokens. Shared across backends so they decode identically.
func SplitBranchFilterTokens(s string) []BranchInfo {
	parts := strings.Split(s, branchListSep)
	out := make([]BranchInfo, 0, len(parts))
	for _, p := range parts {
		project, branch, ok := strings.Cut(p, branchFilterSep)
		if !ok {
			continue
		}
		out = append(out, BranchInfo{
			Project: project,
			Branch:  branch,
			Token:   EncodeBranchFilterToken(project, branch),
		})
	}
	return out
}

// RewriteQualifiedBranchFilterProjects rewrites only the project component of
// project-qualified branch tokens. Plain branch names and sentinel values pass
// through unchanged.
func RewriteQualifiedBranchFilterProjects(
	tokens string,
	rewrite func(string) (string, error),
) (string, error) {
	parts := strings.Split(tokens, branchListSep)
	for i, token := range parts {
		project, branch, qualified := strings.Cut(token, branchFilterSep)
		if !qualified {
			continue
		}
		rewritten, err := rewrite(project)
		if err != nil {
			return "", err
		}
		parts[i] = EncodeBranchFilterToken(rewritten, branch)
	}
	return strings.Join(parts, branchListSep), nil
}

// IntersectBranchFilterTokens ANDs two branch include lists. Two values match
// when they name the same branch and do not name different projects; a value
// without a project matches the branch in any project, and the
// project-qualified value of a matching pair is kept because it is narrower.
// Both lists must name projects the same way, so callers resolve opaque
// project keys to labels first. An empty list applies no filter, and an empty
// overlap returns NoBranchMatchToken so the query fails closed.
func IntersectBranchFilterTokens(left, right string) string {
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	var out []string
	seen := make(map[string]bool)
	for l := range strings.SplitSeq(left, branchListSep) {
		for r := range strings.SplitSeq(right, branchListSep) {
			value, ok := intersectBranchFilterValue(l, r)
			if ok && !seen[value] {
				seen[value] = true
				out = append(out, value)
			}
		}
	}
	if len(out) == 0 {
		return NoBranchMatchToken
	}
	return strings.Join(out, branchListSep)
}

func intersectBranchFilterValue(left, right string) (string, bool) {
	if left == "" || right == "" ||
		left == NoBranchMatchToken || right == NoBranchMatchToken {
		return "", false
	}
	leftProject, leftBranch, leftQualified := splitBranchFilterValue(left)
	rightProject, rightBranch, rightQualified := splitBranchFilterValue(right)
	if leftBranch != rightBranch {
		return "", false
	}
	switch {
	case leftQualified && rightQualified:
		return left, leftProject == rightProject
	case rightQualified:
		return right, true
	default:
		return left, true
	}
}

// splitBranchFilterValue returns the project and branch a filter value names
// and whether it names a project at all. A qualified value can name the empty
// project, which is one project; plain branch names and the no-branch token
// are unqualified and match every project.
func splitBranchFilterValue(value string) (project, branch string, qualified bool) {
	if value == NoBranchFilterToken {
		return "", "", false
	}
	project, branch, qualified = strings.Cut(value, branchFilterSep)
	if !qualified {
		return "", value, false
	}
	return project, branch, true
}

// BranchPairPredicate accepts current branch-name values and legacy
// (project, branch) tokens. Plain branch names match across the separately
// applied project filter; legacy tokens retain old shared URLs precisely.
// The explicit no-match sentinel fails closed instead of matching a real name.
func BranchPairPredicate(
	projectCol, branchCol, tokens string, placeholder func(string) string,
) string {
	for token := range strings.SplitSeq(tokens, branchListSep) {
		if token == NoBranchMatchToken {
			return "1 = 0"
		}
	}

	parts := make([]string, 0, strings.Count(tokens, branchListSep)+1)
	for token := range strings.SplitSeq(tokens, branchListSep) {
		if token == "" {
			continue
		}
		if token == NoBranchFilterToken {
			parts = append(parts, branchCol+" = "+placeholder(""))
			continue
		}
		project, branch, legacy := strings.Cut(token, branchFilterSep)
		if legacy {
			parts = append(parts, "("+projectCol+" = "+placeholder(project)+
				" AND "+branchCol+" = "+placeholder(branch)+")")
			continue
		}
		parts = append(parts, branchCol+" = "+placeholder(token))
	}
	if len(parts) == 0 {
		return "1 = 0"
	}
	return orTree(parts)
}

// orTree ORs predicates together, nesting them as a balanced tree so
// the parse depth stays logarithmic. A flat OR chain parses left-deep,
// and SQLite caps expression nesting at 1000 — which a branch filter
// can exceed (deselect-all in the usage branch dropdown excludes every
// known (project, branch) pair).
func orTree(parts []string) string {
	return predicateTree(parts, " OR ")
}

func predicateTree(parts []string, op string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	mid := len(parts) / 2
	return "(" + predicateTree(parts[:mid], op) + op + predicateTree(parts[mid:], op) + ")"
}

func nonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func terminationPredicate(f SessionFilter, b *QueryBuilder, q func(string) string) string {
	activeSince := func(cutoff time.Time) string {
		activity := b.dialect.terminationExpr + " > "
		own := activity + b.terminationParam(cutoff)
		tree := matchingAncestorPredicate(f, b, q("id"), activity+b.terminationParam(cutoff))
		return "(" + own + " OR " + tree + ")"
	}
	return renderTerminationPredicate(f.Termination, q("termination_status"), activeSince)
}

// TerminationUsesTime reports whether a termination filter compares
// session times with the current time.
func TerminationUsesTime(status string) bool {
	for part := range strings.SplitSeq(status, ",") {
		switch strings.TrimSpace(part) {
		case "active", "stale", "unclean":
			return true
		}
	}
	return false
}

func renderTerminationPredicate(status, statusExpr string, activeSince func(time.Time) string) string {
	if status == "" || status == "all" {
		return ""
	}
	now := time.Now().UTC()
	activeCutoff := now.Add(-activeWindow)
	staleCutoff := now.Add(-staleWindow)
	flagged := statusExpr +
		" IN ('tool_call_pending', 'truncated')"

	parts := strings.Split(status, ",")
	preds := make([]string, 0, len(parts))
	for _, p := range parts {
		switch strings.TrimSpace(p) {
		case "active":
			preds = append(preds, activeSince(activeCutoff))
		case "stale":
			pred := activeSince(staleCutoff) + " AND NOT (" + activeSince(activeCutoff) + ")"
			preds = append(preds, "("+pred+" AND "+flagged+")")
		case "unclean":
			pred := "NOT (" + activeSince(staleCutoff) + ")"
			preds = append(preds, "("+pred+" AND "+flagged+")")
		case "clean":
			preds = append(preds,
				statusExpr+" = 'clean'")
		case "awaiting_user":
			preds = append(preds,
				statusExpr+" = 'awaiting_user'")
		}
	}
	if len(preds) == 0 {
		return ""
	}
	if len(preds) == 1 {
		return preds[0]
	}
	return "(" + strings.Join(preds, " OR ") + ")"
}

func (b *QueryBuilder) terminationParam(t time.Time) string {
	switch b.dialect.terminationKind {
	case timestampUnixSeconds:
		return b.Add(t.Unix())
	case timestampTimestamptz:
		return b.Add(t)
	case timestampCast:
		return b.dialect.activityParam(b.Add(t.Format(time.RFC3339)))
	default:
		return b.dialect.activityParam(b.Add(t))
	}
}

// SessionDateRangePredicates matches sessions whose activity overlaps the inclusive
// calendar-date range. Empty bounds add no restriction, as in session listing.
func (b *QueryBuilder) SessionDateRangePredicates(dateFrom, dateTo, timezone string, q func(string) string) []string {
	var start, end string
	if dateFrom != "" {
		start = sessionDateBoundary(dateFrom, timezone, false)
	}
	if dateTo != "" {
		end = sessionDateBoundary(dateTo, timezone, true)
	}
	if start != "" && start == end {
		return []string{b.dialect.FalseLiteral()}
	}
	var preds []string
	if start != "" {
		preds = append(preds, b.dateEndGTEPredicate(q, start))
	}
	if end != "" {
		preds = append(preds, b.dialect.dateStartExpr(q)+" < "+b.dialect.dateParam(b.Add(end)))
	}
	return preds
}

// sessionIDsPredicate uses equality for exact IDs and literal, case-sensitive
// tilde suffixes for raw IDs. SQL LIKE would treat ID characters as wildcards.
func sessionIDsPredicate(f SessionFilter, b *QueryBuilder, col string) string {
	parts := []string{inPredicate(col, f.IDs, b)}
	if !f.IDsExact {
		for _, id := range f.IDs {
			if strings.Contains(id, "~") {
				continue
			}
			suffix := "~" + id
			ph := b.Add(suffix)
			n := strconv.Itoa(utf8.RuneCountInString(suffix))
			switch b.dialect.name {
			case "sqlite":
				parts = append(parts, "substr("+col+", -"+n+") = "+ph)
			case "clickhouse":
				parts = append(parts, "endsWith("+col+", "+ph+")")
			default:
				parts = append(parts, "right("+col+", "+n+") = "+ph)
			}
		}
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// IsCanonicalChildRelationship reports whether rel places a session under its
// parent in a session tree. Every dialect shares this set.
func IsCanonicalChildRelationship(rel string) bool {
	return slices.Contains(SQLiteQueryDialect().canonicalChildRelationships, rel)
}

// IsSidebarChildRelationship reports whether rel hides a session from flat
// session lists and searches unless children are included. Every dialect
// shares this set.
func IsSidebarChildRelationship(rel string) bool {
	return slices.Contains(SQLiteQueryDialect().sidebarChildRelationships, rel)
}
