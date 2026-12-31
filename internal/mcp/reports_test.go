package mcp

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
)

// seedReportSessions stores n sessions on 2024-06-01, session i lasting
// i+1 minutes, each with one Bash call. Session s0 has tool failures.
func seedReportSessions(t *testing.T, d *archivedb.DB, n int) {
	t.Helper()
	for i := range n {
		id := fmt.Sprintf("s%d", i)
		start := time.Date(2024, 6, 1, 10, 0, 0, 0, time.UTC)
		end := start.Add(time.Duration(i+1) * time.Minute)
		dbtest.SeedSession(t, d, id, "proj", func(s *db.Session) {
			s.StartedAt = new(start.Format(time.RFC3339))
			s.EndedAt = new(end.Format(time.RFC3339))
			s.MessageCount = 2
			s.UserMessageCount = 2
		})
		user := dbtest.UserMsg(id, 0, "go")
		user.Timestamp = start.Format(time.RFC3339)
		reply := toolCallMsg(id, 1, db.ToolCall{ToolName: "Bash", Category: "Bash"})
		reply.Timestamp = end.Format(time.RFC3339)
		dbtest.SeedMessages(t, d, user, reply)
	}
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "s0",
		db.SessionSignalUpdate{ToolFailureSignalCount: 2}))
}

func newReportClient(t *testing.T, n int) *mcp.ClientSession {
	t.Helper()
	d := dbtest.OpenTestDB(t)
	seedReportSessions(t, d, n)
	return newReportClientForDB(t, d)
}

func newReportClientForDB(t *testing.T, d *archivedb.DB) *mcp.ClientSession {
	t.Helper()
	srv := newServer(ServeOptions{Service: service.NewDirectBackend(d, nil), Now: func() time.Time { return fixedNow }})
	st, ct := newInMemoryPair(t, srv)
	t.Cleanup(func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	})
	return ct
}

func TestServer_ActivityReportPagesSessions(t *testing.T) {
	ct := newReportClient(t, 5)
	args := map[string]any{"preset": "day", "date": "2024-06-01", "timezone": "UTC", "sessions_limit": 2}
	res, err := ct.CallTool(t.Context(), callParams(ToolGetActivityReport, args))
	require.NoError(t, err)
	first := decodeStructured[activityReportOut](t, res)
	assert.Equal(t, 5, first.Totals.Sessions)
	assert.Equal(t, 5, first.SessionsTotal)
	require.Len(t, first.Sessions, 2)
	assert.Equal(t, "s4", first.Sessions[0].SessionID, "longest session first")
	require.NotNil(t, first.SessionsNextCursor)
	sessions := first.Sessions
	for next := first.SessionsNextCursor; next != nil; {
		args["sessions_cursor"] = *next
		res, err = ct.CallTool(t.Context(), callParams(ToolGetActivityReport, args))
		require.NoError(t, err)
		page := decodeStructured[activityReportOut](t, res)
		require.NotEmpty(t, page.Sessions)
		sessions = append(sessions, page.Sessions...)
		require.LessOrEqual(t, len(sessions), 5)
		next = page.SessionsNextCursor
	}
	require.Len(t, sessions, 5)
	for i, row := range sessions {
		assert.Equal(t, fmt.Sprintf("s%d", 4-i), row.SessionID)
	}

	res, err = ct.CallTool(t.Context(), callParams(ToolGetActivityReport, map[string]any{
		"preset": "day", "date": "2024-06-01", "sessions_sort": "title",
	}))
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

type activityReportService struct {
	service.SessionService
	report *activity.Report
	last   service.ActivityReportRequest
}

func (a *activityReportService) ActivityReport(
	_ context.Context, req service.ActivityReportRequest,
) (*activity.Report, error) {
	a.last = req
	return a.report, nil
}

func TestActivityReport_ForwardsSelectionAndSortsByCost(t *testing.T) {
	t.Parallel()
	minutes := 5.0
	svc := &activityReportService{report: &activity.Report{BySession: []activity.SessionRow{
		{SessionID: "cheap", AgentMinutes: &minutes},
		{SessionID: "pricey", Cost: money.Money{Microdollars: 900}},
	}}}
	ts := &toolset{svc: svc}
	_, out, err := ts.activityReport(t.Context(), nil, activityReportIn{
		Preset: "week", Date: "2024-06-03", Timezone: "Europe/Berlin",
		Project: "p", Agent: "codex", Machine: "m", Automation: "interactive",
		SessionsSort: "cost",
	})
	require.NoError(t, err)
	assert.Equal(t, service.ActivityReportRequest{
		Preset: "week", Date: "2024-06-03", Timezone: "Europe/Berlin",
		Project: "p", Agent: "codex", Machine: "m", Automation: "interactive",
	}, svc.last)
	require.Len(t, out.Sessions, 2)
	assert.Equal(t, "pricey", out.Sessions[0].SessionID)

	_, _, err = ts.activityReport(t.Context(), nil, activityReportIn{SessionsCursor: -1})
	require.Error(t, err)
}

func TestServer_ToolUsageAndQualitySignals(t *testing.T) {
	ct := newReportClient(t, 3)
	window := map[string]any{"from": "2024-06-01", "to": "2024-06-01", "timezone": "UTC"}

	res, err := ct.CallTool(t.Context(), callParams(ToolGetToolUsage, window))
	require.NoError(t, err)
	usage := decodeStructured[analyticsdb.ToolsAnalyticsResponse](t, res)
	assert.Equal(t, 3, usage.TotalCalls)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetQualitySignals, window))
	require.NoError(t, err)
	plain := decodeStructured[qualitySignalsOut](t, res)
	require.NotNil(t, plain.Signals)
	assert.Equal(t, 2, plain.Signals.ToolHealth.TotalFailureSignals)
	assert.Nil(t, plain.Examples)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetQualitySignals, map[string]any{
		"from": "2024-06-01", "to": "2024-06-01", "timezone": "UTC", "signal": "tool_failure_signals", "examples": 3,
	}))
	require.NoError(t, err)
	withExamples := decodeStructured[qualitySignalsOut](t, res)
	require.NotNil(t, withExamples.Examples)
	require.Len(t, withExamples.Examples.Sessions, 1)
	assert.Equal(t, "s0", withExamples.Examples.Sessions[0].SessionID)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetQualitySignals, map[string]any{"signal": "vibes"}))
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

