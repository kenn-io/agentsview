package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/timeutil"

	"github.com/danielgtaylor/huma/v2"
)

func (s *Server) registerAnalyticsRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/analytics")
	configureRouteGroup(group, "Analytics")

	s.get(group, "/summary", "Get analytics summary", s.humaAnalyticsSummary)
	s.get(group, "/activity", "Get analytics activity", s.humaAnalyticsActivity)
	s.get(group, "/heatmap", "Get analytics heatmap", s.humaAnalyticsHeatmap)
	s.get(group, "/projects", "Get analytics by project", s.humaAnalyticsProjects)
	s.get(group, "/hour-of-week", "Get analytics by hour of week", s.humaAnalyticsHourOfWeek)
	s.get(group, "/sessions", "Get session shape analytics", s.humaAnalyticsSessionShape)
	s.get(group, "/velocity", "Get velocity analytics", s.humaAnalyticsVelocity)
	s.get(group, "/tools", "Get tool analytics", s.humaAnalyticsTools)
	s.get(group, "/skills", "Get skill analytics", s.humaAnalyticsSkills)
	s.get(group, "/top-sessions", "Get top sessions", s.humaAnalyticsTopSessions)
	s.get(group, "/signals", "Get signal analytics", s.humaAnalyticsSignals)
	s.get(group, "/signal-sessions", "Get signal session examples", s.humaAnalyticsSignalSessions)
}

type analyticsGranularity string

type heatmapMetric string

type topSessionMetric string

type AnalyticsFilterInput struct {
	From             string           `query:"from" format:"date" doc:"Range start date"`
	To               string           `query:"to" format:"date" doc:"Range end date"`
	Timezone         string           `query:"timezone" doc:"IANA timezone name"`
	Machine          string           `query:"machine" doc:"Exact machine ID or alias, comma-separated IDs or aliases, or a unique whole display label (case-sensitive). Blank means all machines; unknown or ambiguous values return HTTP 400."`
	Project          string           `query:"project" doc:"Filter by project"`
	ExcludeProject   string           `query:"exclude_project" doc:"Exclude a project"`
	GitBranch        string           `query:"git_branch" doc:"Filter by branch name; multiple names use the branch list separator, and legacy project-qualified values remain accepted"`
	Agent            string           `query:"agent" doc:"Filter by agent"`
	Model            string           `query:"model" doc:"Comma-separated model filter"`
	DayOfWeek        optionalIntParam `query:"dow" minimum:"0" maximum:"6" doc:"Day of week, Monday=0 through Sunday=6"`
	Hour             optionalIntParam `query:"hour" minimum:"0" maximum:"23" doc:"Hour of day, 0 through 23"`
	WeekHours        string           `query:"week_hours" doc:"Comma-separated hours of the week, from 0 (Monday 00:00) through 167 (Sunday 23:00). Only the local SQLite archive supports it."`
	MinUserMessages  int              `query:"min_user_messages" minimum:"0" doc:"Minimum user message count"`
	ActiveSince      string           `query:"active_since" format:"date-time" doc:"Filter sessions active since this RFC3339 timestamp"`
	AutomatedScope   string           `query:"automated_scope" enum:"human,all,automated" doc:"Automation scope"`
	IncludeOneShot   bool             `query:"include_one_shot" doc:"Include one-shot sessions"`
	IncludeAutomated bool             `query:"include_automated" doc:"Include automated sessions"`
	Termination      string           `query:"termination" doc:"Filter by termination reason"`
}

type analyticsSummaryInput struct {
	AnalyticsFilterInput
	GroupModels bool `query:"group_models" doc:"Include model aliases for display grouping"`
}

type analyticsSummaryResponse struct {
	analyticsdb.AnalyticsSummary
	ModelAliases map[string]string `json:"model_aliases,omitempty"`
}

type analyticsActivityInput struct {
	AnalyticsFilterInput
	Granularity analyticsGranularity `query:"granularity" enum:"day,week,month" default:"day" doc:"Time bucket granularity"`
}

type analyticsSkillsInput struct {
	AnalyticsFilterInput
	Granularity analyticsGranularity `query:"granularity" enum:"day,week,month" default:"week" doc:"Trend bucket granularity"`
}

