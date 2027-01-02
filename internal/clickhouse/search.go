package clickhouse

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/textcut"
)

// embeddableMessagePredicate matches messages the search surfaces: not
// flagged as system and not carrying a system prefix.
func embeddableMessagePredicate(alias string) string {
	return alias + ".is_system = false AND " +
		searchdb.ClickHouseSystemPrefixSQL(alias+".content", alias+".role")
}

const systemPrefixSettings = " SETTINGS short_circuit_function_evaluation = 'force_enable'"

// toolCallMessageJoin joins tool calls to their message on the mirror's
// stable (session_id, ordinal) key.
const toolCallMessageJoin = `JOIN messages m ON m.session_id = tc.session_id
			AND m.ordinal = tc.message_ordinal`

// imageTextCallJoin and imageTextEventJoin attach image text to the tool
// call result or result event that held the image. The small image table
// is the join's build side.
const imageTextCallJoin = `JOIN image_text it ON it.session_id = tc.session_id
			AND it.message_ordinal = tc.message_ordinal AND it.call_index = tc.call_index`

const imageTextEventJoin = `JOIN image_text it ON it.session_id = tre.session_id
			AND it.message_ordinal = tre.tool_call_message_ordinal
			AND it.call_index = tre.call_index AND it.event_index = tre.event_index`

// imageTextResultBranches returns the tool_result rows for image text: one
// branch for tool call results and one for result events, each with its
// scope placeholders followed by the predicate's. Rows sort after the text
// of the same source and, as in SQLite, repeat once per distinct text.
func imageTextResultBranches(f db.ContentSearchFilter, scopeWhere, callPredicate, eventPredicate, extra string) []string {
	return []string{
		`
				SELECT DISTINCT it.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal, m.timestamp AS ts,
					` + chImageText + ` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					5 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, toInt64(0) AS event_index` + extra + `
				FROM tool_calls tc ` + imageTextCallJoin + `
				JOIN sessions s ON s.id = tc.session_id
				` + toolCallMessageJoin + `
				WHERE it.source_kind = 'tool_call' AND it.push_version >= s.content_version
					AND ` + toolCallWithoutEvents + `
					AND it.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` +
			searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + callPredicate, `
				SELECT DISTINCT it.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
					tre.tool_call_message_ordinal AS ordinal, tre.timestamp AS ts,
					` + chImageText + ` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					6 AS src, 0 AS row_id,
					tre.call_index AS call_index, tre.event_index AS event_index` + extra + `
				FROM tool_result_events tre ` + imageTextEventJoin + `
				JOIN sessions s ON s.id = tre.session_id
				` + searchdb.MirrorToolEventJoinSQL() + `
				WHERE it.source_kind = 'event' AND it.push_version >= s.content_version
					AND it.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` +
			searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + eventPredicate,
	}
}

// toolCallWithoutEvents excludes tool calls whose result events are stored
// separately, so a result is not reported twice.
const toolCallWithoutEvents = `(tc.session_id, tc.message_ordinal, tc.call_index) NOT IN (
				SELECT session_id, tool_call_message_ordinal, call_index FROM tool_result_events WHERE content.size > 0)`

// chImageTextSearched mirrors SQLite: image text records no result status.
// Tool filters apply through the owning call or event.
func chImageTextSearched(f db.ContentSearchFilter) bool {
	return !f.FailedOnly
}

// chToolCallFilter narrows a branch over tool_calls aliased tc. Its argument
// follows every placeholder before it in the branch.
func chToolCallFilter(f db.ContentSearchFilter) (string, []any) {
	sql := ""
	var args []any
	if f.Tool != "" {
		sql += " AND tc.tool_name = ?"
		args = append(args, f.Tool)
	}
	// ApplyToolFilters validates the operation before search builds this filter.
	if categories, _ := searchdb.FileOperationCategories(f.Operation); len(categories) > 0 {
		sql += " AND tc.category IN (?" + strings.Repeat(", ?", len(categories)-1) + ")"
		for _, c := range categories {
			args = append(args, c)
		}
	}
	return sql, args
}

// chToolEventFilter narrows a branch over tool_result_events aliased tre. An
// event names its tool only through its call, found by position: tool_use_id
// can be empty or reused within a session.
func chToolEventFilter(f db.ContentSearchFilter) (string, []any) {
	sql := ""
	var args []any
	if f.FailedOnly {
		sql += " AND tre.status = 'errored'"
	}
	if f.Tool != "" {
		sql += " AND (tre.session_id, tre.tool_call_message_ordinal, tre.call_index) IN (" +
			"SELECT session_id, message_ordinal, call_index FROM tool_calls WHERE tool_name = ?)"
		args = append(args, f.Tool)
	}
	return sql, args
}

func (s *Store) Search(ctx context.Context, f db.SearchFilter) (searchdb.SearchPage, error) {
	if f.Query == "" {
		return searchdb.SearchPage{}, nil
	}
	if f.Limit <= 0 || f.Limit > searchdb.MaxSearchLimit {
		f.Limit = searchdb.DefaultSearchLimit
	}
	snapshotCtx, err := s.withPartsSnapshot(ctx)
	if err != nil {
		return s.search(ctx, f)
	}
	snapshot := snapshotCtx.Value(partsSnapshotKey{}).(partsSnapshot)
	version, ok, err := s.usageRowsVersion(snapshotCtx, []string{"sessions", "messages", "image_text"}, "")
	if err != nil || !ok {
		return s.search(ctx, f)
	}
	return s.searchReads.DoChecked(ctx, f.Slot(), version, func(ctx context.Context) (searchdb.SearchPage, bool, error) {
		ctx = context.WithValue(ctx, partsSnapshotKey{}, snapshot)
		return kept.LoadJSON(&s.usageDisk, "search-v3|"+f.Slot(), version, func() bool {
			return s.usageCaptureStable(ctx, "sessions", "messages", "image_text")
		}, func() (searchdb.SearchPage, error) {
			if s.beforeSearch != nil {
				s.beforeSearch()
			}
			return s.search(ctx, f)
		})
	})
}

