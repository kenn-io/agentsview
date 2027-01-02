package postgres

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
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/readbase"
	"golang.org/x/sync/semaphore"
)

// Store wraps a PostgreSQL connection for read-only session
// queries.
type Store struct {
	readbase.ReadOnlyStubs
	hostedRelations bool
	cockroach       bool
	serverEncoding  string
	pg              storeExecutor
	ownedDB         *sql.DB
	readTx          *sql.Tx
	pricingSnapshot *pricingSnapshot
	usageCache      *usagedb.UsageCacheReader
	activityDisk    kept.Disk
	trendsDisk      kept.Disk
	trendsIdentity  string
	trendsVersion   string
	runtimeOnce     sync.Once
	runtime         *storeRuntime
}

// storeRuntime is shared by the owning store and its borrowed read views.
// Views never copy locks or start detached work with their transaction.
type storeRuntime struct {
	searchKept           kept.Memo[pgSearchEntry]
	activityKept         kept.Memo[pgActivityKept]
	activityInputs       kept.Memo[pgActivityInputs]
	frustrationMarkers   db.FrustrationMarkerMemo
	frustrationFill      frustrationFillState
	frustrationSaves     frustrationSaveQueue
	serveMaintenance     serveMaintenanceState
	frustrationScansOnce sync.Once
	frustrationScans     *semaphore.Weighted

	cursorMu     sync.RWMutex
	cursorSecret []byte

	insightCapabilityMu          sync.RWMutex
	insightGenerationAvailable   bool
	frictionAvailable            atomic.Bool
	frictionDiagnosticsAvailable atomic.Bool
	// frictionIssueLinksPresent is set once a pattern read finds
	// friction_issue_links; see frictionIssueSelect.
	frictionIssueLinksPresent atomic.Bool
	// frictionIssueLinksWritable is set when startup proved this role can
	// write friction_issue_links.
	frictionIssueLinksWritable atomic.Bool
	// frictionFilingStatePresent is the same for friction_filing_state.
	frictionFilingStatePresent atomic.Bool
	// frictionFindingsPresent is the same for friction_findings.
	frictionFindingsPresent atomic.Bool
	frictionSeatPatterns    atomic.Pointer[[]friction.SeatPattern]

	pricingMu           sync.Mutex
	pricingLoadMu       sync.Mutex
	pricingLoad         *pricingLoad
	customPricing       map[string]config.CustomModelRate
	pricingGeneration   uint64
	usageIdentityDenied atomic.Bool
	dailyUsage          kept.Reads[usagedb.DailyUsageResult]
	analytics           kept.Reads[[]byte]
	search              kept.Reads[searchdb.SearchPage]
	planUsage           kept.Reads[*usagedb.PlanUsageCountSummary]
	topUsage            kept.Reads[[]usagedb.TopSessionEntry]
	standbySearch       kept.Flights[snapshotResult[searchdb.SearchPage]]
	standbyDaily        kept.Flights[snapshotResult[usagedb.DailyUsageResult]]
	standbyPlan         kept.Flights[snapshotResult[*usagedb.PlanUsageCountSummary]]
	standbyTop          kept.Flights[snapshotResult[[]usagedb.TopSessionEntry]]

	// vectorMu guards the semantic-search seam. vectorSearcher is the PG
	// vector searcher wired at pg serve startup when a generation matches
	// the configured embeddings fingerprint; semanticUnavailableReason is a
	// human explanation surfaced (wrapped in db.ErrSemanticUnavailable) when
	// no searcher could be wired (extension missing, no matching generation,
	// stale build).
	vectorMu                  sync.RWMutex
	vectorSearcher            db.VectorSearcher
	semanticUnavailableReason string
}

type frustrationSaveQueue struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	running bool
	jobs    chan frustrationCountSave
	wg      sync.WaitGroup
}

// pgSessionBaseCols is the column list for PG session queries that do not
// expose source paths.
const pgSessionBaseCols = `id, project, project_assigned, machine, agent,
	agent_label, entrypoint, session_kind,
	first_message, COALESCE(display_name, session_name) AS display_name, created_at, started_at,
	ended_at, message_count, user_message_count,
	parent_session_id, parser_parent_session_id, relationship_type,
	total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens,
	is_automated,
	tool_failure_signal_count, tool_retry_count,
	edit_churn_count, consecutive_failure_max,
	outcome, outcome_confidence,
	ended_with_role, final_failure_streak,
	signals_pending_since,
	compaction_count, mid_task_compaction_count,
	context_pressure_max,
	health_score, health_grade,
	has_tool_calls, has_context_data,
	quality_signal_version,
	short_prompt_count, unstructured_start,
	missing_success_criteria_count,
	missing_verification_count, duplicate_prompt_count,
	no_code_context_count, runaway_tool_loop_count,
	data_version,
	cwd, git_branch, source_session_id, forked_from_session_id, source_version,
	group_key, transcript_fidelity, parser_malformed_lines, is_truncated,
	secret_leak_count, secrets_rules_version,
	deleted_at, deletion_cause, termination_status, transcript_revision,
	trash_includes_codex_pages, pr_links, array_to_json(labels)::text AS labels`