func TestServer_SkillUsage(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	msg := toolCallMsg("session", 1, db.ToolCall{ToolName: "Skill", Category: "Skill", SkillName: "review"})
	dbtest.SeedSessionWithMessages(t, d, "session", "app", []db.Message{msg}, func(s *db.Session) { s.StartedAt = new(msg.Timestamp) })
	ct := newReportClientForDB(t, d)
	res, err := ct.CallTool(t.Context(), callParams(ToolGetSkillUsage, map[string]any{
		"from": "2024-06-01", "to": "2024-06-01", "timezone": "UTC", "project": "app", "include_one_shot": true, "granularity": "day",
	}))
	require.NoError(t, err)
	usage := decodeStructured[analyticsdb.SkillsAnalyticsResponse](t, res)
	assert.Equal(t, []analyticsdb.SkillTrendEntry{{Date: "2024-06-01", BySkill: map[string]int{"review": 1}}}, usage.Trend)
}

func TestServer_CommitLinks(t *testing.T) {
	const raw = "12345678-1234-4321-8765-123456789abc"
	const sha = "abc1234567890123456789012345678901234567"
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "codex:"+raw, "app", func(s *db.Session) { s.Agent = "codex" })
	_, err := d.StoreTrailerCommitLinks(t.Context(), "/work/app", "https://github.com/example/app.git", []gitlog.TrailerCommit{{
		SHA: sha, Branch: "main", Subject: "Fix parser", CommittedAt: "2024-06-01T10:00:00Z", Sessions: []string{"codex:" + raw},
	}})
	require.NoError(t, err)
	ct := newReportClientForDB(t, d)

	// A raw UUID resolves to the stored codex: session.
	res, err := ct.CallTool(t.Context(), callParams(ToolGetSessionCommits, map[string]any{"session_id": raw}))
	require.NoError(t, err)
	commits := decodeStructured[annotationdb.SessionCommitList](t, res).Commits
	require.Len(t, commits, 1)
	assert.Equal(t, sha, commits[0].SHA)
	res, err = ct.CallTool(t.Context(), callParams(ToolGetSessionCommits, map[string]any{"session_id": "missing"}))
	require.NoError(t, err)
	assert.True(t, res.IsError)

	// The origin reaches the archive: another repository matches nothing.
	res, err = ct.CallTool(t.Context(), callParams(ToolGetCommitSessions, map[string]any{
		"shas": []string{"abc1234"}, "origin": "github.com/example/other",
	}))
	require.NoError(t, err)
	assert.Equal(t, []annotationdb.CommitSessionMatch{{SHA: "abc1234", Links: []db.CommitLink{}}}, decodeStructured[annotationdb.CommitSessionList](t, res).Commits)
}

