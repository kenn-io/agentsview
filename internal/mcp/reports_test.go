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
	"go.kenn.io/agentsview/internal/db"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

// seedReportSessions stores n sessions on 2024-06-01, session i lasting
// i+1 minutes, each with one Bash call. Session s0 has tool failures.
func seedReportSessions(t *testing.T, d *db.DB, n int) {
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
	return newReportClientForService(t, service.NewDirectBackend(d, nil))
}

func newReportClientForService(t *testing.T, svc service.SessionService) *mcp.ClientSession {
	t.Helper()
	srv := newServer(ServeOptions{Service: svc, Now: func() time.Time { return fixedNow }})
	st, ct := newInMemoryPair(t, srv)
	t.Cleanup(func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	})
	return ct
}

func TestServer_ActivityReportPagesSessions(t *testing.T) {
	ct := newReportClient(t, 5)
	args := map[string]any{"preset": "day", "date": "2024-06-01", "sessions_limit": 2}
	res, err := ct.CallTool(t.Context(), callParams(ToolGetActivityReport, args))
	require.NoError(t, err)
	first := decodeStructured[activityReportOut](t, res)
	assert.Equal(t, 5, first.Totals.Sessions)
	assert.Equal(t, 5, first.SessionsTotal)
	require.Len(t, first.Sessions, 2)
	assert.Equal(t, "s4", first.Sessions[0].SessionID, "longest session first")
	require.NotNil(t, first.SessionsNextCursor)
	assert.Equal(t, 2, *first.SessionsNextCursor)

	args["sessions_cursor"] = 4
	res, err = ct.CallTool(t.Context(), callParams(ToolGetActivityReport, args))
	require.NoError(t, err)
	last := decodeStructured[activityReportOut](t, res)
	require.Len(t, last.Sessions, 1)
	assert.Equal(t, "s0", last.Sessions[0].SessionID)
	assert.Nil(t, last.SessionsNextCursor)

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
	window := map[string]any{"from": "2024-06-01", "to": "2024-06-01"}

	res, err := ct.CallTool(t.Context(), callParams(ToolGetToolUsage, window))
	require.NoError(t, err)
	usage := decodeStructured[db.ToolsAnalyticsResponse](t, res)
	assert.Equal(t, 3, usage.TotalCalls)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetQualitySignals, window))
	require.NoError(t, err)
	plain := decodeStructured[qualitySignalsOut](t, res)
	require.NotNil(t, plain.Signals)
	assert.Equal(t, 2, plain.Signals.ToolHealth.TotalFailureSignals)
	assert.Nil(t, plain.Examples)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetQualitySignals, map[string]any{
		"from": "2024-06-01", "to": "2024-06-01", "signal": "tool_failure_signals", "examples": 3,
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

func requireToolError(t *testing.T, ct *mcp.ClientSession, name string, args map[string]any, want string) {
	t.Helper()
	res, err := ct.CallTool(t.Context(), callParams(name, args))
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.NotEmpty(t, res.Content)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, want)
}

func TestServer_SkillUsage(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	msg := toolCallMsg("session", 1, db.ToolCall{ToolName: "Skill", Category: "Skill", SkillName: "review"})
	dbtest.SeedSessionWithMessages(t, d, "session", "app", []db.Message{dbtest.UserMsg("session", 0, "Review"), msg}, func(s *db.Session) {
		s.StartedAt = new(msg.Timestamp)
		s.MessageCount, s.UserMessageCount = 2, 1
	})
	ct := newReportClientForService(t, service.NewDirectBackend(d, nil))
	args := map[string]any{"from": "2024-06-01", "to": "2024-06-01", "project": "app", "include_one_shot": true}
	res, err := ct.CallTool(t.Context(), callParams(ToolGetSkillUsage, args))
	require.NoError(t, err)
	usage := decodeStructured[db.SkillsAnalyticsResponse](t, res)
	assert.Equal(t, 1, usage.TotalSkillCalls)
	require.Len(t, usage.BySkill, 1)
	assert.Equal(t, "review", usage.BySkill[0].SkillName)
	assert.Equal(t, []db.SkillTrendEntry{{Date: "2024-05-27", BySkill: map[string]int{"review": 1}}}, usage.Trend)

	args["granularity"] = "day"
	res, err = ct.CallTool(t.Context(), callParams(ToolGetSkillUsage, args))
	require.NoError(t, err)
	usage = decodeStructured[db.SkillsAnalyticsResponse](t, res)
	assert.Equal(t, []db.SkillTrendEntry{{Date: "2024-06-01", BySkill: map[string]int{"review": 1}}}, usage.Trend)

	args["from"], args["to"] = "2024-06-02", "2024-06-02"
	res, err = ct.CallTool(t.Context(), callParams(ToolGetSkillUsage, args))
	require.NoError(t, err)
	empty := decodeStructured[db.SkillsAnalyticsResponse](t, res)
	assert.Equal(t, db.SkillsAnalyticsResponse{BySkill: []db.SkillUsage{}, Trend: []db.SkillTrendEntry{}}, empty)

	args["granularity"] = "hour"
	requireToolError(t, ct, ToolGetSkillUsage, args, "invalid granularity")
}