type analyticsHeatmapInput struct {
	AnalyticsFilterInput
	Metric heatmapMetric `query:"metric" enum:"messages,sessions,output_tokens" default:"messages" doc:"Heatmap metric"`
}

type analyticsTopSessionsInput struct {
	AnalyticsFilterInput
	Metric topSessionMetric `query:"metric" enum:"messages,duration,output_tokens" default:"messages" doc:"Ranking metric"`
}

type analyticsSignalSessionsInput struct {
	ToolCategory string `query:"tool_category" doc:"Tool category for a tool rate"`
	ToolName     string `query:"tool_name" doc:"Tool name for a tool rate"`
	Offset       int    `query:"offset" minimum:"0" default:"0" doc:"Session evidence offset for a tool rate"`
	AnalyticsFilterInput
	Signal string `query:"signal" required:"true" doc:"Signal name"`
	Limit  int    `query:"limit" minimum:"0" maximum:"20" default:"10" doc:"Maximum number of session examples"`
}

func (s *Server) analyticsFilterFromInput(ctx context.Context, in AnalyticsFilterInput) (db.AnalyticsFilter, error) {
	tz := in.Timezone
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return db.AnalyticsFilter{}, apiError(http.StatusBadRequest, "invalid timezone: "+tz)
	}
	from, to := service.DefaultDateRange(in.From, in.To, time.Now().UTC())
	if !timeutil.IsValidDate(from) || !timeutil.IsValidDate(to) {
		return db.AnalyticsFilter{}, apiError(http.StatusBadRequest, "invalid date format: use YYYY-MM-DD")
	}
	if from > to {
		return db.AnalyticsFilter{}, apiError(http.StatusBadRequest, "from must not be after to")
	}
	if in.ActiveSince != "" && !timeutil.IsValidTimestamp(in.ActiveSince) {
		return db.AnalyticsFilter{}, apiError(http.StatusBadRequest, "invalid active_since: use RFC3339 timestamp")
	}
	weekHours, err := db.ParseWeekHours(in.WeekHours)
	if err != nil {
		return db.AnalyticsFilter{}, apiError(http.StatusBadRequest, err.Error())
	}
	if _, local := s.db.(*archivedb.DB); weekHours.Active() && !local {
		return db.AnalyticsFilter{}, apiError(http.StatusNotImplemented, "week_hours needs the local SQLite archive")
	}
	machine, err := db.ResolveMachineFilter(ctx, s.db, in.Machine)
	if err != nil {
		return db.AnalyticsFilter{}, serverError(err)
	}
	if n, ok := s.db.(interface{ NoteAnalyticsTimezone(string) }); ok {
		n.NoteAnalyticsTimezone(tz)
	}
	return db.AnalyticsFilter{
		From:             from,
		To:               to,
		Machine:          machine,
		Project:          in.Project,
		ExcludeProject:   in.ExcludeProject,
		GitBranch:        in.GitBranch,
		Agent:            in.Agent,
		Model:            s.modelGroups.Expand(in.Model),
		Timezone:         tz,
		DayOfWeek:        optionalIntValue(in.DayOfWeek),
		Hour:             optionalIntValue(in.Hour),
		WeekHours:        weekHours,
		MinUserMessages:  in.MinUserMessages,
		ExcludeOneShot:   !in.IncludeOneShot,
		ExcludeAutomated: !in.IncludeAutomated,
		AutomatedScope:   in.AutomatedScope,
		ActiveSince:      in.ActiveSince,
		Termination:      in.Termination,
	}, nil
}

func (s *Server) humaAnalyticsSummary(
	ctx context.Context,
	in *analyticsSummaryInput,
) (*jsonOutput[analyticsSummaryResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, in.AnalyticsFilterInput)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsSummary(ctx, f)
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	response := analyticsSummaryResponse{AnalyticsSummary: result}
	if in.GroupModels {
		response.ModelAliases = s.modelGroups.Aliases()
	}
	return &jsonOutput[analyticsSummaryResponse]{Body: response}, nil
}

