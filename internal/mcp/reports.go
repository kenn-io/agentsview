// ABOUTME: Read-only MCP tools for archive-wide reports: the Activity
// ABOUTME: report, tool and skill usage, quality signals, term trends, and usage comparison.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/service"
)

const (
	defaultActivitySessions = 20
	maxActivitySessions     = 100
	defaultSignalExamples   = 5
	maxSignalExamples       = 20
)

// analyticsIn is the shared filter for archive analytics tools.
type analyticsIn struct {
	Timezone         string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	From             string `json:"from,omitempty" jsonschema:"Range start date (YYYY-MM-DD). Default: 29 days before to."`
	To               string `json:"to,omitempty" jsonschema:"Range end date (YYYY-MM-DD). Default: today in timezone."`
	Project          string `json:"project,omitempty" jsonschema:"Filter by project."`
	Agent            string `json:"agent,omitempty" jsonschema:"Filter by agent."`
	Machine          string `json:"machine,omitempty" jsonschema:"Exact ID or alias, comma-separated IDs or aliases, or one unique whole display name. IDs and aliases take precedence; unknown or ambiguous selectors return an error."`
	IncludeOneShot   bool   `json:"include_one_shot,omitempty" jsonschema:"Include one-shot sessions. Default false."`
	IncludeAutomated bool   `json:"include_automated,omitempty" jsonschema:"Include automated sessions. Default false."`
}

func (t *toolset) analyticsRequest(in analyticsIn) (service.AnalyticsRequest, error) {
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return service.AnalyticsRequest{}, err
	}
	return service.AnalyticsRequest{
		From: in.From, To: t.reportEnd(in.To, zone), Timezone: zone, Project: in.Project, Agent: in.Agent, Machine: in.Machine,
		IncludeOneShot: in.IncludeOneShot, IncludeAutomated: in.IncludeAutomated,
	}, nil
}

// --- get_tool_usage ---

type toolUsageIn struct {
	Cursor      int `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	analyticsIn `json:",inline"`
}

type toolUsageOut struct {
	NextCursor                          *int   `json:"next_cursor,omitempty"`
	Timezone                            string `json:"timezone"`
	*analyticsdb.ToolsAnalyticsResponse `json:",inline"`
}

func (t *toolset) toolUsage(
	ctx context.Context, _ *mcp.CallToolRequest, in toolUsageIn,
) (*mcp.CallToolResult, *toolUsageOut, error) {
	filter, err := t.analyticsRequest(in.analyticsIn)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.svc.ToolAnalytics(ctx, filter)
	if err != nil {
		return nil, nil, err
	}
	page := *res
	out := &toolUsageOut{Timezone: filter.Timezone, ToolsAnalyticsResponse: &page}
	err = fitPage(ctx, in.Cursor, len(res.ByTool)+len(res.ByAgent)+len(res.Trend), &out.NextCursor, func(w rowWindow) any {
		page.ByTool = takeRows(&w, res.ByTool)
		page.ByAgent = takeRows(&w, res.ByAgent)
		page.Trend = takeRows(&w, res.Trend)
		return out
	})
	return nil, out, err
}

// --- get_skill_usage ---

type skillUsageIn struct {
	Cursor      int `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	analyticsIn `json:",inline"`
	Granularity string `json:"granularity,omitempty" jsonschema:"Bucket size: day, week (default), or month."`
}

type skillUsageOut struct {
	NextCursor                           *int   `json:"next_cursor,omitempty"`
	Timezone                             string `json:"timezone"`
	*analyticsdb.SkillsAnalyticsResponse `json:",inline"`
}