// pgSessionCols is the column list for full PG session queries.
// PostgreSQL retains the source file path used by read-side session
// functionality while omitting volatile local fingerprint metadata.
const pgSessionCols = pgSessionBaseCols + `,
	file_path`

// paramBuilder generates numbered PostgreSQL placeholders.
type paramBuilder struct {
	n    int
	args []any
}

func (pb *paramBuilder) add(v any) string {
	pb.n++
	pb.args = append(pb.args, v)
	return fmt.Sprintf("$%d", pb.n)
}

const pgSidebarActivityExprS = "COALESCE(s.ended_at, s.started_at, s.created_at)"

func pgSidebarStarredRootCTE(enabled bool) string {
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

func pgSidebarStarredRootJoin(enabled bool) string {
	if !enabled {
		return ""
	}
	return "JOIN eligible_roots e ON e.id = t.root_id"
}

// scanPGSession scans a row with pgSessionCols into a
// db.Session, converting TIMESTAMPTZ columns to string.
func scanPGSession(
	rs interface{ Scan(...any) error },
) (db.Session, error) {
	return scanPGSessionWithSource(rs, true)
}

func scanPGSessionWithSource(
	rs interface{ Scan(...any) error }, includeSource bool,
) (db.Session, error) {
	s, _, err := scanPGSessionWithExtras(rs, includeSource)
	return s, err
}

func scanPGSessionWithExtras(
	rs interface{ Scan(...any) error }, includeSource bool, extraDest ...any,
) (db.Session, string, error) {
	var s db.Session
	var createdAt *time.Time
	var startedAt, endedAt, deletedAt *time.Time
	var prLinks string
	targets := []any{
		&s.ID, &s.Project, &s.ProjectAssigned, &s.Machine, &s.Agent,
		&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
		&s.FirstMessage, &s.DisplayName,
		&createdAt, &startedAt, &endedAt,
		&s.MessageCount, &s.UserMessageCount,
		&s.ParentSessionID, &s.ParserParentSessionID, &s.RelationshipType,
		&s.TotalOutputTokens, &s.PeakContextTokens,
		&s.HasTotalOutputTokens, &s.HasPeakContextTokens,
		&s.IsAutomated,
		&s.ToolFailureSignalCount, &s.ToolRetryCount,
		&s.EditChurnCount, &s.ConsecutiveFailureMax,
		&s.Outcome, &s.OutcomeConfidence,
		&s.EndedWithRole, &s.FinalFailureStreak,
		&s.SignalsPendingSince,
		&s.CompactionCount, &s.MidTaskCompactionCount,
		&s.ContextPressureMax,
		&s.HealthScore, &s.HealthGrade,
		&s.HasToolCalls, &s.HasContextData,
		&s.QualitySignalVersion,
		&s.ShortPromptCount, &s.UnstructuredStart,
		&s.MissingSuccessCriteriaCount,
		&s.MissingVerificationCount, &s.DuplicatePromptCount,
		&s.NoCodeContextCount, &s.RunawayToolLoopCount,
		&s.DataVersion,
		&s.Cwd, &s.GitBranch,
		&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion,
		&s.GroupKey, &s.TranscriptFidelity, &s.ParserMalformedLines, &s.IsTruncated,
		&s.SecretLeakCount, &s.SecretsRulesVersion,
		&deletedAt, &s.DeletionCause, &s.TerminationStatus, &s.TranscriptRevision,
		&s.TrashIncludesCodexPages, &prLinks, db.LabelsScanner(&s.Labels),
	}
	if includeSource {
		targets = append(targets, &s.FilePath)
	}
	targets = append(targets, extraDest...)
	err := rs.Scan(targets...)
	if err != nil {
		return s, "", err
	}
	s.PRLinks = db.DecodePRLinks(prLinks)
	if createdAt != nil {
		s.CreatedAt = FormatISO8601(*createdAt)
	}
	if startedAt != nil {
		str := FormatISO8601(*startedAt)
		s.StartedAt = &str
	}
	if endedAt != nil {
		str := FormatISO8601(*endedAt)
		s.EndedAt = &str
	}
	if deletedAt != nil {
		str := FormatISO8601(*deletedAt)
		s.DeletedAt = &str
	}
	return s, prLinks, nil
}

func (s *Store) FindSessionIDsByPartial(
	ctx context.Context, partial string, limit int,
) ([]string, error) {
	if partial == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pg.QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE strpos(id, $1) > 0 AND deleted_at IS NULL
		 ORDER BY COALESCE(ended_at, started_at, created_at) DESC
		 LIMIT $2`,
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
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// scanPGSessionRows iterates rows and scans each.
func scanPGSessionRows(
	rows *sql.Rows,
) ([]db.Session, error) {
	return listingdb.ScanSessionRows(rows, true, false, scanPGSessionWithSource)
}

func buildPGSessionBaseFilter(
	f db.SessionFilter, dialect db.QueryDialect,
) (string, []any) {
	return db.BuildSessionBaseFilterSQL(f, dialect)
}

// EncodeCursor returns a base64-encoded, HMAC-signed cursor.
func (s *Store) EncodeCursor(c db.SessionCursor) (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode session cursor: %w", err)
	}

	s.runtimeState().cursorMu.RLock()
	secret := make([]byte, len(s.runtimeState().cursorSecret))
	copy(secret, s.runtimeState().cursorSecret)
	s.runtimeState().cursorMu.RUnlock()

	mac := hmac.New(sha256.New, secret)
	mac.Write(data)
	sig := mac.Sum(nil)

	return base64.RawURLEncoding.EncodeToString(data) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

// DecodeCursor parses a base64-encoded cursor string.
func (s *Store) DecodeCursor(
	raw string,
) (db.SessionCursor, error) {
	parts := strings.Split(raw, ".")
	if len(parts) == 1 {
		data, err := base64.RawURLEncoding.DecodeString(
			parts[0],
		)
		if err != nil {
			return db.SessionCursor{},
				fmt.Errorf("%w: %w",
					listingdb.ErrInvalidCursor, err)
		}
		var c db.SessionCursor
		if err := json.Unmarshal(data, &c); err != nil {
			return db.SessionCursor{},
				fmt.Errorf("%w: %w",
					listingdb.ErrInvalidCursor, err)
		}
		c.Total = 0
		return c, nil
	} else if len(parts) != 2 {
		return db.SessionCursor{},
			fmt.Errorf("%w: invalid format",
				listingdb.ErrInvalidCursor)
	}

	payload := parts[0]
	sigStr := parts[1]

	data, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return db.SessionCursor{},
			fmt.Errorf("%w: invalid payload: %w",
				listingdb.ErrInvalidCursor, err)
	}

	sig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil {
		return db.SessionCursor{},
			fmt.Errorf(
				"%w: invalid signature encoding: %w",
				listingdb.ErrInvalidCursor, err)
	}

	s.runtimeState().cursorMu.RLock()
	secret := make([]byte, len(s.runtimeState().cursorSecret))
	copy(secret, s.runtimeState().cursorSecret)
	s.runtimeState().cursorMu.RUnlock()

	mac := hmac.New(sha256.New, secret)
	mac.Write(data)
	expectedSig := mac.Sum(nil)

	if !hmac.Equal(sig, expectedSig) {
		return db.SessionCursor{},
			fmt.Errorf("%w: signature mismatch",
				listingdb.ErrInvalidCursor)
	}

	var c db.SessionCursor
	if err := json.Unmarshal(data, &c); err != nil {
		return db.SessionCursor{},
			fmt.Errorf("%w: invalid json: %w",
				listingdb.ErrInvalidCursor, err)
	}
	return c, nil
}

// ListSessions returns a cursor-paginated list of sessions.
func (s *Store) ListSessions(
	ctx context.Context, f db.SessionFilter,
) (listingdb.SessionPage, error) {
	f.Limit = db.NormalizeSessionLimit(f.Limit)

	where, args := db.BuildSessionFilterSQL(f, s.sessionDialect())

	dialect := db.PostgresQueryDialect()
	rs := listingdb.ResolveSort(f)

	var total int
	var cur db.SessionCursor
	if f.Cursor != "" {
		var err error
		cur, err = s.DecodeCursor(f.Cursor)
		if err != nil {
			return listingdb.SessionPage{}, err
		}
		total = cur.Total
	}

	var exclusions *listingdb.SessionExclusionCounts
	if f.WantsExclusionCounts() {
		var err error
		total, exclusions, err = listingdb.CountSessionExclusions(ctx, s.pg, f, s.sessionDialect())
		if err != nil {
			return listingdb.SessionPage{}, fmt.Errorf("counting session exclusions: %w", err)
		}
	} else if total <= 0 {
		countQ := "SELECT COUNT(*) FROM sessions WHERE " +
			where
		if err := s.pg.QueryRowContext(
			ctx, countQ, args...,
		).Scan(&total); err != nil {
			return listingdb.SessionPage{},
				fmt.Errorf("counting sessions: %w", err)
		}
	}

	cursorArgs := append([]any{}, args...)
	pageBuilder := db.NewQueryBuilder(dialect, len(args))
	cursorWhere := where
	if f.Cursor != "" {
		vals, err := listingdb.CursorPredicateValues(cur, rs)
		if err != nil {
			return listingdb.SessionPage{}, err
		}
		cursorWhere += " AND " + pageBuilder.CursorPredicate(
			rs, f, vals, cur.ID,
		)
	}

	columns := pgSessionBaseCols
	if f.IncludeSource {
		columns = pgSessionCols
	}
	columns, activity := dialect.SessionPageColumns(columns, rs)
	query := "SELECT " + columns +
		" FROM sessions WHERE " + cursorWhere + " " +
		pageBuilder.OrderByClause(rs, f) + " " +
		pageBuilder.Limit(f.Limit+1)
	cursorArgs = append(cursorArgs, pageBuilder.Args()...)

	rows, err := s.pg.QueryContext(
		ctx, query, cursorArgs...,
	)
	if err != nil {
		return listingdb.SessionPage{},
			fmt.Errorf("querying sessions: %w", err)
	}
	defer rows.Close()

	sessions, err := listingdb.ScanSessionRows(rows, f.IncludeSource, activity, scanPGSessionWithSource)
	if err != nil {
		return listingdb.SessionPage{}, err
	}

	exclusions.LoadChildren(ctx, s.pg, f, s.sessionDialect(), total)
	page, err := listingdb.BuildSessionPage(sessions, total, f, rs, s.EncodeCursor)
	if err != nil {
		return listingdb.SessionPage{}, err
	}
	if err := listingdb.LoadSessionModels(ctx, s.pg, dialect, page.Sessions); err != nil {
		return listingdb.SessionPage{}, err
	}
	page.ExclusionCounts = exclusions
	return page, nil
}

// GetSidebarSessionIndex returns the skinny session rows needed by
// the sidebar grouper. Paginated calls page root sessions and include
// each root's descendants so grouped sidebar trees stay complete.
func (s *Store) GetSidebarSessionIndex(
	ctx context.Context, f db.SessionFilter,
) (listingdb.SidebarSessionIndex, error) {
	f.IncludeChildren = true
	f.IncludeOrphans = true
	f.SidebarTree = true

	if f.Limit > 0 || f.Cursor != "" || f.Starred {
		return s.getSidebarSessionIndexPage(ctx, f)
	}

	f.Cursor = ""
	rootFilter := f
	rootFilter.IncludeChildren = false
	rootWhere, rootArgs := db.BuildSidebarRootSQL(rootFilter, s.sessionDialect())
	var total int
	countQuery := "SELECT COUNT(*) FROM sessions WHERE " +
		rootWhere
	if err := s.pg.QueryRowContext(
		ctx, countQuery, rootArgs...,
	).Scan(&total); err != nil {
		return listingdb.SidebarSessionIndex{},
			fmt.Errorf("counting sidebar roots: %w", err)
	}

	where, args := db.BuildSessionFilterSQL(f, s.sessionDialect())
	query := `
		SELECT
			id,
			parent_session_id,
			relationship_type,
			project,
			project_assigned,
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
			` + s.sessionDialect().Position("COALESCE(first_message, '')", "'<teammate-message'") + ` > 0
		FROM sessions
		WHERE ` + where + `
		ORDER BY COALESCE(
			ended_at, started_at, created_at
		) DESC, id DESC`

	rows, err := s.pg.QueryContext(ctx, query, args...)
	if err != nil {
		return listingdb.SidebarSessionIndex{},
			fmt.Errorf("querying sidebar session index: %w", err)
	}
	defer rows.Close()

	sessions, err := scanPGSidebarSessionIndexRows(rows)
	if err != nil {
		return listingdb.SidebarSessionIndex{}, err
	}
	index := listingdb.SidebarSessionIndex{
		Sessions: sessions,
		Total:    total,
	}

	return index, nil
}

func (s *Store) getSidebarSessionIndexPage(
	ctx context.Context, f db.SessionFilter,
) (listingdb.SidebarSessionIndex, error) {
	f.Limit = db.NormalizeSessionLimit(f.Limit)
	dialect := s.sessionDialect()
	recursivePrefix := "WITH RECURSIVE "
	countPrefix := ""
	treeFrom := "FROM sessions s JOIN tree t ON " + dialect.ParentRelation("s", "t")
	if s.hostedRelations {
		parentEdges := "sidebar_parent_edges AS MATERIALIZED (" + hostedSidebarParentEdgesSQL() + ")"
		recursivePrefix += parentEdges + ", "
		countPrefix = "WITH " + parentEdges + " "
		dialect = dialect.WithSidebarParentEdges("sidebar_parent_edges").WithParentRelation(func(child, parent string) string {
			return "EXISTS (SELECT 1 FROM sidebar_parent_edges pe WHERE pe.child_id=" + child + ".id AND pe.parent_id=" + parent + ".id)"
		})
		dialect = dialect.WithOrphanPredicate(func(sessionAlias, _ string) string {
			return "NOT EXISTS (SELECT 1 FROM sidebar_parent_edges pe WHERE pe.child_id=" + sessionAlias + ".id)"
		})
		treeFrom = `FROM tree t
			JOIN sidebar_parent_edges pe ON pe.parent_id=t.id
			JOIN sessions s ON s.id=pe.child_id`
	}

	rootFilter := f
	rootFilter.IncludeChildren = false
	rootFilter.Cursor = ""
	rootFilter.Starred = false
	rootWhere, rootArgs := db.BuildSidebarRootSQL(rootFilter, dialect)
	treeMemberWhere := db.SessionTreeMemberPredicate(f, dialect, "s")

	var total int
	var cur db.SessionCursor
	if f.Cursor != "" {
		var err error
		cur, err = s.DecodeCursor(f.Cursor)
		if err != nil {
			return listingdb.SidebarSessionIndex{}, err
		}
		total = cur.Total
	}
	countQuery := ""
	if total <= 0 {
		if f.Starred {
			countQuery = recursivePrefix + `root_candidates(id) AS (
					SELECT id
					FROM sessions
					WHERE ` + rootWhere + `
				),
				tree(root_id, id) AS (
					SELECT id, id FROM root_candidates
					UNION
					SELECT t.root_id, s.id
					` + treeFrom + `
					WHERE ` + treeMemberWhere + `
				),
				eligible_roots(id) AS (
					SELECT DISTINCT t.root_id
					FROM tree t
					JOIN starred_sessions ss ON ss.session_id = t.id
				)
				SELECT COUNT(*) FROM eligible_roots`
		} else {
			countQuery = countPrefix + "SELECT COUNT(*) FROM sessions WHERE " +
				rootWhere
		}
	}

	pageBuilder := db.NewQueryBuilder(db.PostgresQueryDialect(), len(rootArgs))
	cursorWhere := ""
	if f.Cursor != "" {
		cursorWhere = "WHERE (activity, id) < (" +
			pageBuilder.Add(cur.EndedAt) + "::timestamptz, " +
			pageBuilder.Add(cur.ID) + ")"
	}
	rootQuery := recursivePrefix + `root_candidates(id) AS (
			SELECT id
			FROM sessions
			WHERE ` + rootWhere + `
		),
		tree(root_id, id) AS (
			SELECT id, id FROM root_candidates
			UNION
			SELECT t.root_id, s.id
			` + treeFrom + `
			WHERE ` + treeMemberWhere + `
		)
		` + pgSidebarStarredRootCTE(f.Starred) + `,
		root_activity(id, activity) AS (
			SELECT t.root_id AS id, MAX(` + pgSidebarActivityExprS + `) AS activity
			FROM tree t
			` + pgSidebarStarredRootJoin(f.Starred) + `
			JOIN sessions s ON s.id = t.id
			GROUP BY t.root_id
		)
		SELECT id, activity
		FROM root_activity
		` + cursorWhere + `
		ORDER BY activity DESC, id DESC
		` + pageBuilder.Limit(f.Limit+1)
	rootQueryArgs := append([]any{}, rootArgs...)
	rootQueryArgs = append(rootQueryArgs, pageBuilder.Args()...)

	type rootRow struct {
		id       string
		activity time.Time
	}
	readRoots := func() ([]rootRow, error) {
		rows, err := s.pg.QueryContext(ctx, rootQuery, rootQueryArgs...)
		if err != nil {
			return nil, fmt.Errorf("querying sidebar root page: %w", err)
		}
		defer rows.Close()
		roots := []rootRow{}
		for rows.Next() {
			var row rootRow
			if err := rows.Scan(&row.id, &row.activity); err != nil {
				return nil, fmt.Errorf("scanning sidebar root page: %w", err)
			}
			roots = append(roots, row)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterating sidebar root page: %w", err)
		}
		return roots, nil
	}

	// The root count and the root page are independent reads.
	var roots []rootRow
	var countErr, rootsErr error
	reads := make([]func(), 0, 2)
	if countQuery != "" {
		reads = append(reads, func() {
			if err := s.pg.QueryRowContext(
				ctx, countQuery, rootArgs...,
			).Scan(&total); err != nil {
				countErr = fmt.Errorf("counting sidebar roots: %w", err)
			}
		})
	}
	reads = append(reads, func() { roots, rootsErr = readRoots() })
	s.runIndependentReads(reads...)
	if countErr != nil {
		return listingdb.SidebarSessionIndex{}, countErr
	}
	if rootsErr != nil {
		return listingdb.SidebarSessionIndex{}, rootsErr
	}

	index := listingdb.SidebarSessionIndex{
		Sessions: []listingdb.SidebarSessionIndexRow{},
		Total:    total,
	}
	if len(roots) == 0 {
		return index, nil
	}
	selected := roots
	if len(roots) > f.Limit {
		selected = roots[:f.Limit]
		last := selected[f.Limit-1]
		next, err := s.EncodeCursor(db.SessionCursor{
			EndedAt: FormatISO8601(last.activity),
			ID:      last.id,
			Total:   total,
		})
		if err != nil {
			return listingdb.SidebarSessionIndex{}, err
		}
		index.NextCursor = next
	}

	page := db.NewQueryBuilder(db.PostgresQueryDialect(), 0)
	cteParts := make([]string, 0, len(selected))
	treeArgs := make([]any, 0, len(selected)*2)
	for i, root := range selected {
		id := page.Add(root.id)
		ord := page.Add(i)
		if i == 0 {
			cteParts = append(cteParts,
				"SELECT "+id+"::text AS id, "+ord+"::integer AS ord")
		} else {
			cteParts = append(cteParts,
				"UNION ALL SELECT "+id+"::text, "+ord+"::integer")
		}
	}
	treeArgs = append(treeArgs, page.Args()...)

	treeQuery := recursivePrefix + `root_page(id, ord) AS (
			` + strings.Join(cteParts, "\n") + `
		),
		tree(id, ord) AS (
			SELECT id, ord FROM root_page
			UNION
			SELECT s.id, t.ord
			` + treeFrom + `
			WHERE ` + treeMemberWhere + `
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
			s.project_assigned,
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
			` + s.sessionDialect().Position("COALESCE(s.first_message, '')", "'<teammate-message'") + ` > 0
		FROM sessions s
		JOIN ranked_tree t ON s.id = t.id
		ORDER BY
			t.ord ASC,
			` + pgSidebarActivityExprS + ` DESC,
			s.id DESC`

	rows, err := s.pg.QueryContext(ctx, treeQuery, treeArgs...)
	if err != nil {
		return listingdb.SidebarSessionIndex{},
			fmt.Errorf("querying sidebar tree page: %w", err)
	}
	defer rows.Close()

	index.Sessions, err = scanPGSidebarSessionIndexRows(rows)
	if err != nil {
		return listingdb.SidebarSessionIndex{}, err
	}
	return index, nil
}

func scanPGSidebarSessionIndexRows(
	rows *sql.Rows,
) ([]listingdb.SidebarSessionIndexRow, error) {
	sessions := []listingdb.SidebarSessionIndexRow{}
	for rows.Next() {
		var row listingdb.SidebarSessionIndexRow
		var startedAt, endedAt, createdAt *time.Time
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
			&startedAt,
			&endedAt,
			&createdAt,
			&row.TerminationStatus,
			&row.MessageCount,
			&row.UserMessageCount,
			&row.TranscriptRevision,
			&row.IsAutomated,
			&row.IsTeammate,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning sidebar session index: %w",
				err,
			)
		}
		if startedAt != nil {
			str := FormatISO8601(*startedAt)
			row.StartedAt = &str
		}
		if endedAt != nil {
			str := FormatISO8601(*endedAt)
			row.EndedAt = &str
		}
		if createdAt != nil {
			row.CreatedAt = FormatISO8601(*createdAt)
		}
		sessions = append(sessions, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating sidebar session index: %w", err)
	}
	return sessions, nil
}

// GetSession returns a single session by ID, excluding
// soft-deleted sessions.
func (s *Store) GetSession(
	ctx context.Context, id string,
) (*db.Session, error) {
	row := s.pg.QueryRowContext(
		ctx,
		"SELECT "+pgSessionCols+
			" FROM sessions WHERE id = $1"+
			" AND deleted_at IS NULL",
		id,
	)
	sess, err := scanPGSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"getting session %s: %w", id, err,
		)
	}
	return &sess, nil
}

// pgSessionIDTailExpr computes db.SessionIDTail(id).
// idx_sessions_id_tail indexes this exact expression.
const pgSessionIDTailExpr = `substring(id, '[^:~]*$')`

// FindSessionIDsByRawSuffix returns up to limit session IDs whose
// stored id is either the exact raw input or the raw input preceded
// by an agent or host prefix. The suffix comparison is literal and results
// match SQLite ordering: exact match first, then most recent session. The
// tail predicate lets PostgreSQL seek idx_sessions_id_tail.
func (s *Store) FindSessionIDsByRawSuffix(
	ctx context.Context, raw string, limit int,
) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pg.QueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE `+pgSessionIDTailExpr+` = $3
		   AND (id = $1
		        OR RIGHT(id, LENGTH($1) + 1) IN (':' || $1, '~' || $1))
		   AND deleted_at IS NULL
		 ORDER BY (id = $1) DESC,
		          COALESCE(ended_at, started_at, created_at) DESC
		 LIMIT $2`,
		raw, limit, db.SessionIDTail(raw),
	)
	if err != nil {
		return nil, fmt.Errorf(
			"finding pg sessions by raw suffix %q: %w",
			raw, err,
		)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf(
				"scanning pg session id: %w", err,
			)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating pg raw suffix session ids: %w", err,
		)
	}
	return ids, nil
}

