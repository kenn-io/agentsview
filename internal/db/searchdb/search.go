package searchdb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.kenn.io/kit/search/lexical"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/textcut"

	"go.kenn.io/agentsview/internal/db"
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

// PostgresSystemPrefixSQL is the PostgreSQL form of SystemPrefixSQL.
func PostgresSystemPrefixSQL(contentCol, roleCol string) string {
	return db.SystemPrefixSQLFor(contentCol, roleCol, db.SystemPrefixPostgres, true)
}

// PostgresLatin1SearchSQL removes trim characters a LATIN1 database cannot store.
func PostgresLatin1SearchSQL(query string) string {
	return strings.ReplaceAll(query, "'"+db.SystemPrefixTrimCutset+"'", "' \t\n\v\f\r\u0085\u00a0'")
}

// PostgresSystemPrefixSQLWithoutGuard avoids guard overhead on small candidate sets.
func PostgresSystemPrefixSQLWithoutGuard(contentCol, roleCol string) string {
	return db.SystemPrefixSQLFor(contentCol, roleCol, db.SystemPrefixPostgres, false)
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
func (store *Searcher) Search(
	ctx context.Context, f db.SearchFilter,
) (SearchPage, error) {
	if f.Limit <= 0 || f.Limit > MaxSearchLimit {
		f.Limit = DefaultSearchLimit
	}
	cjk := containsCJK(f.Query) && store.HasCJKFTS(ctx)
	if store.ReadOnly() || (!cjk && store.SearchIndexRepairPending.Load() && containsCJK(f.Query)) {
		return store.search(ctx, f, cjk)
	}
	key := fmt.Sprintf("%s|%t", f.Slot(), cjk)
	if !cjk && lexical.ContainsUnspaced(f.Query) {
		key += "|literal"
	}
	version := store.searchVersion(ctx, cjk)
	if version == "" {
		return store.search(ctx, f, cjk)
	}
	store.TrendsPartsDisk()
	return store.searchKept.DoChecked(ctx, key, version, func(ctx context.Context) (SearchPage, bool, error) {
		return kept.LoadJSON(&store.TrendsDisk, "search|"+key, version, func() bool {
			return store.searchVersion(ctx, cjk) == version
		}, func() (SearchPage, error) {
			if store.afterSearchRead != nil {
				store.afterSearchRead()
			}
			return store.search(ctx, f, cjk)
		})
	})
}

func searchRecencyCandidates(
	ctx context.Context, tx *sql.Tx, f db.SearchFilter, required, size int,
) (ids []string, messageCounts []int, err error) {
	if required <= 0 || required > recencySearchSessionLimit {
		return nil, nil, nil
	}
	sessionWhere := []string{"s.deleted_at IS NULL"}
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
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

func (store *Searcher) searchVersion(ctx context.Context, cjk bool) string {
	var id, token string
	err := store.Reader().QueryRowContext(ctx, `SELECT
		(SELECT value FROM archive_metadata WHERE key = ?),
		(SELECT value FROM archive_metadata WHERE key = 'search_history_token')`,
		db.ArchiveMetadataDatabaseIDKey,
	).Scan(&id, &token)
	if err != nil || strings.TrimSpace(id) == "" || token == "" {
		return ""
	}
	fingerprint := ""
	if cjk {
		fingerprint = db.SimpleFTSRuntimeConfig.Fingerprint
	}
	return fmt.Sprintf("rank-v4|%s|%s|%s", id, token, fingerprint)
}

// Private FTS delimiters have the same byte lengths as their rendered tags.
const snippetOpen, snippetClose = "\xffmark>", "\xff/mark>"

var snippetMarkup = strings.NewReplacer(snippetOpen, "<mark>", snippetClose, "</mark>")

// snippetPassage is the text a snippet shows after its anchoring mark.
const snippetPassage = snippetMaxBytes - 2*db.ContentSnippetRadius

// markSnippet wraps every match of query's terms in body with the snippet
// delimiters and returns the offset of the mark to center on. indexed returns
// the text FTS5 matches in body for one operand, which find locates.
func markSnippet(body, phrase, query string, find func(string, string) (int, int, bool), indexed func(operand string) []string) (string, int) {
	expr, err := db.ParsePreparedFTS(query)
	probeable := err == nil && expr != nil && expr.SQLiteProbeable()
	var terms []string
	if !probeable || expr.HasOrNot() {
		terms = indexed(query)
	}
	if len(terms) == 0 && probeable {
		operands := expr.PositiveTerms()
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
		start, _ = db.SnippetBounds(rendered, mark, mark, db.ContentSnippetRadius)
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

func (store *Searcher) search(ctx context.Context, f db.SearchFilter, cjk bool) (SearchPage, error) {
	page, retry, walked, err := store.searchAttempt(ctx, f, cjk, recencySearchSessionLimit)
	if retry && walked {
		page, retry, _, err = store.searchAttempt(ctx, f, cjk, recencyWalkSessions)
	}
	if retry {
		page, _, _, err = store.searchAttempt(ctx, f, cjk, 0)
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
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	name := func() string {
		return searchtext.ContainsPredicate(b, "agentsview_search_text(COALESCE(s.display_name, s.session_name))", plainQuery)
	}
	opening := func() string {
		return searchtext.ContainsPredicate(b, "agentsview_search_text(s.first_message)", plainQuery)
	}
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
				agentsview_search_text(CASE
					WHEN %s
						THEN COALESCE(s.display_name, s.session_name, '')
					WHEN %s
						THEN COALESCE(s.first_message, '')
					ELSE COALESCE(s.display_name, s.session_name, s.first_message, '')
				END) AS snippet,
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
					  AND `+db.SystemPrefixSQL("mx.content", "mx.role")+`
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
func (store *Searcher) searchAttempt(
	ctx context.Context, f db.SearchFilter, cjk bool, shortlist int,
) (page SearchPage, retry, walked bool, err error) {
	if StripFTSQuotes(db.PrepareFTSQuery(f.Query)) == "" {
		return SearchPage{}, false, false, nil
	}
	// Hold an FTS lane slot for the rank walk so session search bursts leave readers for pages.
	release, err := store.AcquireFTSLane(ctx)
	if err != nil {
		return SearchPage{}, false, false, err
	}
	defer release()
	ftsQuery, err := store.prepareMessageFTSQueryWithCJK(ctx, f.Query, cjk)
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
		matchSQL, ftsArgs = ftsQuery.where("agentsview_search_text(CASE WHEN m2.role = 'user' THEN COALESCE(m2.dialogue_text, m2.content) ELSE m2.content END)", "m2.id", wordRows)
	}
	innerWhere := []string{
		matchSQL,
		"s2.deleted_at IS NULL",
		"m2.is_system = 0",
		db.SystemPrefixSQL("m2.content", "m2.role"),
	}

	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	innerWhere = append(innerWhere, b.SearchSessionPredicates(f, "s2.")...)
	ftsArgs = append(ftsArgs, b.Args()...)
	nameBuilder := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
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
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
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
		store.ReadAhead(ctx, tx, query, f.Query, searchTierMatches+1)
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
		if match := ftsQuery.trigramQuery(); len(recentIDs) == 0 && match != "" && store.HasSubstringIndex(ctx, tx) {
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
	imageVisibilitySQL := `im.is_system = 0 AND ` + db.SystemPrefixSQL("im.content", "im.role")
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
		nameQuery, err = store.SessionNameCandidates(ctx, tx, plainQuery)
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
				list := "SELECT rowid FROM " + db.SessionNameIndexTable +
					" WHERE " + db.SessionNameIndexTable + " MATCH ?" + cutoff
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
func (store *Searcher) SearchSession(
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
	like := "%" + db.EscapeLike(query) + "%"
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT DISTINCT m.ordinal
		 FROM messages m
		 LEFT JOIN tool_calls tc ON tc.message_id = m.id
		 LEFT JOIN tool_result_events tre
		   ON tre.session_id = tc.session_id
		   AND tre.tool_call_message_ordinal = m.ordinal
		   AND tre.call_index = COALESCE(tc.call_index, 0)
		 WHERE m.session_id = ?
		   AND m.is_system = 0
		   AND `+db.SystemPrefixSQL("m.content", "m.role")+`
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
	return strings.Join(db.FTSTerms(v), " ")
}
