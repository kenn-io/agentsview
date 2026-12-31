package mcp

import (
	"context"
	"fmt"
	"maps"
	"strconv"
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
	var links []db.PRLink
	for i := 1; i <= 300; i++ {
		links = append(links, dbtest.AnnotatedPRLink("example/project", i))
	}
	for i := range 2 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		start := fixedNow.AddDate(0, 0, -i).UTC().Format(time.RFC3339)
		content := strings.Repeat("<>&", 200)
		dbtest.SeedSessionWithMessages(t, d, id, fmt.Sprintf("project-%01000d", i), []db.Message{
			{SessionID: id, Role: "user", Content: content, Timestamp: start},
			{SessionID: id, Ordinal: 1, Role: "assistant", Content: content, Timestamp: start, Model: "gpt-5", TokenUsage: []byte(`{"input_tokens":1000,"output_tokens":500}`)},
			{SessionID: id, Ordinal: 2, Role: "user", Content: content, Timestamp: start},
		}, dbtest.WithMessageCounts(3, 2), func(x *db.Session) {
			x.StartedAt, x.EndedAt = &start, &start
			x.FirstMessage = &content
			if i == 0 {
				x.PRLinks = links
			} else {
				// Push both the session list and machine totals onto a second page.
				x.Machine = strings.Repeat("machine-", 1100)
			}
		})
	}

	ctx := t.Context()

	full, err := ts.svc.List(ctx, service.ListFilter{Limit: 100})
	require.NoError(t, err)
	require.Len(t, full.Sessions, 2)
	var ids []string
	for in := (listSessionsIn{Limit: 100}); ; {
		_, page, err := ts.listSessions(ctx, nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		require.Len(t, page.Sessions, 1)
		for _, row := range page.Sessions {
			ids = append(ids, row.SessionID)
		}
		require.LessOrEqual(t, len(ids), len(full.Sessions))
		if page.NextCursor == "" {
			break
		}
		in.Cursor = page.NextCursor
	}
	require.Len(t, ids, len(full.Sessions))
	for i, id := range ids {
		require.Equal(t, full.Sessions[i].ID, id)
	}

	_, filtered, err := ts.listSessions(ctx, nil, listSessionsIn{PR: "example/project#300"})
	require.NoError(t, err)
	require.Len(t, filtered.Sessions, 1)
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
		if in.PullRequestsCursor == 0 {
			require.NotNil(t, page.PullRequestsNextCursor)
		}
		got = append(got, page.Session.PullRequests...)
		if page.PullRequestsNextCursor == nil {
			break
		}
		require.Greater(t, *page.PullRequestsNextCursor, in.PullRequestsCursor)
		in.PullRequestsCursor = *page.PullRequestsNextCursor
	}
	require.Equal(t, links, got)

	readUsage := func(tools *toolset, want *service.UsageSummaryResult) (service.UsageSummaryResult, []usageDay) {
		t.Helper()
		wantTotals := want.Totals
		wantTotals.CopilotUnpricedModels = nil
		var joined service.UsageSummaryResult
		var daily []usageDay
		joined.SessionCounts.ByProject = map[string]int{}
		for in := (usageSummaryIn{Timezone: "UTC"}); ; {
			_, page, err := tools.usageSummary(ctx, nil, in)
			require.NoError(t, err)
			require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
			require.Equal(t, map[string]export.ProjectMapEntry{}, page.Projects)
			require.Nil(t, page.Pricing)
			require.Equal(t, want.Pricing.CostSource, page.CostSource)
			if in.Cursor == 0 {
				require.NotNil(t, page.NextCursor)
			}
			require.Equal(t, wantTotals, page.Totals)
			require.Equal(t, want.SessionCounts.Total, page.SessionCounts.Total)
			maps.Copy(joined.SessionCounts.ByProject, page.SessionCounts.ByProject)
			joined.ModelTotals = append(joined.ModelTotals, page.ModelTotals...)
			joined.AgentTotals = append(joined.AgentTotals, page.AgentTotals...)
			joined.ProjectTotals = append(joined.ProjectTotals, page.ProjectTotals...)
			joined.UnpricedModels = append(joined.UnpricedModels, page.UnpricedModels...)
			daily = append(daily, page.Daily...)
			if len(page.ProjectTotals) > 0 || len(page.UnpricedModels) > 0 {
				require.Len(t, daily, len(want.Daily))
			}
			if page.NextCursor == nil {
				break
			}
			require.Greater(t, *page.NextCursor, in.Cursor)
			in.Cursor = *page.NextCursor
		}
		require.Equal(t, want.ModelTotals, joined.ModelTotals)
		return joined, daily
	}

	archive, err := ts.svc.UsageSummary(ctx, service.UsageRequest{To: fixedNow.Format(time.DateOnly), Timezone: "UTC", IncludeOneShot: true, BranchBreakdowns: new(false)})
	require.NoError(t, err)
	require.NotEmpty(t, archive.Daily)

	joined, daily := readUsage(ts, archive)
	require.Equal(t, archive.AgentTotals, joined.AgentTotals)
	require.Equal(t, archive.ProjectTotals, joined.ProjectTotals)
	require.Equal(t, archive.SessionCounts.ByProject, joined.SessionCounts.ByProject)
	require.Len(t, daily, len(archive.Daily))
	for i, day := range daily {
		require.Equal(t, archive.Daily[i].Date, day.Date)
		require.Equal(t, archive.Daily[i].TotalCost, day.TotalCost)
	}

	svc := &pageService{}
	day := usagedb.DailyUsageEntry{Date: "2024-06-01", InputTokens: 2}
	for i := range 2 {
		name := fmt.Sprintf("unknown-model-%06000d", i)
		day.ModelsUsed = append(day.ModelsUsed, name)
		svc.usage.ModelTotals = append(svc.usage.ModelTotals, service.ModelTotal{Model: name, InputTokens: 1})
	}
	day.UnpricedModels = day.ModelsUsed
	svc.usage.Daily = []usagedb.DailyUsageEntry{day}
	svc.usage.UnpricedModels = day.ModelsUsed
	svc.usage.Totals.CopilotUnpricedModels = day.ModelsUsed
	svc.usage.Pricing = &export.PricingBlock{CostSource: export.CostSourceReported, Fallback: export.PricingFallback{Used: true, Models: day.ModelsUsed}}
	svc.usage.Projects = map[string]export.ProjectMapEntry{"project": {}}

	joined, daily = readUsage(&toolset{svc: svc}, &svc.usage)
	require.Equal(t, day.ModelsUsed, joined.UnpricedModels)
	require.Equal(t, []usageDay{{Date: day.Date, InputTokens: 2}}, daily)
	require.NotEmpty(t, svc.usage.Daily[0].UnpricedModels)
}

