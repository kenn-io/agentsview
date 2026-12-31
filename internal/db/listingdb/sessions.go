package listingdb

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/searchtext"
	"golang.org/x/sync/errgroup"
)

// ErrInvalidCursor is returned when a cursor cannot be decoded or verified.
var ErrInvalidCursor = errors.New("invalid cursor")

// EncodeCursor returns a base64-encoded, HMAC-signed cursor string.
func (store *Listing) EncodeCursor(c db.SessionCursor) (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode session cursor: %w", err)
	}

	store.CursorMu.RLock()
	mac := hmac.New(sha256.New, store.CursorSecret)
	store.CursorMu.RUnlock()

	mac.Write(data)
	sig := mac.Sum(nil)

	return base64.RawURLEncoding.EncodeToString(data) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

// DecodeCursor parses a base64-encoded cursor string.
func (store *Listing) DecodeCursor(s string) (db.SessionCursor, error) {
	parts := strings.Split(s, ".")
	if len(parts) == 1 {
		// Legacy cursor (unsigned). Trust nothing about the Total.
		data, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			return db.SessionCursor{}, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		var c db.SessionCursor
		if err := json.Unmarshal(data, &c); err != nil {
			return db.SessionCursor{}, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		c.Total = 0 // Force re-computation
		return c, nil
	} else if len(parts) != 2 {
		return db.SessionCursor{}, fmt.Errorf("%w: invalid format", ErrInvalidCursor)
	}

	payload := parts[0]
	sigStr := parts[1]

	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return db.SessionCursor{}, fmt.Errorf("%w: invalid payload: %w", ErrInvalidCursor, err)
	}

	sig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil {
		return db.SessionCursor{}, fmt.Errorf("%w: invalid signature encoding: %w", ErrInvalidCursor, err)
	}

	store.CursorMu.RLock()
	mac := hmac.New(sha256.New, store.CursorSecret)
	store.CursorMu.RUnlock()

	mac.Write(data)
	expectedSig := mac.Sum(nil)

	if !hmac.Equal(sig, expectedSig) {
		return db.SessionCursor{}, fmt.Errorf("%w: signature mismatch", ErrInvalidCursor)
	}

	var c db.SessionCursor
	if err := json.Unmarshal(data, &c); err != nil {
		return db.SessionCursor{}, fmt.Errorf("%w: invalid json: %w", ErrInvalidCursor, err)
	}
	return c, nil
}

var sidebarActivityExprSQLiteS = db.SQLiteInstant("COALESCE(" +
	"NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at)")

func sidebarStarredRootCTE(enabled bool) string {
	if !enabled {
		return ""
	}
	return `,
		eligible_roots(id) AS (
			SELECT DISTINCT t.root_id
			FROM tree t
			JOIN starred_sessions ss ON ss.session_id = t.id
		)`
}

func sidebarStarredRootJoin(enabled bool) string {
	if !enabled {
		return ""
	}
	return "JOIN eligible_roots e ON e.id = t.root_id"
}

// SessionPage is a page of session results.
type SessionPage struct {
	ExclusionCounts *SessionExclusionCounts `json:"exclusion_counts,omitempty"`
	Sessions        []db.Session            `json:"sessions"`
	NextCursor      string                  `json:"next_cursor,omitempty"`
	Total           int                     `json:"total"`
}

type SidebarSessionIndexRow struct {
	OmittedRuns [][]string `json:"omitted_runs,omitempty" doc:"Each run starts with a retained row ID followed by the IDs omitted immediately after it, in sidebar order."`

	ParentSessionIDs   []string `json:"parent_session_ids,omitempty"`
	ID                 string   `json:"id"`
	ParentSessionID    *string  `json:"parent_session_id,omitempty"`
	RelationshipType   string   `json:"relationship_type,omitempty"`
	Project            string   `json:"project"`
	ProjectAssigned    bool     `json:"project_assigned,omitempty"`
	Machine            string   `json:"machine"`
	SourceMachines     []string `json:"source_machines,omitempty" doc:"Contributing hosted device machine IDs; omitted for sessions without hosted provenance."`
	Agent              string   `json:"agent"`
	AgentLabel         string   `json:"agent_label,omitempty"`
	Entrypoint         string   `json:"entrypoint,omitempty"`
	SessionKind        string   `json:"session_kind,omitempty"`
	DisplayName        *string  `json:"display_name,omitempty"`
	StartedAt          *string  `json:"started_at"`
	EndedAt            *string  `json:"ended_at"`
	CreatedAt          string   `json:"created_at"`
	TerminationStatus  *string  `json:"termination_status,omitempty"`
	MessageCount       int      `json:"message_count"`
	UserMessageCount   int      `json:"user_message_count"`
	TranscriptRevision *string  `json:"transcript_revision,omitempty"`
	IsAutomated        bool     `json:"is_automated"`
	IsTeammate         bool     `json:"is_teammate"`
}

type SidebarSessionIndex struct {
	Sessions   []SidebarSessionIndexRow `json:"sessions"`
	NextCursor string                   `json:"next_cursor,omitempty"`
	// Total counts canonical root groups matching the filter. Sessions may
	// contain additional descendant rows needed to render those groups.
	Total int `json:"total"`
}

func (row *SidebarSessionIndexRow) parentIDs() []string {
	if len(row.ParentSessionIDs) == 0 && row.ParentSessionID != nil {
		return []string{*row.ParentSessionID}
	}
	return row.ParentSessionIDs
}