// GetSessionFull returns a single session by ID including
// soft-deleted sessions.
func (s *Store) GetSessionFull(
	ctx context.Context, id string,
) (*db.Session, error) {
	row := s.pg.QueryRowContext(
		ctx,
		"SELECT "+pgSessionCols+
			" FROM sessions WHERE id = $1",
		id,
	)
	sess, err := scanPGSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"getting session full %s: %w", id, err,
		)
	}
	return &sess, nil
}

// pgChildUsageBatchSize bounds parent_session_id batches for PostgreSQL.
// Overridable in tests to exercise multi-chunk boundaries with small fixtures.
var pgChildUsageBatchSize = readbase.MaxSQLVars

const pgChildUsageCols = `id, parent_session_id, relationship_type, agent,
	user_message_count, total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens, data_version`

// GetChildSessions returns sessions whose
// parent_session_id matches the given parentID.
func (s *Store) GetChildSessions(
	ctx context.Context, parentID string,
) ([]db.Session, error) {
	query := "SELECT " + pgSessionCols +
		" FROM sessions" +
		" WHERE parent_session_id = $1" +
		" AND deleted_at IS NULL" +
		" ORDER BY COALESCE(started_at, created_at) ASC, id"
	rows, err := s.pg.QueryContext(ctx, query, parentID)
	if err != nil {
		return nil, fmt.Errorf(
			"querying child sessions for %s: %w",
			parentID, err,
		)
	}
	defer rows.Close()

	return scanPGSessionRows(rows)
}

