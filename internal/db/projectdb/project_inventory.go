package projectdb

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// ProjectInventoryRow is one project's aggregated session inventory plus
// worktree-mapping-rule attribution, keyed by opaque project identity.
type ProjectInventoryRow struct {
	Label                 string     `json:"label"`
	ProjectKey            string     `json:"project_key"`
	Sessions              int        `json:"sessions"`
	Machines              int        `json:"machines"`
	Agents                int        `json:"agents"`
	DistinctCwds          int        `json:"distinct_cwds"`
	FirstActivity         *time.Time `json:"first_activity,omitempty"`
	LastActivity          *time.Time `json:"last_activity,omitempty"`
	EnabledRulesTargeting int        `json:"enabled_rules_targeting"`
	RecordedAsOriginal    bool       `json:"recorded_as_original"`
}

// ProjectInventory is the full project inventory: one row per opaque project
// identity, plus archive-wide totals.
type ProjectInventory struct {
	Projects         []ProjectInventoryRow `json:"projects"`
	TotalProjects    int                   `json:"total_projects"`
	TotalSessions    int                   `json:"total_sessions"`
	GovernedSessions int                   `json:"governed_sessions"`
}

// ProjectDateFilter limits the sessions used to browse projects and folders.
// It does not limit the reach of a saved folder rule.
type ProjectDateFilter struct {
	DateFrom string
	DateTo   string
	Timezone string
}

func (f ProjectDateFilter) SessionFilter() db.SessionFilter {
	return db.SessionFilter{
		DateFrom: f.DateFrom, DateTo: f.DateTo, Timezone: f.Timezone,
		IncludeEmpty: true, IncludeChildren: true,
	}
}

// ProjectInventoryAgg is one raw project's aggregate over visible
// (non-deleted) sessions, before display-label sanitization.
type ProjectInventoryAgg struct {
	Sessions     int
	Machines     int
	Agents       int
	DistinctCwds int
	First        *time.Time
	Last         *time.Time
}

// GetProjectInventory aggregates every visible session into a per-project
// inventory: session/machine/agent/cwd counts and activity bounds, plus
// worktree-mapping-rule attribution (which enabled rules target each
// project, and whether it was ever recorded as a rule's original_project).
func (store *Project) GetProjectInventory(ctx context.Context, filter ProjectDateFilter) (ProjectInventory, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := store.AcquireBulkRead(ctx)
	if err != nil {
		return ProjectInventory{}, err
	}
	defer release()

	agg, err := store.projectInventoryAggregate(ctx, filter)
	if err != nil {
		return ProjectInventory{}, err
	}

	rawProjects := make([]string, 0, len(agg))
	for project := range agg {
		rawProjects = append(rawProjects, project)
	}
	mappings, eval, err := store.projectInventoryGovernance(ctx)
	if err != nil {
		return ProjectInventory{}, err
	}
	projects, err := store.BuildProjectIdentityMap(ctx, rawProjects)
	if err != nil {
		return ProjectInventory{}, err
	}
	rows, totalSessions := BuildProjectInventoryRows(agg, rawProjects, projects)
	AnnotateProjectInventoryRows(rows, mappings, eval, projects)

	return ProjectInventory{
		Projects:         rows,
		TotalProjects:    len(rows),
		TotalSessions:    totalSessions,
		GovernedSessions: eval.GovernedSessions,
	}, nil
}

// projectInventoryAggregate runs the one-pass aggregation over visible
// sessions, grouped by raw (unsanitized) project label. cwd distinctness
// normalizes backslashes to forward slashes so a Windows-style cwd and its
// POSIX-style equivalent collapse to one entry; this is the dominant
// cross-platform duplicate case and is expressible in all three storage
// dialects.
func (store *Project) projectInventoryAggregate(
	ctx context.Context,
	filter ProjectDateFilter,
) (map[string]ProjectInventoryAgg, error) {
	where, args := db.BuildSessionBaseFilterSQL(filter.SessionFilter(), db.SQLiteQueryDialect())
	query := strings.Replace(projectInventoryAggregateQuery(), "WHERE deleted_at IS NULL", "WHERE "+where, 1)
	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregating project inventory: %w", err)
	}
	defer rows.Close()

	out := map[string]ProjectInventoryAgg{}
	for rows.Next() {
		var project string
		var agg ProjectInventoryAgg
		var first, last sql.NullString
		if err := rows.Scan(
			&project, &agg.Sessions, &agg.Machines, &agg.Agents,
			&agg.DistinctCwds, &first, &last,
		); err != nil {
			return nil, fmt.Errorf("scanning project inventory row: %w", err)
		}
		if first.Valid && first.String != "" {
			if t, err := db.ParseTimestamp(first.String); err == nil {
				agg.First = &t
			}
		}
		if last.Valid && last.String != "" {
			if t, err := db.ParseTimestamp(last.String); err == nil {
				agg.Last = &t
			}
		}
		out[project] = agg
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating project inventory rows: %w", err)
	}
	return out, nil
}