// TrimDescendants shortens a sidebar page in place without changing its root order or cursor.
func TrimDescendants(index *SidebarSessionIndex, limit int) {
	if limit <= 0 || len(index.Sessions) <= limit {
		return
	}
	type node struct {
		row                                     *SidebarSessionIndexRow
		root                                    *node
		visited, keep, hasSubagent, hasTeammate bool
		selected                                int
	}
	nodes := make([]node, len(index.Sessions))
	byID := make(map[string]*node, len(nodes))
	for i := range nodes {
		nodes[i].row = &index.Sessions[i]
		byID[nodes[i].row.ID] = &nodes[i]
	}

	// A shared branch can appear in multiple tree reads. Keep it whole so
	// loading one tree never changes another's omitted IDs. A nil root
	// marks these branches, including cycles encountered during the walk.
	var rootOf func(*node) *node
	rootOf = func(n *node) *node {
		if !n.visited {
			n.visited = true
			parents := n.row.parentIDs()
			if len(parents) > 1 {
				return nil
			}
			if len(parents) == 1 && byID[parents[0]] != nil {
				n.root = rootOf(byID[parents[0]])
			} else {
				n.root = n
			}
		}
		return n.root
	}
	var keep func(*node)
	keep = func(n *node) {
		if n == nil || n.keep {
			return
		}
		n.keep = true
		for _, id := range n.row.parentIDs() {
			keep(byID[id])
		}
	}
	// Rows within each tree arrive newest first, even before their parents.
	for i := range nodes {
		n := &nodes[i]
		root := rootOf(n)
		if root == nil || root == n {
			keep(n)
			continue
		}
		subagent := n.row.RelationshipType == "subagent"
		if root.selected < limit || subagent && !root.hasSubagent || n.row.IsTeammate && !root.hasTeammate {
			keep(n)
		}
		root.selected++
		root.hasSubagent = root.hasSubagent || subagent
		root.hasTeammate = root.hasTeammate || n.row.IsTeammate
	}
	// Unpaged responses can interleave trees. Give each run a unique
	// retained anchor even when two trees would omit adjacent rows.
	for i := 1; i < len(nodes); i++ {
		if !nodes[i-1].keep && nodes[i-1].root != nodes[i].root {
			keep(&nodes[i])
		}
	}
	for i := 1; i < len(nodes); {
		if nodes[i].keep {
			i++
			continue
		}
		root := nodes[i].root.row
		run := []string{nodes[i-1].row.ID}
		for i < len(nodes) && !nodes[i].keep {
			run = append(run, nodes[i].row.ID)
			i++
		}
		root.OmittedRuns = append(root.OmittedRuns, run)
	}
	rows := index.Sessions[:0]
	for i := range nodes {
		if nodes[i].keep {
			rows = append(rows, *nodes[i].row)
		}
	}
	index.Sessions = rows
}

// buildSessionFilter returns a WHERE clause and args for the
// non-cursor predicates in SessionFilter.
func buildSessionFilter(f db.SessionFilter) (string, []any) {
	return db.BuildSessionFilterSQL(f, db.SQLiteQueryDialect())
}

// ListSessions returns a cursor-paginated list of sessions.
func (store *Listing) ListSessions(
	ctx context.Context, f db.SessionFilter,
) (SessionPage, error) {
	f.Limit = db.NormalizeSessionLimit(f.Limit)

	where, args := buildSessionFilter(f)

	dialect := db.SQLiteQueryDialect()
	rs := ResolveSort(f)

	var total int
	var cur db.SessionCursor
	if f.Cursor != "" {
		var err error
		cur, err = store.DecodeCursor(f.Cursor)
		if err != nil {
			return SessionPage{}, err
		}
		total = cur.Total
	}
	// Total count applies filters but not cursor. To avoid
	// re-counting on every pagination request, newer cursors carry
	// the first-page total and we reuse it here.
	var exclusions *SessionExclusionCounts
	if f.WantsExclusionCounts() {
		var err error
		total, exclusions, err = CountSessionExclusions(ctx, store.Reader(), f, dialect)
		if err != nil {
			return SessionPage{}, fmt.Errorf("counting session exclusions: %w", err)
		}
	} else if total <= 0 {
		countQuery := "SELECT COUNT(*) FROM sessions WHERE " + where
		if err := store.Reader().QueryRowContext(
			ctx, countQuery, args...,
		).Scan(&total); err != nil {
			return SessionPage{},
				fmt.Errorf("counting sessions: %w", err)
		}
	}

	var vals []any
	if f.Cursor != "" {
		var err error
		vals, err = CursorPredicateValues(cur, rs)
		if err != nil {
			return SessionPage{}, err
		}
	}

	columns := db.SessionBaseCols
	if f.IncludeSource {
		columns += ", file_path, file_size, local_modified_at"
	}
	columns, activity := dialect.SessionPageColumns(columns, rs)
	var cursorArgs []any
	pageSQL := func(cols, predicate string, terms []db.ResolvedSort) string {
		cursorArgs = append(cursorArgs, args...)
		b := db.NewQueryBuilder(dialect, len(cursorArgs))
		if f.Cursor != "" {
			predicate += " AND " + b.CursorPredicate(terms, f, vals, cur.ID)
		}
		sql := "SELECT " + cols + " FROM sessions WHERE " + predicate + " " +
			b.OrderByClause(terms, f) + " " + b.Limit(f.Limit+1)
		cursorArgs = append(cursorArgs, b.Args()...)
		return sql
	}

	var query string
	if rs[0].Sort.Key == "recent" {
		// Only sessions without an end time need a message lookup. Take a
		// page from each group so the larger group can walk the time index.
		ended := append([]db.ResolvedSort(nil), rs...)
		ended[0].Sort.Expr = func(*db.QueryBuilder, db.SessionFilter) string {
			return db.SQLiteInstant(db.ActivityCoalesceSQLite)
		}
		withEnd := pageSQL("id", where+" AND ended_at IS NOT NULL AND ended_at != ''", ended)
		withoutEnd := pageSQL("id", where+" AND (ended_at IS NULL OR ended_at = '')", rs)
		b := db.NewQueryBuilder(dialect, len(cursorArgs))
		query = "SELECT " + columns + " FROM sessions WHERE id IN (" +
			"SELECT id FROM (" + withEnd + ") UNION ALL SELECT id FROM (" + withoutEnd + ")) " +
			b.OrderByClause(rs, f) + " " + b.Limit(f.Limit+1)
		cursorArgs = append(cursorArgs, b.Args()...)
	} else {
		query = pageSQL(columns, where, rs)
	}

	rows, err := store.Reader().QueryContext(ctx, query, cursorArgs...)
	if err != nil {
		return SessionPage{},
			fmt.Errorf("querying sessions: %w", err)
	}
	defer rows.Close()

	sessions, err := ScanSessionRows(rows, f.IncludeSource, activity, db.ScanSessionRowWithSource)
	if err != nil {
		return SessionPage{}, err
	}

	exclusions.LoadChildren(ctx, store.Reader(), f, dialect, total)
	page, err := BuildSessionPage(sessions, total, f, rs, store.EncodeCursor)
	if err != nil {
		return SessionPage{}, err
	}
	if err := LoadSessionModels(ctx, store.Reader(), dialect, page.Sessions); err != nil {
		return SessionPage{}, err
	}
	page.ExclusionCounts = exclusions
	return page, nil
}