func (s *Store) search(ctx context.Context, f db.SearchFilter) (searchdb.SearchPage, error) {
	// plainTerm is the de-quoted query joined back into one string; it feeds
	// the name-branch ILIKE. terms is the per-term decomposition: every term
	// must appear in the message content (AND), matching SQLite FTS5's
	// implicit AND. An explicit exact phrase collapses to a single term.
	f.Query = db.PrepareFTSQuery(f.Query)
	plainTerm := searchdb.StripFTSQuotes(f.Query)
	terms := db.FTSTerms(f.Query)
	if plainTerm == "" || len(terms) == 0 {
		return searchdb.SearchPage{}, nil
	}
	firstTerm := terms[0]
	namePattern := "%" + db.EscapeLikePattern(plainTerm) + "%"
	project := ""
	args := []any{firstTerm, plainTerm, firstTerm, plainTerm, firstTerm, plainTerm}

	termClauses := make([]string, len(terms))
	imageClauses := make([]string, len(terms))
	termArgs := make([]any, len(terms))
	for i, t := range terms {
		termClauses[i] = "if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content) ILIKE ?"
		imageClauses[i] = "it.text ILIKE ?"
		termArgs[i] = "%" + db.EscapeLikePattern(t) + "%"
	}
	args = append(args, termArgs...)
	msgTermPredicate := strings.Join(termClauses, "\n\t\t\t\tAND ")
	imageTermPredicate := strings.Join(imageClauses, " AND ")
	builder := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	if predicates := builder.SearchSessionPredicates(f, "s."); len(predicates) > 0 {
		project += " AND " + strings.Join(predicates, " AND ")
	}
	args = append(args, builder.Args()...)
	// image_candidates, then image_ranked with the message branch's filters.
	args = append(args, termArgs...)
	args = append(args, firstTerm, firstTerm)
	args = append(args, termArgs...)
	args = append(args, builder.Args()...)
	args = append(args, namePattern, namePattern, namePattern)
	args = append(args, builder.Args()...)
	args = append(args, namePattern, namePattern)
	orderBy := "match_priority ASC, (match_pos < 0) ASC, abs(match_pos) ASC, session_ended_at DESC, session_id ASC"
	if f.Sort == "recency" {
		orderBy = "session_ended_at DESC, session_id ASC"
	}
	args = append(args, f.Limit+1, f.Cursor)
	// The name branch scopes its embeddable-message and msg_grouped checks
	// to name_candidates. Unscoped, ClickHouse runs the system-prefix regex
	// over every message and recomputes the inlined msg_grouped CTE over the
	// whole table.
	rows, err := s.queryContext(ctx, `
		WITH msg_grouped AS (
			SELECT m.session_id AS session_id,
				argMin(
					tuple(m.ordinal, substringUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), 1, 201), (toInt64(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?)) * if(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?) = 0, -1, 1)),
						s.project, s.agent, s.machine, COALESCE(s.display_name, s.session_name, s.first_message, ''),
						COALESCE(s.ended_at, s.started_at, s.created_at)),
					tuple((toInt64(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?)) * if(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?) = 0, -1, 1)) < 0, abs((toInt64(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?)) * if(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?) = 0, -1, 1))), m.ordinal, m.id)
				) AS winner
			FROM messages m JOIN sessions s ON s.id = m.session_id
			WHERE `+msgTermPredicate+`
				AND `+embeddableMessagePredicate("m")+`
				AND s.deleted_at IS NULL `+project+`
			GROUP BY m.session_id
		),
		msg_matches AS (
			SELECT g.session_id AS session_id, g.winner.4 AS project, g.winner.5 AS agent, g.winner.6 AS machine,
				g.winner.7 AS name, g.winner.8 AS session_ended_at,
				g.winner.1 AS ordinal, g.winner.2 AS snippet,
				1.0 AS rank, 1 AS match_priority, g.winner.3 AS match_pos, toInt64(0) AS snippet_lead
			FROM msg_grouped g
		),
		image_candidates AS (
			SELECT DISTINCT it.session_id AS session_id FROM image_text it WHERE `+imageTermPredicate+`
		),
		-- Sessions that only image text matches rank with name matches,
		-- anchored at the visible message holding the image's tool call.
		image_ranked AS (
			SELECT it.session_id AS session_id, s.project AS project, s.agent AS agent, s.machine AS machine,
				COALESCE(s.display_name, s.session_name, s.first_message, '') AS name,
				COALESCE(s.ended_at, s.started_at, s.created_at) AS session_ended_at,
				it.message_ordinal AS ordinal, substringUTF8(it.text, greatest(1, positionCaseInsensitiveUTF8(it.text, ?) - 132), 233) AS snippet,
				1.0 AS rank, 2 AS match_priority, 0 AS match_pos,
				least(32, greatest(0, toInt64(positionCaseInsensitiveUTF8(it.text, ?)) - 101)) AS snippet_lead,
				ROW_NUMBER() OVER (
					PARTITION BY it.session_id
					ORDER BY it.message_ordinal ASC, it.call_index ASC, it.event_index ASC,
						it.image_index ASC, it.source_kind ASC, it.processor ASC
				) AS rn
			FROM image_text it
			JOIN sessions s ON s.id = it.session_id
			WHERE `+imageTermPredicate+` AND it.push_version >= s.content_version
				AND s.deleted_at IS NULL
				AND (it.session_id, it.message_ordinal) IN (
					SELECT mx.session_id, mx.ordinal FROM messages mx
					WHERE mx.session_id IN (SELECT session_id FROM image_candidates)
						AND `+embeddableMessagePredicate("mx")+`
				)
				AND it.session_id NOT IN (
					SELECT session_id FROM msg_matches
					WHERE session_id IN (SELECT session_id FROM image_candidates)
				)
				`+project+`
		),
		image_matches AS (
			SELECT session_id, project, agent, machine, name, session_ended_at,
				ordinal, snippet, rank, match_priority, match_pos, snippet_lead
			FROM image_ranked
			WHERE rn = 1
		),
		name_candidates AS (
			SELECT s.id AS id FROM sessions s
			WHERE (COALESCE(s.display_name, s.session_name) ILIKE ?
				OR s.first_message ILIKE ?
				OR s.project ILIKE ?)
				AND s.deleted_at IS NULL
				`+project+`
		),
		name_matches AS (
			SELECT s.id AS session_id, s.project AS project, s.agent AS agent, s.machine AS machine,
				COALESCE(s.display_name, s.session_name, s.first_message, '') AS name,
				COALESCE(s.ended_at, s.started_at, s.created_at) AS session_ended_at,
				-1 AS ordinal,
				CASE
					WHEN COALESCE(s.display_name, s.session_name) ILIKE ?
						THEN COALESCE(s.display_name, s.session_name, '')
					WHEN s.first_message ILIKE ?
						THEN COALESCE(s.first_message, '')
					ELSE COALESCE(s.display_name, s.session_name, s.first_message, '')
				END AS snippet,
				1.0 AS rank, 2 AS match_priority, 0 AS match_pos, toInt64(0) AS snippet_lead
			FROM sessions s
			WHERE s.id IN (SELECT id FROM name_candidates)
				AND s.id IN (
					SELECT mx.session_id FROM messages mx
					WHERE mx.session_id IN (SELECT id FROM name_candidates)
						AND `+embeddableMessagePredicate("mx")+`
				)
				AND s.id NOT IN (
					SELECT session_id FROM msg_grouped
					WHERE session_id IN (SELECT id FROM name_candidates)
				)
				AND s.id NOT IN (
					SELECT session_id FROM image_matches
					WHERE session_id IN (SELECT id FROM name_candidates)
				)
		)
		SELECT session_id, project, agent, machine, name,
			session_ended_at, ordinal, snippet, rank, snippet_lead
		FROM (
			SELECT * FROM msg_matches
			UNION ALL
			SELECT * FROM image_matches
			UNION ALL
			SELECT * FROM name_matches
		) AS combined
		ORDER BY `+orderBy+`
		LIMIT ? OFFSET ?`+systemPrefixSettings, args...)
	if err != nil {
		return searchdb.SearchPage{}, fmt.Errorf("clickhouse search: %w", err)
	}
	defer rows.Close()
	var results []searchdb.SearchResult
	for rows.Next() {
		var r searchdb.SearchResult
		var ended any
		var lead int64
		if err := rows.Scan(&r.SessionID, &r.Project, &r.Agent, &r.Machine, &r.Name,
			&ended, &r.Ordinal, &r.Snippet, &r.Rank, &lead); err != nil {
			return searchdb.SearchPage{}, fmt.Errorf("scanning clickhouse search result: %w", err)
		}
		if r.Ordinal >= 0 { // name matches stay whole
			r.Snippet = stringutil.RuneWindow(r.Snippet, int(lead), 200)
		}
		r.SessionEndedAt = formatDBTime(ended)
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return searchdb.SearchPage{}, err
	}
	page := searchdb.SearchPage{Results: results}
	if len(results) > f.Limit {
		page.Results = results[:f.Limit]
		page.NextCursor = f.Cursor + f.Limit
	}
	return page, nil
}