// projectInventoryAggregateQuery returns the one-pass aggregation SQL
// grouped by raw project label. Factored out so tests can EXPLAIN QUERY
// PLAN it directly and assert it stays a single sessions scan. Timestamps
// are stored as TEXT and legacy rows may hold empty strings instead of
// NULL; NULLIF keeps such rows from corrupting MIN (an empty string sorts
// before every real timestamp).
func projectInventoryAggregateQuery() string {
	return `
		SELECT project,
		       COUNT(*),
		       COUNT(DISTINCT machine),
		       COUNT(DISTINCT agent),
		       COUNT(DISTINCT CASE WHEN cwd IS NOT NULL AND cwd != ''
		             THEN replace(cwd, '\', '/') END),
		       MIN(NULLIF(started_at, '')),
		       MAX(COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, '')))
		FROM sessions
		WHERE deleted_at IS NULL
		GROUP BY project
		ORDER BY project`
}

// BuildProjectInventoryRows groups raw project labels by opaque project key.
// Display-label sanitization is presentation-only: distinct absolute-path
// projects may both display as empty without losing either row or key.
func BuildProjectInventoryRows(
	agg map[string]ProjectInventoryAgg,
	rawProjects []string,
	projects map[string]export.ProjectMapEntry,
) ([]ProjectInventoryRow, int) {
	sort.Strings(rawProjects)

	byKey := map[string]*ProjectInventoryRow{}
	totalSessions := 0
	for _, project := range rawProjects {
		a := agg[project]
		totalSessions += a.Sessions
		label := export.SafeProjectDisplayLabel(project)
		projectKey := export.ProjectKeyForEntry(projects[project])
		row, ok := byKey[projectKey]
		if !ok {
			row = &ProjectInventoryRow{
				Label:      label,
				ProjectKey: projectKey,
			}
			byKey[projectKey] = row
		} else if row.Label == "" && label != "" {
			row.Label = label
		}
		row.Sessions += a.Sessions
		row.Machines += a.Machines
		row.Agents += a.Agents
		row.DistinctCwds += a.DistinctCwds
		row.FirstActivity = minTimePtr(row.FirstActivity, a.First)
		row.LastActivity = maxTimePtr(row.LastActivity, a.Last)
	}

	rowList := make([]ProjectInventoryRow, 0, len(byKey))
	for _, row := range byKey {
		rowList = append(rowList, *row)
	}
	sort.Slice(rowList, func(i, j int) bool {
		if rowList[i].Label != rowList[j].Label {
			return rowList[i].Label < rowList[j].Label
		}
		return rowList[i].ProjectKey < rowList[j].ProjectKey
	})
	return rowList, totalSessions
}

// projectInventoryGovernance loads every worktree mapping (enabled and
// disabled) plus the candidate session rows for machines with at least one
// enabled mapping, then runs the shared governed-session evaluator.
func (store *Project) projectInventoryGovernance(
	ctx context.Context,
) ([]db.WorktreeProjectMapping, GovernedEvaluation, error) {
	mappings, err := store.ListAllWorktreeProjectMappings(ctx)
	if err != nil {
		return nil, GovernedEvaluation{}, fmt.Errorf(
			"listing worktree mappings for project inventory: %w", err)
	}
	archiveID, err := store.GetArchiveID(ctx)
	if err != nil {
		return nil, GovernedEvaluation{}, fmt.Errorf(
			"resolving archive id for project inventory: %w", err)
	}

	mappings = store.MergeConfiguredWorktreeMappings("", mappings)
	machines := governedCandidateMachines(mappings)
	candidates, err := store.projectInventoryCandidateRows(ctx, archiveID, machines)
	if err != nil {
		return nil, GovernedEvaluation{}, err
	}

	eval := EvaluateGovernedSessions(
		[]ArchiveMappings{{SourceArchiveID: archiveID, Mappings: mappings}},
		candidates,
	)
	return mappings, eval, nil
}

