package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/stringutil"
)

// SearchContent implements content search for the PostgreSQL read-only store.
// Natural keyword queries use the dialogue word index. Explicit expressions
// retain their Boolean structure and literal operands.
func (s *Store) SearchContent(
	ctx context.Context, f db.ContentSearchFilter,
) (page db.ContentSearchPage, err error) {
	if f.Limit <= 0 || f.Limit > db.MaxContentSearchLimit {
		f.Limit = db.DefaultContentSearchLimit
	}
	if f.Pattern == "" {
		return db.ContentSearchPage{}, nil
	}
	if err := db.ApplyToolFilters(&f); err != nil {
		return db.ContentSearchPage{}, err
	}
	if f.Cursor < 0 {
		return db.ContentSearchPage{}, &db.SearchInputError{Msg: "search: cursor must not be negative"}
	}

	if f.Mode == "terms" || f.Mode == "fts" || f.Mode == "hybrid" {
		var span trace.Span
		ctx, span = otel.Tracer("go.kenn.io/agentsview/internal/postgres").Start(ctx, "postgres.search_content_"+f.Mode)
		span.SetAttributes(attribute.Int("search.limit", f.Limit), attribute.Int("search.cursor", f.Cursor), attribute.Bool("db.cockroach", s.cockroach))
		defer func() {
			if err != nil {
				recordSpanError(span, err)
			}
			span.SetAttributes(attribute.Int("search.matches", len(page.Matches)))
			span.End()
		}()
	}
	// Semantic and hybrid validate Sources themselves (messages only) ahead
	// of the substring/regex/fts source-set default just below, which fills
	// in tool_input/tool_result that neither mode supports -- mirroring
	// internal/db's SearchContent so an empty Sources field is not defaulted
	// out from under ValidateSemanticFilter's empty-or-messages-only check.
	if f.Mode == "semantic" || f.Mode == "hybrid" {
		// Validate input the same way SQLite's semantic/hybrid paths do
		// before reporting the capability gate: an invalid request (bad
		// cursor, non-messages source) must return the same 400
		// SearchInputError on every backend rather than a 501 here and a
		// 400 on SQLite (backend parity, see AGENTS.md).
		if err := db.ValidateSemanticFilter(f); err != nil {
			return db.ContentSearchPage{}, err
		}
		if s.getVectorSearcher() == nil && (f.Mode != "hybrid" || !f.KeywordOnly) {
			return db.ContentSearchPage{}, s.semanticUnavailableError()
		}
		if f.Mode == "semantic" {
			return s.searchContentSemanticPG(ctx, f)
		}
		return s.searchContentHybridPG(ctx, f)
	}
	if f.Mode == "terms" {
		return s.searchContentTermsPG(ctx, f)
	}

	if err := db.ValidateContentSearchScope(f.Scope); err != nil {
		return db.ContentSearchPage{}, err
	}

	if len(f.Sources) == 0 {
		f.Sources = []string{"messages", "tool_input", "tool_result"}
		if f.Mode == "" || f.Mode == "substring" || f.Mode == "regex" || f.Mode == "literal" {
			f.Sources = append(f.Sources, "thinking")
		}
	}
	for _, src := range f.Sources {
		if src != "messages" && src != "thinking" && src != "tool_input" && src != "tool_result" {
			return db.ContentSearchPage{},
				&db.SearchInputError{Msg: fmt.Sprintf("search: unknown source %q", src)}
		}
	}
	switch f.Mode {
	case "", "substring":
		if f.Operation != "" {
			return s.searchContentRegexPG(ctx, f)
		}
		return s.searchContentSubstringPG(ctx, f)
	case "fts":
		f.Sources = []string{"messages"}
		return s.searchContentSubstringPG(ctx, f)
	case "regex":
		return s.searchContentRegexPG(ctx, f)
	case "literal":
		return s.searchContentMatchPG(ctx, f, db.LiteralRequiredText(f.Pattern), db.LiteralMatcher(f.Pattern))
	default:
		return db.ContentSearchPage{},
			&db.SearchInputError{Msg: fmt.Sprintf("search: invalid mode %q", f.Mode)}
	}
}

// pgHasSource reports whether src is in f.Sources.
func pgHasSource(f db.ContentSearchFilter, src string) bool {
	return slices.Contains(f.Sources, src)
}

// pgImageTextSearched mirrors SQLite: image text records no result status.
// Tool filters apply through the owning call or event (pgFilteredImageText).
func pgImageTextSearched(f db.ContentSearchFilter) bool {
	return !f.FailedOnly
}

// pgFilteredImageText applies the tool filter to the call and event image
// branches pgImageTextBranches returns.
func pgFilteredImageText(f db.ContentSearchFilter, pb *paramBuilder, branches []string) []string {
	branches[0] += pgToolCallFilter(f, pb)
	branches[1] += pgToolEventFilter(f, pb)
	return branches
}

// pgToolCallFilter narrows a branch over tool_calls aliased tc.
func pgToolCallFilter(f db.ContentSearchFilter, pb *paramBuilder) string {
	sql := ""
	if f.Tool != "" {
		sql += " AND tc.tool_name = " + pb.add(f.Tool)
	}
	// ApplyToolFilters validates the operation before search builds this filter.
	if categories, _ := db.FileOperationCategories(f.Operation); len(categories) > 0 {
		params := make([]string, len(categories))
		for i, c := range categories {
			params[i] = pb.add(c)
		}
		sql += " AND tc.category IN (" + strings.Join(params, ", ") + ")"
	}
	return sql
}

// pgToolEventFilter narrows a branch over tool_result_events aliased tre. An
// event names its tool only through its call, found by position: tool_use_id
// can be empty or reused within a session.
func pgToolEventFilter(f db.ContentSearchFilter, pb *paramBuilder) string {
	sql := ""
	if f.FailedOnly {
		sql += " AND tre.status = 'errored'"
	}
	if f.Tool != "" {
		sql += " AND EXISTS (SELECT 1 FROM tool_calls ttc" +
			" WHERE ttc.session_id = tre.session_id AND ttc.message_ordinal = tre.tool_call_message_ordinal" +
			" AND ttc.call_index = tre.call_index AND ttc.tool_name = " + pb.add(f.Tool) + ")"
	}
	return sql
}