// HasVisibleSession reports whether the default sidebar has a session to show.
func (store *Listing) HasVisibleSession(ctx context.Context) (bool, error) {
	where, args := db.BuildSidebarRootSQL(db.SessionFilter{ExcludeAutomated: true, IncludeOrphans: true}, db.SQLiteQueryDialect())
	var exists bool
	err := store.Reader().QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM sessions WHERE "+where+")", args...).Scan(&exists)
	return exists, err
}

// GetSidebarSessionIndex returns the skinny session rows needed by
// the sidebar grouper. Paginated calls page root sessions and include
// each root's descendants so grouped sidebar trees stay complete.
func (store *Listing) GetSidebarSessionIndex(
	ctx context.Context, f db.SessionFilter,
) (SidebarSessionIndex, error) {
	f.IncludeChildren = true
	f.IncludeOrphans = true
	f.SidebarTree = true

	if f.Limit > 0 || f.Cursor != "" || f.Starred {
		return store.getSidebarSessionIndexPage(ctx, f)
	}

	f.Cursor = ""
	rootFilter := f
	rootFilter.IncludeChildren = false
	rootWhere, rootArgs := db.BuildSidebarRootSQL(rootFilter, db.SQLiteQueryDialect())
	var total int
	countQuery := "SELECT COUNT(*) FROM sessions WHERE " +
		rootWhere
	if err := store.Reader().QueryRowContext(
		ctx, countQuery, rootArgs...,
	).Scan(&total); err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("counting sidebar roots: %w", err)
	}

	where, args := buildSessionFilter(f)
	query := `
		SELECT
			id,
			parent_session_id,
			relationship_type,
			project,
			EXISTS (
				SELECT 1 FROM session_project_assignments spa
				WHERE spa.session_id = sessions.id AND spa.inherited = 0
			) AS project_assigned,
			machine,
			agent,
			agent_label,
			entrypoint,
			session_kind,
			COALESCE(display_name, session_name) AS display_name,
			started_at,
			ended_at,
			created_at,
			termination_status,
			message_count,
			user_message_count,
			transcript_revision,
			is_automated,
			INSTR(COALESCE(first_message, ''), '<teammate-message') > 0
		FROM sessions
		WHERE ` + where + `
		ORDER BY ` + db.SQLiteInstant(db.ActivityCoalesceSQLite) + ` DESC, id DESC`

	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("querying sidebar session index: %w", err)
	}
	defer rows.Close()

	index := SidebarSessionIndex{
		Sessions: []SidebarSessionIndexRow{},
		Total:    total,
	}
	for rows.Next() {
		var row SidebarSessionIndexRow
		if err := rows.Scan(
			&row.ID,
			&row.ParentSessionID,
			&row.RelationshipType,
			&row.Project,
			&row.ProjectAssigned,
			&row.Machine,
			&row.Agent,
			&row.AgentLabel,
			&row.Entrypoint,
			&row.SessionKind,
			&row.DisplayName,
			&row.StartedAt,
			&row.EndedAt,
			&row.CreatedAt,
			&row.TerminationStatus,
			&row.MessageCount,
			&row.UserMessageCount,
			&row.TranscriptRevision,
			&row.IsAutomated,
			&row.IsTeammate,
		); err != nil {
			return SidebarSessionIndex{},
				fmt.Errorf("scanning sidebar session index: %w", err)
		}
		index.Sessions = append(index.Sessions, row)
	}
	if err := rows.Err(); err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("iterating sidebar session index: %w", err)
	}
	return index, nil
}

type sidebarPredicates struct {
	rootWhere       string
	rootArgs        []any
	treeMemberWhere string
}