func TestServer_CommitLinks(t *testing.T) {
	const raw = "12345678-1234-4321-8765-123456789abc"
	const id = "codex:" + raw
	const sha = "abc1234567890123456789012345678901234567"
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, id, "app", func(s *db.Session) { s.Agent = "codex" })
	dbtest.SeedSession(t, d, "empty", "app")
	_, err := d.StoreTrailerCommitLinks(t.Context(), "/work/app", "https://github.com/example/app.git", []gitlog.TrailerCommit{{
		SHA: sha, Branch: "main", Subject: "Fix parser", CommittedAt: "2024-06-01T10:00:00Z", Sessions: []string{id},
	}})
	require.NoError(t, err)
	ct := newReportClientForService(t, service.NewDirectBackend(d, nil))
	res, err := ct.CallTool(t.Context(), callParams(ToolGetSessionCommits, map[string]any{"session_id": raw}))
	require.NoError(t, err)
	commits := decodeStructured[db.SessionCommitList](t, res)
	require.Len(t, commits.Commits, 1)
	assert.Equal(t, sha, commits.Commits[0].SHA)
	assert.Equal(t, id, commits.Commits[0].SessionID)
	assert.Equal(t, "github.com/example/app", commits.Commits[0].Origin)

	res, err = ct.CallTool(t.Context(), callParams(ToolGetSessionCommits, map[string]any{"session_id": "empty"}))
	require.NoError(t, err)
	assert.Equal(t, []db.CommitLink{}, decodeStructured[db.SessionCommitList](t, res).Commits)
	requireToolError(t, ct, ToolGetSessionCommits, map[string]any{"session_id": "missing"}, service.ErrSessionNotFound.Error())

	args := map[string]any{"shas": []string{"ABC1234", "def5678"}, "origin": "git@github.com:example/app.git"}
	res, err = ct.CallTool(t.Context(), callParams(ToolGetCommitSessions, args))
	require.NoError(t, err)
	matches := decodeStructured[db.CommitSessionList](t, res)
	assert.Equal(t, []db.CommitSessionMatch{
		{SHA: "abc1234", Links: commits.Commits}, {SHA: "def5678", Links: []db.CommitLink{}},
	}, matches.Commits)

	args["origin"] = "github.com/example/other"
	res, err = ct.CallTool(t.Context(), callParams(ToolGetCommitSessions, args))
	require.NoError(t, err)
	matches = decodeStructured[db.CommitSessionList](t, res)
	require.Len(t, matches.Commits, 2)
	assert.Equal(t, []db.CommitLink{}, matches.Commits[0].Links)

	args["origin"] = "/local/path"
	requireToolError(t, ct, ToolGetCommitSessions, args, db.ErrInvalidCommitOrigin.Error())
	requireToolError(t, ct, ToolGetCommitSessions, map[string]any{"shas": []string{}}, "at least one")
	requireToolError(t, ct, ToolGetCommitSessions, map[string]any{"shas": []string{"bad"}}, db.ErrInvalidCommitSHA.Error())
	requireToolError(t, ct, ToolGetCommitSessions, map[string]any{"shas": make([]string, db.MaxCommitSHAs+1)}, "at most 200")
}

func TestServer_CommitLinksUnavailable(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "session", "app")
	ct := newReportClientForService(t, service.NewReadOnlyBackend(struct{ db.Store }{d}))
	requireToolError(t, ct, ToolGetSessionCommits, map[string]any{"session_id": "session"}, db.ErrCommitLinksUnavailable.Error())
	requireToolError(t, ct, ToolGetCommitSessions, map[string]any{"shas": []string{"abc1234"}}, db.ErrCommitLinksUnavailable.Error())

	old := servicehttp.NewHTTPBackendForServer("http://127.0.0.1:1", "", servicehttp.HTTPServerCapabilities{
		APIVersion: service.CommitOriginAPIVersion - 1,
	})
	requireToolError(t, newReportClientForService(t, old), ToolGetCommitSessions, map[string]any{
		"shas": []string{"abc1234"}, "origin": "github.com/example/app",
	}, "commit origin filtering")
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
	ct := newReportClientForService(t, service.NewDirectBackend(d, nil))

	res, err := ct.CallTool(t.Context(), callParams(ToolGetTermTrends, map[string]any{
		"terms": []string{"seam"}, "from": "2024-06-01", "to": "2024-06-09", "granularity": "day",
	}))
	require.NoError(t, err)
	out := decodeStructured[db.TrendsTermsResponse](t, res)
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
