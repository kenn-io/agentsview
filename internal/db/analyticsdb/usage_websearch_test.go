package analyticsdb

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
)

func TestPositUsagePremiumLeavesWebSearchFeeUnadjusted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(
		t, d.DB, d, "claude-websearch-test", 2, "posit-assistant")

	usage, err := d.GetSessionUsage(ctx, "sess-ws", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.Len(t, usage.Breakdown, 2)
	assert.Equal(t, money.MustParseDollars("0.68"), usage.Cost)
	assert.Equal(t, money.MustParseDollars("0.35"), usage.Breakdown[0].Cost)
	assert.Equal(t, money.MustParseDollars("0.33"), usage.Breakdown[1].Cost)

	daily, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-07-01", To: "2026-07-31", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.68"), daily.Totals.TotalCost)

	report, err := d.GetActivityReport(ctx,
		db.AnalyticsFilter{Timezone: "UTC"}, coretest.DayQuery(t, "2026-07-30", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.68"), report.Totals.Cost)
	t.Logf("observed Posit model cost: $%.6f at 11/10=1.1; fixed fee remains $0.02",
		float64(usage.Breakdown[0].Cost.Microdollars)/1_000_000)
}

func TestAsymmetricClaudeSnapshotsPreserveWebSearchFee(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 2, "claude")
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "sess-ws", Ordinal: 2,
		Role:      "assistant",
		Timestamp: "2026-07-30T10:03:00Z",
		Model:     "claude-websearch-test",
		TokenUsage: jsontext.Value(
			`{"input_tokens":100000,"output_tokens":200000,` +
				`"server_tool_use":{"web_search_requests":0}}`),
		OutputTokens:    200000,
		HasOutputTokens: true,
		ClaudeMessageID: "msg_ws_1",
		ClaudeRequestID: "req_ws_1",
	})

	usage, err := d.GetSessionUsage(ctx, "sess-ws", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, money.MustParseDollars("0.82"), usage.Cost)
	require.Len(t, usage.Breakdown, 2)
	assert.Equal(t, 2, usage.Breakdown[1].WebSearchRequests)
	assert.Equal(t, money.MustParseDollars("0.52"),
		usage.Breakdown[1].Cost)

	daily, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{
		From: "2026-07-30", To: "2026-07-30", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.82"),
		daily.Totals.TotalCost)

	report, err := d.GetActivityReport(ctx,
		db.AnalyticsFilter{Timezone: "UTC"},
		coretest.DayQuery(t, "2026-07-30", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.82"), report.Totals.Cost)

	rowSet, err := d.GetSessionUsageRows(ctx, []string{"sess-ws"})
	require.NoError(t, err)
	require.Len(t, rowSet.Rows, 2)
	assert.Equal(t, 2, rowSet.Rows[1].WebSearchRequests)
	assert.Equal(t, money.MustParseDollars("0.52"), rowSet.Rows[1].Cost)
}

func TestActivityReportBillsWebSearchRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 2, "claude")

	report, err := d.GetActivityReport(ctx,
		db.AnalyticsFilter{Timezone: "UTC"},
		coretest.DayQuery(t, "2026-07-30", "UTC"))
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.62"),
		report.Totals.Cost)
}

func TestSessionUsageRowsCarryWebSearchRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 2, "claude")

	rowSet, err := d.GetSessionUsageRows(ctx, []string{"sess-ws"})
	require.NoError(t, err)
	rows := rowSet.Rows
	require.Len(t, rows, 2)
	assert.Equal(t, 2, rows[0].WebSearchRequests)
	assert.Equal(t, money.MustParseDollars("0.32"), rows[0].Cost)
	assert.Zero(t, rows[1].WebSearchRequests)
	assert.Equal(t, money.MustParseDollars("0.30"), rows[1].Cost)
}