// GetChildSessionsForUsage returns the lightweight usage fields of direct
// non-deleted children for every supplied parent session ID, grouped by
// parent_session_id and ordered by COALESCE(started_at, created_at) ASC, id ASC.
func (s *Store) GetChildSessionsForUsage(
	ctx context.Context, parentIDs []string,
) (map[string][]listingdb.UsageDescendant, error) {
	unique := listingdb.UniqueNonEmptyStrings(parentIDs)
	out := make(map[string][]listingdb.UsageDescendant, len(unique))
	if len(unique) == 0 {
		return out, ctx.Err()
	}
	err := db.QueryChunkedSize(unique, pgChildUsageBatchSize, func(chunk []string) error {
		query := "SELECT " + pgChildUsageCols +
			" FROM sessions" +
			" WHERE parent_session_id IS NOT NULL" +
			" AND parent_session_id = ANY($1)" +
			" AND deleted_at IS NULL" +
			" ORDER BY COALESCE(started_at, created_at) ASC, id ASC"
		rows, err := s.pg.QueryContext(ctx, query, chunk)
		if err != nil {
			return fmt.Errorf("querying child sessions for usage: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var child listingdb.UsageDescendant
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

// GetStats counts sessions with the sidebar's canonical root rule.
// Other totals include the same roots and continuation segments.
func (s *Store) GetStats(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) (analyticsdb.Stats, error) {
	filter := "message_count > 0 AND deleted_at IS NULL AND " + db.StatsTotalsRootWhere(s.sessionDialect())
	if excludeOneShot {
		if !excludeAutomated {
			filter += " AND (user_message_count > 1 OR is_automated = TRUE)"
		} else {
			filter += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		filter += " AND is_automated = FALSE"
	}
	billingStart := "NULL"
	if pgHasTable(ctx, s.pg, "cursor_usage_events") {
		billingStart = "(SELECT MIN(occurred_at) FROM cursor_usage_events)"
	}
	count, args := db.StatsRootCountSQL(s.sessionDialect(), excludeOneShot, excludeAutomated)
	query := `SELECT ` + count + `, COALESCE(SUM(message_count), 0),
		COUNT(DISTINCT project), COUNT(DISTINCT machine),
		MIN(COALESCE(started_at, created_at)), ` + billingStart + `
		FROM sessions WHERE ` + filter
	if s.hostedRelations {
		query = `WITH filtered_sessions AS MATERIALIZED (
			SELECT id,tenant_id,project,machine,provenance_kind,
			       message_count,started_at,created_at
			FROM sessions WHERE ` + filter + `
		)` + hostedFilteredMachinesCTESQL + `
		SELECT ` + count + `, COALESCE(SUM(message_count), 0),
		       COUNT(DISTINCT project),
		       (SELECT COUNT(DISTINCT machine) FROM filtered_source_machines),
		       MIN(COALESCE(started_at, created_at)), ` + billingStart + `
		FROM filtered_sessions`
	}

	var st analyticsdb.Stats
	var earliest *time.Time
	var earliestAccount *time.Time
	err := s.pg.QueryRowContext(ctx, query, args...).Scan(
		&st.SessionCount,
		&st.MessageCount,
		&st.ProjectCount,
		&st.MachineCount,
		&earliest,
		&earliestAccount,
	)
	if err != nil {
		return analyticsdb.Stats{},
			fmt.Errorf("fetching stats: %w", err)
	}
	if earliest != nil {
		str := FormatISO8601(*earliest)
		st.EarliestSession = &str
	}
	if earliestAccount != nil {
		str := FormatISO8601(*earliestAccount)
		st.EarliestAccountUsage = &str
	}
	return st, nil
}

// GetProjects returns project names with session counts.
func (s *Store) GetProjects(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]listingdb.ProjectInfo, error) {
	q := `SELECT project, COUNT(*) as session_count
		FROM sessions
		WHERE message_count > 0
		  AND relationship_type NOT IN ('subagent', 'fork')
		  AND deleted_at IS NULL`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = TRUE)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = FALSE"
	}
	q += " GROUP BY project ORDER BY project"
	rows, err := s.pg.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf(
			"querying projects: %w", err,
		)
	}
	defer rows.Close()

	projects := []listingdb.ProjectInfo{}
	for rows.Next() {
		var pi listingdb.ProjectInfo
		if err := rows.Scan(
			&pi.Name, &pi.SessionCount,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning project: %w", err,
			)
		}
		projects = append(projects, pi)
	}
	return projects, rows.Err()
}

func (s *Store) GetActiveProjectLabels(ctx context.Context) ([]string, error) {
	rows, err := s.pg.QueryContext(ctx,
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

// GetAgents returns distinct agent names with session counts.
func (s *Store) GetAgents(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]listingdb.AgentInfo, error) {
	q := `SELECT agent, COUNT(*) as session_count
		FROM sessions
		WHERE message_count > 0 AND agent <> ''
		  AND deleted_at IS NULL
		  AND relationship_type NOT IN ('subagent', 'fork')`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = TRUE)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = FALSE"
	}
	q += " GROUP BY agent ORDER BY agent"
	rows, err := s.pg.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf(
			"querying agents: %w", err,
		)
	}
	defer rows.Close()

	agents := []listingdb.AgentInfo{}
	for rows.Next() {
		var a listingdb.AgentInfo
		if err := rows.Scan(
			&a.Name, &a.SessionCount,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning agent: %w", err,
			)
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func machineVisibilitySQL(prefix string, excludeOneShot, excludeAutomated bool) string {
	var clauses string
	if excludeOneShot {
		if excludeAutomated {
			clauses += " AND " + prefix + "user_message_count > 1"
		} else {
			clauses += " AND (" + prefix + "user_message_count > 1 OR " + prefix + "is_automated = TRUE)"
		}
	}
	if excludeAutomated {
		clauses += " AND " + prefix + "is_automated = FALSE"
	}
	return clauses
}

// GetMachines returns distinct machine names.
func (s *Store) GetMachines(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]string, error) {
	q := `SELECT DISTINCT machine FROM sessions
		WHERE deleted_at IS NULL`
	q += machineVisibilitySQL("", excludeOneShot, excludeAutomated)
	q += " ORDER BY machine"
	rows, err := s.pg.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	machines := []string{}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		machines = append(machines, m)
	}
	return machines, rows.Err()
}

