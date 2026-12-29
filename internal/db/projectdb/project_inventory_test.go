package projectdb

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestGetProjectInventoryAggregates(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "alpha-1", "alpha", func(s *db.Session) {
		s.Machine = "m1"
		s.Agent = "claude"
		s.Cwd = "/w/a"
		s.StartedAt = coretest.Ptr("2024-01-01T00:00:00Z")
		s.EndedAt = coretest.Ptr("2024-01-01T02:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "alpha-2", "alpha", func(s *db.Session) {
		s.Machine = "m2"
		s.Agent = "codex"
		s.Cwd = "/w/a"
		s.StartedAt = coretest.Ptr("2024-01-05T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "alpha-3", "alpha", func(s *db.Session) {
		s.Machine = "m1"
		s.Agent = "claude"
		s.Cwd = ""
		s.StartedAt = coretest.Ptr("2023-12-25T00:00:00Z")
		s.EndedAt = coretest.Ptr("2024-01-10T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "alpha-trashed", "alpha", func(s *db.Session) {
		s.Machine = "m9"
		s.Agent = "trashed-agent"
		s.Cwd = "/w/trash"
		s.StartedAt = coretest.Ptr("2020-01-01T00:00:00Z")
		s.EndedAt = coretest.Ptr("2020-01-02T00:00:00Z")
	})
	require.NoError(t, d.SoftDeleteSession(ctx, "alpha-trashed"))

	coretest.InsertSession(t, d.DB, "beta-1", "beta", func(s *db.Session) {
		s.Machine = "m3"
		s.Agent = "gemini"
		s.Cwd = "/w/b"
		s.StartedAt = coretest.Ptr("2024-02-01T00:00:00Z")
	})

	inv, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)

	require.Len(t, inv.Projects, 2)
	assert.Equal(t, 2, inv.TotalProjects)
	assert.Equal(t, 4, inv.TotalSessions)
	assert.Equal(t, 0, inv.GovernedSessions)

	// Row ordering must be deterministic, sorted by label.
	assert.Equal(t, "alpha", inv.Projects[0].Label)
	assert.Equal(t, "beta", inv.Projects[1].Label)

	alpha := inv.Projects[0]
	assert.Equal(t, 3, alpha.Sessions, "trashed session excluded")
	assert.Equal(t, 2, alpha.Machines)
	assert.Equal(t, 2, alpha.Agents)
	assert.Equal(t, 1, alpha.DistinctCwds, "empty cwd not counted, duplicate collapses")
	require.NotNil(t, alpha.FirstActivity)
	require.NotNil(t, alpha.LastActivity)
	assert.Equal(t, "2023-12-25T00:00:00Z", alpha.FirstActivity.UTC().Format(time.RFC3339))
	assert.Equal(t, "2024-01-10T00:00:00Z", alpha.LastActivity.UTC().Format(time.RFC3339))
	assert.Equal(t, 0, alpha.EnabledRulesTargeting)
	assert.False(t, alpha.RecordedAsOriginal)

	beta := inv.Projects[1]
	assert.Equal(t, 1, beta.Sessions)
	assert.Equal(t, 1, beta.Machines)
	assert.Equal(t, 1, beta.Agents)
	assert.Equal(t, 1, beta.DistinctCwds)
	require.NotNil(t, beta.FirstActivity)
	require.NotNil(t, beta.LastActivity)
	assert.Equal(t, *beta.FirstActivity, *beta.LastActivity,
		"LastActivity falls back to started_at when ended_at is unset")

	projects, err := d.BuildProjectIdentityMap(ctx, []string{"alpha", "beta"})
	require.NoError(t, err)
	assert.NotEmpty(t, alpha.ProjectKey)
	assert.Equal(t, export.ProjectKeyForEntry(projects["alpha"]), alpha.ProjectKey)
	assert.NotEmpty(t, beta.ProjectKey)
	assert.Equal(t, export.ProjectKeyForEntry(projects["beta"]), beta.ProjectKey)
}

func TestProjectDateFilterScopesInventoryAndFolders(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, fixture := range []struct{ id, project, cwd, start, end string }{
		{"august", "alpha", "/work/august", "2026-08-15T12:00:00Z", "2026-08-15T13:00:00Z"},
		{"september", "alpha", "/work/september", "2026-09-01T00:00:00Z", "2026-09-01T01:00:00Z"},
		{"overlap", "beta", "/other/overlap", "2026-07-31T23:00:00Z", "2026-08-01T01:00:00Z"},
		{"july", "old", "/old/july", "2026-07-01T00:00:00Z", "2026-07-01T01:00:00Z"},
	} {
		coretest.InsertSession(t, d.DB, fixture.id, fixture.project, func(s *db.Session) {
			s.Cwd = fixture.cwd
			s.StartedAt = &fixture.start
			s.EndedAt = &fixture.end
		})
	}
	filter := ProjectDateFilter{DateFrom: "2026-08-01", DateTo: "2026-08-31", Timezone: "UTC"}
	inv, err := d.GetProjectInventory(ctx, filter)
	require.NoError(t, err)
	require.Len(t, inv.Projects, 2)
	assert.Equal(t, 2, inv.TotalSessions)
	assert.Equal(t, "alpha", inv.Projects[0].Label)
	assert.Equal(t, 1, inv.Projects[0].Sessions)
	assert.Equal(t, "beta", inv.Projects[1].Label)
	candidates, err := d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: "alpha", ProjectKey: inv.Projects[0].ProjectKey, ProjectDateFilter: filter,
	})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, "/work/august", candidates[0].SuggestedPrefix)
	assert.Equal(t, 1, candidates[0].ContributingSessions)
	all, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)
	assert.Equal(t, 4, all.TotalSessions)
}