func (s *Store) SearchSession(ctx context.Context, sessionID, query string) ([]int, error) {
	if query == "" {
		return nil, nil
	}
	pattern := "%" + db.EscapeLikePattern(query) + "%"
	rows, err := s.queryContext(ctx, `
		SELECT DISTINCT m.ordinal
		FROM messages m
		LEFT JOIN tool_calls tc
			ON tc.session_id = m.session_id
			AND tc.message_ordinal = m.ordinal
		LEFT JOIN tool_result_events tre
			ON tre.session_id = tc.session_id
			AND tre.tool_call_message_ordinal = m.ordinal
			AND tre.call_index = tc.call_index
		WHERE m.session_id = ?
			AND `+embeddableMessagePredicate("m")+`
			AND (if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content) ILIKE ?
				OR tc.result_content ILIKE ?
				OR tre.content ILIKE ?)
		ORDER BY m.ordinal ASC`+systemPrefixSettings,
		sessionID, pattern, pattern, pattern)
	if err != nil {
		return nil, fmt.Errorf("clickhouse session search: %w", err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var ordinal int
		if err := rows.Scan(&ordinal); err != nil {
			return nil, err
		}
		out = append(out, ordinal)
	}
	return out, rows.Err()
}

func (s *Store) SearchContent(ctx context.Context, f db.ContentSearchFilter) (db.ContentSearchPage, error) {
	if f.Limit <= 0 || f.Limit > searchdb.MaxContentSearchLimit {
		f.Limit = searchdb.DefaultContentSearchLimit
	}
	if f.Pattern == "" {
		return db.ContentSearchPage{}, nil
	}
	if err := searchdb.ApplyToolFilters(&f); err != nil {
		return db.ContentSearchPage{}, err
	}
	if f.Mode == "semantic" || f.Mode == "hybrid" {
		// Invalid input returns the same 400 on every backend before the
		// capability gate reports 501 (backend parity, see AGENTS.md).
		if err := searchdb.ValidateSemanticFilter(f); err != nil {
			return db.ContentSearchPage{}, err
		}
		if s.getVectorSearcher() == nil && (f.Mode != "hybrid" || !f.KeywordOnly) {
			return db.ContentSearchPage{}, s.semanticUnavailableError()
		}
		if f.Mode == "hybrid" {
			return s.searchContentHybrid(ctx, f)
		}
		return s.searchContentSemantic(ctx, f)
	}
	if err := searchdb.ValidateContentSearchScope(f.Scope); err != nil {
		return db.ContentSearchPage{}, err
	}

	if len(f.Sources) == 0 {
		f.Sources = []string{"messages", "tool_input", "tool_result"}
		if f.Mode == "" || f.Mode == "substring" || f.Mode == "regex" || f.Mode == "literal" {
			f.Sources = append(f.Sources, "thinking")
		}
	}
	for _, source := range f.Sources {
		if source != "messages" && source != "thinking" && source != "tool_input" && source != "tool_result" {
			return db.ContentSearchPage{},
				&db.SearchInputError{Msg: fmt.Sprintf("search: unknown source %q", source)}
		}
	}
	switch f.Mode {
	case "", "substring", "regex", "literal":
	case "fts":
		f.Sources = []string{"messages"}
	default:
		return db.ContentSearchPage{},
			&db.SearchInputError{Msg: fmt.Sprintf("search: invalid mode %q", f.Mode)}
	}
	var matches []db.ContentMatch
	var err error
	switch {
	case f.Mode == "literal":
		matches, err = s.collectContentMatches(ctx, f, boundRegexRequiredText(searchdb.LiteralRequiredText(f.Pattern)), searchdb.LiteralMatcher(f.Pattern))
	case f.Mode == "regex" || f.Operation != "":
		matches, err = s.collectContentRegexMatches(ctx, f)
	default:
		matches, err = s.collectContentSubstringMatches(ctx, f)
	}
	if err != nil {
		return db.ContentSearchPage{}, err
	}
	page := f.Page(matches)
	if err := s.deriveLexicalUnits(ctx, page.Matches); err != nil {
		return db.ContentSearchPage{}, err
	}
	return page, nil
}

// contentScope filters sessions to those f selects. Candidates found by lookup
// have passed that filter, and repeating it in every branch slows the search.
func contentScope(f db.ContentSearchFilter, lookup string) (string, []any) {
	if lookup != "" {
		return "id IN " + candidateSessions, nil
	}
	scopeWhere, scopeArgs := db.BuildContentScopeSQL(f, db.ClickHouseQueryDialect())
	return db.AppendExcludeSessionIDs(scopeWhere, scopeArgs, "id", f.ExcludeSessionIDs)
}

// contentSearchPredicate returns the ILIKE predicate for one source column.
// FTS mode requires every term; substring mode requires the literal pattern.
func contentSearchPredicate(column string, f db.ContentSearchFilter, args *[]any) string {
	if f.Mode != "fts" {
		*args = append(*args, "%"+db.EscapeLikePattern(f.Pattern)+"%")
		return column + " ILIKE ?"
	}
	terms := db.FTSTerms(db.PrepareFTSQuery(f.Pattern))
	clauses := make([]string, 0, len(terms))
	for _, term := range terms {
		if term == "" {
			continue
		}
		*args = append(*args, "%"+db.EscapeLikePattern(term)+"%")
		clauses = append(clauses, column+" ILIKE ?")
	}
	if len(clauses) == 0 {
		return "false"
	}
	return strings.Join(clauses, " AND ")
}

// collectContentSubstringMatches lists exact text, then messages holding every
// query word, then, when those don't fill the page, messages holding fewer.
func (s *Store) collectContentSubstringMatches(
	ctx context.Context, f db.ContentSearchFilter,
) ([]db.ContentMatch, error) {
	f, words, ranked := searchdb.RouteContentWords(f)
	scopeWhere, scopeArgs := contentScope(f, "")
	return newestMatches(ctx, s, f, scopeWhere, scopeArgs, contentLookup(f), words,
		func(ctx context.Context, f db.ContentSearchFilter, lookup, matched string) ([]db.ContentMatch, error) {
			if ranked && lookup == "" {
				rows, err := s.collectContentSubstringPass(ctx, f, words, true, "", "true")
				if err != nil || len(rows) > f.Limit {
					return rows, err
				}
			}
			return s.collectContentSubstringPass(ctx, f, words, false, lookup, matched)
		})
}

// Search standalone output literally, even when dialogue also matches loose words.
func toolOutputBranch(f db.ContentSearchFilter, scopeWhere, predicate, extra string) string {
	system := "true"
	if f.ExcludeSystem {
		system = embeddableMessagePredicate("m")
	}
	return `
		SELECT m.session_id AS session_id, s.project AS project, s.agent AS agent,
			'tool_result' AS location, m.role AS role, '' AS tool_name, m.ordinal AS ordinal,
			m.timestamp AS ts, ` + chDialogueText + ` AS body,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			0 AS src, m.id AS row_id, toInt64(0) AS call_index, toInt64(0) AS event_index` + extra + `
		FROM messages m JOIN sessions s ON s.id = m.session_id
		WHERE ` + db.ToolOutputPredicate + " AND " + system + " AND " + predicate + `
			AND m.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())
}

// contentLookup returns the textLookup for contentSearchPredicate.
func contentLookup(f db.ContentSearchFilter) string {
	literals := []string{f.Pattern}
	if f.Mode == "fts" {
		literals = db.FTSTerms(db.PrepareFTSQuery(f.Pattern))
	}
	return textLookup(literals, len(literals))
}

// collectContentSubstringPass lists the rows holding the exact text or, when
// matched is set, the ranked rows that pass it; see searchdb.WordRankedSQL.
func (s *Store) collectContentSubstringPass(
	ctx context.Context, f db.ContentSearchFilter, words searchdb.ContentWords, all bool, lookup, matched string,
) ([]db.ContentMatch, error) {
	ranked := matched != ""
	eventAnchorJoin := searchdb.MirrorToolEventJoinSQL()

	scopeWhere, scopeArgs := contentScope(f, lookup)
	callSQL, callArgs := chToolCallFilter(f)
	eventSQL, eventArgs := chToolEventFilter(f)
	var branches []string
	var args []any
	addSearchArgs := func(column string) string {
		predicate := couldHold(lookup, column) + " AND " + contentSearchPredicate(column, f, &args)
		args = append(args, scopeArgs...)
		return predicate
	}
	for _, source := range f.Sources {
		switch source {
		case "messages":
			sysPred := "true"
			if f.ExcludeSystem {
				sysPred = embeddableMessagePredicate("m")
			}
			sysPred += " AND " + db.DialoguePredicate("m")
			var contentPred string
			if ranked {
				b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
				contentPred = couldHold(lookup, chDialogueText) + " AND " + searchdb.WordFilterSQL(b, chDialogueText, f, words, all)
				args = append(append(args, b.Args()...), scopeArgs...)
			} else {
				contentPred = addSearchArgs(chDialogueText)
			}
			branches = append(branches, `
				SELECT m.session_id AS session_id, s.project AS project, s.agent AS agent,
					'message' AS location, m.role AS role, '' AS tool_name, m.ordinal AS ordinal,
					m.timestamp AS ts,
					`+chDialogueText+` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					0 AS src, m.id AS row_id,
					toInt64(0) AS call_index, toInt64(0) AS event_index
				FROM messages m JOIN sessions s ON s.id = m.session_id
				WHERE `+contentPred+`
					AND `+sysPred+`
					AND m.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()))
			// Image text here holds the exact text, so a ranked list read after
			// the exact one has none.
			if (f.Mode == "" || f.Mode == "substring") && (!ranked || lookup == "") {
				args = append(args, scopeArgs...)
				pred := " AND " + contentSearchPredicate(chImageText, f, &args)
				branches = append(branches, promptImageBranch(f, source, scopeWhere, pred, ""))
			}
		case "thinking":
			sysPred := "true"
			if f.ExcludeSystem {
				sysPred = embeddableMessagePredicate("m")
			}
			contentPred := couldHold(lookup, chThinkingText) + " AND " + contentSearchPredicate(chThinkingText, f, &args)
			if slices.Contains(f.Sources, "messages") {
				legacyPred := contentSearchPredicate(searchText("m.content"), f, &args)
				contentPred += " AND (m.dialogue_text IS NOT NULL OR NOT (" + legacyPred + "))"
			}
			args = append(args, scopeArgs...)
			branches = append(branches, `
				SELECT m.session_id AS session_id, s.project AS project, s.agent AS agent,
					'thinking' AS location, m.role AS role, '' AS tool_name, m.ordinal AS ordinal,
					m.timestamp AS ts,
					`+chThinkingText+` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					4 AS src, m.id AS row_id,
					toInt64(0) AS call_index, toInt64(0) AS event_index
				FROM messages m JOIN sessions s ON s.id = m.session_id
				WHERE `+contentPred+`
					AND `+sysPred+`
					AND m.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()))
		case "tool_input":
			inputPred := addSearchArgs(chInputText)
			inputQuery := `
				SELECT tc.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_input' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal,
					m.timestamp AS ts,
					` + chInputText + ` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					1 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, toInt64(0) AS event_index
				FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id
				` + toolCallMessageJoin + `
				WHERE ` + inputPred + `
					AND tc.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + callSQL
			if f.Operation == "" {
				inputQuery = `SELECT * FROM (` + inputQuery + `
				ORDER BY tc.session_id, m.ordinal, tc.message_id, tc.call_index
				LIMIT 1 BY tc.session_id, tc.message_id,
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_name, toString(tc.call_index)),
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_use_id, ''),
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.input_json, ''))`
			}
			branches = append(branches, inputQuery)
			args = append(args, callArgs...)
		case "tool_result":
			if f.SearchToolOutput() {
				branches = append(branches, toolOutputBranch(f, scopeWhere, addSearchArgs(chDialogueText), ""))
				args = append(args, scopeArgs...)
				pred := " AND " + contentSearchPredicate(chImageText, f, &args)
				branches = append(branches, promptImageBranch(f, source, scopeWhere, pred, ""))
			}
			if !f.FailedOnly {
				contentPred := addSearchArgs(chResultText)
				branches = append(branches, `SELECT * FROM (
				SELECT tc.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal,
					m.timestamp AS ts,
					`+chResultText+` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					2 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, 0 AS event_index
				FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id
				`+toolCallMessageJoin+`
				WHERE `+contentPred+`
					AND `+toolCallWithoutEvents+`
					AND tc.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+callSQL+`
				ORDER BY tc.session_id, m.ordinal, tc.message_id, tc.call_index
				LIMIT 1 BY tc.session_id, tc.message_id,
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_name, toString(tc.call_index)),
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_use_id, ''),
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.result_content, ''))`)
				args = append(args, callArgs...)
			}
			eventPred := addSearchArgs(chEventText)
			branches = append(branches, `SELECT * FROM (
				SELECT tre.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
					tre.tool_call_message_ordinal AS ordinal,
					tre.timestamp AS ts,
					`+chEventText+` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					3 AS src, 0 AS row_id,
					tre.call_index AS call_index,
					tre.event_index AS event_index
				FROM tool_result_events tre JOIN sessions s ON s.id = tre.session_id
				`+eventAnchorJoin+`
				WHERE `+eventPred+`
					AND tre.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+eventSQL+`
				ORDER BY tre.session_id, tre.tool_call_message_ordinal, tre.call_index, tre.event_index
				LIMIT 1 BY tre.session_id, tre.tool_call_message_ordinal, tre.event_index,
					if(COALESCE(tc.tool_name, '') IN ('apply_patch', 'patch'), COALESCE(tc.tool_name, ''), toString(tre.call_index)),
					if(COALESCE(tc.tool_name, '') IN ('apply_patch', 'patch'), COALESCE(tc.tool_use_id, tre.tool_use_id, ''), ''),
					if(COALESCE(tc.tool_name, '') IN ('apply_patch', 'patch'), tre.content, ''))`)
			args = append(args, eventArgs...)
			if chImageTextSearched(f) {
				args = append(args, scopeArgs...)
				callImagePred := " AND " + contentSearchPredicate(chImageText, f, &args) + callSQL
				args = append(args, callArgs...)
				args = append(args, scopeArgs...)
				eventImagePred := " AND " + contentSearchPredicate(chImageText, f, &args) + eventSQL
				args = append(args, eventArgs...)
				branches = append(branches, imageTextResultBranches(f, scopeWhere, callImagePred, eventImagePred, "")...)
			}
		default:
			return nil, &db.SearchInputError{Msg: fmt.Sprintf("search: unknown source %q", source)}
		}
	}
	if len(branches) == 0 {
		return nil, nil
	}
	query := `
		SELECT session_id, project, agent, location, role, tool_name,
			ordinal, ts, body, ` + strconv.Itoa(len(words.Terms)) + ` AS n
		FROM (` + strings.Join(branches, " UNION ALL ") + `) AS matches
		ORDER BY sort_ts DESC, session_id ASC, ordinal ASC,
			src ASC, row_id ASC, call_index ASC, event_index ASC, body ASC
		LIMIT ? OFFSET ?`
	if ranked {
		b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
		query = searchdb.WordRankedSQL(b, branches, f, words, all, matched)
		args = append(args, b.Args()...)
	}
	args = append(args, f.Limit+1, f.Cursor)
	materialize := ranked && !all
	if f.ExcludeSystem && (f.SearchToolOutput() || slices.Contains(f.Sources, "messages") || slices.Contains(f.Sources, "thinking")) {
		query += systemPrefixSettings
		if materialize {
			query += ", enable_materialized_cte = 1"
		}
	} else if materialize {
		query += " SETTINGS enable_materialized_cte = 1"
	}
	rows, err := s.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse content search: %w", err)
	}
	return scanContentRows(rows, func(body string) string {
		if len(words.Terms) > 0 {
			start, end := searchdb.WordSnippetRange(body, f.Pattern, words)
			return f.BuildSnippet(body, start, end)
		}
		if f.Mode == "fts" {
			start, end := searchdb.FTSSnippetRange(f.Pattern, body)
			return f.BuildSnippet(body, start, end)
		}
		start, end, _ := stringutil.CaseInsensitiveSpan(body, f.Pattern)
		return f.BuildSnippet(body, start, end)
	})
}