// appendExcludeSessionIDsPG adds `NOT (col = ANY($n))` using a Postgres text
// array bind. Empty IDs are a no-op so callers can thread ContentSearchFilter
// through without a nil check.
func appendExcludeSessionIDsPG(
	where string, args []any, col string, ids []string,
) (string, []any) {
	ids = db.NormalizeExcludeSessionIDs(ids)
	if len(ids) == 0 {
		return where, args
	}
	out := make([]any, 0, len(args)+1)
	out = append(out, args...)
	out = append(out, ids)
	return where + fmt.Sprintf(" AND NOT (%s = ANY($%d))", col, len(out)), out
}

// searchContentSubstringPG runs ILIKE-based UNION ALL across the selected
// sources, scoped to qualifying sessions via a WITH scoped CTE.
func (s *Store) searchContentSubstringPG(
	ctx context.Context, f db.ContentSearchFilter,
) (db.ContentSearchPage, error) {
	f, words, ranked := db.RouteContentWords(f)
	ranked = ranked && !s.cockroach
	if ranked && s.readTx == nil {
		tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		defer func() { _ = tx.Rollback() }()
		s = s.readView(tx)
	}
	scopeWhere, scopeArgs := db.BuildContentScopeSQL(f, s.sessionDialect())
	scopeWhere, scopeArgs = appendExcludeSessionIDsPG(
		scopeWhere, scopeArgs, "id", f.ExcludeSessionIDs)
	if ranked && f.Mode == "fts" {
		return s.searchContentWordsPG(ctx, f, words, scopeWhere, scopeArgs)
	}
	escapedPat := escapeLike(f.Pattern)

	pb := &paramBuilder{
		n:    len(scopeArgs),
		args: append([]any{}, scopeArgs...),
	}

	var branches []string
	if f.MessageRowPredicate() != "" {
		var op string
		if f.Mode == "fts" {
			var err error
			op, err = s.cjkOperator(ctx, f.Pattern)
			if err != nil {
				return db.ContentSearchPage{}, err
			}
		}
		branch, err := pgMessagesBranch(ctx, s.textDialect(), f, escapedPat, pb, op)
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		branches = append(branches, branch)
		if f.Mode == "" || f.Mode == "substring" {
			predicate := f.MessageMatch(
				func() string { return pgCaseMatch("it.text", pb, escapedPat) },
				func() string { return textMatch(s.textDialect(), "it.text", pb, escapedPat) })
			branches = append(branches, pgPromptImageBranch(f, predicate, "snippet", ""))
		}
	}
	if pgHasSource(f, "thinking") {
		branch, err := pgThinkingBranch(s.textDialect(), f, escapedPat, pb)
		if err != nil {
			return db.ContentSearchPage{}, err
		}
		branches = append(branches, branch)
	}
	if pgHasSource(f, "tool_input") {
		branches = append(branches, pgToolInputBranch(f, escapedPat, pb)+pgToolCallFilter(f, pb))
	}
	if pgHasSource(f, "tool_result") {
		if !f.FailedOnly {
			branches = append(branches, pgToolResultContentBranch(f, escapedPat, pb)+pgToolCallFilter(f, pb))
		}
		branches = append(branches, pgToolResultEventsBranch(f, escapedPat, pb)+pgToolEventFilter(f, pb))
		if pgImageTextSearched(f) {
			predicate := fmt.Sprintf("it.text ILIKE '%%'||%s||'%%' ESCAPE E'\\\\'", pb.add("%"+escapedPat+"%"))
			branches = append(branches, pgFilteredImageText(f, pb, pgImageTextBranches(f, predicate, "snippet", ""))...)
		}
	}
	if len(branches) == 0 {
		return db.ContentSearchPage{}, nil
	}

	countArgs := append([]any(nil), pb.args...)
	limitP := pb.add(f.Limit + 1)
	offsetP := pb.add(f.Cursor)
	query := "WITH scoped AS (SELECT id FROM sessions WHERE " + scopeWhere + ") " +
		"SELECT session_id, project, agent, transcript_revision, location, role, tool_name, " +
		"ordinal, ts, snippet, " + strconv.Itoa(len(words.Terms)) + " FROM (" +
		strings.Join(branches, " UNION ALL ") +
		") sub ORDER BY sort_ts DESC NULLS LAST, session_id ASC, ordinal ASC, src ASC, row_id ASC, snippet ASC " +
		"LIMIT " + limitP + " OFFSET " + offsetP

	exactCount := 0
	if ranked && f.Cursor > 0 {
		countQuery := "WITH scoped AS (SELECT id FROM sessions WHERE " + scopeWhere + ") SELECT count(*) FROM (" + strings.Join(branches, " UNION ALL ") + ") sub"
		if err := s.pg.QueryRowContext(ctx, s.latin1SearchSQL(countQuery), countArgs...).Scan(&exactCount); err != nil {
			return db.ContentSearchPage{}, fmt.Errorf("pg content count: %w", err)
		}
		if exactCount <= f.Cursor {
			originalCursor := f.Cursor
			f.Cursor -= exactCount
			page, err := s.searchContentWordsPG(ctx, f, words, scopeWhere, scopeArgs)
			if page.NextCursor != 0 {
				page.NextCursor = originalCursor + f.Limit
			}
			return page, err
		}
	}
	page, err := s.scanPGContentMatches(ctx, query, pb.args, f.Limit, f.Cursor,
		func(location, body string) string { return pgSubstringSnippet(f, location, body) })
	if !ranked || err != nil {
		return page, err
	}
	if page.NextCursor != 0 {
		return page, nil
	}
	if f.Cursor == 0 {
		exactCount = len(page.Matches)
	}
	originalCursor, originalLimit := f.Cursor, f.Limit
	f.Cursor = max(0, f.Cursor-exactCount)
	need := f.Limit - len(page.Matches)
	f.Limit = max(1, need)
	wordPage, err := s.searchContentWordsPG(ctx, f, words, scopeWhere, scopeArgs)
	page.Matches = append(page.Matches, wordPage.Matches[:min(need, len(wordPage.Matches))]...)
	if len(wordPage.Matches) > need || wordPage.NextCursor != 0 {
		page.NextCursor = originalCursor + originalLimit
	}
	return page, err
}

