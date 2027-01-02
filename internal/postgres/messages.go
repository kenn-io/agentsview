package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/stringutil"
)

const attachToolCallBatchSize = 500

// GetMessages returns paginated messages for a session.
func (s *Store) GetMessages(
	ctx context.Context,
	sessionID string, from, limit int, asc bool,
) ([]db.Message, error) {
	if limit <= 0 || limit > db.MaxMessageLimit {
		limit = db.DefaultMessageLimit
	}

	dir := "ASC"
	op := ">="
	if !asc {
		dir = "DESC"
		op = "<="
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = $1 AND ordinal %s $2
		ORDER BY ordinal %s
		LIMIT $3`, pgMessageCols, op, dir)

	rows, err := s.pg.QueryContext(
		ctx, query, sessionID, from, limit,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"querying messages: %w", err,
		)
	}
	defer rows.Close()

	msgs, err := scanPGMessages(rows)
	if err != nil {
		return nil, err
	}
	if err := s.attachToolCalls(ctx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

const pgMessageBaseCols = `session_id, ordinal, role, content, thinking_text,
	timestamp, has_thinking, has_tool_use,
	content_length, is_system, model, reasoning_effort, token_usage,
	context_tokens, output_tokens, provider_id,
	has_context_tokens, has_output_tokens,
	claude_message_id, claude_request_id,
	source_type, source_subtype, prompt_source, direct_skills, source_uuid,
	source_parent_uuid, is_sidechain,
	is_compact_boundary`

const pgMessageCols = pgMessageBaseCols + `, dialogue_text, dialogue_is_content`

// pgRevisionCol selects the session transcript revision as a window
// statement's first column. It binds $1, which every window statement
// reserves for the session ID, so the revision comes from the same
// statement snapshot as the message rows.
const pgRevisionCol = `COALESCE((SELECT transcript_revision FROM sessions WHERE id = $1), '')`

// GetMessagesWindow mirrors internal/db's GetMessagesWindow: linear mode
// pages by ordinal (optionally role-filtered); Around mode returns the
// before, anchor, and after rows merged into one ascending slice. The
// anchor rows have no role predicate so the anchor row is always present
// regardless of Roles; before/after apply the role filter first, so
// Before/After count role-matching messages, not raw ordinal distance.
//
// Every window statement selects the session transcript revision as its
// first column, so the revision reported through ObservedRevision comes
// from the same statement snapshot as the rows. Around mode runs as one
// statement for the same reason.
func (s *Store) GetMessagesWindow(
	ctx context.Context, sessionID string, w db.MessageWindow,
) ([]db.Message, error) {
	if w.Around != nil {
		return s.getMessagesAroundAnchor(ctx, sessionID, w)
	}
	from := 0
	if w.From != nil {
		from = *w.From
	}
	if w.ObservedRevision == nil && len(w.Roles) == 0 && !w.CompactBoundaryOnly {
		return s.GetMessages(ctx, sessionID, from, w.Limit, w.Asc)
	}
	return s.getMessagesLinear(ctx, sessionID, from, w)
}

func (s *Store) getMessagesLinear(
	ctx context.Context, sessionID string, from int, w db.MessageWindow,
) ([]db.Message, error) {
	limit := w.Limit
	if limit <= 0 || limit > db.MaxMessageLimit {
		limit = db.DefaultMessageLimit
	}
	dir, op := "ASC", ">="
	if !w.Asc {
		dir, op = "DESC", "<="
	}
	roleClause, roleArgs := pgRoleFilterClause(w.Roles, 3)
	if w.CompactBoundaryOnly {
		roleClause += " AND is_compact_boundary = TRUE"
	}
	query := fmt.Sprintf(`
		SELECT %s, %s
		FROM messages
		WHERE session_id = $1 AND ordinal %s $2%s
		ORDER BY ordinal %s
		LIMIT $%d`, pgRevisionCol, pgMessageCols, op, roleClause, dir, len(roleArgs)+3)
	args := append([]any{sessionID, from}, roleArgs...)
	args = append(args, limit)
	msgs, err := db.QueryMessagesWithRevision(ctx, s.pg.QueryContext, scanPGMessages, w.ObservedRevision, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying messages: %w", err)
	}
	if err := s.attachToolCalls(ctx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s *Store) getMessagesAroundAnchor(
	ctx context.Context, sessionID string, w db.MessageWindow,
) ([]db.Message, error) {
	anchor := *w.Around
	roleClause, roleArgs := pgRoleFilterClause(w.Roles, 4)
	if w.ExcludeSystem {
		roleClause += " AND is_system = FALSE AND " + searchdb.PostgresSystemPrefixSQL("content", "role")
	}
	query := fmt.Sprintf(`
		SELECT %s, w.*
		FROM (
			SELECT * FROM (
				SELECT %s FROM messages
				WHERE session_id = $1 AND ordinal < $2%s
				ORDER BY ordinal DESC LIMIT $3) AS before_rows
			UNION ALL
			SELECT %s FROM messages WHERE session_id = $1 AND ordinal = $2
			UNION ALL
			SELECT * FROM (
				SELECT %s FROM messages
				WHERE session_id = $1 AND ordinal > $2%s
				ORDER BY ordinal ASC LIMIT $%d) AS after_rows
		) AS w
		ORDER BY w.ordinal`,
		pgRevisionCol, pgMessageCols, roleClause, pgMessageCols,
		pgMessageCols, roleClause, len(roleArgs)+4)
	args := append([]any{sessionID, anchor, max(w.Before, 0)}, roleArgs...)
	args = append(args, max(w.After, 0))
	msgs, err := db.QueryMessagesWithRevision(ctx, s.pg.QueryContext, scanPGMessages, w.ObservedRevision, s.latin1SearchSQL(query), args...)
	if err != nil {
		return nil, fmt.Errorf("querying around-window messages: %w", err)
	}
	if err := s.attachToolCalls(ctx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// pgRoleFilterClause returns an "AND role IN ($n, ...)" clause and its bind
// args for the given roles, or ("", nil) when roles is empty. startAt is the
// first placeholder ordinal to use (the caller's query already consumes
// $1..$(startAt-1)).
func pgRoleFilterClause(roles []string, startAt int) (string, []any) {
	if len(roles) == 0 {
		return "", nil
	}
	placeholders := make([]string, len(roles))
	args := make([]any, len(roles))
	for i, r := range roles {
		placeholders[i] = fmt.Sprintf("$%d", startAt+i)
		args[i] = r
	}
	return " AND role IN (" + strings.Join(placeholders, ",") + ")", args
}

// GetAllMessages returns all messages for a session ordered
// by ordinal.
func (s *Store) GetAllMessages(
	ctx context.Context, sessionID string,
) ([]db.Message, error) {
	return loadPGMessagesWithQueryer(ctx, s.pg, sessionID)
}

func loadPGMessagesWithQueryer(
	ctx context.Context, q pgSessionQueryer, sessionID string,
) ([]db.Message, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = $1
		ORDER BY ordinal ASC`, pgMessageCols), sessionID)
	if err != nil {
		return nil, fmt.Errorf(
			"querying all messages: %w", err,
		)
	}
	defer rows.Close()

	msgs, err := scanPGMessages(rows)
	if err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := attachPGToolCalls(ctx, q, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s *Store) GetResumeModelCounts(
	ctx context.Context, sessionID string,
) ([]db.ModelCount, error) {
	rows, err := s.pg.QueryContext(ctx, `
		SELECT model, COUNT(*)
		FROM messages
		WHERE session_id = $1
			AND role = 'assistant'
			AND model != ''
			AND model != '<synthetic>'
		GROUP BY model`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("querying postgres resume model counts: %w", err)
	}
	defer rows.Close()
	var counts []db.ModelCount
	for rows.Next() {
		var count db.ModelCount
		if err := rows.Scan(&count.Model, &count.Count); err != nil {
			return nil, fmt.Errorf("scanning postgres resume model count: %w", err)
		}
		counts = append(counts, count)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating postgres resume model counts: %w", err)
	}
	return counts, nil
}