// collectContentRegexMatches loads in-scope regex candidates for the requested
// sources, filters with Go's regexp, and pages the sorted result.
func (s *Store) collectContentRegexMatches(
	ctx context.Context, f db.ContentSearchFilter,
) ([]db.ContentMatch, error) {
	re, err := regexp.Compile(searchdb.OperationPattern(f))
	if err != nil {
		return nil, &db.SearchInputError{Msg: fmt.Sprintf("search: invalid regex: %v", err)}
	}
	return s.collectContentMatches(ctx, f,
		boundRegexRequiredText(searchdb.OperationLiterals(f, searchdb.RegexRequiredText(re))), searchdb.RegexMatcher(re))
}

// collectContentMatches loads in-scope candidates for the requested sources
// that hold the required text, keeps the ones match accepts, and pages the
// sorted result.
func (s *Store) collectContentMatches(
	ctx context.Context, f db.ContentSearchFilter, literals []db.RegexText, match searchdb.ContentMatcher,
) ([]db.ContentMatch, error) {
	var required []string
	atLeast := len(literals)
	for _, literal := range literals {
		required = append(required, literal.Text)
		if literal.Decoded { // Escaped text can hold it, and then stands for every literal.
			required = append(required, db.LiteralEscapedText...)
		}
	}
	scopeWhere, scopeArgs := contentScope(f, "")
	return newestMatches(ctx, s, f, scopeWhere, scopeArgs, textLookup(required, atLeast), searchdb.ContentWords{},
		func(ctx context.Context, f db.ContentSearchFilter, lookup, _ string) ([]db.ContentMatch, error) {
			return s.collectContentMatchesPass(ctx, f, literals, match, lookup)
		})
}

