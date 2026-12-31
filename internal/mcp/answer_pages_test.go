package mcp

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/service"
)

func TestAnswerPages(t *testing.T) {
	ts, d := newTestToolset(t)
	now := fixedNow
	ts.now = func() time.Time { return now }
	var links []db.PRLink
	for i := 1; i <= 300; i++ {
		links = append(links, db.PRLink{Host: "github.com", Repository: "example/project", Number: i, URL: fmt.Sprintf("https://github.com/example/project/pull/%d", i)})
	}
	for s := range 100 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", s)
		start := now.AddDate(0, 0, -(s % 30)).UTC().Format(time.RFC3339)
		dbtest.SeedSession(t, d, id, fmt.Sprintf("project-%d", s%20), dbtest.WithMessageCounts(4, 2), func(x *db.Session) {
			x.StartedAt, x.EndedAt = &start, &start
			x.FirstMessage = new("make the example widget faster and add a test for it please")
			if s < 5 {
				x.PRLinks = links
				x.FirstMessage = new(strings.Repeat("<>&", 200))
			}
		})
		var msgs []db.Message
		for m := range 4 {
			role := []string{"user", "assistant"}[m%2]
			msg := db.Message{SessionID: id, Ordinal: m, Role: role, Content: "hello", Timestamp: start}
			if s < 5 {
				msg.Content = strings.Repeat("<>&", 200)
			}
			if role == "assistant" {
				msg.Model = []string{"claude-sonnet-4-5", "claude-opus-4-1", "gpt-5", "claude-haiku-4-5", "gpt-5-mini"}[(s+m)%5]
				msg.TokenUsage = []byte(`{"input_tokens":1000,"output_tokens":500}`)
			}
			msgs = append(msgs, msg)
		}
		dbtest.SeedMessages(t, d, msgs...)
	}

	ctx := t.Context()

	full, err := ts.svc.List(ctx, service.ListFilter{Limit: 100})
	require.NoError(t, err)
	require.Len(t, full.Sessions, 100)
	var ids []string
	for in := (listSessionsIn{Limit: 100}); ; {
		_, page, err := ts.listSessions(ctx, nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		require.NotEmpty(t, page.Sessions)
		for _, row := range page.Sessions {
			ids = append(ids, row.SessionID)
		}
		require.LessOrEqual(t, len(ids), 100)
		if page.NextCursor == "" {
			break
		}
		in.Cursor = page.NextCursor
	}
	require.Len(t, ids, 100)
	for i, id := range ids {
		require.Equal(t, full.Sessions[i].ID, id)
	}

	_, filtered, err := ts.listSessions(ctx, nil, listSessionsIn{PR: "example/project#300"})
	require.NoError(t, err)
	require.Len(t, filtered.Sessions, 5)
	row := filtered.Sessions[0]
	require.Equal(t, 300, row.PullRequestCount)
	require.Len(t, row.PullRequests, 3)
	var got []db.PRLink
	for in := (sessionOverviewIn{SessionID: row.SessionID}); ; {
		_, page, err := ts.sessionOverview(ctx, nil, in)
		require.NoError(t, err)
		require.True(t, page.FirstMessageTruncated)
		require.Less(t, len(page.FirstMessage), 500)
		require.Len(t, page.LastMessages, 3)
		for _, m := range page.LastMessages {
			require.True(t, m.Truncated)
			require.Less(t, len(m.Content), 500)
		}
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		got = append(got, page.Session.PullRequests...)
		if page.PullRequestsNextCursor == nil {
			break
		}
		require.Greater(t, *page.PullRequestsNextCursor, in.PullRequestsCursor)
		in.PullRequestsCursor = *page.PullRequestsNextCursor
	}
	require.Equal(t, links, got)

	client := newReportClientForDB(t, d)
	result, err := client.CallTool(ctx, callParams(ToolGetUsageSummary, map[string]any{"from": now.AddDate(0, 0, -30).Format(time.DateOnly), "to": now.Format(time.DateOnly)}))
	require.NoError(t, err)
	summary := decodeStructured[usageSummaryOut](t, result)
	require.NotEmpty(t, summary.ModelTotals)
	require.NotNil(t, summary.Projects)
	require.NotNil(t, summary.Pricing)
	require.NotNil(t, summary.Pricing.Models)

	_, activity, err := ts.activityReport(ctx, nil, activityReportIn{Preset: "custom", From: now.AddDate(0, 0, -31).Format(time.RFC3339), To: now.Format(time.RFC3339)})
	require.NoError(t, err)
	require.LessOrEqual(t, responseSize(activity), responseBudgetBytes)
	require.NotNil(t, activity.SessionsNextCursor)
	var joined service.UsageSummaryResult
	var daily []usageDay
	counts := map[string]int{}
	var want *service.UsageSummaryResult
	for in := (usageSummaryIn{}); ; {
		_, page, err := ts.usageSummary(ctx, nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		if want == nil {
			want, err = ts.svc.UsageSummary(ctx, service.UsageRequest{To: page.To, Timezone: page.Timezone, IncludeOneShot: true, BranchBreakdowns: new(false)})
			require.NoError(t, err)
			require.NotEmpty(t, want.Daily)
			require.NotNil(t, page.NextCursor)
		}
		require.Equal(t, want.Totals, page.Totals)
		require.Equal(t, want.SessionCounts.Total, page.SessionCounts.Total)
		maps.Copy(counts, page.SessionCounts.ByProject)
		joined.ModelTotals = append(joined.ModelTotals, page.ModelTotals...)
		joined.AgentTotals = append(joined.AgentTotals, page.AgentTotals...)
		joined.ProjectTotals = append(joined.ProjectTotals, page.ProjectTotals...)
		daily = append(daily, page.Daily...)
		if page.NextCursor == nil {
			break
		}
		require.Greater(t, *page.NextCursor, in.Cursor)
		in.Cursor = *page.NextCursor
	}
	require.Equal(t, want.ModelTotals, joined.ModelTotals)
	require.Equal(t, want.AgentTotals, joined.AgentTotals)
	require.Equal(t, want.ProjectTotals, joined.ProjectTotals)
	require.Equal(t, want.SessionCounts.ByProject, counts)
	require.Len(t, daily, len(want.Daily))
	for i, d := range daily {
		day := want.Daily[i]
		require.Equal(t, day.Date, d.Date)
		require.Equal(t, day.TotalCost, d.TotalCost)
	}
}

func TestOverviewKeepsFittingPreviews(t *testing.T) {
	ts, d := newTestToolset(t)
	text := strings.Repeat("<", 500)
	dbtest.SeedSessionWithMessages(t, d, "short", "project", []db.Message{
		{SessionID: "short", Role: "user", Content: text},
	}, func(s *db.Session) { s.FirstMessage = &text })
	_, page, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: "short"})
	require.NoError(t, err)
	require.Equal(t, text, page.FirstMessage)
	require.False(t, page.FirstMessageTruncated)
	require.Len(t, page.LastMessages, 1)
	require.Equal(t, text, page.LastMessages[0].Content)
	require.False(t, page.LastMessages[0].Truncated)
}