func buildSidebarPredicates(f db.SessionFilter) sidebarPredicates {
	rootFilter := f
	rootFilter.Cursor = ""
	rootFilter.Starred = false
	rootFilter.IncludeChildren = false
	rootWhere, rootArgs := db.BuildSidebarRootSQL(rootFilter, db.SQLiteQueryDialect())
	treeMemberWhere := db.SessionTreeMemberPredicate(f, db.SQLiteQueryDialect(), "s")
	return sidebarPredicates{
		rootWhere:       rootWhere,
		rootArgs:        rootArgs,
		treeMemberWhere: treeMemberWhere,
	}
}

func sidebarUseRecentRoots(f db.SessionFilter) bool {
	return !f.Starred && f.IDs == nil && f.SessionID == "" &&
		f.Project == "" && f.ProjectLabels == nil && f.ExcludeProject == "" && f.Machine == "" &&
		len(f.StartFolders) == 0 && f.GitBranch == "" && f.GitBranchExact == "" && f.Agent == "" &&
		f.Date == "" && f.DateFrom == "" && f.DateTo == "" && f.ActiveSince == "" &&
		f.MinMessages == 0 && f.MaxMessages == 0 && f.MinUserMessages == 0 && f.ExcludeActiveSince.IsZero() &&
		(f.AutomatedScope == "" || f.AutomatedScope == "all") && len(f.Outcome) == 0 &&
		len(f.HealthGrade) == 0 && f.MinToolFailures == nil && !f.HasSecret && len(f.Labels) == 0 &&
		f.Model == "" && f.PR.IsZero() && (f.Termination == "" || f.Termination == "all")
}

func sidebarRootPageQuery(f db.SessionFilter, cur db.SessionCursor, predicates sidebarPredicates) (string, []any) {
	pageBuilder := db.NewQueryBuilder(db.SQLiteQueryDialect(), len(predicates.rootArgs))
	cursorWhere := ""
	if f.Cursor != "" {
		cursorWhere = "WHERE (activity, id) < (" +
			db.SQLiteInstant(pageBuilder.Add(cur.EndedAt)) + ", " +
			pageBuilder.Add(cur.ID) + ")"
	}
	query := `
		WITH RECURSIVE root_candidates(id) AS (
			SELECT id
			FROM sessions
			WHERE ` + predicates.rootWhere + `
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE ` + predicates.treeMemberWhere + `
		)
		` + sidebarStarredRootCTE(f.Starred) + `,
		root_activity(id, activity) AS (
			SELECT t.root_id AS id, MAX(` + sidebarActivityExprSQLiteS + `) AS activity
			FROM tree t
			` + sidebarStarredRootJoin(f.Starred) + `
			JOIN sessions s ON s.id = t.id
			GROUP BY t.root_id
		)
		SELECT id, activity
		FROM root_activity
		` + cursorWhere + `
		ORDER BY activity DESC, id DESC
		` + pageBuilder.Limit(f.Limit+1)
	args := append([]any{}, predicates.rootArgs...)
	args = append(args, pageBuilder.Args()...)
	return query, args
}

type sidebarRootRow struct {
	id       string
	activity string
}

func sidebarRecentWhere(f db.SessionFilter) string {
	where := "deleted_at IS NULL"
	if !f.IncludeEmpty {
		// Keep SQLite on the activity index instead of sorting the message-count index.
		where += " AND NOT (message_count <= 0)"
	}
	return where
}

// Exclude the boundary tie: unseen sessions may change its roots or their order.
// Stale parent-index statistics can make SQLite scan all children once per
// ancestor. Keep up on the outside and seek sessions by primary key.
func sidebarRecentRootsQuery(f db.SessionFilter, predicates sidebarPredicates, window int) string {
	activity := db.SQLiteInstant(db.ActivityCoalesceSQLite)
	bound, recentBound, rootBound := "", "", ""
	if f.Cursor != "" {
		bound = "bound(activity, id) AS (SELECT " + db.SQLiteInstant("?") + ", ?),"
		recentBound = " AND " + activity + " <= (SELECT activity FROM bound)"
		rootBound = " AND (root_activity.activity, root_activity.id) < (SELECT activity, id FROM bound)"
	}
	return fmt.Sprintf(`
		WITH RECURSIVE %s recent(src_id, src_activity) AS MATERIALIZED (
			SELECT id, %s FROM sessions WHERE %s%s
			ORDER BY %s DESC, id DESC LIMIT %d
		),
		boundary(activity) AS (
			SELECT CASE WHEN COUNT(*) < %d THEN NULL ELSE MIN(src_activity) END FROM recent
		),
		up(node_id) AS (
			SELECT src_id FROM recent
			UNION
			SELECT s.parent_session_id
			FROM up CROSS JOIN sessions s INDEXED BY sqlite_autoindex_sessions_1 ON s.id = up.node_id
			WHERE s.parent_session_id IS NOT NULL AND %s
		),
		root_candidates(id) AS (
			SELECT sessions.id
			FROM up CROSS JOIN sessions ON sessions.id = up.node_id
			WHERE %s
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE %s
		),
		root_activity(id, activity) AS (
			SELECT t.root_id, MAX(%s)
			FROM tree t JOIN sessions s ON s.id = t.id
			GROUP BY t.root_id
		)
		SELECT root_activity.id, root_activity.activity, boundary.activity IS NULL
		FROM boundary LEFT JOIN root_activity ON (boundary.activity IS NULL OR root_activity.activity > boundary.activity)%s
		ORDER BY root_activity.activity DESC, root_activity.id DESC`, bound, activity, sidebarRecentWhere(f), recentBound, activity, window, window,
		predicates.treeMemberWhere, predicates.rootWhere,
		predicates.treeMemberWhere, sidebarActivityExprSQLiteS, rootBound)
}