// GetBranches mirrors the stable qualified branch metadata contract.
func (s *Store) GetBranches(
	ctx context.Context,
	excludeOneShot, excludeAutomated bool,
) ([]db.BranchInfo, error) {
	q := `SELECT DISTINCT project, git_branch FROM sessions
		WHERE message_count > 0
		  AND relationship_type NOT IN ('subagent', 'fork')
		  AND deleted_at IS NULL`
	if excludeOneShot {
		if !excludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = TRUE)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		q += " AND is_automated = FALSE"
	}
	q += " ORDER BY project, git_branch"
	rows, err := s.pg.QueryContext(ctx, q)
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

func (s *Store) GetMatchingMachineIDs(ctx context.Context, candidates []string) ([]string, error) {
	return db.MatchingMachineIDs(ctx, s.pg, db.PostgresQueryDialect(), candidates)
}

// SearchBranchNames mirrors db.DB.SearchBranchNames for PostgreSQL.
func (s *Store) SearchBranchNames(
	ctx context.Context, query listingdb.BranchQuery,
) (listingdb.BranchResult, error) {
	query = listingdb.NormalizeBranchQuery(query)
	q := `SELECT git_branch FROM sessions
		WHERE message_count > 0
		  AND deleted_at IS NULL`
	pb := &paramBuilder{}
	if query.Scope == db.BranchScopeRoots {
		q += " AND relationship_type NOT IN ('subagent', 'fork')"
	}
	if query.ExcludeOneShot {
		if !query.ExcludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = TRUE)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if query.ExcludeAutomated {
		q += " AND is_automated = FALSE"
	}
	if len(query.Projects) > 0 {
		q += " AND project IN " + pgInPlaceholders(query.Projects, pb)
	}
	if len(query.ExcludeProjects) > 0 {
		q += " AND project NOT IN " + pgInPlaceholders(query.ExcludeProjects, pb)
	}
	if query.Search != "" {
		q += ` AND git_branch ILIKE ` + pb.add(
			"%"+db.EscapeLikePattern(query.Search)+"%") + ` ESCAPE '\'`
	}
	limitPlaceholder := pb.add(query.Limit + 1)
	q += ` GROUP BY git_branch
		ORDER BY MAX(COALESCE(ended_at, started_at, created_at)) DESC NULLS LAST, git_branch
		LIMIT ` + limitPlaceholder
	rows, err := s.pg.QueryContext(ctx, q, pb.args...)
	if err != nil {
		return listingdb.BranchResult{}, fmt.Errorf("querying branches: %w", err)
	}
	defer rows.Close()
	return listingdb.ScanBranchResult(rows, query)
}