// pgMessagesBranch builds the messages source branch SQL.
// Placeholders continue from pb's current position.
func pgMessagesBranch(
	ctx context.Context, d db.QueryDialect, f db.ContentSearchFilter, escapedPat string,
	pb *paramBuilder, op string,
) (string, error) {
	// Each arm binds its parameters only when its SQL is used.
	var err error
	contentPred := f.MessageMatch(
		func() string { return pgCaseMatch(dialogueColumn, pb, escapedPat) },
		func() string {
			var pred string
			pred, err = pgContentSearchPredicate(d, dialogueColumn, f, escapedPat, pb, op)
			return pred
		})
	if err != nil {
		return "", err
	}
	// The CASE hides both arms from the trigram index, so narrow by what
	// each arm's matches hold.
	if literal := db.TrimmedLiteral(f.Pattern); f.SearchToolOutput() && literal != "" {
		contentPred = textMatch(d, dialogueColumn, pb, escapeLike(literal)) + " AND " + contentPred
	}

	source, contentPred := keywordSource(ctx, f, op, contentPred)
	sysPred := "TRUE"
	if f.ExcludeSystem {
		sysPred = "m.is_system = FALSE AND " +
			db.PostgresSystemPrefixSQL("m.content", "m.role")
	}

	sysPred += " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())

	location := db.MessageLocationSQL
	if f.Mode == "fts" {
		location = "'message'"
	}

	// Select the full content; the snippet is windowed and redacted in Go.
	return fmt.Sprintf(`
		SELECT m.session_id, s.project, s.agent,
			s.transcript_revision,
			`+location+` AS location,
			m.role AS role, '' AS tool_name, m.ordinal,
			m.timestamp AS ts,
			COALESCE(m.dialogue_text, m.content) AS snippet, 0 AS src, 0::bigint AS row_id,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM %s m
		JOIN sessions s ON s.id = m.session_id
		JOIN scoped sc ON sc.id = m.session_id
		WHERE %s
		  AND %s`,
		source, contentPred, f.MessageRowPredicate()+" AND "+sysPred), nil
}

// pgContentSearchPredicate matches ordinary text in column.
func pgContentSearchPredicate(
	d db.QueryDialect, column string, f db.ContentSearchFilter, escapedPat string,
	pb *paramBuilder, op string,
) (string, error) {
	if f.Mode != "fts" {
		return textMatch(d, column, pb, escapedPat), nil
	}
	return pgFTSExpression(d, f.Pattern, column, pb, op)
}

func pgToolInputScoped(f db.ContentSearchFilter) bool {
	return db.ContentSearchHasSessionScope(f, db.PostgresQueryDialect()) || len(db.NormalizeExcludeSessionIDs(f.ExcludeSessionIDs)) > 0 || (f.Scope != "" && f.Scope != "all")
}

// pgCaseMatch matches column against an escaped LIKE pattern body by letter
// case only, as tool text does.
func pgCaseMatch(column string, pb *paramBuilder, escaped string) string {
	return column + " ILIKE '%'||" + pb.add(escaped) + "||'%' ESCAPE E'\\\\'"
}

// pgTrigramText reports whether a substring has a trigram pg_trgm can extract.
func pgTrigramText(text string) bool {
	run := 0
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			run++
			if run == 3 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// pgToolInputBranch builds the tool_input source branch SQL.
func pgToolInputBranch(
	f db.ContentSearchFilter, escapedPat string, pb *paramBuilder,
) string {
	ilikePat := "%" + escapedPat + "%"
	ilikeParam := pb.add(ilikePat)
	from := "tool_calls tc"
	where := fmt.Sprintf(`tc.input_json ILIKE '%%'||%s||'%%' ESCAPE E'\\'`, ilikeParam)
	if !pgToolInputScoped(f) && pgTrigramText(f.Pattern) {
		from = "(SELECT * FROM tool_calls tc WHERE " + where + " OFFSET 0) tc"
		where = "TRUE"
	}

	return fmt.Sprintf(`
		SELECT tc.session_id, s.project, s.agent,
			s.transcript_revision,
			'tool_input' AS location,
			'assistant' AS role, tc.tool_name, tc.message_ordinal AS ordinal,
			m.timestamp AS ts,
			tc.input_json AS snippet, 1 AS src, tc.id AS row_id,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM %s
		JOIN sessions s ON s.id = tc.session_id
		JOIN scoped sc ON sc.id = tc.session_id
		JOIN messages m ON m.session_id = tc.session_id
			AND m.ordinal = tc.message_ordinal
		WHERE %s AND %s`, from, where, db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect()))
}

// A tool_use_id can identify more than one call in a session.
const pgToolCallWithoutEvents = `NOT EXISTS (
			SELECT 1 FROM tool_result_events tre
			WHERE tre.session_id = tc.session_id
			  AND tre.tool_call_message_ordinal = tc.message_ordinal
			  AND tre.call_index = tc.call_index
			  AND tre.content <> ''
		  )`