// A nil result asks the caller to use the full root query after two probes.
func (store *Listing) sidebarFirstRootPage(ctx context.Context, f db.SessionFilter, cur db.SessionCursor, predicates sidebarPredicates, window int) ([]sidebarRootRow, error) {
	args := []any{}
	if f.Cursor != "" {
		args = append(args, cur.EndedAt, cur.ID)
	}
	args = append(args, predicates.rootArgs...)
	for range 2 {
		roots, short, err := func() ([]sidebarRootRow, bool, error) {
			rows, err := store.Reader().QueryContext(ctx, sidebarRecentRootsQuery(f, predicates, window), args...)
			if err != nil {
				return nil, false, fmt.Errorf("querying recent sidebar roots: %w", err)
			}
			defer rows.Close()
			roots := []sidebarRootRow{}
			var short bool
			for rows.Next() {
				var id, activity sql.NullString
				if err := rows.Scan(&id, &activity, &short); err != nil {
					return nil, false, fmt.Errorf("scanning recent sidebar roots: %w", err)
				}
				if id.Valid {
					roots = append(roots, sidebarRootRow{id: id.String, activity: activity.String})
					if len(roots) == f.Limit+1 {
						break
					}
				}
			}
			if err := rows.Err(); err != nil {
				return nil, false, fmt.Errorf("iterating recent sidebar roots: %w", err)
			}
			return roots, short, nil
		}()
		if err != nil {
			return nil, err
		}
		if short || len(roots) >= f.Limit+1 {
			return roots, nil
		}
		window *= 4
	}
	return nil, nil
}

func sidebarStarredRootCountQuery(predicates sidebarPredicates) string {
	return `
		WITH RECURSIVE root_candidates(id) AS (
			SELECT id
			FROM sessions
			WHERE ` + predicates.rootWhere + `
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE ` + predicates.treeMemberWhere + `
		),
		eligible_roots(id) AS (
			SELECT DISTINCT t.root_id
			FROM tree t
			JOIN starred_sessions ss ON ss.session_id = t.id
		)
		SELECT COUNT(*) FROM eligible_roots`
}

func sidebarTreePageQuery(predicates sidebarPredicates, cteParts []string) string {
	return `
		WITH RECURSIVE root_page(id, ord) AS (
			` + strings.Join(cteParts, "\n") + `
		),
		tree(id, ord) AS (
			SELECT id, ord FROM root_page
			UNION
			SELECT s.id, t.ord
			FROM tree t
			CROSS JOIN sessions s ON s.parent_session_id = t.id
			WHERE ` + predicates.treeMemberWhere + `
		),
		ranked_tree(id, ord) AS (
			SELECT id, MIN(ord) AS ord
			FROM tree
			GROUP BY id
		)
		SELECT
			s.id,
			s.parent_session_id,
			s.relationship_type,
			s.project,
			EXISTS (
				SELECT 1 FROM session_project_assignments spa
				WHERE spa.session_id = s.id AND spa.inherited = 0
			) AS project_assigned,
			s.machine,
			s.agent,
			s.agent_label,
			s.entrypoint,
			s.session_kind,
			COALESCE(s.display_name, s.session_name) AS display_name,
			s.started_at,
			s.ended_at,
			s.created_at,
			s.termination_status,
			s.message_count,
			s.user_message_count,
			s.transcript_revision,
			s.is_automated,
			INSTR(COALESCE(s.first_message, ''), '<teammate-message') > 0
		FROM sessions s
		JOIN ranked_tree t ON s.id = t.id
		ORDER BY
			t.ord ASC,
			` + sidebarActivityExprSQLiteS + ` DESC,
			s.id DESC`
}

