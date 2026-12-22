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
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/stringutil"
)

// embeddableMessagePredicate matches messages the search surfaces: not
// flagged as system and not carrying a system prefix.
func embeddableMessagePredicate(alias string) string {
	return alias + ".is_system = false AND " +
		db.ClickHouseSystemPrefixSQL(alias+".content", alias+".role")
}

const systemPrefixSettings = " SETTINGS short_circuit_function_evaluation = 'force_enable'"

// toolCallMessageJoin joins tool calls to their message on the mirror's
// stable (session_id, ordinal) key.
func (c contentSessions) toolCallMessageJoin() string {
	return `JOIN ` + c.messages + ` m ON m.session_id = tc.session_id
			AND m.ordinal = tc.message_ordinal`
}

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
func imageTextResultBranches(f db.ContentSearchFilter, sessions contentSessions, callPredicate, eventPredicate, extra string) []string {
	return []string{
		`
				SELECT DISTINCT it.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal, m.timestamp AS ts,
					it.text AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					5 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, toInt64(0) AS event_index` + extra + `
				FROM tool_calls tc ` + imageTextCallJoin + `
				JOIN sessions s ON s.id = tc.session_id
				` + sessions.toolCallMessageJoin() + `
				WHERE it.source_kind = 'tool_call' AND it.push_version >= s.content_version
					AND ` + sessions.toolCallWithoutEvents() + `
					AND it.session_id IN (SELECT id FROM sessions WHERE ` + sessions.where + `) AND ` +
			db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + callPredicate, `
				SELECT DISTINCT it.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, '' AS tool_name,
					tre.tool_call_message_ordinal AS ordinal, tre.timestamp AS ts,
					it.text AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					6 AS src, 0 AS row_id,
					tre.call_index AS call_index, tre.event_index AS event_index` + extra + `
				FROM tool_result_events tre ` + imageTextEventJoin + `
				JOIN sessions s ON s.id = tre.session_id
				` + db.LexicalEventAnchorJoinSQL(f.Scope, sessions.messages) + `
				WHERE it.source_kind = 'event' AND it.push_version >= s.content_version
					AND it.session_id IN (SELECT id FROM sessions WHERE ` + sessions.where + `) AND ` +
			db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + eventPredicate,
	}
}

// toolCallWithoutEvents excludes tool calls whose result events are stored
// separately, so a result is not reported twice.
func (c contentSessions) toolCallWithoutEvents() string {
	return `NOT (tc.tool_use_id <> '' AND (tc.session_id, tc.tool_use_id) IN (
				SELECT session_id, tool_use_id FROM ` + c.events + ` AS events))`
}

// chImageTextSearched mirrors SQLite: image text records no result status.
// Tool filters apply through the owning call or event.
func chImageTextSearched(f db.ContentSearchFilter) bool {
	return !f.FailedOnly
}

