package clickhouse

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/agentsview/internal/db"
)

const sessionCols = `id, project, project_assigned, machine, agent,
	agent_label, entrypoint, session_kind,
	first_message, COALESCE(display_name, session_name) AS display_name, created_at, started_at,
	ended_at, message_count, user_message_count,
	parent_session_id, relationship_type,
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
	quality_signal_version, short_prompt_count, unstructured_start,
	missing_success_criteria_count, missing_verification_count,
	duplicate_prompt_count, no_code_context_count, runaway_tool_loop_count,
	data_version,
	cwd, git_branch, source_session_id, forked_from_session_id, source_version, group_key, transcript_fidelity,
	parser_malformed_lines, is_truncated,
	secret_leak_count, secrets_rules_version,
	deleted_at, deletion_cause, termination_status, transcript_revision,
	pr_links, labels`

// sessionFullCols retains the detail route's path-only source projection.
const sessionFullCols = sessionCols + `, file_path`

// sessionActivityExpr orders sessions by their most recent activity.
const sessionActivityExpr = "COALESCE(ended_at, started_at, created_at)"

func scanSession(rs interface{ Scan(...any) error }) (db.Session, error) {
	return scanSessionWithSource(rs, false)
}

func scanSessionWithSource(
	rs interface{ Scan(...any) error }, includeSource bool,
) (db.Session, error) {
	return scanSessionProjection(rs, includeSource, includeSource)
}

func scanSessionProjection(
	rs interface{ Scan(...any) error }, includeSource, includeComparison bool,
) (db.Session, error) {
	var s db.Session
	var createdAt, startedAt, endedAt, deletedAt, localModifiedAt any
	var prLinks string
	var labels []string
	targets := []any{
		&s.ID, &s.Project, &s.ProjectAssigned, &s.Machine, &s.Agent,
		&s.AgentLabel, &s.Entrypoint, &s.SessionKind,
		&s.FirstMessage, &s.DisplayName,
		&createdAt, &startedAt, &endedAt,
		&s.MessageCount, &s.UserMessageCount,
		&s.ParentSessionID, &s.RelationshipType,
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
		&s.QualitySignalVersion, &s.ShortPromptCount,
		&s.UnstructuredStart, &s.MissingSuccessCriteriaCount,
		&s.MissingVerificationCount, &s.DuplicatePromptCount,
		&s.NoCodeContextCount, &s.RunawayToolLoopCount,
		&s.DataVersion,
		&s.Cwd, &s.GitBranch,
		&s.SourceSessionID, &s.ForkedFromSessionID, &s.SourceVersion, &s.GroupKey, &s.TranscriptFidelity,
		&s.ParserMalformedLines, &s.IsTruncated,
		&s.SecretLeakCount, &s.SecretsRulesVersion,
		&deletedAt, &s.DeletionCause, &s.TerminationStatus, &s.TranscriptRevision,
		&prLinks, &labels,
	}
	if includeSource {
		targets = append(targets, &s.FilePath)
	}
	if includeComparison {
		targets = append(targets, &s.FileSize, &localModifiedAt)
	}
	if err := rs.Scan(targets...); err != nil {
		return s, err
	}
	s.PRLinks = db.DecodePRLinks(prLinks)
	// SQLite reports an unlabeled session as nil; match it so API output
	// does not depend on the backend.
	if len(labels) > 0 {
		s.Labels = labels
	}
	s.CreatedAt = formatDBTime(createdAt)
	if v := formatDBTime(localModifiedAt); v != "" {
		s.LocalModifiedAt = &v
	}
	if v := formatDBTime(startedAt); v != "" {
		s.StartedAt = &v
	}
	if v := formatDBTime(endedAt); v != "" {
		s.EndedAt = &v
	}
	if v := formatDBTime(deletedAt); v != "" {
		s.DeletedAt = &v
	}
	return s, nil
}

func scanSessionRowsWithSource(rows *sql.Rows, includeSource bool) ([]db.Session, error) {
	sessions := []db.Session{}
	for rows.Next() {
		s, err := scanSessionWithSource(rows, includeSource)
		if err != nil {
			return nil, fmt.Errorf("scanning clickhouse session: %w", err)
		}
		sessions = append(sessions, s)
	}
	return sessions, rows.Err()
}