func TestGetProjectInventoryKeepsSanitizedLabelCollisionsDistinct(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "private-a-1", "/private/repos/alpha")
	coretest.InsertSession(t, d.DB, "private-b-1", "/private/repos/beta")
	coretest.InsertSession(t, d.DB, "private-b-2", "/private/repos/beta")

	inv, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)
	require.Len(t, inv.Projects, 2)
	assert.Equal(t, 2, inv.TotalProjects)
	assert.Equal(t, 3, inv.TotalSessions)

	keys := map[string]struct{}{}
	counts := make([]int, 0, len(inv.Projects))
	for _, row := range inv.Projects {
		assert.Empty(t, row.Label)
		assert.NotEmpty(t, row.ProjectKey)
		keys[row.ProjectKey] = struct{}{}
		counts = append(counts, row.Sessions)
	}
	assert.Len(t, keys, 2, "each private-path project keeps its deep-link key")
	sort.Ints(counts)
	assert.Equal(t, []int{1, 2}, counts)
}

func TestGetProjectInventoryIgnoresEmptyTimestampStrings(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "legacy-1", "alpha", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2024-01-05T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "legacy-2", "alpha")
	// Legacy rows can hold '' instead of NULL in the TEXT timestamp
	// columns; an empty string sorts before every real timestamp and would
	// corrupt MIN(started_at) without the NULLIF guard.
	_, err := d.Writer().Exec(ctx,
		`UPDATE sessions SET started_at = '', ended_at = '' WHERE id = 'legacy-2'`)
	require.NoError(t, err)

	inv, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)

	require.Len(t, inv.Projects, 1)
	row := inv.Projects[0]
	require.NotNil(t, row.FirstActivity,
		"'' started_at must not shadow the real first activity")
	assert.Equal(t, "2024-01-05T00:00:00Z",
		row.FirstActivity.UTC().Format(time.RFC3339))
	require.NotNil(t, row.LastActivity)
	assert.Equal(t, "2024-01-05T00:00:00Z",
		row.LastActivity.UTC().Format(time.RFC3339))
}

func TestGetProjectInventoryCwdNormalization(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "win-1", "winproj", func(s *db.Session) {
		s.Cwd = `C:\w\repo`
		s.StartedAt = coretest.Ptr("2024-01-01T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "win-2", "winproj", func(s *db.Session) {
		s.Cwd = `C:/w/repo`
		s.StartedAt = coretest.Ptr("2024-01-02T00:00:00Z")
	})

	inv, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)

	require.Len(t, inv.Projects, 1)
	assert.Equal(t, 2, inv.Projects[0].Sessions)
	assert.Equal(t, 1, inv.Projects[0].DistinctCwds,
		"backslash and forward-slash cwds normalize to the same path")
}