// chToolCallFilter narrows a branch over tool_calls aliased tc. Its argument
// follows every placeholder before it in the branch.
func chToolCallFilter(f db.ContentSearchFilter) (string, []any) {
	if f.Tool == "" {
		return "", nil
	}
	return " AND tc.tool_name = ?", []any{f.Tool}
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

func (s *Store) Search(ctx context.Context, f db.SearchFilter) (db.SearchPage, error) {
	if f.Query == "" {
		return db.SearchPage{}, nil
	}
	if f.Limit <= 0 || f.Limit > db.MaxSearchLimit {
		f.Limit = db.DefaultSearchLimit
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
	return s.searchReads.DoChecked(ctx, f.Slot(), version, func(ctx context.Context) (db.SearchPage, bool, error) {
		ctx = context.WithValue(ctx, partsSnapshotKey{}, snapshot)
		return kept.LoadJSON(&s.usageDisk, "search-v2|"+f.Slot(), version, func() bool {
			return s.usageCaptureStable(ctx, "sessions", "messages", "image_text")
		}, func() (db.SearchPage, error) {
			if s.beforeSearch != nil {
				s.beforeSearch()
			}
			return s.search(ctx, f)
		})
	})
}

func (s *Store) search(ctx context.Context, f db.SearchFilter) (db.SearchPage, error) {
	// plainTerm is the de-quoted query joined back into one string; it feeds
	// the name-branch ILIKE. terms is the per-term decomposition: every term
	// must appear in the message content (AND), matching SQLite FTS5's
	// implicit AND. An explicit exact phrase collapses to a single term.
	f.Query = db.PrepareFTSQuery(f.Query)
	plainTerm := db.StripFTSQuotes(f.Query)
	terms := db.FTSTerms(f.Query)
	if plainTerm == "" || len(terms) == 0 {
		return db.SearchPage{}, nil
	}
	firstTerm := terms[0]
	namePattern := "%" + db.EscapeLikePattern(plainTerm) + "%"
	project := ""
	nameProject := ""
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
	if f.Project != "" {
		project = "AND s.project = ?"
		args = append(args, f.Project)
		nameProject = "AND s.project = ?"
	}
	dateBuilder := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	var nameProjectDates strings.Builder
	var projectDates strings.Builder
	for _, pred := range dateBuilder.SessionDateRangePredicates(
		f.DateFrom, f.DateTo, f.Timezone, func(col string) string { return "s." + col },
	) {
		projectDates.WriteString(" AND " + pred)
		nameProjectDates.WriteString(" AND " + pred)
	}
	nameProject += nameProjectDates.String()
	project += projectDates.String()
	args = append(args, dateBuilder.Args()...)
	// image_candidates, then image_ranked with the message branch's filters.
	args = append(args, termArgs...)
	args = append(args, firstTerm)
	args = append(args, termArgs...)
	if f.Project != "" {
		args = append(args, f.Project)
	}
	args = append(args, dateBuilder.Args()...)
	args = append(args, namePattern, namePattern)
	if f.Project != "" {
		args = append(args, f.Project)
	}
	args = append(args, dateBuilder.Args()...)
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
					tuple(m.ordinal, substringUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), 1, 200), (toInt64(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?)) * if(positionCaseInsensitiveUTF8(if(m.role = 'user', COALESCE(m.dialogue_text, m.content), m.content), ?) = 0, -1, 1)),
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
				1.0 AS rank, 1 AS match_priority, g.winner.3 AS match_pos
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
				it.message_ordinal AS ordinal, substringUTF8(it.text, greatest(1, positionCaseInsensitiveUTF8(it.text, ?) - 100), 200) AS snippet,
				1.0 AS rank, 2 AS match_priority, 0 AS match_pos,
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
				ordinal, snippet, rank, match_priority, match_pos
			FROM image_ranked
			WHERE rn = 1
		),
		name_candidates AS (
			SELECT s.id AS id FROM sessions s
			WHERE (COALESCE(s.display_name, s.session_name) ILIKE ?
				OR s.first_message ILIKE ?)
				AND s.deleted_at IS NULL
				`+nameProject+`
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
				1.0 AS rank, 2 AS match_priority, 0 AS match_pos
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
			session_ended_at, ordinal, snippet, rank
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
		return db.SearchPage{}, fmt.Errorf("clickhouse search: %w", err)
	}
	defer rows.Close()
	var results []db.SearchResult
	for rows.Next() {
		var r db.SearchResult
		var ended any
		if err := rows.Scan(&r.SessionID, &r.Project, &r.Agent, &r.Machine, &r.Name,
			&ended, &r.Ordinal, &r.Snippet, &r.Rank); err != nil {
			return db.SearchPage{}, fmt.Errorf("scanning clickhouse search result: %w", err)
		}
		r.SessionEndedAt = formatDBTime(ended)
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return db.SearchPage{}, err
	}
	page := db.SearchPage{Results: results}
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
	if f.Limit <= 0 || f.Limit > db.MaxContentSearchLimit {
		f.Limit = db.DefaultContentSearchLimit
	}
	if f.Pattern == "" {
		return db.ContentSearchPage{}, nil
	}
	if err := db.ApplyToolFilters(&f); err != nil {
		return db.ContentSearchPage{}, err
	}
	if f.Mode == "semantic" || f.Mode == "hybrid" {
		// Invalid input returns the same 400 on every backend before the
		// capability gate reports 501 (backend parity, see AGENTS.md).
		if err := db.ValidateSemanticFilter(f); err != nil {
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
	if err := db.ValidateContentSearchScope(f.Scope); err != nil {
		return db.ContentSearchPage{}, err
	}

	if len(f.Sources) == 0 {
		f.Sources = []string{"messages", "tool_input", "tool_result"}
		if f.Mode == "" || f.Mode == "substring" || f.Mode == "regex" {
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
	case "", "substring", "regex":
	case "fts":
		f.Sources = []string{"messages"}
	default:
		return db.ContentSearchPage{},
			&db.SearchInputError{Msg: fmt.Sprintf("search: invalid mode %q", f.Mode)}
	}
	var matches []db.ContentMatch
	var err error
	if f.Mode == "regex" {
		matches, err = s.collectContentRegexMatches(ctx, f)
	} else {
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

func contentScope(f db.ContentSearchFilter) (string, []any) {
	scopeWhere, scopeArgs := db.BuildContentScopeSQL(f, db.ClickHouseQueryDialect())
	return db.AppendExcludeSessionIDs(scopeWhere, scopeArgs, "id", f.ExcludeSessionIDs)
}

// contentSearchText is the text every match of contentSearchPredicate holds.
func contentSearchText(f db.ContentSearchFilter) textLookup {
	if f.Mode == "fts" {
		return lookupAll(db.FTSTerms(db.PrepareFTSQuery(f.Pattern))...)
	}
	return lookupAll(f.Pattern)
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
	f, words, ranked := db.RouteContentWords(f)
	matches, ok, err := s.collectIndexedContentMatches(ctx, f, words, ranked)
	if err != nil || ok {
		return matches, err
	}
	sessions := allContentSessions(f)
	if ranked {
		rows, err := s.collectContentSubstringPass(ctx, f, sessions, words, true, true)
		if err != nil || len(rows) > f.Limit {
			return rows, err
		}
	}
	return s.collectContentSubstringPass(ctx, f, sessions, words, ranked, false)
}

// collectIndexedContentMatches returns the page collectContentSubstringPass
// would, from the text indexes. The ranked order is one newest-first list per
// rank: rows with the exact text, then messages holding every query word,
// then one fewer, and so on. It reads those lists until the page is full, and
// reports false when the page needs one the indexes cannot answer.
func (s *Store) collectIndexedContentMatches(
	ctx context.Context, f db.ContentSearchFilter, words db.ContentWords, ranked bool,
) ([]db.ContentMatch, bool, error) {
	// Each list is read from its start, so the page is cut from the whole.
	upTo := f
	upTo.Cursor, upTo.Limit = 0, f.Cursor+f.Limit
	want := upTo.Limit + 1
	var matches []db.ContentMatch
	if !ranked || f.Mode != "fts" {
		exact, ok, err := newestMatches(ctx, s, upTo, allContentSessions(f), contentSearchText(f), want,
			func(ctx context.Context, sessions contentSessions) ([]db.ContentMatch, error) {
				return s.collectContentSubstringPass(ctx, upTo, sessions, words, false, false)
			})
		if err != nil || !ok {
			return nil, false, err
		}
		for i := range exact {
			exact[i].MatchedWords = len(words.Terms)
		}
		matches = exact
	}
	if ranked && len(matches) < want {
		filter := "true"
		var args []any
		if f.Mode != "fts" {
			// Rows with the exact text are already listed.
			filter = "NOT (" + contentSearchPredicate(messageBodySQL, f, &args) + ")"
		}
		rows, ok, err := s.newestWordMatches(ctx, f, allContentSessions(f), words, want-len(matches), filter, args,
			func(body string) string {
				start, end := db.WordSnippetRange(body, f.Pattern, words)
				return f.BuildSnippet(body, start, end)
			})
		if err != nil || !ok {
			return nil, false, err
		}
		matches = append(matches, rows...)
	}
	return matches[min(f.Cursor, len(matches)):], true, nil
}

// messageBodySQL is the text content search matches in a message aliased m.
const messageBodySQL = "COALESCE(m.dialogue_text, m.content)"

// newestWordMatches returns the leading want messages of a ranked word
// search that pass filter: those holding every query word first, then one
// fewer, and so on, each newest first. It reports false when it would need a
// list the text indexes cannot answer.
func (s *Store) newestWordMatches(
	ctx context.Context, f db.ContentSearchFilter, within contentSessions, words db.ContentWords, want int,
	filter string, filterArgs []any, makeSnippet func(string) string,
) ([]db.ContentMatch, bool, error) {
	f.Sources = []string{"messages"}
	var matches []db.ContentMatch
	for held := len(words.Terms); held > 0 && len(matches) < want; held-- {
		text := textLookup{literals: words.CandidatePrefixes(), atLeast: held}
		missing := want - len(matches)
		rows, ok, err := newestMatches(ctx, s, f, within, text, missing,
			func(ctx context.Context, sessions contentSessions) ([]db.ContentMatch, error) {
				return s.collectMessagesHoldingWords(ctx, f, sessions, words, held, missing, filter, filterArgs, makeSnippet)
			})
		if err != nil || !ok {
			return nil, false, err
		}
		matches = append(matches, rows...)
	}
	return matches, true, nil
}

// collectMessagesHoldingWords lists the newest messages of the candidate
// sessions, among those the text index names, that hold exactly held of the query words and every quoted phrase.
func (s *Store) collectMessagesHoldingWords(
	ctx context.Context, f db.ContentSearchFilter, sessions contentSessions, words db.ContentWords, held, limit int,
	filter string, filterArgs []any, makeSnippet func(string) string,
) ([]db.ContentMatch, error) {
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	where := db.WordCountSQL(b, messageBodySQL, words) + " = " + strconv.Itoa(held) +
		" AND " + db.WordRegexSQL(b, messageBodySQL, words, false) + " AND " + filter
	args := append(b.Args(), filterArgs...)
	if f.ExcludeSystem {
		where += " AND " + embeddableMessagePredicate("m")
	}
	rows, err := s.queryContext(ctx, `
		SELECT m.session_id, s.project, s.agent, 'message', m.role, '', m.ordinal, m.timestamp, `+messageBodySQL+`, `+strconv.Itoa(held)+`
		FROM `+sessions.rows("messages", messageDialogueColumn)+` m
		JOIN sessions s ON s.id = m.session_id
		WHERE `+where+`
			AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+`
		ORDER BY COALESCE(s.ended_at, s.started_at, s.created_at) DESC, m.session_id ASC, m.ordinal ASC, m.id ASC
		LIMIT ?`+systemPrefixSettings, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse content word search: %w", err)
	}
	return scanContentRows(rows, makeSnippet)
}

func (s *Store) collectContentSubstringPass(
	ctx context.Context, f db.ContentSearchFilter, sessions contentSessions, words db.ContentWords, ranked, all bool,
) ([]db.ContentMatch, error) {
	eventAnchorJoin := db.LexicalEventAnchorJoinSQL(f.Scope, sessions.messages)

	scopeWhere, scopeArgs := sessions.where, sessions.args
	callSQL, callArgs := chToolCallFilter(f)
	eventSQL, eventArgs := chToolEventFilter(f)
	var branches []string
	var args []any
	addSearchArgs := func(column string) string {
		predicate := contentSearchPredicate(column, f, &args)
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
			var contentPred string
			if ranked {
				b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
				contentPred = db.WordFilterSQL(b, "COALESCE(m.dialogue_text, m.content)", f, words, all)
				args = append(append(args, b.Args()...), scopeArgs...)
			} else {
				contentPred = addSearchArgs("COALESCE(m.dialogue_text, m.content)")
			}
			branches = append(branches, `
				SELECT m.session_id AS session_id, s.project AS project, s.agent AS agent,
					'message' AS location, m.role AS role, '' AS tool_name, m.ordinal AS ordinal,
					m.timestamp AS ts,
					COALESCE(m.dialogue_text, m.content) AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					0 AS src, m.id AS row_id,
					toInt64(0) AS call_index, toInt64(0) AS event_index
				FROM `+sessions.rows("messages", messageDialogueColumn)+` m JOIN sessions s ON s.id = m.session_id
				WHERE `+contentPred+`
					AND `+sysPred+`
					AND m.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()))
			if f.Mode == "" || f.Mode == "substring" {
				args = append(args, scopeArgs...)
				pred := " AND " + contentSearchPredicate("it.text", f, &args)
				branches = append(branches, promptImageBranch(f, sessions, pred, ""))
			}
		case "thinking":
			sysPred := "true"
			if f.ExcludeSystem {
				sysPred = embeddableMessagePredicate("m")
			}
			contentPred := contentSearchPredicate("m.thinking_text", f, &args)
			if slices.Contains(f.Sources, "messages") {
				legacyPred := contentSearchPredicate("m.content", f, &args)
				contentPred += " AND (m.dialogue_text IS NOT NULL OR NOT (" + legacyPred + "))"
			}
			args = append(args, scopeArgs...)
			branches = append(branches, `
				SELECT m.session_id AS session_id, s.project AS project, s.agent AS agent,
					'thinking' AS location, m.role AS role, '' AS tool_name, m.ordinal AS ordinal,
					m.timestamp AS ts,
					m.thinking_text AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					4 AS src, m.id AS row_id,
					toInt64(0) AS call_index, toInt64(0) AS event_index
				FROM `+sessions.rows("messages", messageThinkingColumn)+` m JOIN sessions s ON s.id = m.session_id
				WHERE `+contentPred+`
					AND `+sysPred+`
					AND m.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()))
		case "tool_input":
			inputPred := addSearchArgs("tc.input_json")
			branches = append(branches, `
				SELECT tc.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_input' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal,
					m.timestamp AS ts,
					tc.input_json AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					1 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, toInt64(0) AS event_index
				FROM `+sessions.rows("tool_calls", toolInputColumn)+` tc JOIN sessions s ON s.id = tc.session_id
				`+sessions.toolCallMessageJoin()+`
				WHERE `+inputPred+`
					AND tc.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+callSQL)
			args = append(args, callArgs...)
		case "tool_result":
			if !f.FailedOnly {
				contentPred := addSearchArgs("tc.result_content")
				branches = append(branches, `
				SELECT tc.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal,
					m.timestamp AS ts,
					tc.result_content AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					2 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, 0 AS event_index
				FROM `+sessions.rows("tool_calls", toolResultColumn)+` tc JOIN sessions s ON s.id = tc.session_id
				`+sessions.toolCallMessageJoin()+`
				WHERE `+contentPred+`
					AND `+sessions.toolCallWithoutEvents()+`
					AND tc.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+callSQL)
				args = append(args, callArgs...)
			}
			eventPred := addSearchArgs("tre.content")
			branches = append(branches, `
				SELECT tre.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, '' AS tool_name,
					tre.tool_call_message_ordinal AS ordinal,
					tre.timestamp AS ts,
					tre.content AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					3 AS src, 0 AS row_id,
					tre.call_index AS call_index,
					tre.event_index AS event_index
				FROM `+sessions.rows("tool_result_events", resultEventColumn)+` tre JOIN sessions s ON s.id = tre.session_id
				`+eventAnchorJoin+`
				WHERE `+eventPred+`
					AND tre.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+eventSQL)
			args = append(args, eventArgs...)
			if chImageTextSearched(f) {
				args = append(args, scopeArgs...)
				callImagePred := " AND " + contentSearchPredicate("it.text", f, &args) + callSQL
				args = append(args, callArgs...)
				args = append(args, scopeArgs...)
				eventImagePred := " AND " + contentSearchPredicate("it.text", f, &args) + eventSQL
				args = append(args, eventArgs...)
				branches = append(branches, imageTextResultBranches(f, sessions, callImagePred, eventImagePred, "")...)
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
			ordinal, ts, body, 0 AS n
		FROM (` + strings.Join(branches, " UNION ALL ") + `) AS matches
		ORDER BY sort_ts DESC, session_id ASC, ordinal ASC,
			src ASC, row_id ASC, call_index ASC, event_index ASC, body ASC
		LIMIT ? OFFSET ?`
	if ranked {
		b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
		query = db.WordRankedSQL(b, branches, f, words, all)
		args = append(args, b.Args()...)
	}
	args = append(args, f.Limit+1, f.Cursor)
	materialize := ranked && !all
	if f.ExcludeSystem && (slices.Contains(f.Sources, "messages") || slices.Contains(f.Sources, "thinking")) {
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
			start, end := db.WordSnippetRange(body, f.Pattern, words)
			return f.BuildSnippet(body, start, end)
		}
		if f.Mode == "fts" {
			start, end := db.FTSSnippetRange(f.Pattern, body)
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
	re, err := regexp.Compile(f.Pattern)
	if err != nil {
		return nil, &db.SearchInputError{Msg: fmt.Sprintf("search: invalid regex: %v", err)}
	}
	literals := boundRegexRequiredText(db.RegexRequiredText(re))
	required := make([]string, len(literals))
	for i, literal := range literals {
		required[i] = literal.Text
	}
	search := func(ctx context.Context, sessions contentSessions) ([]db.ContentMatch, error) {
		return s.collectContentRegexPass(ctx, f, sessions, re, literals)
	}
	matches, ok, err := newestMatches(ctx, s, f, allContentSessions(f), lookupAll(required...), f.Cursor+f.Limit+1, search)
	if err == nil && !ok {
		matches, err = search(ctx, allContentSessions(f))
	}
	if err != nil {
		return nil, err
	}
	matches = matches[min(f.Cursor, len(matches)):]
	return matches[:min(f.Limit+1, len(matches))], nil
}

// collectContentRegexPass returns every regex match within sessions, newest
// session first.
func (s *Store) collectContentRegexPass(
	ctx context.Context, f db.ContentSearchFilter, sessions contentSessions, re *regexp.Regexp, literals []db.RegexText,
) ([]db.ContentMatch, error) {
	var all []contentCandidate
	for _, source := range f.Sources {
		candidates, err := s.collectContentSource(ctx, source, sessions, literals, f)
		if err != nil {
			return nil, err
		}
		all = append(all, candidates...)
	}
	filtered := all[:0]
	for _, m := range all {
		if loc := re.FindStringIndex(m.body); loc != nil {
			m.match.Snippet = f.BuildSnippet(m.body, loc[0], loc[1])
			filtered = append(filtered, m)
		}
	}
	all = filtered
	sortContentCandidates(all)
	// Deduplicate legacy thinking before the caller applies the page cursor.
	var dedupe db.LegacyThinkingDedupe
	filtered = all[:0]
	for _, m := range all {
		if dedupe.Suppress(m.match, m.legacyThinking) {
			continue
		}
		filtered = append(filtered, m)
	}
	all = filtered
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
		literals[i].Text = stringutil.SafeTruncate(literals[i].Text, 512)
	}
	return literals
}

func (s *Store) collectContentSource(
	ctx context.Context, source string, sessions contentSessions, literals []db.RegexText, f db.ContentSearchFilter,
) ([]contentCandidate, error) {
	eventAnchorJoin := db.LexicalEventAnchorJoinSQL(f.Scope, sessions.messages)

	scopeWhere, scopeArgs := sessions.where, sessions.args
	var query string
	args := append([]any{}, scopeArgs...)
	// Call prefixFilter in SQL text order: its arguments follow the
	// placeholders already in args.
	prefixFilter := func(col string) string {
		b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
		filter := b.RegexLiteralFilter(col, literals)
		args = append(args, b.Args()...)
		return filter
	}
	switch source {
	case "messages":
		query = `SELECT m.session_id, s.project, s.agent, 'message',
			m.role, '', m.ordinal, m.timestamp,
			COALESCE(m.dialogue_text, m.content),
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			0 AS src, m.id AS row_id,
			toInt64(0) AS call_index, toInt64(0) AS event_index, false AS legacy_thinking
			FROM ` + sessions.rows("messages", messageDialogueColumn) + ` m JOIN sessions s ON s.id = m.session_id
			WHERE m.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())
		if f.ExcludeSystem {
			query += " AND " + embeddableMessagePredicate("m")
		}
		query += prefixFilter("COALESCE(m.dialogue_text, m.content)")
		args = append(args, scopeArgs...)
		imageFilter := prefixFilter("it.text")
		query = "SELECT * FROM (" + query + " UNION ALL " + promptImageBranch(f, sessions, imageFilter, ", false AS legacy_thinking") + ") ORDER BY session_id, ordinal, row_id"
	case "thinking":
		query = `SELECT m.session_id, s.project, s.agent, 'thinking',
			m.role, '', m.ordinal, m.timestamp,
			m.thinking_text,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			4 AS src, m.id AS row_id,
			toInt64(0) AS call_index, toInt64(0) AS event_index, m.dialogue_text IS NULL AS legacy_thinking
			FROM ` + sessions.rows("messages", messageThinkingColumn) + ` m JOIN sessions s ON s.id = m.session_id
			WHERE m.thinking_text <> '' AND m.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())
		if f.ExcludeSystem {
			query += " AND " + embeddableMessagePredicate("m")
		}
		query += prefixFilter("m.thinking_text")
		query += " ORDER BY m.session_id, m.ordinal, m.id"
	case "tool_input":
		query = `SELECT tc.session_id, s.project, s.agent, 'tool_input',
			'assistant', tc.tool_name, m.ordinal, m.timestamp,
			tc.input_json,
			COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
			1 AS src, tc.message_id AS row_id,
			tc.call_index AS call_index, toInt64(0) AS event_index, false AS legacy_thinking
			FROM ` + sessions.rows("tool_calls", toolInputColumn) + ` tc JOIN sessions s ON s.id = tc.session_id
			` + sessions.toolCallMessageJoin() + `
			WHERE tc.session_id IN (SELECT id FROM sessions WHERE ` + scopeWhere + `) AND ` + db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) +
			prefixFilter("tc.input_json")
		callSQL, callArgs := chToolCallFilter(f)
		query += callSQL + `
			ORDER BY tc.session_id, m.ordinal, tc.message_id, tc.call_index`
		args = append(args, callArgs...)
	case "tool_result":
		// Each branch repeats the scope, so its arguments restart from it.
		args = nil
		var parts []string
		if !f.FailedOnly {
			args = append(args, scopeArgs...)
			resultFilter := prefixFilter("tc.result_content")
			callSQL, callArgs := chToolCallFilter(f)
			args = append(args, callArgs...)
			parts = append(parts, `
				SELECT tc.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, tc.tool_name AS tool_name,
					m.ordinal AS ordinal, m.timestamp AS ts,
					tc.result_content AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					2 AS src, tc.message_id AS row_id,
					tc.call_index AS call_index, 0 AS event_index, false AS legacy_thinking
				FROM `+sessions.rows("tool_calls", toolResultColumn)+` tc JOIN sessions s ON s.id = tc.session_id
				`+sessions.toolCallMessageJoin()+`
				WHERE tc.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+`
					AND `+sessions.toolCallWithoutEvents()+resultFilter+callSQL)
		}
		args = append(args, scopeArgs...)
		eventFilter := prefixFilter("tre.content")
		eventSQL, eventArgs := chToolEventFilter(f)
		args = append(args, eventArgs...)
		parts = append(parts, `
				SELECT tre.session_id AS session_id, s.project AS project, s.agent AS agent,
					'tool_result' AS location, 'assistant' AS role, '' AS tool_name,
					tre.tool_call_message_ordinal AS ordinal, tre.timestamp AS ts,
					tre.content AS body,
					COALESCE(s.ended_at, s.started_at, s.created_at) AS sort_ts,
					3 AS src, 0 AS row_id,
					tre.call_index AS call_index, tre.event_index AS event_index, false AS legacy_thinking
				FROM `+sessions.rows("tool_result_events", resultEventColumn)+` tre JOIN sessions s ON s.id = tre.session_id
				`+eventAnchorJoin+`
				WHERE tre.session_id IN (SELECT id FROM sessions WHERE `+scopeWhere+`) AND `+db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect())+eventFilter+eventSQL)
		if chImageTextSearched(f) {
			callSQL, callArgs := chToolCallFilter(f)
			args = append(args, scopeArgs...)
			callImageFilter := prefixFilter("it.text") + callSQL
			args = append(args, callArgs...)
			args = append(args, scopeArgs...)
			eventImageFilter := prefixFilter("it.text") + eventSQL
			args = append(args, eventArgs...)
			parts = append(parts, imageTextResultBranches(f, sessions, callImageFilter, eventImageFilter, ", false AS legacy_thinking")...)
		}
		query = `SELECT session_id, project, agent, location, role,
			tool_name, ordinal, ts, body, sort_ts, src, row_id, call_index, event_index, legacy_thinking
			FROM (` + strings.Join(parts, `
				UNION ALL`) + `
			) AS results
			ORDER BY session_id, ordinal, src, row_id, call_index, event_index`
	default:
		return nil, &db.SearchInputError{Msg: fmt.Sprintf("search: unknown source %q", source)}
	}
	if f.ExcludeSystem && (source == "messages" || source == "thinking") {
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

func promptImageBranch(f db.ContentSearchFilter, sessions contentSessions, predicate, extra string) string {
	system := "true"
	if f.ExcludeSystem {
		system = embeddableMessagePredicate("m")
	}
	return `SELECT DISTINCT m.session_id AS session_id,s.project AS project,s.agent AS agent,'message' AS location,'user' AS role,'' AS tool_name,m.ordinal AS ordinal,m.timestamp AS ts,it.text AS body,COALESCE(s.ended_at,s.started_at,s.created_at) AS sort_ts,7 AS src,m.id AS row_id,toInt64(0) AS call_index,toInt64(0) AS event_index` + extra + `
 FROM image_text it JOIN ` + sessions.messages + ` m ON m.session_id=it.session_id AND m.ordinal=it.message_ordinal JOIN sessions s ON s.id=m.session_id
 WHERE it.source_kind='message' AND it.push_version >= s.content_version AND m.session_id IN (SELECT id FROM sessions WHERE ` + sessions.where + `) AND ` + db.LexicalAnchorScopeSQL(f, "s", "m", db.ClickHouseQueryDialect()) + ` AND ` + system + predicate
}