func TestChildSessionPages(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "parent", "project")
	for i := 99; i >= 0; i-- {
		dbtest.SeedSession(t, d, fmt.Sprintf("child-%02d", i), "project", func(s *db.Session) {
			s.StartedAt = new(fixedNow.Format(time.RFC3339))
			s.ParentSessionID = new("parent")
			s.RelationshipType = "subagent"
		})
	}
	count := 0
	for in := (childSessionsIn{SessionID: "parent"}); ; {
		_, page, err := ts.childSessions(t.Context(), nil, in)
		require.NoError(t, err)
		require.Equal(t, 100, page.Total)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		require.NotEmpty(t, page.Sessions)
		for _, child := range page.Sessions {
			require.Equal(t, fmt.Sprintf("child-%02d", count), child.SessionID)
			count++
		}
		if page.NextCursor == nil {
			break
		}
		in.Cursor = *page.NextCursor
	}
	require.Equal(t, 100, count)
}

type pageService struct {
	*activityReportService
	tools    analyticsdb.ToolsAnalyticsResponse
	commits  annotationdb.CommitSessionList
	files    []analyticsdb.FileActivity
	skills   analyticsdb.SkillsAnalyticsResponse
	signals  analyticsdb.SignalsAnalyticsResponse
	examples analyticsdb.SignalSessionsResponse
	trends   analyticsdb.TrendsTermsResponse
	hits     []searchdb.SearchResult
	usage    service.UsageSummaryResult
}