func (s *Store) collectContentMatchesPass(
	ctx context.Context, f db.ContentSearchFilter, literals []db.RegexText, match searchdb.ContentMatcher, lookup string,
) ([]db.ContentMatch, error) {
	scopeWhere, scopeArgs := contentScope(f, lookup)
	var all []contentCandidate
	for _, source := range f.Sources {
		candidates, err := s.collectContentSource(ctx, source, scopeWhere, scopeArgs, literals, lookup, f)
		if err != nil {
			return nil, err
		}
		all = append(all, candidates...)
	}
	filtered := all[:0]
	for _, m := range all {
		if text, start, end, ok := match.Match(f, &m.match, m.sourceRank, m.body); ok {
			m.match.Snippet = f.BuildSnippet(text, start, end)
			filtered = append(filtered, m)
		}
	}
	all = filtered
	sortContentCandidates(all)
	// Deduplicate legacy thinking before applying the page cursor.
	var dedupe searchdb.LegacyThinkingDedupe
	filtered = all[:0]
	for _, m := range all {
		if dedupe.Suppress(m.match, m.legacyThinking) {
			continue
		}
		filtered = append(filtered, m)
	}
	all = filtered
	all = all[min(f.Cursor, len(all)):]
	all = all[:min(f.Limit+1, len(all))]
	out := make([]db.ContentMatch, len(all))
	for i, candidate := range all {
		out[i] = candidate.match
	}
	return out, nil
}