func TestListSessionsOversizedLabels(t *testing.T) {
	t.Parallel()
	ts, d := newTestToolset(t)
	want := []string{"first", "middle", "last"}
	for i, id := range want {
		stamp := fixedNow.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339)
		dbtest.SeedSession(t, d, id, "project", dbtest.WithMessageCounts(4, 2), func(s *db.Session) {
			s.StartedAt, s.EndedAt = &stamp, &stamp
		})
	}
	labels := make([]string, 64)
	for i := range labels {
		labels[i] = fmt.Sprintf("%0200d", i)
	}
	_, err := d.SetSessionLabels(t.Context(), "middle", labels)
	require.NoError(t, err)
	var got []string
	for in := (listSessionsIn{}); ; {
		_, page, err := ts.listSessions(t.Context(), nil, in)
		require.NoError(t, err)
		require.Len(t, page.Sessions, 1)
		got = append(got, page.Sessions[0].SessionID)
		if page.NextCursor == "" {
			break
		}
		require.Less(t, len(got), len(want))
		in.Cursor = page.NextCursor
	}
	require.Equal(t, want, got)
}

func TestChildSessionPages(t *testing.T) {
	ts, d := newTestToolset(t)
	dbtest.SeedSession(t, d, "parent", "project")
	var want, got []string
	project := strings.Repeat("project-", 100)
	for i := range 20 {
		id := fmt.Sprintf("child-%02d", i)
		want = append(want, id)
		dbtest.SeedSession(t, d, id, project, func(s *db.Session) {
			s.StartedAt = new(fixedNow.Format(time.RFC3339))
			s.ParentSessionID = new("parent")
			s.RelationshipType = "subagent"
		})
	}
	pages := 0
	for in := (childSessionsIn{SessionID: "parent"}); ; {
		_, page, err := ts.childSessions(t.Context(), nil, in)
		require.NoError(t, err)
		pages++
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		require.NotEmpty(t, page.Sessions)
		for _, child := range page.Sessions {
			got = append(got, child.SessionID)
		}
		if page.NextCursor == nil {
			break
		}
		require.Greater(t, *page.NextCursor, in.Cursor)
		in.Cursor = *page.NextCursor
	}
	require.Greater(t, pages, 1)
	require.ElementsMatch(t, want, got)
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

func TestSearchSessionsOversizedLastHit(t *testing.T) {
	t.Parallel()
	svc := &pageService{hits: []searchdb.SearchResult{{SessionID: "last", Project: strings.Repeat("<", 2100)}}}
	page := mustSearch(t, &toolset{svc: svc}, searchSessionsIn{Query: "example", IncludeActive: true})
	require.Len(t, page.Results, 1)
	require.Greater(t, responseSize(page), responseBudgetBytes)
	require.Nil(t, page.NextCursor)
}

func TestSearchSessionBytePages(t *testing.T) {
	svc := &pageService{}
	var want, got []string
	for i := range 30 {
		id := strconv.Itoa(i)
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

func TestUsageDailyUnpricedAndMachineTotals(t *testing.T) {
	_, d := newTestToolset(t)
	for i, model := range []string{"claude-sonnet-4-5", "local-llama-99", "claude-sonnet-4-5"} {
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
	result, err := client.CallTool(t.Context(), callParams(ToolGetUsageSummary, args))
	require.NoError(t, err)
	all := decodeStructured[struct {
		Daily         []map[string]any           `json:"daily"`
		MachineTotals []usagedb.MachineBreakdown `json:"machineTotals"`
	}](t, result)
	require.Len(t, all.Daily, 2)
	require.Equal(t, "2024-06-01", all.Daily[0]["date"])
	require.Equal(t, true, all.Daily[0]["unpriced"])
	require.NotContains(t, all.Daily[1], "unpriced")
	require.Len(t, all.MachineTotals, 2)
	desktop := all.MachineTotals[0]
	require.Equal(t, "desktop", desktop.MachineName)
	require.Equal(t, 2000, desktop.InputTokens)
	require.Equal(t, "laptop", all.MachineTotals[1].MachineName)
	require.Equal(t, 1000, all.MachineTotals[1].InputTokens)
	args["from"] = args["to"]
	result, err = client.CallTool(t.Context(), callParams(ToolGetUsageSummary, args))
	require.NoError(t, err)
	single := decodeStructured[usageSummaryOut](t, result)
	require.Len(t, single.MachineTotals, 1)
	require.Positive(t, single.MachineTotals[0].Cost.Microdollars)
	require.Equal(t, desktop.Cost.Microdollars, 2*single.MachineTotals[0].Cost.Microdollars)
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
	for i := range 2 {
		key := fmt.Sprintf("project-%06000d", i)
		date := fixedNow.AddDate(0, 0, i).Format(time.DateOnly)
		report.ByProject = append(report.ByProject, activity.KeyMinutes{Key: key})
		report.BySession = append(report.BySession, activity.SessionRow{SessionID: strconv.Itoa(i)})
		svc.tools.ByTool = append(svc.tools.ByTool, analyticsdb.ToolUsageAnalysis{ToolName: key})
		svc.tools.ByAgent = append(svc.tools.ByAgent, analyticsdb.ToolAgentBreakdown{Agent: key})
		svc.tools.Trend = append(svc.tools.Trend, analyticsdb.ToolTrendEntry{Date: date, ByCat: map[string]int{"read": i}})
		svc.skills.BySkill = append(svc.skills.BySkill, analyticsdb.SkillUsage{SkillName: key})
		svc.skills.Trend = append(svc.skills.Trend, analyticsdb.SkillTrendEntry{Date: date, BySkill: map[string]int{key: i}})
		svc.signals.Trend = append(svc.signals.Trend, analyticsdb.SignalsTrendBucket{Date: date})
		svc.signals.ByAgent = append(svc.signals.ByAgent, analyticsdb.SignalsAgentRow{Agent: key})
		svc.signals.ByProject = append(svc.signals.ByProject, analyticsdb.SignalsProjectRow{Project: key})
		date += strings.Repeat("x", 2000)
		svc.trends.Buckets = append(svc.trends.Buckets, analyticsdb.TrendBucket{Date: date})
		for j := range svc.trends.Series {
			series := &svc.trends.Series[j]
			series.Points = append(series.Points, analyticsdb.TrendPoint{Date: date, Count: i + j})
		}
	}
	ts := toolset{svc: svc}
	projects := report.ByProject
	report.ByProject = projects[:1]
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
					if i == 0 {
						require.Less(t, len(page.ByProject), len(report.ByProject))
					}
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
					signals.ByAgent = append(signals.ByAgent, page.Signals.ByAgent...)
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
				require.Equal(t, report.BySession, sessions)
				require.Equal(t, report.ByModel, models)
				require.Equal(t, report.ByAgent, agents)
				require.Equal(t, report.ByProject, projects)
			case ToolGetQualitySignals:
				require.Equal(t, svc.examples.Sessions, examples)
				require.Equal(t, svc.signals.ByAgent, signals.ByAgent)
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

func TestSkillOversizeProjects(t *testing.T) {
	svc := &pageService{}
	svc.skills.BySkill = []analyticsdb.SkillUsage{
		{SkillName: "one"},
		{SkillName: "two", CallCount: 1, ProjectBreakdown: []analyticsdb.SkillProjectBreakdown{{Project: strings.Repeat("x", responseBudgetBytes), Count: 1}}},
	}
	ts := toolset{svc: svc}
	_, first, err := ts.skillUsage(t.Context(), nil, skillUsageIn{})
	require.NoError(t, err)
	require.Equal(t, new(1), first.NextCursor)
	_, last, err := ts.skillUsage(t.Context(), nil, skillUsageIn{Cursor: *first.NextCursor})
	require.NoError(t, err)
	require.Greater(t, responseSize(last), responseBudgetBytes)
	require.Nil(t, last.NextCursor)
	require.Equal(t, svc.skills.BySkill, append(first.BySkill, last.BySkill...))
}

func TestCommitSessionPages(t *testing.T) {
	svc := &pageService{}
	match := annotationdb.CommitSessionMatch{SHA: "abcdef1"}
	for i := range 2 {
		match.Links = append(match.Links, db.CommitLink{SHA: match.SHA, SessionID: fmt.Sprintf("%06000d", i)})
	}
	svc.commits.Commits = []annotationdb.CommitSessionMatch{{SHA: "abcdef0"}, match, {SHA: "abcdef2"}}
	ts := toolset{svc: svc}
	var links []db.CommitLink
	var empty []string
	for in := (commitSessionsIn{SHAs: []string{"abcdef0", "abcdef1", "abcdef2"}}); ; {
		_, page, err := ts.commitSessions(t.Context(), nil, in)
		require.NoError(t, err)
		require.LessOrEqual(t, responseSize(page), responseBudgetBytes)
		if in.Cursor == 0 {
			require.NotNil(t, page.NextCursor)
		}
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
		svc.files = append(svc.files, analyticsdb.FileActivity{FilePath: strconv.Itoa(i) + strings.Repeat("dir/", 300)})
	}
	ts := toolset{svc: svc}
	var files []analyticsdb.FileActivity
	for in := (recentFilesIn{Limit: 20}); ; {
		_, page, err := ts.recentFilePage(t.Context(), in, "")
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
	svc.files[0].FilePath = strings.Repeat("x", responseBudgetBytes)
	_, page, err := ts.recentFilePage(t.Context(), recentFilesIn{}, "Read")
	require.NoError(t, err)
	require.Equal(t, svc.files[:1], page.Files)
	require.Equal(t, new(1), page.NextCursor)
}