func TestServer_TermTrends(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	const start = "2024-06-03T09:00:00Z"
	dbtest.SeedSession(t, d, "s1", "proj", func(s *db.Session) {
		s.StartedAt = new(start)
		s.CreatedAt = start
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	user := dbtest.UserMsg("s1", 0, "a seam here")
	user.Timestamp = start
	reply := dbtest.AsstMsg("s1", 1, "two seams")
	reply.Timestamp = start
	dbtest.SeedMessages(t, d, user, reply)
	ct := newReportClientForDB(t, d)

	res, err := ct.CallTool(t.Context(), callParams(ToolGetTermTrends, map[string]any{
		"terms": []string{"seam"}, "from": "2024-06-01", "to": "2024-06-09", "granularity": "day",
	}))
	require.NoError(t, err)
	out := decodeStructured[analyticsdb.TrendsTermsResponse](t, res)
	assert.Equal(t, "day", out.Granularity)
	assert.Equal(t, 2, out.MessageCount)
	require.Len(t, out.Series, 1)
	assert.Equal(t, 2, out.Series[0].Total)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetTermTrends, map[string]any{
		"terms": []string{"seam"}, "granularity": "year",
	}))
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

func TestBlankTimezoneDefaultsToLocal(t *testing.T) {
	t.Setenv("TZ", "Pacific/Kiritimati")
	zone, err := toolTimezone(" ")
	require.NoError(t, err)
	assert.Equal(t, "Pacific/Kiritimati", zone)
}

func TestServer_LocalDateFilters(t *testing.T) {
	t.Setenv("TZ", "Pacific/Kiritimati")
	// June 1 at 10:00 UTC is midnight on June 2 locally.
	const day = "2024-06-02"
	d := localDateDB(t)
	ct := newReportClientForDB(t, d)

	window := map[string]any{"from": day, "to": day}
	for _, tc := range []struct {
		tool  string
		args  map[string]any
		count func(*testing.T, *mcp.CallToolResult) int
		want  int
	}{
		{ToolListSessions, map[string]any{"date_from": day, "date_to": day}, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return len(decodeStructured[listSessionsOut](t, r).Sessions)
		}, 1},
		{ToolSearchSessions, map[string]any{"date_from": day, "date_to": day, "query": "needle"}, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return len(decodeStructured[searchSessionsOut](t, r).Results)
		}, 1},
		{ToolSearchContent, map[string]any{"date_from": day, "date_to": day, "pattern": "needle"}, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return len(decodeStructured[searchContentOut](t, r).Matches)
		}, 1},
		{ToolGetUsageSummary, window, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return decodeStructured[service.UsageSummaryResult](t, r).Totals.InputTokens
		}, 42},
		{ToolCompareUsage, map[string]any{"from": day, "to": day, "dimension": "project", "left": "proj", "right": "other"}, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return decodeStructured[service.UsagePairwiseComparisonResponse](t, r).Left.InputTokens
		}, 42},
		{ToolGetToolUsage, window, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return decodeStructured[analyticsdb.ToolsAnalyticsResponse](t, r).TotalCalls
		}, 1},
		{ToolGetSkillUsage, window, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return decodeStructured[analyticsdb.SkillsAnalyticsResponse](t, r).TotalSkillCalls
		}, 1},
		{ToolGetQualitySignals, window, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return decodeStructured[qualitySignalsOut](t, r).Signals.ToolHealth.TotalFailureSignals
		}, 2},
		{ToolGetActivityReport, map[string]any{"preset": "day", "date": day}, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			return decodeStructured[activityReportOut](t, r).Totals.Sessions
		}, 1},
		{ToolGetTermTrends, map[string]any{"from": day, "to": day, "terms": []string{"needle"}}, func(t *testing.T, r *mcp.CallToolResult) int {
			t.Helper()
			out := decodeStructured[analyticsdb.TrendsTermsResponse](t, r)
			require.Len(t, out.Series, 1)
			return out.Series[0].Total
		}, 1},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			res, err := ct.CallTool(t.Context(), callParams(tc.tool, tc.args))
			require.NoError(t, err)
			assert.Equal(t, "Pacific/Kiritimati", decodeStructured[map[string]any](t, res)["timezone"])
			assert.Equal(t, tc.want, tc.count(t, res))
		})
	}

	res, err := ct.CallTool(t.Context(), callParams(ToolListSessions, map[string]any{"date_from": day, "date_to": day, "timezone": "UTC"}))
	require.NoError(t, err)
	out := decodeStructured[listSessionsOut](t, res)
	assert.Equal(t, "UTC", out.Timezone)
	assert.Empty(t, out.Sessions)
}