// GetSessionTreeMarker reads the parent and direct children in one query.
func (s *Store) GetSessionTreeMarker(ctx context.Context, id string) (db.SessionTreeSnapshot, error) {
	rows, err := s.pg.QueryContext(ctx, "SELECT id, "+sessionVersionColumns+" FROM sessions WHERE id = $1 OR (parent_session_id = $1 AND deleted_at IS NULL)", id)
	if err != nil {
		return db.SessionTreeSnapshot{}, err
	}
	defer rows.Close()
	var parent *db.SessionTreeEntry
	var children []db.SessionTreeEntry
	for rows.Next() {
		var e db.SessionTreeEntry
		var v sessionVersionRow
		if err := rows.Scan(append([]any{&e.ID}, v.fields()...)...); err != nil {
			return db.SessionTreeSnapshot{}, err
		}
		e.Count, e.Version = v.count, v.version()
		if e.ID == id {
			parent = &e
		} else {
			children = append(children, e)
		}
	}
	if err := rows.Err(); err != nil {
		return db.SessionTreeSnapshot{}, err
	}
	if parent == nil {
		return db.SessionTreeSnapshot{}, errors.New("session not found")
	}
	return db.NewSessionTreeSnapshot(append([]db.SessionTreeEntry{*parent}, children...))
}