func (store *Listing) getSidebarSessionIndexPage(
	ctx context.Context, f db.SessionFilter,
) (SidebarSessionIndex, error) {
	f.Limit = db.NormalizeSessionLimit(f.Limit)

	predicates := buildSidebarPredicates(f)

	var total int
	var cur db.SessionCursor
	if f.Cursor != "" {
		var err error
		cur, err = store.DecodeCursor(f.Cursor)
		if err != nil {
			return SidebarSessionIndex{}, err
		}
		total = cur.Total
	}
	var roots []sidebarRootRow
	group, groupCtx := errgroup.WithContext(ctx)
	if total <= 0 {
		group.Go(func() error {
			countQuery := "SELECT COUNT(*) FROM sessions WHERE " + predicates.rootWhere
			if f.Starred {
				countQuery = sidebarStarredRootCountQuery(predicates)
			}
			if err := store.Reader().QueryRowContext(groupCtx, countQuery, predicates.rootArgs...).Scan(&total); err != nil {
				return fmt.Errorf("counting sidebar roots: %w", err)
			}
			return nil
		})
	}
	group.Go(func() error {
		if sidebarUseRecentRoots(f) {
			var err error
			roots, err = store.sidebarFirstRootPage(groupCtx, f, cur, predicates, 4*(f.Limit+1))
			if err != nil || roots != nil {
				return err
			}
		}
		rootQuery, rootQueryArgs := sidebarRootPageQuery(f, cur, predicates)
		rows, err := store.Reader().QueryContext(groupCtx, rootQuery, rootQueryArgs...)
		if err != nil {
			return fmt.Errorf("querying sidebar root page: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var row sidebarRootRow
			if err := rows.Scan(&row.id, &row.activity); err != nil {
				return fmt.Errorf("scanning sidebar root page: %w", err)
			}
			roots = append(roots, row)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterating sidebar root page: %w", err)
		}
		return nil
	})
	if err := group.Wait(); err != nil {
		return SidebarSessionIndex{}, err
	}
	if f.Cursor == "" && len(roots) <= f.Limit {
		total = len(roots)
	}

	index := SidebarSessionIndex{
		Sessions: []SidebarSessionIndexRow{},
		Total:    total,
	}
	if len(roots) == 0 {
		return index, nil
	}
	selected := roots
	if len(roots) > f.Limit {
		selected = roots[:f.Limit]
		last := selected[f.Limit-1]
		next, err := store.EncodeCursor(db.SessionCursor{
			EndedAt: last.activity, ID: last.id, Total: total,
		})
		if err != nil {
			return SidebarSessionIndex{}, err
		}
		index.NextCursor = next
	}

	cteParts := make([]string, 0, len(selected))
	treeArgs := make([]any, 0, len(selected)*2)
	for i, root := range selected {
		if i == 0 {
			cteParts = append(cteParts, "SELECT ? AS id, ? AS ord")
		} else {
			cteParts = append(cteParts, "UNION ALL SELECT ?, ?")
		}
		treeArgs = append(treeArgs, root.id, i)
	}

	treeQuery := sidebarTreePageQuery(predicates, cteParts)

	rows, err := store.Reader().QueryContext(ctx, treeQuery, treeArgs...)
	if err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("querying sidebar tree page: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var row SidebarSessionIndexRow
		if err := rows.Scan(
			&row.ID,
			&row.ParentSessionID,
			&row.RelationshipType,
			&row.Project,
			&row.ProjectAssigned,
			&row.Machine,
			&row.Agent,
			&row.AgentLabel,
			&row.Entrypoint,
			&row.SessionKind,
			&row.DisplayName,
			&row.StartedAt,
			&row.EndedAt,
			&row.CreatedAt,
			&row.TerminationStatus,
			&row.MessageCount,
			&row.UserMessageCount,
			&row.TranscriptRevision,
			&row.IsAutomated,
			&row.IsTeammate,
		); err != nil {
			return SidebarSessionIndex{},
				fmt.Errorf("scanning sidebar tree page: %w", err)
		}
		index.Sessions = append(index.Sessions, row)
	}
	if err := rows.Err(); err != nil {
		return SidebarSessionIndex{},
			fmt.Errorf("iterating sidebar tree page: %w", err)
	}

	return index, nil
}

// childUsageBatchSize bounds parent_session_id IN (...) chunks for SQLite.
// Overridable in tests to exercise multi-chunk boundaries with small fixtures.
var childUsageBatchSize = db.MaxSQLVars

const childUsageCols = `id, parent_session_id, relationship_type, agent,
	user_message_count, total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens, data_version`

// GetChildSessions returns sessions whose parent_session_id
// matches the given parentID, ordered by started_at ascending.
func (store *Listing) GetChildSessions(
	ctx context.Context, parentID string,
) ([]db.Session, error) {
	query := "SELECT " + db.SessionBaseCols +
		" FROM sessions WHERE parent_session_id = ?" +
		" AND deleted_at IS NULL" +
		" ORDER BY started_at"
	rows, err := store.Reader().QueryContext(ctx, query, parentID)
	if err != nil {
		return nil, fmt.Errorf(
			"querying child sessions for %s: %w", parentID, err,
		)
	}
	defer rows.Close()

	return scanSessionRows(rows)
}

// GetChildSessionsForUsage returns the lightweight usage fields of direct
// non-deleted children for every supplied parent session ID, grouped by
// parent_session_id and ordered by COALESCE(started_at, created_at) ASC, id ASC.
func (store *Listing) GetChildSessionsForUsage(
	ctx context.Context, parentIDs []string,
) (map[string][]UsageDescendant, error) {
	unique := UniqueNonEmptyStrings(parentIDs)
	out := make(map[string][]UsageDescendant, len(unique))
	if len(unique) == 0 {
		return out, ctx.Err()
	}
	err := db.QueryChunkedSize(unique, childUsageBatchSize, func(chunk []string) error {
		ph, args := db.InPlaceholders(chunk)
		query := "SELECT " + childUsageCols +
			" FROM sessions" +
			" WHERE parent_session_id IS NOT NULL" +
			" AND parent_session_id IN " + ph +
			" AND deleted_at IS NULL" +
			" ORDER BY COALESCE(started_at, created_at) ASC, id ASC"
		rows, err := store.Reader().QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("querying child sessions for usage: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var child UsageDescendant
			if err := rows.Scan(
				&child.ID,
				&child.ParentSessionID,
				&child.RelationshipType,
				&child.Agent,
				&child.UserMessageCount,
				&child.TotalOutputTokens,
				&child.PeakContextTokens,
				&child.HasTotalOutputTokens,
				&child.HasPeakContextTokens,
				&child.DataVersion,
			); err != nil {
				return fmt.Errorf("scanning child session for usage: %w", err)
			}
			out[child.ParentSessionID] = append(out[child.ParentSessionID], child)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UniqueNonEmptyStrings returns the unique non-empty strings from values in
// first-seen order.
func UniqueNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// SubagentChildSessionIDs returns the distinct children the given sessions'
// spawn edges currently reference (tool_calls.subagent_session_id). Sync
// captures this BEFORE a full rewrite or parser-exclusion delete: those
// writes cascade tool_calls away, and LinkSubagentSessionsForSessions
// discovers children only through post-write edges, so a child whose edge is
// about to disappear must be carried into the scoped batch explicitly to be
// re-resolved against its remaining spawners.
func (store *Listing) SubagentChildSessionIDs(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var children []string
	err := db.QueryChunked(ids, func(chunk []string) error {
		ph, args := db.InPlaceholders(chunk)
		rows, err := store.Reader().Query(ctx, `
			SELECT DISTINCT tc.subagent_session_id
			FROM tool_calls tc
			WHERE tc.session_id IN `+ph+`
			AND tc.subagent_session_id IS NOT NULL
			AND tc.session_id IS NOT tc.subagent_session_id
			AND `+db.ActiveSubagentSpawnerSQL+`
			AND NOT EXISTS (SELECT 1 FROM session_push_receipts spr
				WHERE spr.session_id = tc.subagent_session_id)`, args...)
		if err != nil {
			return fmt.Errorf(
				"listing subagent children of %d sessions: %w",
				len(chunk), err,
			)
		}
		defer rows.Close()
		for rows.Next() {
			var child string
			if err := rows.Scan(&child); err != nil {
				return fmt.Errorf("scanning subagent child: %w", err)
			}
			children = append(children, child)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return children, nil
}

// FindSessionIDsByPartial returns up to limit session IDs that contain the
// given literal, case-sensitive substring. Used by CLI lookups so users can
// reference sessions by a short prefix shown in list output.
// Excludes soft-deleted sessions.
func (store *Listing) FindSessionIDsByPartial(
	ctx context.Context, partial string, limit int,
) ([]string, error) {
	if partial == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE instr(id, ?) > 0 AND deleted_at IS NULL
		 ORDER BY COALESCE(
		     NULLIF(ended_at, ''),
		     NULLIF(started_at, ''),
		     created_at
		 ) DESC
		 LIMIT ?`,
		partial, limit,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"finding sessions by partial id %q: %w",
			partial, err,
		)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning session id: %w", err,
			)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// GetProjects returns project names with session counts.
func (store *Listing) GetProjects(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]ProjectInfo, error) {
	rows, err := store.Reader().QueryContext(ctx, ProjectsSQL(excludeOneShot, excludeAutomated))
	if err != nil {
		return nil, fmt.Errorf("querying projects: %w", err)
	}
	defer rows.Close()

	var projects []ProjectInfo
	for rows.Next() {
		var p ProjectInfo
		if err := rows.Scan(&p.Name, &p.SessionCount); err != nil {
			return nil, fmt.Errorf("scanning project: %w", err)
		}
		projects = append(projects, p)
	}
	return projects, rows.Err()
}

func ProjectsSQL(excludeOneShot, excludeAutomated bool) string {
	q := `SELECT project, COUNT(*) as session_count
		FROM sessions
		WHERE message_count > 0
		  AND relationship_type NOT IN ('subagent', 'fork')
		  AND deleted_at IS NULL`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	// The project index avoids sorting but requires a table read for every row.
	return q + " GROUP BY +project ORDER BY +project"
}

// GetActiveProjectLabels returns every project attached to a non-deleted
// session, including fork and subagent sessions whose unique usage is eligible
// for aggregation.
func (store *Listing) GetActiveProjectLabels(ctx context.Context) ([]string, error) {
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT DISTINCT project
		 FROM sessions
		 WHERE deleted_at IS NULL
		 ORDER BY project`)
	if err != nil {
		return nil, fmt.Errorf("querying active project labels: %w", err)
	}
	defer rows.Close()

	var labels []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("scanning active project label: %w", err)
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

// ProjectInfo holds a project name and its session count.
type ProjectInfo struct {
	Name         string `json:"name"`
	SessionCount int    `json:"session_count"`
}

// GetAgents returns distinct agent names with session counts.
func (store *Listing) GetAgents(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]AgentInfo, error) {
	rows, err := store.Reader().QueryContext(ctx, AgentsSQL(excludeOneShot, excludeAutomated))
	if err != nil {
		return nil, fmt.Errorf("querying agents: %w", err)
	}
	defer rows.Close()

	agents := []AgentInfo{}
	for rows.Next() {
		var a AgentInfo
		if err := rows.Scan(&a.Name, &a.SessionCount); err != nil {
			return nil, fmt.Errorf("scanning agent: %w", err)
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func AgentsSQL(excludeOneShot, excludeAutomated bool) string {
	q := `SELECT agent, COUNT(*) as session_count
		FROM sessions
		WHERE message_count > 0 AND agent <> ''
		  AND deleted_at IS NULL
		  AND relationship_type NOT IN ('subagent', 'fork')`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	// The agent index avoids sorting but requires a table read for every row.
	return q + " GROUP BY +agent ORDER BY +agent"
}

// AgentInfo holds an agent name and its session count.
type AgentInfo struct {
	Name         string `json:"name"`
	SessionCount int    `json:"session_count"`
}

// GetBranches returns distinct (project, git_branch) pairs, including the empty
// branch used for sessions with no recorded branch. This is the stable metadata
// contract consumed by clients that need opaque project-qualified tokens.
func (store *Listing) GetBranches(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]db.BranchInfo, error) {
	q := `SELECT DISTINCT project, git_branch
		FROM sessions
		WHERE message_count > 0
		  AND relationship_type NOT IN ('subagent', 'fork')
		  AND deleted_at IS NULL`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = 0"
	}
	q += " ORDER BY project, git_branch"
	rows, err := store.Reader().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("querying branches: %w", err)
	}
	defer rows.Close()

	branches := []db.BranchInfo{}
	for rows.Next() {
		var branch db.BranchInfo
		if err := rows.Scan(&branch.Project, &branch.Branch); err != nil {
			return nil, fmt.Errorf("scanning branch: %w", err)
		}
		branch.Token = db.EncodeBranchFilterToken(branch.Project, branch.Branch)
		branches = append(branches, branch)
	}
	return branches, rows.Err()
}

const MaxBranchLimit = 100

// BranchQuery controls the branch-name picker query. Project filtering is
// applied before branch names are deduplicated across projects.
type BranchQuery struct {
	Projects []string
	// ExcludeProjects drops these projects before branch names are
	// deduplicated, so a name used only in an excluded project is not offered.
	ExcludeProjects  []string
	Search           string
	Limit            int
	Scope            db.BranchScope
	ExcludeOneShot   bool
	ExcludeAutomated bool
}

// BranchOption is one unqualified branch name offered by the picker.
type BranchOption struct {
	Branch string `json:"branch"`
}

// BranchResult is one bounded page of branch picker metadata.
type BranchResult struct {
	Branches []BranchOption `json:"branches"`
	HasMore  bool           `json:"has_more"`
}

// NormalizeBranchQuery applies the picker limit contract consistently across
// storage backends.
func NormalizeBranchQuery(q BranchQuery) BranchQuery {
	q.Search = strings.TrimSpace(q.Search)
	if q.Limit <= 0 || q.Limit > MaxBranchLimit {
		q.Limit = MaxBranchLimit
	}
	return q
}

// ScanBranchResult scans a limit+1 query and applies the shared has_more
// truncation contract. Rows must contain only git_branch in result order.
func ScanBranchResult(rows *sql.Rows, q BranchQuery) (BranchResult, error) {
	q = NormalizeBranchQuery(q)
	branches := []BranchOption{}
	for rows.Next() {
		var branch BranchOption
		if err := rows.Scan(&branch.Branch); err != nil {
			return BranchResult{}, fmt.Errorf("scanning branch: %w", err)
		}
		branches = append(branches, branch)
	}
	if err := rows.Err(); err != nil {
		return BranchResult{}, fmt.Errorf("iterating branches: %w", err)
	}
	hasMore := len(branches) > q.Limit
	if hasMore {
		branches = branches[:q.Limit]
	}
	return BranchResult{Branches: branches, HasMore: hasMore}, nil
}

// SearchBranchNames returns distinct git_branch values, including the empty
// branch, ordered by the latest matching session activity and then branch name.
func (store *Listing) SearchBranchNames(
	ctx context.Context, query BranchQuery,
) (BranchResult, error) {
	query = NormalizeBranchQuery(query)
	q := `SELECT git_branch
		FROM sessions
		WHERE message_count > 0
		  AND deleted_at IS NULL`
	args := []any{}
	if query.Scope == db.BranchScopeRoots {
		q += " AND relationship_type NOT IN ('subagent', 'fork')"
	}
	if query.ExcludeOneShot {
		if !query.ExcludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = 1)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if query.ExcludeAutomated {
		q += " AND is_automated = 0"
	}
	if len(query.Projects) > 0 {
		placeholders, projectArgs := db.InPlaceholders(query.Projects)
		q += " AND project IN " + placeholders
		args = append(args, projectArgs...)
	}
	if len(query.ExcludeProjects) > 0 {
		placeholders, projectArgs := db.InPlaceholders(query.ExcludeProjects)
		q += " AND project NOT IN " + placeholders
		args = append(args, projectArgs...)
	}
	if query.Search != "" {
		b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
		q += " AND " + searchtext.ContainsPredicate(b, "git_branch", query.Search)
		args = append(args, b.Args()...)
	}
	q += ` GROUP BY git_branch
		ORDER BY MAX(` + db.ActivityCoalesceSQLite + `) DESC,
			git_branch
		LIMIT ?`
	args = append(args, query.Limit+1)
	rows, err := store.Reader().QueryContext(ctx, q, args...)
	if err != nil {
		return BranchResult{}, fmt.Errorf("querying branches: %w", err)
	}
	defer rows.Close()
	return ScanBranchResult(rows, query)
}

// scanSessionRows iterates rows and scans each using
// scanSessionRow.
func scanSessionRows(rows *sql.Rows) ([]db.Session, error) {
	return ScanSessionRows(rows, false, false, db.ScanSessionRowWithSource)
}

// ScanSessionRows reads a store's session projection and optional trailing recent sort key.
func ScanSessionRows(rows *sql.Rows, includeSource, activity bool, scan func(db.RowScanner, bool) (db.Session, error)) ([]db.Session, error) {
	var row db.RowScanner = rows
	var recent db.ActivityRow
	if activity {
		recent.Rows = rows
		row = &recent
	}

	sessions := []db.Session{}
	for rows.Next() {
		s, err := scan(row, includeSource)
		if err != nil {
			return nil, fmt.Errorf("scanning session: %w", err)
		}
		s.SetListedActivity(recent.Activity.String)
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

// TrashedWithParentSQL marks subagents trashed along with their parent. Trash
// lists them after the session that restores them.
const TrashedWithParentSQL = `EXISTS (SELECT 1 FROM sessions parent
	WHERE parent.id = sessions.parent_session_id AND parent.deleted_at = sessions.deleted_at
	  AND sessions.relationship_type = 'subagent')`

// ListTrashedSessions returns sessions that have been soft-deleted.
func (store *Listing) ListTrashedSessions(
	ctx context.Context,
) ([]db.Session, error) {
	query := "SELECT " + db.SessionBaseCols +
		" FROM sessions WHERE deleted_at IS NOT NULL" +
		" ORDER BY deleted_at DESC, " + TrashedWithParentSQL
	rows, err := store.Reader().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("querying trashed sessions: %w", err)
	}
	defer rows.Close()
	return scanSessionRows(rows)
}