func (t *toolset) skillUsage(
	ctx context.Context, _ *mcp.CallToolRequest, in skillUsageIn,
) (*mcp.CallToolResult, *skillUsageOut, error) {
	filter, err := t.analyticsRequest(in.analyticsIn)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.svc.SkillAnalytics(ctx, service.SkillAnalyticsRequest{
		AnalyticsRequest: filter, Granularity: in.Granularity,
	})
	if err != nil {
		return nil, nil, err
	}
	page := *res
	out := &skillUsageOut{Timezone: filter.Timezone, SkillsAnalyticsResponse: &page}
	skills := res.BySkill
	total := len(skills) + len(res.Trend)
	build := func(w rowWindow) any {
		page.BySkill = takeRows(&w, skills)
		page.Trend = takeRows(&w, res.Trend)
		return out
	}
	err = fitPage(ctx, in.Cursor, total, &out.NextCursor, build)
	if errors.Is(err, errRowTooLarge) && in.Cursor < len(skills) {
		skills = slices.Clone(skills)
		skills[in.Cursor].ProjectBreakdown = nil
		err = fitPage(ctx, in.Cursor, total, &out.NextCursor, build)
	}
	return nil, out, err
}

// --- get_quality_signals ---

type qualitySignalsIn struct {
	Cursor      int `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	analyticsIn `json:",inline"`
	Signal      string `json:"signal,omitempty" jsonschema:"Also return example sessions for this signal, such as tool_failure_signals, tool_retries, edit_churn, outcome_errored, outcome_abandoned, high_pressure_sessions, runaway_tool_loop_count, or frustration_marker_count."`
	Examples    int    `json:"examples,omitempty" jsonschema:"Max example sessions when signal is set, default 5, max 20."`
}

type qualitySignalsOut struct {
	NextCursor *int                                  `json:"next_cursor,omitempty"`
	Timezone   string                                `json:"timezone"`
	Signals    *analyticsdb.SignalsAnalyticsResponse `json:"signals"`
	Examples   *analyticsdb.SignalSessionsResponse   `json:"examples,omitempty"`
}

func (t *toolset) qualitySignals(
	ctx context.Context, _ *mcp.CallToolRequest, in qualitySignalsIn,
) (*mcp.CallToolResult, qualitySignalsOut, error) {
	if in.Signal != "" && !analyticsdb.IsSupportedAnalyticsSignal(in.Signal) {
		return nil, qualitySignalsOut{}, fmt.Errorf("unsupported signal %q", in.Signal)
	}
	filter, err := t.analyticsRequest(in.analyticsIn)
	if err != nil {
		return nil, qualitySignalsOut{}, err
	}
	signals, err := t.svc.SignalAnalytics(ctx, filter)
	if err != nil {
		return nil, qualitySignalsOut{}, err
	}
	out := qualitySignalsOut{Timezone: filter.Timezone, Signals: signals}
	if in.Signal != "" {
		out.Examples, err = t.svc.SignalSessions(ctx, service.SignalSessionsRequest{
			AnalyticsRequest: filter, Signal: in.Signal,
			Limit: clampLimit(in.Examples, defaultSignalExamples, maxSignalExamples),
		})
		if err != nil {
			return nil, qualitySignalsOut{}, err
		}
	}
	page := *signals
	out.Signals = &page
	var examples []analyticsdb.SignalSessionExample
	if out.Examples != nil {
		copyExamples := *out.Examples
		out.Examples = &copyExamples
		examples = copyExamples.Sessions
	}
	err = fitPage(ctx, in.Cursor, len(examples)+len(signals.Trend)+len(signals.ByProject), &out.NextCursor, func(w rowWindow) any {
		if out.Examples != nil {
			out.Examples.Sessions = takeRows(&w, examples)
		}
		page.Trend = takeRows(&w, signals.Trend)
		page.ByProject = takeRows(&w, signals.ByProject)
		return out
	})
	return nil, out, err
}

// --- get_term_trends ---

type termTrendsIn struct {
	Cursor      int `json:"cursor,omitempty" jsonschema:"Resume from next_cursor."`
	analyticsIn `json:",inline"`
	Terms       []string `json:"terms" jsonschema:"Terms to count, one series each, max 12. Separate variants with |. Single words match on word boundaries and also count a plural formed by adding s."`
	Granularity string   `json:"granularity,omitempty" jsonschema:"Bucket size: day, week (default), or month."`
}

type termTrendsOut struct {
	NextCursor                       *int   `json:"next_cursor,omitempty"`
	Timezone                         string `json:"timezone"`
	*analyticsdb.TrendsTermsResponse `json:",inline"`
}

func (t *toolset) termTrends(
	ctx context.Context, _ *mcp.CallToolRequest, in termTrendsIn,
) (*mcp.CallToolResult, *termTrendsOut, error) {
	filter, err := t.analyticsRequest(in.analyticsIn)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.svc.TermTrends(ctx, service.TermTrendsRequest{
		AnalyticsRequest: filter, Terms: in.Terms, Granularity: in.Granularity,
	})
	if err != nil {
		return nil, nil, err
	}
	page := *res
	page.Series = slices.Clone(res.Series)
	out := &termTrendsOut{Timezone: filter.Timezone, TrendsTermsResponse: &page}
	err = fitPage(ctx, in.Cursor, len(res.Buckets), &out.NextCursor, func(w rowWindow) any {
		for i, series := range res.Series {
			points := w
			page.Series[i].Points = takeRows(&points, series.Points)
		}
		page.Buckets = takeRows(&w, res.Buckets)
		return out
	})
	return nil, out, err
}

// --- get_activity_report ---

type activityReportIn struct {
	Timezone       string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	Preset         string `json:"preset,omitempty" jsonschema:"day (default), week, month, or custom."`
	Date           string `json:"date,omitempty" jsonschema:"Day inside the day, week, or month to report (YYYY-MM-DD). Default: today in timezone."`
	From           string `json:"from,omitempty" jsonschema:"Custom range start (RFC3339)."`
	To             string `json:"to,omitempty" jsonschema:"Custom range end (RFC3339)."`
	Project        string `json:"project,omitempty" jsonschema:"Filter by project."`
	Agent          string `json:"agent,omitempty" jsonschema:"Filter by agent."`
	Machine        string `json:"machine,omitempty" jsonschema:"Exact ID or alias, comma-separated IDs or aliases, or one unique whole display name. IDs and aliases take precedence; unknown or ambiguous selectors return an error."`
	Automation     string `json:"automation,omitempty" jsonschema:"all (default), interactive, or automated."`
	SessionsSort   string `json:"sessions_sort,omitempty" jsonschema:"Order of the session list: agent_minutes (default) or cost, largest first."`
	SessionsLimit  int    `json:"sessions_limit,omitempty" jsonschema:"Sessions per page, default 20, max 100."`
	SessionsCursor int    `json:"sessions_cursor,omitempty" jsonschema:"Pagination cursor from a previous sessions_next_cursor."`
}

type activityReportOut struct {
	Timezone           string                `json:"timezone"`
	RangeStart         string                `json:"range_start"`
	RangeEnd           string                `json:"range_end"`
	Partial            bool                  `json:"partial" jsonschema:"True when the range extends past now."`
	Totals             activity.Totals       `json:"totals"`
	Peak               activity.Peak         `json:"peak" jsonschema:"Most agents running at once."`
	ByProject          []activity.KeyMinutes `json:"by_project"`
	ByModel            []activity.KeyMinutes `json:"by_model"`
	ByAgent            []activity.KeyMinutes `json:"by_agent"`
	Sessions           []activity.SessionRow `json:"sessions"`
	SessionsTotal      int                   `json:"sessions_total"`
	SessionsNextCursor *int                  `json:"sessions_next_cursor,omitempty"`
}

func (t *toolset) activityReport(
	ctx context.Context, _ *mcp.CallToolRequest, in activityReportIn,
) (*mcp.CallToolResult, activityReportOut, error) {
	if in.SessionsCursor < 0 {
		return nil, activityReportOut{}, errors.New("sessions_cursor must not be negative")
	}
	sortKey := activity.SessionSortAgentMinutes
	switch in.SessionsSort {
	case "", string(activity.SessionSortAgentMinutes):
	case string(activity.SessionSortCost):
		sortKey = activity.SessionSortCost
	default:
		return nil, activityReportOut{}, errors.New("sessions_sort must be agent_minutes or cost")
	}
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return nil, activityReportOut{}, err
	}
	report, err := t.svc.ActivityReport(ctx, service.ActivityReportRequest{
		Preset: in.Preset, Date: in.Date, From: in.From, To: in.To, Timezone: zone,
		Project: in.Project, Agent: in.Agent, Machine: in.Machine, Automation: in.Automation,
	})
	if err != nil {
		return nil, activityReportOut{}, err
	}
	breakdowns := len(report.ByModel) + len(report.ByAgent) + len(report.ByProject)
	page, err := activity.PageSessions(report.BySession, nil, activity.SessionPageOptions{
		Limit:  clampLimit(in.SessionsLimit, defaultActivitySessions, maxActivitySessions),
		Offset: max(in.SessionsCursor-breakdowns, 0), Sort: sortKey, Direction: "desc",
	})
	if err != nil {
		return nil, activityReportOut{}, err
	}
	out := activityReportOut{
		Timezone: report.Timezone, RangeStart: report.RangeStart, RangeEnd: report.RangeEnd,
		Partial: report.Partial, Totals: report.Totals, Peak: report.Peak,
		SessionsTotal: page.Total,
	}
	fits := func(n int) bool {
		w := rowWindow{min(in.SessionsCursor, breakdowns), n}
		out.ByModel = takeRows(&w, report.ByModel)
		out.ByAgent = takeRows(&w, report.ByAgent)
		out.ByProject = takeRows(&w, report.ByProject)
		out.Sessions = takeRows(&w, page.Sessions)
		next := in.SessionsCursor + n
		out.SessionsNextCursor = nil
		if next < breakdowns+page.Total {
			out.SessionsNextCursor = new(next)
		}
		return fitsResponse(ctx, out)
	}
	size := max(breakdowns-in.SessionsCursor, 0) + len(page.Sessions)
	if !fits(size) && fitPrefix(size, fits) == 0 {
		return nil, activityReportOut{}, errRowTooLarge
	}
	return nil, out, nil
}

// --- compare_usage ---

type compareUsageIn struct {
	Timezone  string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates, e.g. America/New_York. Default: the MCP server's local zone."`
	Dimension string `json:"dimension" jsonschema:"What the two sides name: model or project."`
	Left      string `json:"left" jsonschema:"Left side: one model or project name, or several separated by commas."`
	Right     string `json:"right" jsonschema:"Right side, in the same form as left."`
	From      string `json:"from,omitempty" jsonschema:"Range start date (YYYY-MM-DD)."`
	To        string `json:"to,omitempty" jsonschema:"Range end date (YYYY-MM-DD)."`
	Agent     string `json:"agent,omitempty" jsonschema:"Filter both sides by agent."`
	Machine   string `json:"machine,omitempty" jsonschema:"Exact ID or alias, comma-separated IDs or aliases, or one unique whole display name. IDs and aliases take precedence; unknown or ambiguous selectors return an error."`
}

type compareUsageOut struct {
	Timezone                                 string `json:"timezone"`
	*service.UsagePairwiseComparisonResponse `json:",inline"`
}

func (t *toolset) compareUsage(
	ctx context.Context, _ *mcp.CallToolRequest, in compareUsageIn,
) (*mcp.CallToolResult, *compareUsageOut, error) {
	if in.Dimension != "model" && in.Dimension != "project" {
		return nil, nil, errors.New("dimension must be model or project")
	}
	zone, err := toolTimezone(in.Timezone)
	if err != nil {
		return nil, nil, err
	}
	res, err := t.svc.UsagePairwiseComparison(ctx, service.UsagePairwiseComparisonRequest{
		From: in.From, To: t.reportEnd(in.To, zone), Timezone: zone, Agent: in.Agent, Machine: in.Machine,
		// Count one-shot sessions like get_usage_summary does.
		IncludeOneShot: true,
		LeftDimension:  in.Dimension, LeftValue: in.Left,
		RightDimension: in.Dimension, RightValue: in.Right,
	})
	if err != nil {
		return nil, nil, err
	}
	return nil, &compareUsageOut{Timezone: zone, UsagePairwiseComparisonResponse: res}, nil
}