// boundRegexRequiredText limits inlined ClickHouse query text, which repeats
// each escaped literal across result branches.
func boundRegexRequiredText(literals []db.RegexText) []db.RegexText {
	for i := range literals {
		literals[i].Text = textcut.PrefixBytes(literals[i].Text, 512)
	}
	return literals
}

func (s *Store) collectContentSource(
	ctx context.Context, source, scopeWhere string, scopeArgs []any, literals []db.RegexText, lookup string, f db.ContentSearchFilter,
) ([]contentCandidate, error) {
	eventAnchorJoin := searchdb.MirrorToolEventJoinSQL()
	var query string
	args := append([]any{}, scopeArgs...)
	// Call prefixFilter in SQL text order: its arguments follow the
	// placeholders already in args.
	prefixFilter := func(col string) string {
		b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
		filter := " AND " + couldHold(lookup, col) + b.RegexLiteralFilter(col, literals)
		args = append(args, b.Args()...)
		return filter
	}
	switch source {
	case "messages":
		query = `SELECT m.session_id, s.project, s.agent, 'message',
			m.role, '', m.ordinal, m.timestamp,
			` + chDialogueText + `,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			0 AS src, m.id AS row_id,
			toInt64(0) AS call_index, toInt64(0) AS event_index, false AS legacy_thinking
			FROM messages m JOIN sessions s ON s.id = m.session_id
			WHERE m.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())
		if f.ExcludeSystem {
			query += " AND " + embeddableMessagePredicate("m")
		}
		query += " AND " + db.DialoguePredicate("m") + prefixFilter(chDialogueText)
		args = append(args, scopeArgs...)
		imageFilter := prefixFilter(chImageText)
		query = "SELECT * FROM (" + query + " UNION ALL " + promptImageBranch(f, source, scopeWhere, imageFilter, ", false AS legacy_thinking") + ") ORDER BY session_id, ordinal, row_id"
	case "thinking":
		query = `SELECT m.session_id, s.project, s.agent, 'thinking',
			m.role, '', m.ordinal, m.timestamp,
			` + chThinkingText + `,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			4 AS src, m.id AS row_id,
			toInt64(0) AS call_index, toInt64(0) AS event_index, m.dialogue_text IS NULL AS legacy_thinking
			FROM messages m JOIN sessions s ON s.id = m.session_id
			WHERE m.thinking_text <> '' AND m.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())
		if f.ExcludeSystem {
			query += " AND " + embeddableMessagePredicate("m")
		}
		query += prefixFilter(chThinkingText)
		query += " ORDER BY m.session_id, m.ordinal, m.id"
	case "tool_input":
		body := chInputText
		if f.Operation != "" {
			body = "toJSONString(map('input', " + chInputText + ", 'path', COALESCE(tc.file_path, ''), 'outcome', COALESCE(tc.observed_outcome, '')))"
		}
		query = `SELECT tc.session_id, s.project, s.agent, 'tool_input',
			'assistant', tc.tool_name, m.ordinal, m.timestamp,
			` + body + `,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			1 AS src, tc.message_id AS row_id,
			tc.call_index AS call_index, toInt64(0) AS event_index, false AS legacy_thinking
			FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id
			` + toolCallMessageJoin + `
			WHERE tc.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) +
			prefixFilter(chInputText)
		callSQL, callArgs := chToolCallFilter(f)
		query += callSQL + `
			ORDER BY tc.session_id, m.ordinal, tc.message_id, tc.call_index`
		if f.Operation == "" {
			query += `
			LIMIT 1 BY tc.session_id, tc.message_id,
				if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_name, toString(tc.call_index)),
				if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_use_id, ''),
				if(tc.tool_name IN ('apply_patch', 'patch'), tc.input_json, '')`
		}
		args = append(args, callArgs...)
	case "tool_result":
		// Each branch repeats the scope, so its arguments restart from it.
		args = nil
		var parts []string
		if f.SearchToolOutput() {
			predicate := "true" + prefixFilter(chDialogueText)
			args = append(args, scopeArgs...)
			parts = append(parts, toolOutputBranch(f, scopeWhere, predicate, ", false AS legacy_thinking"))
			args = append(args, scopeArgs...)
			parts = append(parts, promptImageBranch(f, source, scopeWhere, prefixFilter(chImageText), ", false AS legacy_thinking"))
		}
		if !f.FailedOnly {
			args = append(args, scopeArgs...)
			resultFilter := prefixFilter(chResultText)
			callSQL, callArgs := chToolCallFilter(f)
			args = append(args, callArgs...)
			parts = append(parts, `SELECT * FROM (
				SELECT tc.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal, m.timestamp AS ts,
					`+chResultText+` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					2 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, 0 AS event_index, false AS legacy_thinking
				FROM tool_calls tc JOIN sessions s ON s.id = tc.session_id
				`+toolCallMessageJoin+`
				WHERE tc.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+`
					AND `+toolCallWithoutEvents+resultFilter+callSQL+`
				ORDER BY tc.session_id, m.ordinal, tc.message_id, tc.call_index
				LIMIT 1 BY tc.session_id, tc.message_id,
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_name, toString(tc.call_index)),
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.tool_use_id, ''),
					if(tc.tool_name IN ('apply_patch', 'patch'), tc.result_content, ''))`)
		}
		args = append(args, scopeArgs...)
		eventFilter := prefixFilter(chEventText)
		eventSQL, eventArgs := chToolEventFilter(f)
		args = append(args, eventArgs...)
		parts = append(parts, `SELECT * FROM (
				SELECT tre.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, COALESCE(tc.tool_name, '') AS tool_name,
					tre.tool_call_message_ordinal AS ordinal, tre.timestamp AS ts,
					`+chEventText+` AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					3 AS src, 0 AS row_id,
					tre.call_index AS call_index, tre.event_index AS event_index, false AS legacy_thinking
				FROM tool_result_events tre JOIN sessions s ON s.id = tre.session_id
				`+eventAnchorJoin+`
				WHERE tre.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+eventFilter+eventSQL+`
				ORDER BY tre.session_id, tre.tool_call_message_ordinal, tre.call_index, tre.event_index
				LIMIT 1 BY tre.session_id, tre.tool_call_message_ordinal, tre.event_index,
					if(COALESCE(tc.tool_name, '') IN ('apply_patch', 'patch'), COALESCE(tc.tool_name, ''), toString(tre.call_index)),
					if(COALESCE(tc.tool_name, '') IN ('apply_patch', 'patch'), COALESCE(tc.tool_use_id, tre.tool_use_id, ''), ''),
					if(COALESCE(tc.tool_name, '') IN ('apply_patch', 'patch'), tre.content, ''))`)
		if chImageTextSearched(f) {
			callSQL, callArgs := chToolCallFilter(f)
			args = append(args, scopeArgs...)
			callImageFilter := prefixFilter(chImageText) + callSQL
			args = append(args, callArgs...)
			args = append(args, scopeArgs...)
			eventImageFilter := prefixFilter(chImageText) + eventSQL
			args = append(args, eventArgs...)
			parts = append(parts, imageTextResultBranches(f, scopeWhere, callImageFilter, eventImageFilter, ", false AS legacy_thinking")...)
		}
		query = `SELECT session_id, project, agent, location, role,
			tool_name, ordinal, ts, body, sort_ts, src, row_id, call_index, event_index, legacy_thinking
			FROM (` + strings.Join(parts, `
				UNION ALL
				`) + `
			) AS results
			ORDER BY session_id, ordinal, src, row_id, call_index, event_index`
	default:
		return nil, &db.SearchInputError{Msg: fmt.Sprintf("search: unknown source %q", source)}
	}
	if f.ExcludeSystem && (source == "messages" || source == "thinking" || (source == "tool_result" && f.SearchToolOutput())) {
		query += systemPrefixSettings
	}
	rows, err := s.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse content search: %w", err)
	}
	return scanContentCandidateRows(rows)
}

type contentCandidate struct {
	match          db.ContentMatch
	body           string
	sortTime       time.Time
	hasSort        bool
	sourceRank     int
	rowID          int64
	callIndex      int
	eventIndex     int
	legacyThinking bool
}

func sortContentCandidates(all []contentCandidate) {
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.hasSort && b.hasSort && !a.sortTime.Equal(b.sortTime) {
			return a.sortTime.After(b.sortTime)
		}
		if a.hasSort != b.hasSort {
			return a.hasSort
		}
		if a.match.SessionID != b.match.SessionID {
			return a.match.SessionID < b.match.SessionID
		}
		if a.match.Ordinal != b.match.Ordinal {
			return a.match.Ordinal < b.match.Ordinal
		}
		if a.sourceRank != b.sourceRank {
			return a.sourceRank < b.sourceRank
		}
		if a.rowID != b.rowID {
			return a.rowID < b.rowID
		}
		if a.callIndex != b.callIndex {
			return a.callIndex < b.callIndex
		}
		if a.eventIndex != b.eventIndex {
			return a.eventIndex < b.eventIndex
		}
		if a.match.Location != b.match.Location {
			return a.match.Location < b.match.Location
		}
		if a.match.ToolName != b.match.ToolName {
			return a.match.ToolName < b.match.ToolName
		}
		if a.match.Role != b.match.Role {
			return a.match.Role < b.match.Role
		}
		if a.match.Timestamp != b.match.Timestamp {
			return a.match.Timestamp < b.match.Timestamp
		}
		if a.match.Project != b.match.Project {
			return a.match.Project < b.match.Project
		}
		if a.match.Agent != b.match.Agent {
			return a.match.Agent < b.match.Agent
		}
		return a.match.Snippet < b.match.Snippet
	})
}

func scanContentRows(rows *sql.Rows, makeSnippet func(string) string) ([]db.ContentMatch, error) {
	defer rows.Close()
	var out []db.ContentMatch
	for rows.Next() {
		var m db.ContentMatch
		var body string
		var ts any
		if err := rows.Scan(&m.SessionID, &m.Project, &m.Agent,
			&m.Location, &m.Role, &m.ToolName, &m.Ordinal, &ts, &body, &m.MatchedWords); err != nil {
			return nil, fmt.Errorf("scanning clickhouse content match: %w", err)
		}
		m.Timestamp = formatDBTime(ts)
		m.Snippet = makeSnippet(body)
		out = append(out, m)
	}
	return out, rows.Err()
}

func scanContentCandidateRows(rows *sql.Rows) ([]contentCandidate, error) {
	defer rows.Close()
	var out []contentCandidate
	for rows.Next() {
		var candidate contentCandidate
		var sortTS, ts any
		if err := rows.Scan(
			&candidate.match.SessionID, &candidate.match.Project,
			&candidate.match.Agent, &candidate.match.Location,
			&candidate.match.Role, &candidate.match.ToolName,
			&candidate.match.Ordinal, &ts,
			&candidate.body, &sortTS, &candidate.sourceRank,
			&candidate.rowID, &candidate.callIndex, &candidate.eventIndex, &candidate.legacyThinking,
		); err != nil {
			return nil, fmt.Errorf("scanning clickhouse content candidate: %w", err)
		}
		candidate.match.Timestamp = formatDBTime(ts)
		candidate.sortTime, candidate.hasSort = parseTimestamp(formatDBTime(sortTS))
		candidate.match.Snippet = candidate.body
		out = append(out, candidate)
	}
	return out, rows.Err()
}

func promptImageBranch(f db.ContentSearchFilter, source, scopeWhere, predicate, extra string) string {
	f.Sources = []string{source}
	system := "true"
	if f.ExcludeSystem {
		system = embeddableMessagePredicate("m")
	}
	return `
		SELECT DISTINCT m.session_id AS session_id,s.project AS project,s.agent AS agent,` + searchdb.MessageLocationSQL + ` AS location,'user' AS role,'' AS tool_name,m.ordinal AS ordinal,m.timestamp AS ts,` + chImageText + ` AS body,COALESCE(s.ended_at,s.started_at,s.created_at) AS sort_ts,7 AS src,m.id AS row_id,toInt64(0) AS call_index,toInt64(0) AS event_index` + extra + `
 FROM image_text it JOIN messages m ON m.session_id=it.session_id AND m.ordinal=it.message_ordinal JOIN sessions s ON s.id=m.session_id
 WHERE ` + f.MessageRowPredicate() + ` AND it.source_kind='message' AND it.push_version >= s.content_version AND m.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + searchdb.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + ` AND ` + system + predicate
}