// SearchSession performs ILIKE substring search within a single
// session's messages, returning matching ordinals.
func (s *Store) SearchSession(
	ctx context.Context, sessionID, query string,
) ([]int, error) {
	if query == "" {
		return nil, nil
	}
	like := "%" + escapeLike(query) + "%"
	rows, err := s.pg.QueryContext(ctx, `
		SELECT DISTINCT m.ordinal
		FROM messages m
		LEFT JOIN tool_calls tc
			ON tc.session_id = m.session_id
			AND tc.message_ordinal = m.ordinal
		LEFT JOIN tool_result_events tre
			ON tre.session_id = tc.session_id
			AND tre.tool_call_message_ordinal = m.ordinal
			AND tre.call_index = tc.call_index
		WHERE m.session_id = $1
			AND m.is_system = FALSE
			AND `+searchdb.PostgresSystemPrefixSQL("m.content", "m.role")+`
			AND ((CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END) ILIKE $2
				OR tc.result_content ILIKE $2
				OR tre.content ILIKE $2)
		ORDER BY m.ordinal ASC`,
		sessionID, like,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"searching session: %w", err,
		)
	}
	defer rows.Close()

	var ordinals []int
	for rows.Next() {
		var ord int
		if err := rows.Scan(&ord); err != nil {
			return nil, fmt.Errorf(
				"scanning ordinal: %w", err,
			)
		}
		ordinals = append(ordinals, ord)
	}
	return ordinals, rows.Err()
}

