package exportdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestAccountUsageEventsKeepAgentsDatesAndReportedZero(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	events := []db.CursorUsageEvent{
		{Agent: "grok", OccurredAt: "2026-11-05T00:30:00Z", Model: "", InputTokens: 12, CacheReadTokens: 128, OutputTokens: 7, DedupKey: "xai:item-a"},
		{Agent: "grok-bot", OccurredAt: "2026-11-04T13:00:00Z", Model: "", InputTokens: 11, CacheWriteTokens: 32, CacheReadTokens: 64, OutputTokens: 5, DedupKey: "xai:item-b"},
		{OccurredAt: "2026-11-04T13:00:00Z", Model: "grok-4.7-build", InputTokens: 9, OutputTokens: 3, DedupKey: "cursor:item-c"},
	}
	require.NoError(t, d.InsertCursorUsageEvents(ctx, events))
	require.NoError(t, d.InsertCursorUsageEvents(ctx, events))
	stored, err := d.GetCursorUsageEvents(ctx, 0)
	require.NoError(t, err)
	require.Len(t, stored, 3, "reimport must not duplicate billing items")
	stats, err := d.GetStats(ctx, false, false)
	require.NoError(t, err)
	assert.Nil(t, stats.EarliestSession)
	require.NotNil(t, stats.EarliestAccountUsage)
	assert.Equal(t, "2026-11-04T13:00:00Z", *stats.EarliestAccountUsage)
	for _, tc := range []struct {
		agent                    string
		input, output, cacheRead int
	}{
		{"grok", 12, 7, 128}, {"grok-bot", 11, 5, 64}, {"cursor", 9, 3, 0},
	} {
		result, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "America/New_York", Agent: tc.agent, Breakdowns: true})
		require.NoError(t, err)
		require.Len(t, result.Daily, 1, tc.agent)
		assert.Equal(t, tc.input, result.Daily[0].InputTokens)
		assert.Equal(t, tc.output, result.Daily[0].OutputTokens)
		assert.Equal(t, tc.cacheRead, result.Daily[0].CacheReadTokens)
		assert.Zero(t, result.Daily[0].TotalCost.Microdollars)
		require.Len(t, result.Daily[0].AgentBreakdowns, 1)
		assert.Equal(t, tc.agent, result.Daily[0].AgentBreakdowns[0].Agent)
		assert.Zero(t, result.SessionCounts.Total)
		assert.Empty(t, result.Projects)
	}
	result, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "America/New_York", ExcludeAgent: "grok-bot"})
	require.NoError(t, err)
	require.Len(t, result.Daily, 1)
	assert.Equal(t, 21, result.Daily[0].InputTokens)
	result, err = d.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "America/New_York", Agent: "grok, grok-bot", Breakdowns: true})
	require.NoError(t, err)
	require.Len(t, result.Daily, 1)
	assert.Len(t, result.Daily[0].AgentBreakdowns, 2, "unknown models from different products must not merge their agents")
	assert.Equal(t, 23, result.Daily[0].InputTokens)
	assert.Equal(t, 32, result.Daily[0].CacheCreationTokens)
	day, err := d.ExportReportingDay(ctx, ReportingExportOptions{
		Date: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC),
		Now:  time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	assert.EqualValues(t, 12, day.Hours[0].Usage.Totals.InputTokens)
	require.Len(t, day.Hours[0].Usage.ByAgent, 1)
	assert.Equal(t, "grok", day.Hours[0].Usage.ByAgent[0].Key)
}