func (s *Server) humaAnalyticsActivity(
	ctx context.Context,
	in *analyticsActivityInput,
) (*jsonOutput[analyticsdb.ActivityResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, in.AnalyticsFilterInput)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsActivity(ctx, f, string(in.Granularity))
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.ActivityResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsHeatmap(
	ctx context.Context,
	in *analyticsHeatmapInput,
) (*jsonOutput[analyticsdb.HeatmapResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, in.AnalyticsFilterInput)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsHeatmap(ctx, f, string(in.Metric))
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.HeatmapResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsProjects(
	ctx context.Context,
	in *AnalyticsFilterInput,
) (*jsonOutput[analyticsdb.ProjectsAnalyticsResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, *in)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsProjects(ctx, f)
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.ProjectsAnalyticsResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsHourOfWeek(
	ctx context.Context,
	in *AnalyticsFilterInput,
) (*jsonOutput[analyticsdb.HourOfWeekResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, *in)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsHourOfWeek(ctx, f)
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.HourOfWeekResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsSessionShape(
	ctx context.Context,
	in *AnalyticsFilterInput,
) (*jsonOutput[analyticsdb.SessionShapeResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, *in)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsSessionShape(ctx, f)
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.SessionShapeResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsVelocity(
	ctx context.Context,
	in *AnalyticsFilterInput,
) (*jsonOutput[analyticsdb.VelocityResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, *in)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsVelocity(ctx, f)
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.VelocityResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsTools(
	ctx context.Context,
	in *AnalyticsFilterInput,
) (*jsonOutput[analyticsdb.ToolsAnalyticsResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, *in)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsTools(ctx, f)
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.ToolsAnalyticsResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsSkills(
	ctx context.Context,
	in *analyticsSkillsInput,
) (*jsonOutput[analyticsdb.SkillsAnalyticsResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, in.AnalyticsFilterInput)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsSkills(ctx, f, string(in.Granularity))
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.SkillsAnalyticsResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsTopSessions(
	ctx context.Context,
	in *analyticsTopSessionsInput,
) (*jsonOutput[analyticsdb.TopSessionsResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, in.AnalyticsFilterInput)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsTopSessions(ctx, f, string(in.Metric))
	if err != nil {
		return nil, internalError("analytics error", err)
	}
	return &jsonOutput[analyticsdb.TopSessionsResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsSignals(
	ctx context.Context,
	in *AnalyticsFilterInput,
) (*jsonOutput[analyticsdb.SignalsAnalyticsResponse], error) {
	f, err := s.analyticsFilterFromInput(ctx, *in)
	if err != nil {
		return nil, err
	}
	result, err := s.db.GetAnalyticsSignals(ctx, f)
	if err != nil {
		return nil, internalError("analytics signals error", err)
	}
	return &jsonOutput[analyticsdb.SignalsAnalyticsResponse]{Body: result}, nil
}

func (s *Server) humaAnalyticsSignalSessions(
	ctx context.Context,
	in *analyticsSignalSessionsInput,
) (*jsonOutput[analyticsdb.SignalSessionsResponse], error) {
	if !analyticsdb.IsToolMetric(in.Signal) && (in.Offset > 0 || in.ToolName != "" || in.ToolCategory != "") {
		return nil, apiError(http.StatusBadRequest, "offset and tool filters require a tool rate signal")
	}
	f, err := s.analyticsFilterFromInput(ctx, in.AnalyticsFilterInput)
	if err != nil {
		return nil, err
	}
	f.ToolName, f.ToolCategory, f.EvidenceOffset = in.ToolName, in.ToolCategory, in.Offset
	result, err := s.db.GetAnalyticsSignalSessions(
		ctx, f, in.Signal, in.Limit,
	)
	if err != nil {
		if errors.Is(err, analyticsdb.ErrUnsupportedAnalyticsSignal) {
			return nil, apiError(http.StatusBadRequest,
				"unsupported signal")
		}
		return nil, internalError("analytics signal sessions error", err)
	}
	return &jsonOutput[analyticsdb.SignalSessionsResponse]{Body: result}, nil
}