// HasFTS returns true because ILIKE search is available.
func (s *Store) HasFTS(ctx context.Context) bool { return true }

// HasSemantic reports whether a PG vector searcher was wired at startup
// (pg serve found a generation matching its embeddings fingerprint). When
// false, SearchContent rejects "semantic"/"hybrid" modes up front with
// db.ErrSemanticUnavailable.
func (s *Store) HasSemantic() bool { return s.getVectorSearcher() != nil }

// MemoryBackendName identifies this store in the transport-neutral memory
// readiness response.
func (s *Store) MemoryBackendName() string {
	if s.cockroach {
		return "cockroach"
	}
	return "postgres"
}

// escapeLike escapes SQL LIKE metacharacters so the bind
// parameter is treated as a literal substring.
func escapeLike(v string) string {
	return db.EscapeLikePattern(v)
}

// Search performs ILIKE-based full-text search across messages,
// grouped to one result per session via DISTINCT ON, UNION'd with a
// session name (display_name / first_message) branch.
func (s *Store) Search(
	ctx context.Context, f db.SearchFilter,
) (searchdb.SearchPage, error) {
	if f.Limit <= 0 || f.Limit > searchdb.MaxSearchLimit {
		f.Limit = searchdb.DefaultSearchLimit
	}

	runtime := s.runtimeState()
	page, handled, err := snapshotRetained(ctx, s, "search|"+f.Slot(), &runtime.search, &runtime.standbySearch, func(ctx context.Context, view *Store, version string) (searchdb.SearchPage, error) {
		page, _, err := kept.LoadJSON(&s.trendsDisk, "search-v3|"+f.Slot(), version, nil, func() (searchdb.SearchPage, error) { return s.searchKept(ctx, view, f) })
		return page, err
	})
	if handled && err == nil {
		s.keepSearchKeys(f)
	}
	if handled || err != nil {
		return page, err
	}
	return s.search(ctx, f)
}

func searchOrderBy(sort string) string {
	if sort == "recency" {
		return "session_ended_at DESC NULLS LAST, session_id ASC"
	}
	return "match_priority ASC, (match_pos < 0) ASC, ABS(match_pos) ASC, session_ended_at DESC NULLS LAST, session_id ASC"
}