// governedCandidateMachines returns the set of machines carrying at least
// one enabled worktree mapping. Only these machines' sessions are fetched
// as governed-evaluation candidates; a machine whose mappings are all
// disabled (or that has no mapping at all) contributes no candidate rows,
// regardless of its session count.
func governedCandidateMachines(
	mappings []db.WorktreeProjectMapping,
) map[string]struct{} {
	machines := map[string]struct{}{}
	for _, m := range mappings {
		if m.Enabled {
			machines[m.Machine] = struct{}{}
		}
	}
	return machines
}

// projectInventoryCandidateRows returns the prefiltered session rows the
// evaluator needs: every visible session on a machine with at least one
// enabled worktree mapping. SourceArchiveID is set to the local archive ID
// for every row, matching the ArchiveMappings entry built by the caller.
func (store *Project) projectInventoryCandidateRows(
	ctx context.Context, archiveID string, machines map[string]struct{},
) ([]MappingEvaluationRow, error) {
	if len(machines) == 0 {
		return nil, nil
	}
	machineList := db.SortedKeys(machines)
	query, args := projectInventoryCandidateQuery(machineList)
	rows, err := store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf(
			"querying project inventory candidate sessions: %w", err)
	}
	defer rows.Close()

	var out []MappingEvaluationRow
	for rows.Next() {
		var row MappingEvaluationRow
		if err := rows.Scan(
			&row.SessionID, &row.Machine, &row.Project, &row.Cwd, &row.FilePath,
			&row.ProjectAssigned,
		); err != nil {
			return nil, fmt.Errorf(
				"scanning project inventory candidate session: %w", err)
		}
		row.SourceArchiveID = archiveID
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf(
			"iterating project inventory candidate sessions: %w", err)
	}
	return out, nil
}

// projectInventoryCandidateQuery returns the candidate-row SQL and its bind
// args for the given machine list. Factored out so tests can EXPLAIN QUERY
// PLAN it directly and assert it uses the sessions machine index.
func projectInventoryCandidateQuery(machineList []string) (string, []any) {
	placeholders := make([]string, len(machineList))
	args := make([]any, len(machineList))
	for i, m := range machineList {
		placeholders[i] = "?"
		args[i] = m
	}
	query := `
		SELECT id, machine, project, cwd, COALESCE(file_path, ''),
			EXISTS (
				SELECT 1 FROM session_project_assignments spa
				WHERE spa.session_id = sessions.id
			)
		FROM sessions
		WHERE deleted_at IS NULL
		  AND machine IN (` + strings.Join(placeholders, ",") + `)`
	return query, args
}

// AnnotateProjectInventoryRows sets EnabledRulesTargeting and
// RecordedAsOriginal on rows in place, keyed by opaque project identity.
//
// Static attribution counts every enabled explicit-layout rule whose
// target project resolves to a row's key, regardless of whether
// that rule currently governs any session. Dynamic attribution adds, per
// project key, the number of distinct dynamic rules the evaluator
// found currently resolving at least one row to it (eval.DynamicLabelRules).
// RecordedAsOriginal scans every mapping, including disabled ones, since
// original_project is the historical display label the user renamed away
// from. A duplicate display label is intentionally left unattributed because
// the historical field cannot identify which opaque project it represented.
func AnnotateProjectInventoryRows(
	rows []ProjectInventoryRow,
	mappings []db.WorktreeProjectMapping,
	eval GovernedEvaluation,
	projects map[string]export.ProjectMapEntry,
) {
	byKey := make(map[string]*ProjectInventoryRow, len(rows))
	byLabel := make(map[string][]*ProjectInventoryRow, len(rows))
	for i := range rows {
		row := &rows[i]
		byKey[row.ProjectKey] = row
		byLabel[row.Label] = append(byLabel[row.Label], row)
	}
	rowForProject := func(project string) *ProjectInventoryRow {
		key := export.ProjectKeyForEntry(projects[project])
		return byKey[key]
	}

	for _, m := range mappings {
		if m.Enabled && !isDynamicWorktreeLayout(m.Layout) && m.Project != "" {
			if row := rowForProject(m.Project); row != nil {
				row.EnabledRulesTargeting++
			}
		}
		if m.OriginalProject != "" {
			if matches := byLabel[m.OriginalProject]; len(matches) == 1 {
				matches[0].RecordedAsOriginal = true
			}
		}
	}
	for project, rules := range eval.DynamicLabelRules {
		if row := rowForProject(project); row != nil {
			row.EnabledRulesTargeting += len(rules)
		}
	}
}

// minTimePtr returns the earlier of a and b, treating nil as "no bound".
func minTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.Before(*a) {
		return b
	}
	return a
}

// maxTimePtr returns the later of a and b, treating nil as "no bound".
func maxTimePtr(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if b.After(*a) {
		return b
	}
	return a
}