// pgToolResultContentBranch matches result_content when no event holds output.
func pgToolResultContentBranch(
	f db.ContentSearchFilter, escapedPat string, pb *paramBuilder,
) string {
	ilikePat := "%" + escapedPat + "%"
	ilikeParam := pb.add(ilikePat)

	return fmt.Sprintf(`
		SELECT tc.session_id, s.project, s.agent,
			s.transcript_revision,
			'tool_result' AS location,
			'assistant' AS role, tc.tool_name, tc.message_ordinal AS ordinal,
			m.timestamp AS ts,
			tc.result_content AS snippet, 2 AS src, tc.id AS row_id,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM tool_calls tc
		JOIN sessions s ON s.id = tc.session_id
		JOIN scoped sc ON sc.id = tc.session_id
		JOIN messages m ON m.session_id = tc.session_id
			AND m.ordinal = tc.message_ordinal
		WHERE tc.result_content ILIKE '%%'||%s||'%%' ESCAPE E'\\'
		  AND `+pgToolCallWithoutEvents,
		ilikeParam) + " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
}

// pgToolResultEventsBranch matches tool_result_events.content.
func pgToolResultEventsBranch(
	f db.ContentSearchFilter, escapedPat string, pb *paramBuilder,
) string {
	eventAnchorJoin := db.MirrorToolEventJoinSQL()
	ilikePat := "%" + escapedPat + "%"
	ilikeParam := pb.add(ilikePat)

	return fmt.Sprintf(`
		SELECT tre.session_id, s.project, s.agent,
			s.transcript_revision,
			'tool_result' AS location,
			'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
			tre.tool_call_message_ordinal AS ordinal,
			tre.timestamp AS ts,
			tre.content AS snippet, 3 AS src, tre.id AS row_id,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM tool_result_events tre
		JOIN sessions s ON s.id = tre.session_id
		JOIN scoped sc ON sc.id = tre.session_id
		`+eventAnchorJoin+`
		WHERE tre.content ILIKE '%%'||%s||'%%' ESCAPE E'\\'`,
		ilikeParam) + " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
}

// scanPGContentMatches runs query and assembles a ContentSearchPage. The
// query's final column is the full source field; makeSnippet derives the
// windowed, redacted snippet so redaction sees whole secrets. The returned
// page then gets its derived unit ranges and lineage assigned by the shared
// deriveLexicalUnitsPG pass (post-truncation, O(page)).
func (s *Store) scanPGContentMatches(
	ctx context.Context, query string, args []any, limit, cursor int,
	makeSnippet func(location, body string) string,
) (db.ContentSearchPage, error) {
	rows, err := s.pg.QueryContext(ctx, s.latin1SearchSQL(query), args...)
	if err != nil {
		return db.ContentSearchPage{}, fmt.Errorf("pg content search: %w", err)
	}
	defer rows.Close()

	out := make([]db.ContentMatch, 0)
	for rows.Next() {
		var m db.ContentMatch
		var body string
		var ts *time.Time
		if err := rows.Scan(
			&m.SessionID, &m.Project, &m.Agent, &m.TranscriptRevision,
			&m.Location, &m.Role, &m.ToolName, &m.Ordinal,
			&ts, &body, &m.MatchedWords,
		); err != nil {
			return db.ContentSearchPage{}, fmt.Errorf("scan pg match: %w", err)
		}
		if ts != nil {
			m.Timestamp = FormatISO8601(*ts)
		}
		m.Snippet = makeSnippet(m.Location, body)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return db.ContentSearchPage{}, err
	}
	// Close the cursor before deriving units (exhausting Next already
	// auto-closed it; this keeps the release explicit): deriveLexicalUnitsPG
	// issues new queries, which must never wait on a connection this cursor
	// would otherwise still pin.
	if err := rows.Close(); err != nil {
		return db.ContentSearchPage{}, fmt.Errorf("closing pg content matches: %w", err)
	}
	page := db.ContentSearchPage{Matches: out}
	if len(out) > limit {
		page.Matches = out[:limit]
		page.NextCursor = cursor + limit
	}
	if err := s.deriveLexicalUnitsPG(ctx, page.Matches); err != nil {
		return db.ContentSearchPage{}, err
	}
	return page, nil
}

// searchContentRegexPG filters on required text, then matches with Go RE2.
func (s *Store) searchContentRegexPG(
	ctx context.Context, f db.ContentSearchFilter,
) (db.ContentSearchPage, error) {
	re, err := regexp.Compile(db.OperationPattern(f))
	if err != nil {
		return db.ContentSearchPage{},
			&db.SearchInputError{Msg: fmt.Sprintf("search: invalid regex: %v", err)}
	}
	lit := s.pgEncodableRegexText(db.OperationLiterals(f, db.RegexRequiredText(re)))
	return s.searchContentMatchPG(ctx, f, lit, db.RegexMatcher(re))
}

// searchContentMatchPG reads candidate rows holding the required text and
// keeps the ones match accepts.
func (s *Store) searchContentMatchPG(
	ctx context.Context, f db.ContentSearchFilter, lit []db.RegexText, match db.ContentMatcher,
) (db.ContentSearchPage, error) {
	rows, err := s.pgRegexCandidateRows(ctx, f, lit)
	if err != nil {
		return db.ContentSearchPage{}, err
	}
	defer rows.Close()

	out := make([]db.ContentMatch, 0)
	seen := 0
	var dedupe db.LegacyThinkingDedupe
	for rows.Next() {
		var m db.ContentMatch
		var body string
		var src int
		var legacyThinking bool
		var ts *time.Time
		if err := rows.Scan(
			&m.SessionID, &m.Project, &m.Agent, &m.TranscriptRevision,
			&m.Location, &m.Role, &m.ToolName, &m.Ordinal,
			&ts, &body, &src, &legacyThinking,
		); err != nil {
			return db.ContentSearchPage{},
				fmt.Errorf("scan pg regex candidate: %w", err)
		}
		if ts != nil {
			m.Timestamp = FormatISO8601(*ts)
		}
		text, start, end, ok := match.Match(f, &m, src, body)
		if !ok {
			continue
		}
		if dedupe.Suppress(m, legacyThinking) {
			continue
		}
		if seen < f.Cursor {
			seen++
			continue
		}
		m.Snippet = f.BuildSnippet(text, start, end)
		out = append(out, m)
		if len(out) > f.Limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return db.ContentSearchPage{}, err
	}
	// Close the candidate cursor before deriving units: the loop breaks out
	// with rows still open once Limit+1 matches are collected, and
	// deriveLexicalUnitsPG issues new queries that could otherwise block on a
	// constrained connection pool while this cursor pins a connection.
	if err := rows.Close(); err != nil {
		return db.ContentSearchPage{}, fmt.Errorf("closing pg regex candidates: %w", err)
	}
	page := f.Page(out)
	if err := s.deriveLexicalUnitsPG(ctx, page.Matches); err != nil {
		return db.ContentSearchPage{}, err
	}
	return page, nil
}