func (s *Store) searchQuery(f db.SearchFilter, ids []string, keys bool) (string, []any) {
	// plainTerm is the de-quoted query joined back into one string. It feeds
	// the name-branch ILIKE (matching the typed text against the short session
	// name) and centers the message snippet, mirroring SQLite's plainQuery.
	// terms is the per-term decomposition: every term must appear in the
	// message content (AND), matching SQLite FTS5's implicit AND so the same
	// user query behaves identically across backends. An explicit exact phrase
	// (user-supplied leading quote) collapses to a single term, preserving the
	// exact-phrase opt-in.
	f.Query = db.PrepareFTSQuery(f.Query)
	plainTerm := searchdb.StripFTSQuotes(f.Query)
	terms := db.FTSTerms(f.Query)
	if plainTerm == "" || len(terms) == 0 {
		return "", nil
	}
	// firstTerm anchors POSITION-based ordering and snippet centering.
	firstTerm := terms[0]

	// Validate Sort before interpolating into ORDER BY.
	// session_id ASC is a deterministic tie-breaker for both modes,
	// preventing pagination instability when sort keys are equal.
	// NULLS LAST ensures sessions with NULL timestamps sort after
	// sessions with real timestamps under DESC ordering.
	// match_priority: 1 = message content match, 2 = name-only match.
	// This ensures content matches always rank above name-only fallbacks
	// regardless of match_pos (name-only rows have match_pos=0 which would
	// otherwise sort them before content matches under match_pos ASC alone).
	// match_priority: 1 = message content match, 2 = name-only match.
	// Only applied in relevance mode so content matches rank above name-only
	// fallbacks. Recency mode orders purely by time so the newest session
	// wins regardless of match type.
	outerOrderBy := searchOrderBy(f.Sort)
	pageOrderBy := strings.NewReplacer("match_priority", "p.match_priority", "match_pos", "p.match_pos", "session_ended_at", "p.session_ended_at", "session_id", "p.session_id").Replace(outerOrderBy)

	// $1 = escaped ILIKE pattern for the name branch (full plain term)
	// $2 = raw first term (for POSITION — case folded in expression)
	args := []any{escapeLike(plainTerm), firstTerm, plainTerm}
	argIdx := 4

	// Message branch matches every term (AND). Each term gets its own escaped
	// ILIKE placeholder so a multi-word query requires all terms to be present
	// without demanding they be contiguous, exactly like SQLite FTS5.
	termParams := make([]int, len(terms))
	for i, t := range terms {
		termParams[i] = argIdx
		args = append(args, escapeLike(t))
		argIdx++
	}
	termPredicate := func(column string) string {
		clauses := make([]string, len(termParams))
		for i, p := range termParams {
			clauses[i] = fmt.Sprintf(
				"%s ILIKE '%%' || $%d || '%%' ESCAPE E'\\\\'", column, p)
		}
		return strings.Join(clauses, "\n\t\t\t\t\tAND ")
	}

	builder := db.NewQueryBuilder(db.PostgresQueryDialect(), argIdx-1)
	sessionClause := ""
	if predicates := builder.SearchSessionPredicates(f, "s."); len(predicates) > 0 {
		sessionClause = " AND " + strings.Join(predicates, " AND ")
	}
	args = append(args, builder.Args()...)
	argIdx += len(builder.Args())

	if ids != nil {
		clause := fmt.Sprintf(" AND s.id = ANY($%d)", argIdx)
		sessionClause += clause
		args = append(args, ids)
		argIdx++
	}
	limit := ""
	if !keys {
		limit = fmt.Sprintf("LIMIT $%d OFFSET $%d", argIdx, argIdx+1)
		args = append(args, f.Limit+1, f.Cursor)
	}
	tail := `SELECT session_id, match_priority, match_pos, session_ended_at, ordinal, kind, source_kind, call_index, event_index, image_index, processor FROM page ORDER BY ` + outerOrderBy
	if !keys {
		tail = searchRowsTail(pageOrderBy)
	}
	query := fmt.Sprintf(`
		WITH msg_matches AS (
			SELECT DISTINCT ON (m.session_id)
				m.session_id,
				COALESCE(s.ended_at, s.started_at) AS session_ended_at,
				m.ordinal,
				(POSITION(LOWER($2) IN LOWER(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END)) * CASE WHEN POSITION(LOWER($3) IN LOWER(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END)) = 0 THEN -1 ELSE 1 END) AS match_pos,
				'message' AS kind,
				NULL::text AS source_kind, NULL::integer AS call_index,
				NULL::integer AS event_index, NULL::integer AS image_index, NULL::text AS processor
			FROM messages m
			JOIN sessions s ON m.session_id = s.id
			WHERE %s
				AND s.deleted_at IS NULL
				AND m.is_system = FALSE
				AND `+searchdb.PostgresSystemPrefixSQL("m.content", "m.role")+`
				%s
			ORDER BY m.session_id,
				(POSITION(LOWER($2) IN LOWER(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END)) * CASE WHEN POSITION(LOWER($3) IN LOWER(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END)) = 0 THEN -1 ELSE 1 END) < 0 ASC, ABS(POSITION(LOWER($2) IN LOWER(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END))) ASC,
				m.ordinal ASC
		),
		-- Image text matches sessions without a message match. It ranks with
		-- name-only rows and anchors at the tool call's message, which must
		-- pass the message branch's visibility checks.
		image_matches AS (
			SELECT DISTINCT ON (s.id)
				s.id AS session_id,
				COALESCE(s.ended_at, s.started_at) AS session_ended_at,
				im.ordinal,
				0 AS match_pos,
				'image' AS kind, it.source_kind, it.call_index, it.event_index,
				it.image_index, it.processor
			FROM image_text it
			JOIN sessions s ON s.id = it.session_id
			JOIN messages im ON im.session_id = it.session_id
				AND im.ordinal = it.message_ordinal
			WHERE %s
				AND s.deleted_at IS NULL
				AND im.is_system = FALSE
				AND `+searchdb.PostgresSystemPrefixSQL("im.content", "im.role")+`
				AND s.id NOT IN (SELECT session_id FROM msg_matches)
				%s
			ORDER BY s.id, it.message_ordinal, it.call_index,
				it.source_kind, it.event_index, it.image_index, it.processor
		),
		name_matches AS (
			SELECT
				s.id AS session_id,
				COALESCE(s.ended_at, s.started_at) AS session_ended_at,
				-1 AS ordinal,
				0 AS match_pos,
				'name' AS kind,
				NULL::text AS source_kind, NULL::integer AS call_index,
				NULL::integer AS event_index, NULL::integer AS image_index, NULL::text AS processor
			FROM sessions s
			WHERE (COALESCE(s.display_name, s.session_name) ILIKE '%%' || $1 || '%%' ESCAPE E'\\'
				OR s.first_message ILIKE '%%' || $1 || '%%' ESCAPE E'\\'
				OR s.project ILIKE '%%' || $1 || '%%' ESCAPE E'\\')
				AND s.deleted_at IS NULL
				AND EXISTS (
					SELECT 1 FROM messages mx
					WHERE mx.session_id = s.id
					  AND mx.is_system = FALSE
					  AND `+searchdb.PostgresSystemPrefixSQL("mx.content", "mx.role")+`
				)
				AND s.id NOT IN (SELECT session_id FROM msg_matches)
				AND s.id NOT IN (SELECT session_id FROM image_matches)
				%s
		),
		page AS MATERIALIZED (
		SELECT * FROM (
			SELECT *, 1 AS match_priority FROM msg_matches
			UNION ALL
			SELECT *, 2 AS match_priority FROM image_matches
			UNION ALL
			SELECT *, 2 AS match_priority FROM name_matches
		) combined
		ORDER BY %s
		%s
		)
		%s`,
		termPredicate("(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END)"), sessionClause,
		termPredicate("it.text"), sessionClause, sessionClause,
		outerOrderBy, limit, tail)
	return query, args
}

