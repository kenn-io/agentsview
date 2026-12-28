package exportdb

import (
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestUsageCounterReadsMatchWhilePending(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "proj", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = coretest.Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = coretest.Ptr("2026-06-16T10:02:00Z")
		s.UserMessageCount = 1
	})
	first := coretest.AsstMsg("s", 0, "first")
	first.Timestamp = "2026-06-16T10:00:30Z"
	first.Model = "claude-sonnet-4-20250514"
	first.ClaudeMessageID, first.ClaudeRequestID = "message", "request"
	first.TokenUsage = jsontext.Value(`{"input_tokens":20,"output_tokens":12,"server_tool_use":{"web_search_requests":2}}`)
	second := coretest.AsstMsg("s", 1, "second")
	second.Timestamp = "2026-06-16T10:01:00Z"
	second.Model = first.Model
	second.ClaudeMessageID, second.ClaudeRequestID = first.ClaudeMessageID, first.ClaudeRequestID
	second.TokenUsage = jsontext.Value(`{"output_tokens":7,"server_tool_use":{"web_search_requests":3}}`)
	coretest.InsertMessages(t, d.DB, first, second)
	wantLegacy, err := d.GetDailyUsageLegacy(t.Context(), usagedb.UsageFilter{})
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0, usage_web_search_requests=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return db.SetUsageCounterFillVersion(t.Context(), tx, true) }))
	date := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
	capture := func() (any, any, any, any, any) {
		all, err := d.GetDailyUsageUncached(t.Context(), usagedb.UsageFilter{})
		require.NoError(t, err)
		bounded, err := d.GetDailyUsageUncached(t.Context(), usagedb.UsageFilter{From: "2026-06-16", To: "2026-06-16"})
		require.NoError(t, err)
		rows, err := d.GetSessionUsageRows(t.Context(), []string{"s"})
		require.NoError(t, err)
		report, err := d.BuildActivityReportArtifacts(t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, coretest.DayQuery(t, "2026-06-16", "UTC"), nil)
		require.NoError(t, err)
		day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(48 * time.Hour)})
		require.NoError(t, err)
		return all, bounded, rows, report, day
	}
	a, b, c, report, day := capture()
	assert.Equal(t, 12, a.(usagedb.DailyUsageResult).Totals.OutputTokens)
	legacy, err := d.GetDailyUsageLegacy(t.Context(), usagedb.UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, 12, legacy.Totals.OutputTokens)
	assert.Equal(t, wantLegacy.Totals.TotalCost, legacy.Totals.TotalCost)
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	a2, b2, c2, report2, day2 := capture()
	assert.Equal(t, a, a2)
	assert.Equal(t, b, b2)
	assert.Equal(t, c, c2)
	assert.Equal(t, report, report2)
	assert.Equal(t, day, day2)
}