func (s *pageService) ToolAnalytics(context.Context, service.AnalyticsRequest) (*analyticsdb.ToolsAnalyticsResponse, error) {
	return &s.tools, nil
}
func (s *pageService) CommitSessions(context.Context, []string, string) (*annotationdb.CommitSessionList, error) {
	return &s.commits, nil
}
func (s *pageService) RecentFileActivity(_ context.Context, f service.RecentFileActivityFilter) (*analyticsdb.RecentFileActivityResult, error) {
	end := min(len(s.files), f.Offset+f.Limit)
	return &analyticsdb.RecentFileActivityResult{Files: s.files[f.Offset:end], HasMore: end < len(s.files)}, nil
}
func (s *pageService) SkillAnalytics(context.Context, service.SkillAnalyticsRequest) (*analyticsdb.SkillsAnalyticsResponse, error) {
	return &s.skills, nil
}
func (s *pageService) SignalAnalytics(context.Context, service.AnalyticsRequest) (*analyticsdb.SignalsAnalyticsResponse, error) {
	return &s.signals, nil
}
func (s *pageService) SignalSessions(context.Context, service.SignalSessionsRequest) (*analyticsdb.SignalSessionsResponse, error) {
	return &s.examples, nil
}
func (s *pageService) TermTrends(context.Context, service.TermTrendsRequest) (*analyticsdb.TrendsTermsResponse, error) {
	return &s.trends, nil
}
func (s *pageService) UsageSummary(context.Context, service.UsageRequest) (*service.UsageSummaryResult, error) {
	return &s.usage, nil
}
func (s *pageService) Search(_ context.Context, req service.SearchRequest) (*service.SessionSearchResult, error) {
	return &service.SessionSearchResult{Results: s.hits[max(0, req.Cursor):]}, nil
}

func TestSearchSessionBytePages(t *testing.T) {
	svc := &pageService{}
	var want, got []string
	for i := range 30 {
		id := fmt.Sprint(i)
		ended := fixedNow
		if i%3 != 0 {
			ended = ended.Add(-time.Hour)
			want = append(want, id)
		}
		svc.hits = append(svc.hits, searchdb.SearchResult{SessionID: id, SessionEndedAt: ended.Format(time.RFC3339), Snippet: strings.Repeat("example ", 200)})
	}
	ts := toolset{svc: svc, now: func() time.Time { return fixedNow }}
	hidden := 0
	for in := (searchSessionsIn{Query: "example", Limit: 30, Cursor: -1}); ; {
		page := mustSearch(t, &ts, in)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		hidden += page.ExcludedActive
		for _, hit := range page.Results {
			got = append(got, hit.SessionID)
		}
		if page.NextCursor == nil {
			break
		}
		require.Greater(t, *page.NextCursor, in.Cursor)
		in.Cursor = *page.NextCursor
	}
	require.Equal(t, want, got)
	require.Equal(t, 10, hidden)
}