func searchRowsTail(orderBy string) string {
	return `SELECT p.session_id, s.project, s.agent, s.machine,
			COALESCE(s.display_name, s.session_name, s.first_message, '') AS name,
			p.session_ended_at, p.ordinal,
			CASE WHEN p.kind = 'name' THEN
				CASE WHEN COALESCE(s.display_name, s.session_name) ILIKE '%' || $1 || '%' ESCAPE E'\\'
					THEN COALESCE(s.display_name, s.session_name, '')
					WHEN s.first_message ILIKE '%' || $1 || '%' ESCAPE E'\\'
					THEN COALESCE(s.first_message, '')
					ELSE COALESCE(s.display_name, s.session_name, s.first_message, '') END
			ELSE SUBSTRING(COALESCE(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END, it.text)
				FROM CASE WHEN POSITION(LOWER($2) IN LOWER(COALESCE(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END, it.text))) > 100
					THEN POSITION(LOWER($2) IN LOWER(COALESCE(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END, it.text))) - 82
					ELSE 1 END
				FOR 233)
			END AS snippet, 1.0 AS rank, p.match_pos,
			CASE WHEN POSITION(LOWER($2) IN LOWER(COALESCE(CASE WHEN m.role = 'user' THEN COALESCE(m.dialogue_text, m.content) ELSE m.content END, it.text))) > 100 THEN 32 ELSE 0 END AS snippet_lead
		FROM page p
		JOIN sessions s ON s.id = p.session_id
		LEFT JOIN messages m ON p.kind = 'message' AND m.session_id = p.session_id AND m.ordinal = p.ordinal
		LEFT JOIN image_text it ON p.kind = 'image' AND it.session_id = p.session_id
			AND it.message_ordinal = p.ordinal AND it.source_kind = p.source_kind
			AND it.call_index = p.call_index AND it.event_index = p.event_index
			AND it.image_index = p.image_index AND it.processor = p.processor
		ORDER BY ` + orderBy
}

