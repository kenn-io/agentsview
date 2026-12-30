package usagedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

// seedBranchUsageFixture seeds "" and "unknown" as distinct branch buckets.
// Shared by TestGetDailyUsageBranchBreakdowns and TestGetDailyUsageGitBranchFilter
// so it only needs updating in one place.
func seedBranchUsageFixture(t *testing.T, d *Usage) {
	t.Helper()
	seed := []struct {
		id, project, branch string
		input, output       int
	}{
		{"a", "proj-a", "main", 100, 10},
		{"b", "proj-a", "feature-x", 200, 20},
		{"c", "proj-b", "main", 300, 30},
		{"d", "proj-a", "", 400, 40},
		{"e", "proj-a", "unknown", 500, 50},
	}
	for _, s := range seed {
		input, output := s.input, s.output
		coretest.InsertSession(t, d.DB, s.id, s.project, func(sess *db.Session) {
			sess.GitBranch = s.branch
			sess.StartedAt = new("2026-05-14T10:00:00Z")
			sess.UserMessageCount = 2
		})
		require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), s.id, []db.UsageEvent{{
			SessionID:    s.id,
			Source:       "session",
			Model:        "gpt-5.4",
			InputTokens:  input,
			OutputTokens: output,
			DedupKey:     s.id + "-key",
		}}), "replace usage event for %s", s.id)
	}
}

func TestSanitizeDailyUsageProjectLabelsKeepsBranchIdentity(t *testing.T) {
	t.Parallel()
	first := "/Users/example/one/private/repo"
	second := "/Users/example/two/private/repo"
	result := DailyUsageResult{Daily: []DailyUsageEntry{{
		BranchBreakdowns: []BranchBreakdown{
			{Project: first, Branch: "main", Cost: money.MustParseDollars("1")},
			{Project: second, Branch: "main", Cost: money.MustParseDollars("2")},
		},
	}}}
	projects := map[string]export.ProjectMapEntry{
		first:  {ProjectKey: "pl1:sha256:first"},
		second: {ProjectKey: "pl1:sha256:second"},
	}

	SanitizeDailyUsageProjectLabelsWithCatalog(&result, projects)

	require.Len(t, result.Daily, 1)
	require.Len(t, result.Daily[0].BranchBreakdowns, 2)
	assert.Equal(t, "pl1:sha256:first", result.Daily[0].BranchBreakdowns[0].ProjectKey)
	assert.Equal(t, "pl1:sha256:second", result.Daily[0].BranchBreakdowns[1].ProjectKey)
	assert.Empty(t, result.Daily[0].BranchBreakdowns[0].Project)
	assert.Empty(t, result.Daily[0].BranchBreakdowns[1].Project)
}

func TestGetDailyUsageBranchBreakdowns(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedBranchUsageFixture(t, d)

	withoutBranches, err := d.GetDailyUsage(ctx, UsageFilter{
		From:       "2026-05-14",
		To:         "2026-05-14",
		Breakdowns: true,
	})
	require.NoError(t, err, "GetDailyUsage without branch breakdowns")
	require.Len(t, withoutBranches.Daily, 1, "one day")
	assert.Empty(t, withoutBranches.Daily[0].BranchBreakdowns)
	assert.NotEmpty(t, withoutBranches.Daily[0].ProjectBreakdowns)

	daily, err := d.GetDailyUsage(ctx, UsageFilter{
		From:             "2026-05-14",
		To:               "2026-05-14",
		Breakdowns:       true,
		BranchBreakdowns: true,
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, daily.Daily, 1, "one day")
	assert.Equal(t, withoutBranches.Totals, daily.Totals)

	byKey := map[db.BranchInfo]BranchBreakdown{}
	for _, b := range daily.Daily[0].BranchBreakdowns {
		byKey[db.BranchInfo{Project: b.Project, Branch: b.Branch}] = b
	}
	require.Len(t, byKey, 5, "one bucket per distinct (project, branch)")
	assert.Equal(t, 100, byKey[db.BranchInfo{Project: "proj-a", Branch: "main"}].InputTokens)
	assert.Equal(t, 200, byKey[db.BranchInfo{Project: "proj-a", Branch: "feature-x"}].InputTokens)
	assert.Equal(t, 300, byKey[db.BranchInfo{Project: "proj-b", Branch: "main"}].InputTokens)
	assert.Equal(t, 400, byKey[db.BranchInfo{Project: "proj-a", Branch: ""}].InputTokens)
	assert.Equal(t, 500, byKey[db.BranchInfo{Project: "proj-a", Branch: "unknown"}].InputTokens)
}

func TestGetDailyUsageGitBranchFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedBranchUsageFixture(t, d)

	daily, err := d.GetDailyUsage(ctx, UsageFilter{
		From:      "2026-05-14",
		To:        "2026-05-14",
		GitBranch: db.EncodeBranchFilterToken("proj-a", "main"),
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, daily.Daily, 1, "one day")
	assert.Equal(t, 100, daily.Daily[0].InputTokens,
		"usage filter uses scoped (project, branch), not branch name alone")
}

// API contract: a git_branch value whose tokens all lack the pair
// separator decodes to an empty pair set and fails closed to zero rows.
// The frontend relies on this by sending a deliberately separator-less
// token when the sidebar branch filter and the usage page's local
// selection have no overlap, so the disjoint filters must yield an
// empty result rather than an error or unfiltered totals.
func TestGetDailyUsageMalformedGitBranchTokenFailsClosed(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedBranchUsageFixture(t, d)

	daily, err := d.GetDailyUsage(ctx, UsageFilter{
		From:      "2026-05-14",
		To:        "2026-05-14",
		GitBranch: db.NoBranchMatchToken,
	})
	require.NoError(t, err, "GetDailyUsage")
	assert.Empty(t, daily.Daily,
		"separator-less branch token must fail closed, not broaden")
	assert.Zero(t, daily.Totals.InputTokens)
	assert.Zero(t, daily.Totals.TotalCost)
}