func (s *Store) FindSessionIDsByPartial(ctx context.Context, partial string, limit int) ([]string, error) {
	if partial == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pageQueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE position(id, ?) > 0 AND deleted_at IS NULL
		 ORDER BY `+sessionActivityExpr+` DESC
		 LIMIT ?`, partial, limit)
	if err != nil {
		return nil, fmt.Errorf("finding clickhouse sessions by partial id %q: %w", partial, err)
	}
	defer rows.Close()
	return scanIDs(rows)
}

// chSessionIDTailExpr computes db.SessionIDTail(id). The id_tail skipping
// index uses this exact expression, and a query must repeat it verbatim for
// ClickHouse to apply the index.
const chSessionIDTailExpr = `extract(id, '[^:~]*$')`

// FindSessionIDsByRawSuffix returns IDs that equal raw or end with a literal
// colon/tilde delimiter followed by raw, exact match first, then most recent.
//
// The inner query finds candidate IDs through the id_tail index. It reads
// without FINAL because the connection's final=1 makes ClickHouse widen each
// matching granule to every overlapping key range in other parts, which
// reads about half the table. Older row versions keep their id, so the
// unmerged read returns the same IDs. The outer query then reads those IDs
// by primary key with FINAL, so deleted_at and the activity order come from
// the current version.
func (s *Store) FindSessionIDsByRawSuffix(ctx context.Context, raw string, limit int) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.pageQueryContext(ctx,
		`SELECT id FROM sessions
		 WHERE id IN (
		     SELECT id FROM sessions
		     WHERE `+chSessionIDTailExpr+` = ?
		       AND (id = ? OR endsWith(id, ?) OR endsWith(id, ?))
		     SETTINGS final = 0)
		   AND deleted_at IS NULL
		 ORDER BY (id = ?) DESC, `+sessionActivityExpr+` DESC
		 LIMIT ?`, db.SessionIDTail(raw), raw, ":"+raw, "~"+raw, raw, limit)
	if err != nil {
		return nil, fmt.Errorf("finding clickhouse sessions by raw suffix %q: %w", raw, err)
	}
	defer rows.Close()
	ids, err := scanIDs(rows)
	if err != nil {
		return nil, err
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

// chChildUsageBatchSize bounds parent_session_id IN (...) chunks on ClickHouse.
// Each chunk is inlined twice in the two-stage query (inner final=0 candidate
// subquery and outer final=1 check), so 256 keeps query text well below
// ClickHouse's 256 KiB max_query_size and keeps bloom_filter false positives
// low. Overridable in tests to exercise multi-chunk boundaries.
var chChildUsageBatchSize = 256

const chChildUsageCols = `id, ifNull(parent_session_id, ''), relationship_type, agent,
	user_message_count, total_output_tokens, peak_context_tokens,
	has_total_output_tokens, has_peak_context_tokens`

// GetChildSessionsForUsage returns the lightweight usage fields of direct
// non-deleted children for every supplied parent session ID, grouped by
// parent_session_id and ordered by COALESCE(started_at, created_at) ASC, id ASC.
//
// The inner query collects candidate child IDs without FINAL so the
// parent_session_id bloom_filter skips non-matching granules and reads only
// id and parent_session_id. The outer query then fetches only those candidate
// IDs by primary key with FINAL and re-checks parent_session_id and deleted_at
// against the current row version.
func (s *Store) GetChildSessionsForUsage(
	ctx context.Context, parentIDs []string,
) (map[string][]db.UsageDescendant, error) {
	unique := db.UniqueNonEmptyStrings(parentIDs)
	out := make(map[string][]db.UsageDescendant, len(unique))
	if len(unique) == 0 {
		return out, ctx.Err()
	}
	err := db.QueryChunkedSize(unique, chChildUsageBatchSize, func(chunk []string) error {
		ph, inArgs := db.InPlaceholders(chunk)
		args := make([]any, 0, len(inArgs)*2)
		args = append(args, inArgs...)
		args = append(args, inArgs...)
		query := "SELECT " + chChildUsageCols + ` FROM sessions
			WHERE id IN (
				SELECT id FROM sessions
				WHERE parent_session_id IN ` + ph + `
				SETTINGS final = 0
			)
			  AND parent_session_id IN ` + ph + `
			  AND deleted_at IS NULL
			ORDER BY COALESCE(started_at, created_at) ASC, id ASC`
		rows, err := s.pageQueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("querying clickhouse child sessions for usage: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var child db.UsageDescendant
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
			); err != nil {
				return fmt.Errorf("scanning clickhouse child session for usage: %w", err)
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

func scanIDs(rows *sql.Rows) ([]string, error) {
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning clickhouse session id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) GetStats(ctx context.Context, excludeOneShot, excludeAutomated bool) (db.Stats, error) {
	count, args := db.StatsRootCountSQL(db.ClickHouseQueryDialect(), excludeOneShot, excludeAutomated)
	filter := sessionWhere(db.StatsTotalsRootWhere(db.ClickHouseQueryDialect()), excludeOneShot, excludeAutomated)
	query := `
		SELECT
			` + count + `,
			SUM(message_count),
			toInt64(COUNT(DISTINCT project)),
			toInt64(COUNT(DISTINCT machine)),
			MIN(COALESCE(started_at, created_at)),
			(SELECT MIN(occurred_at) FROM cursor_usage_events)
		FROM sessions
		WHERE ` + filter
	var stats db.Stats
	var earliest any
	var earliestAccount any
	if err := s.pageQueryRowContext(ctx, query, args...).Scan(
		&stats.SessionCount, &stats.MessageCount,
		&stats.ProjectCount, &stats.MachineCount, &earliest, &earliestAccount,
	); err != nil {
		return db.Stats{}, fmt.Errorf("fetching clickhouse stats: %w", err)
	}
	if v := formatDBTime(earliest); v != "" {
		stats.EarliestSession = &v
	}
	if v := formatDBTime(earliestAccount); v != "" {
		stats.EarliestAccountUsage = &v
	}
	return stats, nil
}

func (s *Store) GetProjects(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]db.ProjectInfo, error) {
	rows, err := s.pageQueryContext(ctx,
		`SELECT project, toInt64(COUNT(*)) FROM sessions WHERE `+
			rootSessionWhere(excludeOneShot, excludeAutomated)+
			` GROUP BY project ORDER BY project`)
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse projects: %w", err)
	}
	defer rows.Close()
	var out []db.ProjectInfo
	for rows.Next() {
		var p db.ProjectInfo
		if err := rows.Scan(&p.Name, &p.SessionCount); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetActiveProjectLabels(ctx context.Context) ([]string, error) {
	rows, err := s.pageQueryContext(ctx,
		`SELECT DISTINCT project FROM sessions WHERE deleted_at IS NULL ORDER BY project`)
	if err != nil {
		return nil, fmt.Errorf("querying active project labels: %w", err)
	}
	defer rows.Close()
	return scanIDs(rows)
}

func (s *Store) GetAgents(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]db.AgentInfo, error) {
	rows, err := s.pageQueryContext(ctx,
		`SELECT agent, toInt64(COUNT(*)) FROM sessions WHERE agent <> '' AND `+
			rootSessionWhere(excludeOneShot, excludeAutomated)+
			` GROUP BY agent ORDER BY agent`)
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse agents: %w", err)
	}
	defer rows.Close()
	var out []db.AgentInfo
	for rows.Next() {
		var a db.AgentInfo
		if err := rows.Scan(&a.Name, &a.SessionCount); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetMachines(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]string, error) {
	rows, err := s.pageQueryContext(ctx,
		`SELECT DISTINCT machine FROM sessions WHERE `+
			rootSessionWhere(excludeOneShot, excludeAutomated)+
			` ORDER BY machine`)
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse machines: %w", err)
	}
	defer rows.Close()
	return scanIDs(rows)
}

func (s *Store) GetBranches(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]db.BranchInfo, error) {
	rows, err := s.pageQueryContext(ctx,
		`SELECT DISTINCT project, git_branch FROM sessions WHERE `+
			rootSessionWhere(excludeOneShot, excludeAutomated)+
			` ORDER BY project, git_branch`)
	if err != nil {
		return nil, fmt.Errorf("querying clickhouse branches: %w", err)
	}
	defer rows.Close()
	out := []db.BranchInfo{}
	for rows.Next() {
		var bi db.BranchInfo
		if err := rows.Scan(&bi.Project, &bi.Branch); err != nil {
			return nil, fmt.Errorf("scanning clickhouse branch: %w", err)
		}
		bi.Token = db.EncodeBranchFilterToken(bi.Project, bi.Branch)
		out = append(out, bi)
	}
	return out, rows.Err()
}

// SearchBranchNames mirrors db.DB.SearchBranchNames for ClickHouse.
func (s *Store) SearchBranchNames(ctx context.Context, query db.BranchQuery) (db.BranchResult, error) {
	query = db.NormalizeBranchQuery(query)
	q := `SELECT git_branch FROM sessions
		WHERE message_count > 0
		  AND deleted_at IS NULL`
	args := []any{}
	if query.Scope == db.BranchScopeRoots {
		q += " AND relationship_type NOT IN ('subagent', 'fork')"
	}
	if query.ExcludeOneShot {
		if !query.ExcludeAutomated {
			q += " AND (user_message_count > 1 OR is_automated = true)"
		} else {
			q += " AND user_message_count > 1"
		}
	}
	if query.ExcludeAutomated {
		q += " AND is_automated = false"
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
		q += " AND git_branch ILIKE ?"
		args = append(args, "%"+db.EscapeLikePattern(query.Search)+"%")
	}
	q += ` GROUP BY git_branch
		ORDER BY MAX(` + sessionActivityExpr + `) DESC NULLS LAST, git_branch
		LIMIT ?`
	args = append(args, query.Limit+1)
	// The picker is an interactive page read, so it uses the page pool and
	// does not wait behind usage or dashboard scans.
	rows, err := s.pageQueryContext(ctx, q, args...)
	if err != nil {
		return db.BranchResult{}, fmt.Errorf("querying clickhouse branch names: %w", err)
	}
	defer rows.Close()
	return db.ScanBranchResult(rows, query)
}

func rootSessionWhere(excludeOneShot, excludeAutomated bool) string {
	return sessionWhere("relationship_type NOT IN ('subagent', 'fork')", excludeOneShot, excludeAutomated)
}

func sessionWhere(relationshipFilter string, excludeOneShot, excludeAutomated bool) string {
	filter := `message_count > 0 AND deleted_at IS NULL AND ` + relationshipFilter
	if excludeOneShot {
		if !excludeAutomated {
			filter += " AND (user_message_count > 1 OR is_automated = true)"
		} else {
			filter += " AND user_message_count > 1"
		}
	}
	if excludeAutomated {
		filter += " AND is_automated = false"
	}
	return filter
}