func (s *Store) search(ctx context.Context, f db.SearchFilter) (searchdb.SearchPage, error) {
	query, args := s.searchQuery(f, nil, false)
	if query == "" {
		return searchdb.SearchPage{}, nil
	}

	rows, err := s.pg.QueryContext(ctx, query, args...)
	if err != nil {
		return searchdb.SearchPage{},
			fmt.Errorf("searching: %w", err)
	}
	defer rows.Close()
	return scanSearchRows(rows, f)
}

func scanSearchRows(rows *sql.Rows, f db.SearchFilter) (searchdb.SearchPage, error) {
	results := []searchdb.SearchResult{}
	for rows.Next() {
		var r searchdb.SearchResult
		var endedAt *time.Time
		var matchPos, lead int
		if err := rows.Scan(
			&r.SessionID, &r.Project, &r.Agent, &r.Machine, &r.Name,
			&endedAt, &r.Ordinal,
			&r.Snippet, &r.Rank, &matchPos, &lead,
		); err != nil {
			return searchdb.SearchPage{},
				fmt.Errorf(
					"scanning search result: %w", err,
				)
		}
		if endedAt != nil {
			r.SessionEndedAt = FormatISO8601(*endedAt)
		}
		if r.Ordinal >= 0 { // name matches stay whole
			window := stringutil.RuneWindow(r.Snippet, lead, 200)
			if lead > 0 {
				window = "..." + window + "..."
			} else if len(window) < len(r.Snippet) {
				window += "..."
			}
			r.Snippet = window
		}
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

// attachToolCalls loads tool_calls for the given messages and
// attaches them to each message's ToolCalls field.
func (s *Store) attachToolCalls(
	ctx context.Context, msgs []db.Message,
) error {
	return attachPGToolCalls(ctx, s.pg, msgs)
}

func attachPGToolCalls(
	ctx context.Context, q pgSessionQueryer, msgs []db.Message,
) error {
	if len(msgs) == 0 {
		return nil
	}

	ordToIdx := make(map[int]int, len(msgs))
	sessionID := msgs[0].SessionID
	ordinals := make([]int, 0, len(msgs))
	for i, m := range msgs {
		ordToIdx[m.Ordinal] = i
		ordinals = append(ordinals, m.Ordinal)
	}

	for i := 0; i < len(ordinals); i += attachToolCallBatchSize {
		end := min(i+attachToolCallBatchSize, len(ordinals))
		if err := attachPGToolCallsBatch(
			ctx, q, msgs, ordToIdx, sessionID,
			ordinals[i:end],
		); err != nil {
			return err
		}
	}
	if err := attachPGToolResultEvents(
		ctx, q, msgs, ordToIdx, sessionID, ordinals,
	); err != nil {
		return err
	}
	// Mirrors the SQLite load boundary: a summary the call's single result
	// event already carries is not stored, so refill it here.
	db.RestoreMessageResultContent(msgs)
	return nil
}

func attachPGToolCallsBatch(
	ctx context.Context,
	q pgSessionQueryer,
	msgs []db.Message,
	ordToIdx map[int]int,
	sessionID string,
	batch []int,
) error {
	if len(batch) == 0 {
		return nil
	}

	args := []any{sessionID}
	phs := make([]string, len(batch))
	for i, ord := range batch {
		args = append(args, ord)
		phs[i] = fmt.Sprintf("$%d", i+2)
	}

	query := fmt.Sprintf(`
		SELECT message_ordinal, session_id, tool_name,
			category,
			tool_use_id,
			COALESCE(input_json, ''),
			COALESCE(skill_name, ''),
			COALESCE(result_content_length, 0),
			COALESCE(result_content, ''),
			COALESCE(subagent_session_id, ''),
			COALESCE(file_path, ''),
			call_index, observed_outcome, observed_repeat, sequence_ending
		FROM tool_calls
		WHERE session_id = $1
			AND message_ordinal IN (%s)
		ORDER BY message_ordinal, call_index`,
		strings.Join(phs, ","))

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf(
			"querying tool_calls: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var tc db.ToolCall
		var msgOrdinal int
		if err := rows.Scan(
			&msgOrdinal, &tc.SessionID,
			&tc.ToolName, &tc.Category,
			&tc.ToolUseID, &tc.InputJSON, &tc.SkillName,
			&tc.ResultContentLength, &tc.ResultContent,
			&tc.SubagentSessionID,
			&tc.FilePath, &tc.CallIndex, &tc.ObservedOutcome, &tc.ObservedRepeat, &tc.SequenceEnding,
		); err != nil {
			return fmt.Errorf(
				"scanning tool_call: %w", err,
			)
		}
		if idx, ok := ordToIdx[msgOrdinal]; ok {
			msgs[idx].ToolCalls = append(
				msgs[idx].ToolCalls, tc,
			)
		}
	}
	return rows.Err()
}

func attachPGToolResultEvents(
	ctx context.Context,
	q pgSessionQueryer,
	msgs []db.Message,
	ordToIdx map[int]int,
	sessionID string,
	ordinals []int,
) error {
	for i := 0; i < len(ordinals); i += attachToolCallBatchSize {
		end := min(i+attachToolCallBatchSize, len(ordinals))
		if err := attachPGToolResultEventsBatch(
			ctx, q, msgs, ordToIdx, sessionID, ordinals[i:end],
		); err != nil {
			return err
		}
	}
	return nil
}

func attachPGToolResultEventsBatch(
	ctx context.Context,
	q pgSessionQueryer,
	msgs []db.Message,
	ordToIdx map[int]int,
	sessionID string,
	ordinals []int,
) error {
	if len(ordinals) == 0 {
		return nil
	}

	args := []any{sessionID}
	phs := make([]string, len(ordinals))
	for i, ord := range ordinals {
		args = append(args, ord)
		phs[i] = fmt.Sprintf("$%d", i+2)
	}

	query := fmt.Sprintf(`
		SELECT tool_call_message_ordinal, call_index,
			COALESCE(tool_use_id, ''),
			COALESCE(agent_id, ''),
			COALESCE(subagent_session_id, ''),
			source, status, content, content_length,
			timestamp, event_index
		FROM tool_result_events
		WHERE session_id = $1
			AND tool_call_message_ordinal IN (%s)
		ORDER BY tool_call_message_ordinal, call_index, event_index`,
		strings.Join(phs, ","))

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("querying tool_result_events: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			msgOrdinal int
			callIndex  int
			ev         db.ToolResultEvent
			ts         *time.Time
		)
		if err := rows.Scan(
			&msgOrdinal, &callIndex,
			&ev.ToolUseID, &ev.AgentID,
			&ev.SubagentSessionID,
			&ev.Source, &ev.Status,
			&ev.Content, &ev.ContentLength,
			&ts, &ev.EventIndex,
		); err != nil {
			return fmt.Errorf("scanning tool_result_event: %w", err)
		}
		if ts != nil {
			ev.Timestamp = FormatISO8601(*ts)
		}
		idx, ok := ordToIdx[msgOrdinal]
		if !ok {
			continue
		}
		tc := db.FindToolCallByIndex(msgs[idx].ToolCalls, callIndex)
		if tc == nil {
			continue
		}
		tc.ResultEvents = append(tc.ResultEvents, ev)
	}
	return rows.Err()
}

// scanPGMessages scans message rows from PostgreSQL,
// converting TIMESTAMPTZ to string.
//
// The PG messages table has no id column (composite PK on
// session_id, ordinal), so we synthesize Message.ID = int64(ordinal)
// to match the convention used by TurnRow.MessageID and
// CallRow.MessageID in session_timing.go. The frontend keys
// {#each messages (message.id)} and looks up turns via
// turnByMessage.get(message.id); both depend on Message.ID being
// non-zero, unique within a session, and equal to int64(ordinal)
// so it joins with TurnRow.MessageID.
func scanPGMessages(rows db.MessageRows) ([]db.Message, error) {
	msgs := []db.Message{}
	for rows.Next() {
		var m db.Message
		var ts *time.Time
		var tokenUsage string
		var dialogueIsContent bool
		if err := rows.Scan(
			&m.SessionID, &m.Ordinal, &m.Role,
			&m.Content, &m.ThinkingText, &ts, &m.HasThinking,
			&m.HasToolUse, &m.ContentLength, &m.IsSystem,
			&m.Model, &m.ReasoningEffort, &tokenUsage,
			&m.ContextTokens, &m.OutputTokens,
			&m.ProviderID,
			&m.HasContextTokens, &m.HasOutputTokens,
			&m.ClaudeMessageID, &m.ClaudeRequestID,
			&m.SourceType, &m.SourceSubtype, &m.PromptSource, &m.DirectSkills, &m.SourceUUID,
			&m.SourceParentUUID, &m.IsSidechain,
			&m.IsCompactBoundary, &m.DialogueText, &dialogueIsContent,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning message: %w", err,
			)
		}
		m.ID = int64(m.Ordinal)
		if m.DialogueText == nil && dialogueIsContent {
			m.DialogueText = new(m.Content)
		}
		if ts != nil {
			m.Timestamp = FormatISO8601(*ts)
		}
		// Shares one guard with the other backends so they cannot drift:
		// "" must yield nil, since a zero-length jsontext.Value fails to
		// marshal and pg serve reaches the same response encoder.
		// Validation happens only here, on read (see
		// db.DecodeStoredTokenUsage).
		m.TokenUsage = db.DecodeStoredTokenUsage(tokenUsage)
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}