// pgEncodableRegexText keeps predicates PostgreSQL can receive in its server encoding.
func (s *Store) pgEncodableRegexText(literals []db.RegexText) []db.RegexText {
	if s.cockroach || s.serverEncoding == "UTF8" {
		return literals
	}
	maxRune := rune(127)
	if s.serverEncoding == "LATIN1" {
		maxRune = 255
	}
	filtered := literals[:0]
	for _, literal := range literals {
		if strings.IndexFunc(literal.Text, func(r rune) bool { return r > maxRune }) < 0 {
			filtered = append(filtered, literal)
		}
	}
	return filtered
}

// pgRegexCandidateRows fetches full-body rows for regex pre-filtering.
func (s *Store) pgRegexCandidateRows(
	ctx context.Context, f db.ContentSearchFilter, lit []db.RegexText,
) (*sql.Rows, error) {
	scopeWhere, scopeArgs := db.BuildContentScopeSQL(f, s.sessionDialect())
	scopeWhere, scopeArgs = appendExcludeSessionIDsPG(
		scopeWhere, scopeArgs, "id", f.ExcludeSessionIDs)

	pb := &paramBuilder{
		n:    len(scopeArgs),
		args: append([]any{}, scopeArgs...),
	}

	var branches []string
	if f.MessageRowPredicate() != "" {
		branches = append(branches, pgMessagesCandidateBranch(s.textDialect(), f, lit, pb))
		branches = append(branches, pgPromptImageBranch(f, pgTextPrefilterClause(s.textDialect(), "it.text", lit, pb), "body", ", FALSE AS legacy_thinking"))
	}
	if pgHasSource(f, "thinking") {
		branches = append(branches, pgThinkingCandidateBranch(s.textDialect(), f, lit, pb))
	}
	if pgHasSource(f, "tool_input") {
		branches = append(branches, pgToolInputCandidateBranch(f, lit, pb)+pgToolCallFilter(f, pb))
	}
	if pgHasSource(f, "tool_result") {
		if !f.FailedOnly {
			branches = append(branches,
				pgToolResultContentCandidateBranch(f, lit, pb)+pgToolCallFilter(f, pb))
		}
		branches = append(branches,
			pgToolResultEventsCandidateBranch(f, lit, pb)+pgToolEventFilter(f, pb))
		if pgImageTextSearched(f) {
			branches = append(branches, pgFilteredImageText(f, pb, pgImageTextBranches(
				f, pgPrefilterClause("it.text", lit, pb), "body", ", FALSE AS legacy_thinking"))...)
		}
	}
	if len(branches) == 0 {
		q := "SELECT '' AS session_id, '' AS project, '' AS agent, " +
			"'' AS transcript_revision, '' AS location, '' AS role, " +
			"'' AS tool_name, 0 AS ordinal, " +
			"NULL::timestamptz AS ts, '' AS body, 0 AS src, FALSE AS legacy_thinking WHERE FALSE"
		return s.pg.QueryContext(ctx, q)
	}

	query := "WITH scoped AS (SELECT id FROM sessions WHERE " + scopeWhere + ") " +
		"SELECT session_id, project, agent, transcript_revision, location, role, tool_name, " +
		"ordinal, ts, body, src, legacy_thinking FROM (" +
		strings.Join(branches, " UNION ALL ") +
		") sub ORDER BY sort_ts DESC NULLS LAST, session_id ASC, ordinal ASC, src ASC, row_id ASC, body ASC"
	return s.pg.QueryContext(ctx, query, pb.args...)
}

// pgPrefilterClause filters candidates by text required by the regex.
func pgPrefilterClause(col string, lit []db.RegexText, pb *paramBuilder) string {
	if len(lit) == 0 {
		return col + " IS NOT NULL"
	}
	clauses := make([]string, 0, len(lit))
	for _, text := range lit {
		var b strings.Builder
		if text.Fold {
			t := stringutil.SafeTruncate(text.Text, pgFoldedMaxBytes)
			b.WriteString(col + " ~ " + pb.add(pgFoldedPattern(t)))
		} else {
			fmt.Fprintf(&b, "%s ILIKE '%%'||%s||'%%' ESCAPE E'\\\\'", col, pb.add(escapeLike(text.Text)))
		}
		clause := b.String()
		if text.Decoded {
			for _, alt := range db.LiteralEscapedText {
				fmt.Fprintf(&b, " OR %s ILIKE '%%'||%s||'%%' ESCAPE E'\\\\'", col, pb.add(escapeLike(alt)))
			}
			clause = "(" + b.String() + ")"
		}
		clauses = append(clauses, clause)
	}
	return strings.Join(clauses, " AND ")
}

// pgTextPrefilterClause filters ordinary text by what survives folding of the
// text a regex requires.
func pgTextPrefilterClause(d db.QueryDialect, col string, lit []db.RegexText, pb *paramBuilder) string {
	if !db.NewQueryBuilder(d, 0).FoldsText() {
		return pgPrefilterClause(col, lit, pb)
	}
	clauses := []string{col + " IS NOT NULL"}
	for _, text := range lit {
		literal := db.TrimmedLiteral(text.Text)
		if literal == "" {
			continue
		}
		clause := textMatch(d, col, pb, escapeLike(literal))
		if text.Decoded {
			alternatives := []string{clause}
			for _, alt := range db.LiteralEscapedText {
				alternatives = append(alternatives, textMatch(d, col, pb, escapeLike(alt)))
			}
			clause = "(" + strings.Join(alternatives, " OR ") + ")"
		}
		clauses = append(clauses, clause)
	}
	return strings.Join(clauses, " AND ")
}