func TestUsageModelPages(t *testing.T) {
	day := usagedb.DailyUsageEntry{Date: "2024-06-01", InputTokens: 606}
	svc := &pageService{}
	for i := range 606 {
		name := fmt.Sprintf("model-%04d", i)
		day.ModelsUsed = append(day.ModelsUsed, name)
		svc.usage.ModelTotals = append(svc.usage.ModelTotals, service.ModelTotal{Model: name, InputTokens: 1})
	}
	svc.usage.Daily = []usagedb.DailyUsageEntry{day}
	ts := toolset{svc: svc}
	var models []service.ModelTotal
	var days []usageDay
	for in := (usageSummaryIn{}); ; {
		_, page, err := ts.usageSummary(t.Context(), nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		models = append(models, page.ModelTotals...)
		days = append(days, page.Daily...)
		if page.NextCursor == nil {
			break
		}
		require.Greater(t, *page.NextCursor, in.Cursor)
		in.Cursor = *page.NextCursor
	}
	require.Equal(t, svc.usage.ModelTotals, models)
	require.Equal(t, []usageDay{{Date: day.Date, InputTokens: 606}}, days)
}

func TestUsageDailyUnpriced(t *testing.T) {
	_, d := newTestToolset(t)
	for i, model := range []string{"claude-sonnet-4-5", "local-llama-99", "claude-sonnet-4-5"} {
		id := fmt.Sprintf("session-%d", i)
		stamp := fmt.Sprintf("2024-06-%02dT12:00:00Z", 1+i/2)
		dbtest.SeedSessionWithMessages(t, d, id, "project", []db.Message{
			{SessionID: id, Role: "assistant", Timestamp: stamp, Model: model, TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":500}`)},
		}, func(s *db.Session) {
			s.StartedAt, s.EndedAt = &stamp, &stamp
		})
	}
	client := newReportClientForDB(t, d)
	result, err := client.CallTool(t.Context(), callParams(ToolGetUsageSummary, map[string]any{"from": "2024-06-01", "to": "2024-06-02", "timezone": "UTC"}))
	require.NoError(t, err)
	summary := decodeStructured[struct {
		Daily []map[string]any `json:"daily"`
	}](t, result)
	require.Len(t, summary.Daily, 2)
	require.Equal(t, "2024-06-01", summary.Daily[0]["date"])
	require.Equal(t, true, summary.Daily[0]["unpriced"])
	require.NotContains(t, summary.Daily[1], "unpriced")
}

func TestUsageMachineAndModelFilters(t *testing.T) {
	_, d := newTestToolset(t)
	for i, model := range []string{"claude-sonnet-4-5", "claude-opus-4-1", "claude-sonnet-4-5"} {
		id := fmt.Sprintf("session-%d", i)
		stamp := fmt.Sprintf("2024-06-%02dT12:00:00Z", 1+i/2)
		dbtest.SeedSessionWithMessages(t, d, id, "project", []db.Message{
			{SessionID: id, Role: "assistant", Timestamp: stamp, Model: model, TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":500}`)},
		}, func(s *db.Session) {
			s.Machine = []string{"desktop", "laptop"}[i%2]
			s.StartedAt, s.EndedAt = &stamp, &stamp
		})
	}
	client := newReportClientForDB(t, d)
	args := map[string]any{"from": "2024-06-01", "to": "2024-06-02", "timezone": "UTC"}
	read := func() usageSummaryOut {
		result, err := client.CallTool(t.Context(), callParams(ToolGetUsageSummary, args))
		require.NoError(t, err)
		return decodeStructured[usageSummaryOut](t, result)
	}
	all := read()
	require.Len(t, all.MachineTotals, 2)
	args["model"] = "claude-sonnet-4-5"
	filtered := read()
	require.Len(t, filtered.ModelTotals, 1)
	require.Len(t, filtered.Daily, 2)
	for _, day := range filtered.Daily {
		require.Equal(t, 1000, day.InputTokens)
	}
	require.Len(t, filtered.MachineTotals, 1)
	desktop := filtered.MachineTotals[0]
	require.Equal(t, "desktop", desktop.MachineName)
	require.Equal(t, 2000, desktop.InputTokens)
	require.Contains(t, all.MachineTotals, desktop)
	delete(args, "model")
	args["from"] = args["to"]
	single := read()
	require.Len(t, single.MachineTotals, 1)
	require.Positive(t, single.MachineTotals[0].Cost.Microdollars)
	require.Equal(t, desktop.Cost.Microdollars, 2*single.MachineTotals[0].Cost.Microdollars)
}

func TestCompactionDefaultBudget(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	for i := range 20 {
		id := fmt.Sprintf("session-%02d", i)
		dbtest.SeedSessionWithMessages(t, d, id, "project", []db.Message{
			{SessionID: id, Role: "assistant", IsCompactBoundary: true, Content: strings.Repeat("a", 4000)},
		}, func(s *db.Session) { s.EndedAt = new("2024-06-02T00:00:00Z") })
	}
	client := newReportClientForDB(t, d)
	args := map[string]any{"active_since": "2024-06-01T00:00:00Z"}
	read := func() service.CompactionSummariesResult {
		r, err := client.CallTool(t.Context(), callParams(ToolGetCompactionSummaries, args))
		require.NoError(t, err)
		return decodeStructured[service.CompactionSummariesResult](t, r)
	}
	page := read()
	require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
	require.NotEmpty(t, page.Summaries)
	require.NotEmpty(t, page.OmittedSessions)
	args["max_bytes"] = 0
	full := read()
	require.Len(t, full.Summaries, 20)
	var omitted []string
	for _, row := range full.Summaries[len(page.Summaries):] {
		omitted = append(omitted, row.SessionID)
	}
	require.Equal(t, omitted, page.OmittedSessions)
}

func TestReportAnswerPages(t *testing.T) {
	report := &activity.Report{ByModel: []activity.KeyMinutes{{Key: "one"}, {Key: "two"}, {Key: "three"}}, ByAgent: []activity.KeyMinutes{{Key: "agent"}}}
	svc := &pageService{activityReportService: &activityReportService{report: report}}
	svc.signals.GradeDistribution = map[string]int{}
	svc.signals.OutcomeDistribution = map[string]int{}
	svc.signals.OutcomeConfidenceDistribution = map[string]int{}
	svc.signals.Calibration = map[string]analyticsdb.SignalCalibration{}
	svc.examples.Sessions = []analyticsdb.SignalSessionExample{{SessionID: "example"}}
	svc.trends.Series = []analyticsdb.TrendSeries{{Term: "one"}, {Term: "two"}}
	for i := range 200 {
		key := fmt.Sprintf("project-%03d", i)
		date := fixedNow.AddDate(0, 0, i).Format(time.DateOnly)
		report.ByProject = append(report.ByProject, activity.KeyMinutes{Key: key})
		if i < 25 {
			report.BySession = append(report.BySession, activity.SessionRow{SessionID: key})
		}
		svc.tools.ByTool = append(svc.tools.ByTool, analyticsdb.ToolUsageAnalysis{ToolName: key})
		svc.tools.ByAgent = append(svc.tools.ByAgent, analyticsdb.ToolAgentBreakdown{Agent: key})
		svc.tools.Trend = append(svc.tools.Trend, analyticsdb.ToolTrendEntry{Date: date, ByCat: map[string]int{"read": i}})
		svc.skills.BySkill = append(svc.skills.BySkill, analyticsdb.SkillUsage{SkillName: key})
		svc.skills.Trend = append(svc.skills.Trend, analyticsdb.SkillTrendEntry{Date: date, BySkill: map[string]int{key: i}})
		svc.signals.Trend = append(svc.signals.Trend, analyticsdb.SignalsTrendBucket{Date: date})
		svc.signals.ByProject = append(svc.signals.ByProject, analyticsdb.SignalsProjectRow{Project: key})
		svc.trends.Buckets = append(svc.trends.Buckets, analyticsdb.TrendBucket{Date: date})
		for j := range svc.trends.Series {
			series := &svc.trends.Series[j]
			series.Points = append(series.Points, analyticsdb.TrendPoint{Date: date, Count: i + j})
		}
	}
	ts := toolset{svc: svc}
	projects := report.ByProject
	report.ByProject = projects[:30]
	_, first, err := ts.activityReport(t.Context(), nil, activityReportIn{SessionsLimit: 1})
	require.NoError(t, err)
	require.Equal(t, report.ByModel, first.ByModel)
	require.Equal(t, report.ByProject, first.ByProject)
	require.Equal(t, report.ByAgent, first.ByAgent)
	require.Len(t, first.Sessions, 1)
	report.ByProject = projects
	srv := newServer(ServeOptions{Service: svc})
	st, ct := newInMemoryPair(t, srv)
	t.Cleanup(func() { require.NoError(t, ct.Close()); require.NoError(t, st.Wait()) })
	for _, tool := range []string{ToolGetActivityReport, ToolGetToolUsage, ToolGetQualitySignals, ToolGetSkillUsage, ToolGetTermTrends} {
		t.Run(tool, func(t *testing.T) {
			args := map[string]any{}
			if tool == ToolGetActivityReport {
				args["sessions_limit"] = 1
			}
			if tool == ToolGetQualitySignals {
				args["signal"] = "tool_retries"
			}
			if tool == ToolGetTermTrends {
				args["terms"] = []string{"one", "two"}
			}
			var sessions []activity.SessionRow
			var models, agents, projects []activity.KeyMinutes
			var tools analyticsdb.ToolsAnalyticsResponse
			var skills analyticsdb.SkillsAnalyticsResponse
			var signals analyticsdb.SignalsAnalyticsResponse
			var examples []analyticsdb.SignalSessionExample
			var buckets []analyticsdb.TrendBucket
			points := make([][]analyticsdb.TrendPoint, 2)
			for i := 0; ; i++ {
				require.Less(t, i, 200)
				r, err := ct.CallTool(t.Context(), callParams(tool, args))
				require.NoError(t, err)
				require.LessOrEqual(t, responseSize(r.StructuredContent), responseBudgetBytes)
				var next *int
				switch tool {
				case ToolGetActivityReport:
					page := decodeStructured[activityReportOut](t, r)
					sessions = append(sessions, page.Sessions...)
					models = append(models, page.ByModel...)
					agents = append(agents, page.ByAgent...)
					projects = append(projects, page.ByProject...)
					next = page.SessionsNextCursor
					if next != nil {
						args["sessions_cursor"] = *next
					}
				case ToolGetQualitySignals:
					page := decodeStructured[qualitySignalsOut](t, r)
					examples = append(examples, page.Examples.Sessions...)
					signals.Trend = append(signals.Trend, page.Signals.Trend...)
					signals.ByProject = append(signals.ByProject, page.Signals.ByProject...)
					next = page.NextCursor
				case ToolGetToolUsage:
					page := decodeStructured[toolUsageOut](t, r)
					tools.ByTool = append(tools.ByTool, page.ByTool...)
					tools.ByAgent = append(tools.ByAgent, page.ByAgent...)
					tools.Trend = append(tools.Trend, page.Trend...)
					next = page.NextCursor
				case ToolGetSkillUsage:
					page := decodeStructured[skillUsageOut](t, r)
					skills.BySkill = append(skills.BySkill, page.BySkill...)
					skills.Trend = append(skills.Trend, page.Trend...)
					next = page.NextCursor
				case ToolGetTermTrends:
					page := decodeStructured[termTrendsOut](t, r)
					buckets = append(buckets, page.Buckets...)
					for j, series := range page.Series {
						require.Len(t, series.Points, len(page.Buckets))
						points[j] = append(points[j], series.Points...)
					}
					next = page.NextCursor
				}
				if next == nil {
					require.Positive(t, i)
					break
				}
				if tool != ToolGetActivityReport {
					args["cursor"] = *next
				}
			}
			switch tool {
			case ToolGetActivityReport:
				require.ElementsMatch(t, report.BySession, sessions)
				require.Equal(t, report.ByModel, models)
				require.Equal(t, report.ByAgent, agents)
				require.Equal(t, report.ByProject, projects)
			case ToolGetQualitySignals:
				require.Equal(t, svc.examples.Sessions, examples)
				require.Equal(t, svc.signals.ByProject, signals.ByProject)
				require.Equal(t, svc.signals.Trend, signals.Trend)
			case ToolGetToolUsage:
				require.Equal(t, svc.tools, tools)
			case ToolGetSkillUsage:
				require.Equal(t, svc.skills, skills)
			case ToolGetTermTrends:
				require.Equal(t, svc.trends.Buckets, buckets)
				for j, series := range svc.trends.Series {
					require.Equal(t, series.Points, points[j])
				}
			}
		})
	}
}

func TestUsageUnpricedPages(t *testing.T) {
	svc := &pageService{}
	for i := range 900 {
		name := fmt.Sprintf("unknown-model-%04d", i)
		svc.usage.UnpricedModels = append(svc.usage.UnpricedModels, name)
		svc.usage.Totals.CopilotUnpricedModels = append(svc.usage.Totals.CopilotUnpricedModels, name)
	}
	svc.usage.Pricing = &export.PricingBlock{CostSource: "reported", Models: map[string]export.ModelPricingProvenance{"example": {}}}
	svc.usage.Projects = map[string]export.ProjectMapEntry{"project": {}}
	svc.usage.Daily = []usagedb.DailyUsageEntry{{Date: "2024-06-01", UnpricedModels: svc.usage.UnpricedModels}}
	ts := toolset{svc: svc}
	var models, credits []string
	for in := (usageSummaryIn{}); ; {
		_, page, err := ts.usageSummary(t.Context(), nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		require.Empty(t, page.Projects)
		require.Empty(t, page.Pricing.Models)
		require.Equal(t, svc.usage.Pricing.CostSource, page.Pricing.CostSource)
		models = append(models, page.UnpricedModels...)
		credits = append(credits, page.Totals.CopilotUnpricedModels...)
		if page.NextCursor == nil {
			require.Len(t, page.Daily, 1)
			require.Equal(t, "2024-06-01", page.Daily[0].Date)
			break
		}
		require.Greater(t, *page.NextCursor, in.Cursor)
		in.Cursor = *page.NextCursor
	}
	require.Equal(t, svc.usage.UnpricedModels, models)
	require.Equal(t, svc.usage.Totals.CopilotUnpricedModels, credits)
	require.NotEmpty(t, svc.usage.Daily[0].UnpricedModels)
	require.NotEmpty(t, svc.usage.Pricing.Models)
}

func TestSkillOversizeProjects(t *testing.T) {
	svc := &pageService{}
	svc.skills.BySkill = []analyticsdb.SkillUsage{{SkillName: "one"}, {SkillName: "two", CallCount: 600, ProjectBreakdown: make([]analyticsdb.SkillProjectBreakdown, 600)}}
	ts := toolset{svc: svc}
	_, page, err := ts.skillUsage(t.Context(), nil, skillUsageIn{Cursor: 1})
	require.NoError(t, err)
	require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
	require.Len(t, page.BySkill, 1)
	require.Nil(t, page.BySkill[0].ProjectBreakdown)
	require.Equal(t, 600, page.BySkill[0].CallCount)
	require.Len(t, svc.skills.BySkill[1].ProjectBreakdown, 600)
}

func TestCommitSessionPages(t *testing.T) {
	svc := &pageService{}
	match := annotationdb.CommitSessionMatch{SHA: "abcdef1"}
	for i := range 150 {
		match.Links = append(match.Links, db.CommitLink{SHA: match.SHA, SessionID: fmt.Sprint(i)})
	}
	svc.commits.Commits = []annotationdb.CommitSessionMatch{{SHA: "abcdef0"}, match, {SHA: "abcdef2"}}
	ts := toolset{svc: svc}
	var links []db.CommitLink
	var empty []string
	for in := (commitSessionsIn{SHAs: []string{"abcdef0", "abcdef1", "abcdef2"}}); ; {
		_, page, err := ts.commitSessions(t.Context(), nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		for _, c := range page.Commits {
			if len(c.Links) == 0 {
				empty = append(empty, c.SHA)
			} else {
				require.Equal(t, match.SHA, c.SHA)
				links = append(links, c.Links...)
			}
		}
		if page.NextCursor == nil {
			break
		}
		require.Greater(t, *page.NextCursor, in.Cursor)
		in.Cursor = *page.NextCursor
	}
	require.Equal(t, []string{"abcdef0", "abcdef2"}, empty)
	require.Equal(t, match.Links, links)
}

func TestRecentFileBytePages(t *testing.T) {
	svc := &pageService{}
	for i := range 30 {
		svc.files = append(svc.files, analyticsdb.FileActivity{FilePath: fmt.Sprint(i) + strings.Repeat("dir/", 300)})
	}
	ts := toolset{svc: svc}
	for _, category := range []string{"", "Read"} {
		var files []analyticsdb.FileActivity
		for in := (recentFilesIn{Limit: 20}); ; {
			_, page, err := ts.recentFilePage(t.Context(), in, category)
			require.NoError(t, err)
			require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
			files = append(files, page.Files...)
			if page.NextCursor == nil {
				break
			}
			require.Greater(t, *page.NextCursor, in.Cursor)
			in.Cursor = *page.NextCursor
		}
		require.Equal(t, svc.files, files)
	}
	svc.files[0].FilePath = strings.Repeat("x", responseBudgetBytes)
	_, _, err := ts.recentFilePage(t.Context(), recentFilesIn{}, "Read")
	require.ErrorIs(t, err, errRowTooLarge)
}