func TestGetProjectInventoryAnnotations(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "alpha-1", "alpha", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2024-01-01T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "beta-1", "beta", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2024-01-01T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "gamma-1", "gamma", func(s *db.Session) {
		s.StartedAt = coretest.Ptr("2024-01-01T00:00:00Z")
	})

	// Enabled explicit rule targeting "alpha" whose machine has no
	// sessions at all, so it contributes zero governed sessions but must
	// still count as static attribution.
	_, err := d.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine:    "empty-host",
		PathPrefix: "/unused/prefix",
		Layout:     db.WorktreeMappingLayoutExplicit,
		Project:    "alpha",
		Enabled:    true,
	})
	require.NoError(t, err)

	// Disabled rule recording original_project "beta": must set
	// RecordedAsOriginal but must NOT contribute to EnabledRulesTargeting.
	_, err = d.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine:         "disabled-host",
		PathPrefix:      "/unused/other",
		Layout:          db.WorktreeMappingLayoutExplicit,
		Project:         "beta",
		OriginalProject: "beta",
		Enabled:         false,
	})
	require.NoError(t, err)

	// Enabled repo_dot_worktrees rule that dynamically resolves one
	// visible session's cwd to project "gamma".
	repoRoot := t.TempDir()
	_, err = d.CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine:    "dyn-host",
		PathPrefix: repoRoot,
		Layout:     WorktreeMappingLayoutRepoDotWorktrees,
		Enabled:    true,
	})
	require.NoError(t, err)

	coretest.InsertSession(t, d.DB, "gamma-dynamic", "misc", func(s *db.Session) {
		s.Machine = "dyn-host"
		s.Cwd = repoRoot + "/gamma.worktrees/branch1"
		s.StartedAt = coretest.Ptr("2024-01-02T00:00:00Z")
	})

	inv, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err)

	byLabel := map[string]ProjectInventoryRow{}
	for _, row := range inv.Projects {
		byLabel[row.Label] = row
	}

	require.Contains(t, byLabel, "alpha")
	assert.Equal(t, 1, byLabel["alpha"].EnabledRulesTargeting,
		"static attribution counts even with zero governed sessions")
	assert.False(t, byLabel["alpha"].RecordedAsOriginal)

	require.Contains(t, byLabel, "beta")
	assert.True(t, byLabel["beta"].RecordedAsOriginal)
	assert.Equal(t, 0, byLabel["beta"].EnabledRulesTargeting,
		"disabled rule's target must not count toward enabled attribution")

	require.Contains(t, byLabel, "gamma")
	assert.Equal(t, 1, byLabel["gamma"].EnabledRulesTargeting,
		"dynamic attribution from a resolving repo_dot_worktrees rule")

	assert.Equal(t, 1, inv.GovernedSessions)
}

// TestProjectInventorySingleAggregationPass is a cardinality-scaling
// regression on the inventory read path's SQL shape: the aggregation query
// must do a single sessions scan (no correlated subquery re-scanning
// sessions per output row), and the governed-evaluation candidate query
// must use the sessions machine index rather than a full table scan.
func TestGetProjectInventoryManyDistinctProjects(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	// Exceed the forced bind-variable limit (999) with distinct visible
	// project labels: the inventory feeds every raw label to
	// BuildProjectIdentityMap at once, so the identity-observation lookup
	// must chunk its IN list instead of binding one variable per label.
	const projectCount = 1200
	seedDistinctProjectSessions(t, d, projectCount)
	coretest.ForceReaderVarLimit(t, d.DB, 999)

	inv, err := d.GetProjectInventory(ctx, ProjectDateFilter{})
	require.NoError(t, err,
		"inventory must not expand one bind variable per distinct project")
	assert.Equal(t, projectCount, inv.TotalProjects)
	assert.Equal(t, projectCount, inv.TotalSessions)
	assert.Len(t, inv.Projects, projectCount)
}

func TestProjectInventorySingleAggregationPass(t *testing.T) {
	t.Run("aggregation query is a single sessions scan", func(t *testing.T) {
		d := testDB(t)
		rows, err := d.Reader().Query(t.Context(),
			"EXPLAIN QUERY PLAN "+projectInventoryAggregateQuery(),
		)
		require.NoError(t, err)
		defer rows.Close()

		details := coretest.ExplainQueryPlanDetails(t, rows)
		sessionsScans := 0
		for _, detail := range details {
			if strings.Contains(detail, "sessions") {
				sessionsScans++
			}
		}
		assert.Equal(t, 1, sessionsScans,
			"aggregation must scan sessions exactly once, got plan: %s",
			strings.Join(details, "; "))
	})

	t.Run("candidate query uses the sessions machine index", func(t *testing.T) {
		d := testDB(t)
		query, args := projectInventoryCandidateQuery([]string{"ws"})
		rows, err := d.Reader().Query(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		defer rows.Close()

		details := coretest.ExplainQueryPlanDetails(t, rows)
		assert.Contains(t, strings.Join(details, "\n"), "idx_sessions_machine",
			"candidate fetch must use the sessions machine index, not a full scan")
	})
}