// Folded letters expand to character classes in PostgreSQL regex predicates.
const pgFoldedMaxBytes = 64

// pgFoldedPattern matches ASCII case without relying on the database locale.
func pgFoldedPattern(text string) string {
	var pattern strings.Builder
	for _, r := range text {
		if r >= 'a' && r <= 'z' {
			fmt.Fprintf(&pattern, "[%c%c]", r, r-'a'+'A')
		} else if strings.ContainsRune(`\.+*?()|[]{}^$`, r) {
			pattern.WriteByte('\\')
			pattern.WriteRune(r)
		} else {
			pattern.WriteRune(r)
		}
	}
	return pattern.String()
}

// pgMessagesCandidateBranch: candidate rows for regex from messages.
func pgMessagesCandidateBranch(
	d db.QueryDialect, f db.ContentSearchFilter, lit []db.RegexText, pb *paramBuilder,
) string {
	prefilter := pgTextPrefilterClause(d, "COALESCE(m.dialogue_text, m.content)", lit, pb)

	sysPred := "TRUE"
	if f.ExcludeSystem {
		sysPred = "m.is_system = FALSE AND " +
			db.PostgresSystemPrefixSQL("m.content", "m.role")
	}

	sysPred += " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	return fmt.Sprintf(`
		SELECT m.session_id, s.project, s.agent,
			s.transcript_revision,
			`+db.MessageLocationSQL+` AS location,
			m.role AS role, '' AS tool_name, m.ordinal,
			m.timestamp AS ts,
			COALESCE(m.dialogue_text, m.content) AS body, 0 AS src, 0::bigint AS row_id, FALSE AS legacy_thinking,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM messages m
		JOIN sessions s ON s.id = m.session_id
		JOIN scoped sc ON sc.id = m.session_id
		WHERE %s AND %s`,
		prefilter, f.MessageRowPredicate()+" AND "+sysPred)
}

// pgToolInputCandidateBranch: candidate rows for regex from tool_input.
func pgToolInputCandidateBranch(
	f db.ContentSearchFilter, lit []db.RegexText, pb *paramBuilder,
) string {
	selective := false
	for _, text := range lit {
		literal := text.Text
		if text.Fold {
			literal = stringutil.SafeTruncate(literal, pgFoldedMaxBytes)
		}
		if pgTrigramText(literal) {
			selective = true
			break
		}
	}
	prefilter := pgPrefilterClause("tc.input_json", lit, pb)
	from := "tool_calls tc"
	where := prefilter + " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	if selective && f.Operation == "" && !pgToolInputScoped(f) {
		from = "(SELECT * FROM tool_calls tc WHERE " + prefilter + " OFFSET 0) tc"
		where = db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	}

	body := "tc.input_json"
	if f.Operation != "" {
		body = "json_build_object('input', tc.input_json, 'path', COALESCE(tc.file_path, ''), 'outcome', COALESCE(tc.observed_outcome, ''))::text"
	}
	return "\n\t\tSELECT tc.session_id, s.project, s.agent,\n\t\t\ts.transcript_revision,\n\t\t\t'tool_input' AS location, 'assistant' AS role, tc.tool_name,\n\t\t\ttc.message_ordinal AS ordinal, m.timestamp AS ts,\n\t\t\t" + body + " AS body, 1 AS src, tc.id AS row_id, FALSE AS legacy_thinking,\n\t\t\tCOALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts\n\t\tFROM " + from + "\n\t\tJOIN sessions s ON s.id = tc.session_id\n\t\tJOIN scoped sc ON sc.id = tc.session_id\n\t\tJOIN messages m ON m.session_id = tc.session_id\n\t\t\tAND m.ordinal = tc.message_ordinal\n\t\tWHERE " + where
}

// pgToolResultContentCandidateBranch: candidate result_content rows (no events).
func pgToolResultContentCandidateBranch(
	f db.ContentSearchFilter, lit []db.RegexText, pb *paramBuilder,
) string {
	prefilter := pgPrefilterClause("tc.result_content", lit, pb)
	prefilter += " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())

	return fmt.Sprintf(`
		SELECT tc.session_id, s.project, s.agent,
			s.transcript_revision,
			'tool_result' AS location,
			'assistant' AS role, tc.tool_name, tc.message_ordinal AS ordinal,
			m.timestamp AS ts,
			tc.result_content AS body, 2 AS src, tc.id AS row_id, FALSE AS legacy_thinking,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM tool_calls tc
		JOIN sessions s ON s.id = tc.session_id
		JOIN scoped sc ON sc.id = tc.session_id
		JOIN messages m ON m.session_id = tc.session_id
			AND m.ordinal = tc.message_ordinal
		WHERE %s
		  AND `+pgToolCallWithoutEvents,
		prefilter)
}

// pgToolResultEventsCandidateBranch: candidate tool_result_events.content rows.
func pgToolResultEventsCandidateBranch(
	f db.ContentSearchFilter, lit []db.RegexText, pb *paramBuilder,
) string {
	eventAnchorJoin := db.MirrorToolEventJoinSQL()
	prefilter := pgPrefilterClause("tre.content", lit, pb)
	prefilter += " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())

	return "\n\t\tSELECT tre.session_id, s.project, s.agent,\n\t\t\ts.transcript_revision,\n\t\t\t'tool_result' AS location, 'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,\n\t\t\ttre.tool_call_message_ordinal AS ordinal, tre.timestamp AS ts,\n\t\t\ttre.content AS body, 3 AS src, tre.id AS row_id, FALSE AS legacy_thinking,\n\t\t\tCOALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts\n\t\tFROM tool_result_events tre\n\t\tJOIN sessions s ON s.id = tre.session_id\n\t\tJOIN scoped sc ON sc.id = tre.session_id\n" + eventAnchorJoin + "\n\t\tWHERE " + prefilter
}

// pgImageTextBranches search extracted image text as more tool_result content,
// anchored like the result_content and event branches. A call or event can hold
// several images, so the final text column breaks ordering ties.
func pgImageTextBranches(f db.ContentSearchFilter, predicate, body, extra string) []string {
	call := fmt.Sprintf(`
		SELECT DISTINCT tc.session_id, s.project, s.agent,
			s.transcript_revision,
			'tool_result' AS location,
			'assistant' AS role, tc.tool_name, tc.message_ordinal AS ordinal,
			m.timestamp AS ts,
			it.text AS %[1]s, 5 AS src, tc.id AS row_id%[2]s,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM image_text it
		JOIN tool_calls tc ON tc.session_id = it.session_id
			AND tc.message_ordinal = it.message_ordinal
			AND tc.call_index = it.call_index
		JOIN sessions s ON s.id = tc.session_id
		JOIN scoped sc ON sc.id = tc.session_id
		JOIN messages m ON m.session_id = tc.session_id
			AND m.ordinal = tc.message_ordinal
		WHERE it.source_kind = 'tool_call' AND %[3]s
		  AND `+pgToolCallWithoutEvents, body, extra, predicate) + " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	event := fmt.Sprintf(`
		SELECT DISTINCT tre.session_id, s.project, s.agent,
			s.transcript_revision,
			'tool_result' AS location,
			'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
			tre.tool_call_message_ordinal AS ordinal,
			tre.timestamp AS ts,
			it.text AS %[1]s, 6 AS src, tre.id AS row_id%[2]s,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
		FROM image_text it
		JOIN tool_result_events tre ON tre.session_id = it.session_id
			AND tre.tool_call_message_ordinal = it.message_ordinal
			AND tre.call_index = it.call_index
			AND tre.event_index = it.event_index
		JOIN sessions s ON s.id = tre.session_id
		JOIN scoped sc ON sc.id = tre.session_id
		%[4]s
		WHERE it.source_kind = 'event' AND %[3]s`, body, extra, predicate, db.MirrorToolEventJoinSQL()) +
		" AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	return []string{call, event}
}

// pgSubstringSnippet builds a substring-match snippet: it locates the pattern
// by the location's matching rule (the predicate already matched, so it is
// present; fall back to the start) and windows it.
func pgSubstringSnippet(f db.ContentSearchFilter, location, body string) string {
	if f.Mode == "fts" {
		start, end := db.FTSSnippetRange(f.Pattern, body)
		return f.BuildSnippet(body, start, end)
	}
	start, end, _ := db.SourceSpan(location, body, f.Pattern)
	return f.BuildSnippet(body, start, end)
}

// pgThinkingBranch suppresses a legacy thinking hit when its rendered message
// already matched. Classified messages keep both independent source hits.
func pgThinkingBranch(d db.QueryDialect, f db.ContentSearchFilter, escapedPat string, pb *paramBuilder) (string, error) {
	predicate, err := pgContentSearchPredicate(d, "m.thinking_text", f, escapedPat, pb, "")
	if err != nil {
		return "", err
	}
	if pgHasSource(f, "messages") {
		messagePredicate, err := pgContentSearchPredicate(d, "m.content", f, escapedPat, pb, "")
		if err != nil {
			return "", err
		}
		predicate += " AND (m.dialogue_text IS NOT NULL OR NOT (" + messagePredicate + "))"
	}
	sysPred := "TRUE"
	if f.ExcludeSystem {
		sysPred = "m.is_system = FALSE AND " + db.PostgresSystemPrefixSQL("m.content", "m.role")
	}
	sysPred += " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	return fmt.Sprintf(`SELECT m.session_id, s.project, s.agent,
        s.transcript_revision,
        'thinking' AS location, m.role, '' AS tool_name, m.ordinal,
        m.timestamp AS ts, m.thinking_text AS snippet,
        4 AS src, 0::bigint AS row_id,
        COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
        FROM messages m JOIN sessions s ON s.id=m.session_id
        JOIN scoped sc ON sc.id=m.session_id
        WHERE %s AND %s`, predicate, sysPred), nil
}

func pgThinkingCandidateBranch(d db.QueryDialect, f db.ContentSearchFilter, lit []db.RegexText, pb *paramBuilder) string {
	predicate := pgTextPrefilterClause(d, "m.thinking_text", lit, pb)
	sysPred := "TRUE"
	if f.ExcludeSystem {
		var prefix string
		if f.SessionID != "" {
			prefix = db.PostgresSystemPrefixSQLWithoutGuard("m.content", "m.role")
		} else {
			prefix = db.PostgresSystemPrefixSQL("m.content", "m.role")
		}
		sysPred = "m.is_system = FALSE AND " + prefix
	}
	sysPred += " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	return fmt.Sprintf(`SELECT m.session_id, s.project, s.agent,
        s.transcript_revision,
        'thinking' AS location, m.role, '' AS tool_name, m.ordinal,
        m.timestamp AS ts, m.thinking_text AS body,
        4 AS src, 0::bigint AS row_id, m.dialogue_text IS NULL AS legacy_thinking,
        COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts
        FROM messages m JOIN sessions s ON s.id=m.session_id
        JOIN scoped sc ON sc.id=m.session_id
        WHERE %s AND m.thinking_text <> '' AND %s`, predicate, sysPred)
}

// searchContentWordsPG lists messages holding every query word, then retries
// with partial matches when those don't fill the page.
func (s *Store) searchContentWordsPG(
	ctx context.Context, f db.ContentSearchFilter, words db.ContentWords,
	scopeWhere string, scopeArgs []any,
) (db.ContentSearchPage, error) {
	sysPred := "TRUE"
	if f.ExcludeSystem {
		sysPred = "m.is_system = FALSE AND " + db.PostgresSystemPrefixSQL("m.content", "m.role")
	}
	from := "FROM messages m JOIN scoped s ON s.id = m.session_id WHERE " +
		db.DialoguePredicate("m") + " AND " + sysPred + " AND " + db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect())
	indexed, err := s.wordIndexReady(ctx, words)
	if err != nil {
		return db.ContentSearchPage{}, err
	}
	var page db.ContentSearchPage
	for _, all := range []bool{true, false} {
		pb := &paramBuilder{n: len(scopeArgs), args: append([]any{}, scopeArgs...)}
		matches := pgWordMatches(s.textDialect(), f, words, all, from, pb, indexed)
		query := pgSelectedWordsSQL(scopeWhere, matches, pb, f.Limit+1, f.Cursor, all) + `
				SELECT m.session_id, s.project, s.agent, s.transcript_revision, 'message' AS location,
					m.role, '' AS tool_name, m.ordinal, m.timestamp AS ts,
					COALESCE(m.dialogue_text, m.content) AS snippet, selected.n
				FROM selected
				JOIN messages m ON m.session_id = selected.session_id AND m.ordinal = selected.ordinal
				JOIN sessions s ON s.id = selected.session_id
				ORDER BY selected.n DESC, selected.sort_ts DESC NULLS LAST,
					selected.session_id ASC, selected.ordinal ASC`
		page, err = s.scanPGContentMatches(ctx, query, pb.args, f.Limit, f.Cursor, func(_, body string) string {
			start, end := db.WordSnippetRange(body, f.Pattern, words)
			return f.BuildSnippet(body, start, end)
		})
		if err != nil || page.NextCursor != 0 {
			break
		}
	}
	return page, err
}

func (s *Store) latin1SearchSQL(query string) string {
	if s.serverEncoding == "LATIN1" {
		return db.PostgresLatin1SearchSQL(query)
	}
	return query
}

// pgSelectedWordsSQL selects as selected one page of word_matches, as
// pgWordMatches renders them, ranked by matched words. The
// all-word pass applies its offset inside word_matches.
func pgSelectedWordsSQL(scopeWhere, matches string, pb *paramBuilder, limit, offset int, all bool) string {
	if all {
		offset = 0
	}
	return fmt.Sprintf(`WITH scoped AS NOT MATERIALIZED (SELECT * FROM sessions WHERE %s), %s,
				selected AS MATERIALIZED (
					SELECT session_id, ordinal, sort_ts, n FROM word_matches
					WHERE n >= 1 ORDER BY n DESC, sort_ts DESC NULLS LAST, session_id ASC, ordinal ASC
					LIMIT %s OFFSET %s
				)`, scopeWhere, matches, pb.add(limit), pb.add(offset))
}

// pgWordMatches renders CTEs listing as word_matches the messages in from, a
// FROM clause over messages m and sessions s ending in WHERE conditions, that
// hold every query word, or with all false any of them, n being how many.
// Outside fts mode it leaves the exact text to the caller. The partial pass
// materializes candidates and computes n once.
func pgWordMatches(
	d db.QueryDialect, f db.ContentSearchFilter, words db.ContentWords, all bool, from string,
	pb *paramBuilder, indexed bool,
) string {
	column := "COALESCE(m.dialogue_text, m.content)"
	b := db.NewQueryBuilder(d, pb.n)
	var rawWhere string
	if indexed {
		rawWhere = keywordCandidates(b, column, words, all)
	} else {
		rawWhere = db.WordCandidateSQL(b, column, words, all)
	}
	if f.Mode != "fts" {
		rawWhere += " AND NOT " + b.ContainsPredicate(column, f.Pattern)
	}
	n := strconv.Itoa(len(words.Terms))
	if !all {
		n = db.WordCountSQL(b, "body", words)
	}
	regex := db.WordRegexSQL(b, "body", words, all)
	pb.args = append(pb.args, b.Args()...)
	pb.n += len(b.Args())
	candidateColumns := `m.session_id, s.project, s.agent, s.transcript_revision, m.role, m.ordinal,
				m.timestamp AS ts, ` + column + ` AS body,
				COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts`
	candidates := `SELECT ` + candidateColumns + `
			` + from
	materialized := " AS MATERIALIZED"
	if all {
		materialized = " AS"
	}
	var order, window string
	if all {
		order = " ORDER BY sort_ts DESC NULLS LAST, session_id ASC, ordinal ASC"
		window = order + " LIMIT " + pb.add(f.Limit+1) + " OFFSET " + pb.add(f.Cursor)
		order += " OFFSET 0"
	}
	return fmt.Sprintf(`word_candidates%s (
			%s AND %s%s
		), word_matches%s (
			SELECT word_candidates.*, %s AS n
			FROM word_candidates WHERE %s%s
		)`, materialized, candidates, rawWhere, order, materialized, n, regex, window)
}

func pgPromptImageBranch(f db.ContentSearchFilter, predicate, body, extra string) string {
	system := "TRUE"
	if f.ExcludeSystem {
		system = "m.is_system = FALSE AND " + db.PostgresSystemPrefixSQL("m.content", "m.role")
	}
	return fmt.Sprintf(`SELECT DISTINCT m.session_id,s.project,s.agent,s.transcript_revision,`+db.MessageLocationSQL+` AS location,'user' AS role,'' AS tool_name,m.ordinal,m.timestamp AS ts,it.text AS %s,7 AS src,0::bigint AS row_id%s,COALESCE(s.ended_at,s.started_at,s.created_at) AS sort_ts
 FROM image_text it JOIN messages m ON m.session_id=it.session_id AND m.ordinal=it.message_ordinal JOIN sessions s ON s.id=m.session_id JOIN scoped sc ON sc.id=m.session_id
 WHERE `+f.MessageRowPredicate()+` AND it.source_kind='message' AND %s AND %s AND %s`, body, extra, predicate, system, db.LexicalAnchorScopeSQL(f, "s", "m", db.PostgresQueryDialect()))
}