func TestExactLookupIgnoresTimezone(t *testing.T) {
	ct := newReportClient(t, 1)
	res, err := ct.CallTool(t.Context(), callParams(ToolSearchSessions, map[string]any{"session_id": "s0", "timezone": "Bad/Zone"}))
	require.NoError(t, err)
	require.NotContains(t, decodeStructured[map[string]any](t, res), "timezone")
	require.Equal(t, "s0", decodeStructured[searchSessionsOut](t, res).Results[0].SessionID)
}

func localDateDB(t *testing.T) *archivedb.DB {
	t.Helper()
	d := dbtest.OpenTestDB(t)
	reply := toolCallMsg("s0", 1, db.ToolCall{ToolName: "Skill", Category: "Skill", SkillName: "review"})
	reply.Model = "claude-sonnet-4-20250514"
	reply.TokenUsage = []byte(`{"input_tokens":42}`)
	user := dbtest.UserMsg("s0", 0, "needle")
	user.Timestamp = reply.Timestamp
	dbtest.SeedSessionWithMessages(t, d, "s0", "proj", []db.Message{user, reply}, dbtest.WithMessageCounts(2, 2), func(s *db.Session) {
		s.StartedAt = &user.Timestamp
		s.EndedAt = &reply.Timestamp
	})
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "s0", db.SessionSignalUpdate{ToolFailureSignalCount: 2}))
	return d
}

func TestReportDefaultLocalEnd(t *testing.T) {
	// At 10:00 UTC the session falls on June 2 in Kiritimati.
	const zone = "Pacific/Kiritimati"
	ts := &toolset{svc: service.NewDirectBackend(localDateDB(t), nil)}
	for _, tc := range []struct {
		hour          int
		end           string
		tokens, calls int
	}{
		{9, "2024-06-01", 0, 0},
		{12, "2024-06-02", 42, 1},
	} {
		ts.now = func() time.Time { return time.Date(2024, 6, 1, tc.hour, 0, 0, 0, time.UTC) }
		_, summary, err := ts.usageSummary(t.Context(), nil, usageSummaryIn{From: "2024-06-01", Timezone: zone})
		require.NoError(t, err)
		assert.Equal(t, tc.end, summary.To)
		assert.Equal(t, tc.tokens, summary.Totals.InputTokens)

		_, comparison, err := ts.compareUsage(t.Context(), nil, compareUsageIn{From: "2024-06-01", Timezone: zone, Dimension: "project", Left: "proj", Right: "other"})
		require.NoError(t, err)
		assert.Equal(t, tc.tokens, comparison.Left.InputTokens)

		_, usage, err := ts.toolUsage(t.Context(), nil, toolUsageIn{analyticsIn: analyticsIn{From: "2024-06-01", Timezone: zone}})
		require.NoError(t, err)
		assert.Equal(t, tc.calls, usage.TotalCalls)
	}
}
