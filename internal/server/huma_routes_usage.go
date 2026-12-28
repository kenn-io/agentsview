package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
)

func (s *Server) registerUsageRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/usage")
	configureRouteGroup(group, "Usage")

	// A cold report builds the requested usage data before returning exact
	// totals. Its lifetime is the request context, not the normal write limit.
	s.getLong(group, "/summary", "Get usage summary", s.humaUsageSummary)
	s.stream(group, http.MethodGet, "/summary/stream", "Get usage summary with progress", s.humaUsageSummaryStream)
	s.getLong(group, "/hourly", "Get hourly usage", s.humaUsageHourly)
	s.getLong(group, "/comparison", "Get usage comparison", s.humaUsageComparison)
	s.getLong(group, "/pairwise-comparison",
		"Get usage pairwise comparison", s.humaUsagePairwiseComparison,
	)
	deltaSchema := s.api.OpenAPI().Components.Schemas.Map()["ServiceUsagePairwiseComparisonDelta"]
	if deltaSchema == nil {
		panic("pairwise comparison delta OpenAPI schema is missing")
	}
	costPerSessionSchema := deltaSchema.Properties["costPerSessionDelta"]
	if costPerSessionSchema == nil || costPerSessionSchema.Ref == "" {
		panic("costPerSessionDelta OpenAPI reference is missing")
	}
	costPerSessionSchema.AnyOf = []*huma.Schema{
		{Ref: costPerSessionSchema.Ref},
		{Type: "null"},
	}
	costPerSessionSchema.Ref = ""
	s.getLong(group, "/top-sessions", "Get top usage sessions", s.humaUsageTopSessions)
}

type UsageFilterInput struct {
	From              string `query:"from" format:"date" doc:"Range start date"`
	To                string `query:"to" format:"date" doc:"Range end date"`
	Timezone          string `query:"timezone" doc:"IANA timezone name"`
	Agent             string `query:"agent" doc:"Filter by agent"`
	Project           string `query:"project" doc:"Filter by project"`
	ProjectKey        string `query:"project_key" doc:"Filter by an opaque project key"`
	Machine           string `query:"machine" doc:"Exact machine ID or alias, comma-separated IDs or aliases, or a unique whole display label (case-sensitive). Blank means all machines; unknown or ambiguous values return HTTP 400."`
	GitBranch         string `query:"git_branch" doc:"Filter by branch name; multiple names use the branch list separator, and legacy project-qualified values remain accepted"`
	SelectedGitBranch string `query:"selected_git_branch" doc:"Second branch include list, matched against git_branch by branch name and project; project-qualified values may use opaque project keys"`
	ExcludeProject    string `query:"exclude_project" doc:"Exclude a project"`
	ExcludeProjectKey string `query:"exclude_project_key" doc:"Exclude an opaque project key"`
	ExcludeAgent      string `query:"exclude_agent" doc:"Exclude an agent"`
	ExcludeModel      string `query:"exclude_model" doc:"Exclude a model"`
	Model             string `query:"model" doc:"Filter by model"`
	MinUserMessages   int    `query:"min_user_messages" minimum:"0" doc:"Minimum user message count"`
	ActiveSince       string `query:"active_since" format:"date-time" doc:"Filter sessions active since this RFC3339 timestamp"`
	Termination       string `query:"termination" doc:"Filter by termination status"`
	IncludeOneShot    bool   `query:"include_one_shot" default:"true" doc:"Include one-shot sessions"`
	IncludeAutomated  bool   `query:"include_automated" doc:"Include automated sessions"`
	NoDefaultRange    bool   `query:"no_default_range" doc:"Preserve omitted from/to without applying default range"`
	Breakdowns        bool   `query:"breakdowns" default:"true" doc:"Include per-model, per-project, and per-agent breakdowns"`
	BranchBreakdowns  bool   `query:"branch_breakdowns" default:"false" doc:"Include per-project branch breakdowns"`
	SessionCounts     bool   `query:"session_counts" default:"true" doc:"Include distinct session counts"`
}

type UsageSummaryInput struct {
	GroupModels bool `query:"group_models" doc:"Group model aliases in report rows"`
	UsageFilterInput
}

type UsageHourlyInput struct {
	From              string `query:"from" format:"date" doc:"Range start date (defaults to to, or today in timezone when both omitted)"`
	To                string `query:"to" format:"date" doc:"Range end date (defaults to from, or today in timezone when both omitted; max 31 days inclusive)"`
	Timezone          string `query:"timezone" doc:"IANA timezone name"`
	Agent             string `query:"agent" doc:"Filter by agent"`
	Project           string `query:"project" doc:"Filter by project"`
	ProjectKey        string `query:"project_key" doc:"Filter by an opaque project key"`
	Machine           string `query:"machine" doc:"Exact machine ID or alias, comma-separated IDs or aliases, or a unique whole display label (case-sensitive). Blank means all machines; unknown or ambiguous values return HTTP 400."`
	GitBranch         string `query:"git_branch" doc:"Filter by branch name; multiple names use the branch list separator, and legacy project-qualified values remain accepted"`
	SelectedGitBranch string `query:"selected_git_branch" doc:"Second branch include list, matched against git_branch by branch name and project; project-qualified values may use opaque project keys"`
	ExcludeProject    string `query:"exclude_project" doc:"Exclude a project"`
	ExcludeProjectKey string `query:"exclude_project_key" doc:"Exclude an opaque project key"`
	ExcludeAgent      string `query:"exclude_agent" doc:"Exclude an agent"`
	ExcludeModel      string `query:"exclude_model" doc:"Exclude a model"`
	Model             string `query:"model" doc:"Filter by model"`
	MinUserMessages   int    `query:"min_user_messages" minimum:"0" doc:"Minimum user message count"`
	ActiveSince       string `query:"active_since" format:"date-time" doc:"Filter sessions active since this RFC3339 timestamp"`
	Termination       string `query:"termination" doc:"Filter by termination status"`
	IncludeOneShot    bool   `query:"include_one_shot" default:"true" doc:"Include one-shot sessions"`
	IncludeAutomated  bool   `query:"include_automated" doc:"Include automated sessions"`
}

func usageHourlyRequestFromInput(in UsageHourlyInput) service.UsageRequest {
	return service.UsageRequest{
		From:              in.From,
		To:                in.To,
		Timezone:          in.Timezone,
		Agent:             in.Agent,
		Project:           in.Project,
		ProjectKey:        in.ProjectKey,
		Machine:           in.Machine,
		GitBranch:         in.GitBranch,
		SelectedGitBranch: in.SelectedGitBranch,
		ExcludeProject:    in.ExcludeProject,
		ExcludeProjectKey: in.ExcludeProjectKey,
		ExcludeAgent:      in.ExcludeAgent,
		ExcludeModel:      in.ExcludeModel,
		Model:             in.Model,
		MinUserMessages:   in.MinUserMessages,
		ActiveSince:       in.ActiveSince,
		Termination:       in.Termination,
		IncludeOneShot:    in.IncludeOneShot,
		IncludeAutomated:  in.IncludeAutomated,
	}
}

type usagePartialSummaryInput struct {
	UsageSummaryInput
	Partial bool `query:"partial" doc:"Allow installed totals while usage catches up"`
}

func usageSummaryRequestFromInput(in UsageSummaryInput) service.UsageRequest {
	req := usageRequestFromInput(in.UsageFilterInput)
	req.GroupModels = in.GroupModels
	return req
}

type usageTopSessionsInput struct {
	UsageFilterInput
	Limit      int    `query:"limit" minimum:"0" maximum:"100" default:"20" doc:"Maximum number of sessions"`
	Sort       string `query:"sort" enum:"cost,tokens" default:"cost" doc:"Rank sessions by cost or selected token types"`
	GroupBy    string `query:"group_by" enum:"group" doc:"Merge sessions by project and group; a trailing row with no session or group ID sums rows past limit"`
	TokenTypes string `query:"token_types" doc:"Comma-separated token counters for token ranking: input, cache_write, cache_read, output"`
}

type usageComparisonInput struct {
	UsageFilterInput
	CurrentMicrodollars int64 `query:"current_microdollars" required:"true" minimum:"0" doc:"Current period total cost in microdollars"`
}

type usagePairwiseComparisonInput struct {
	UsageSummaryInput
	LeftDimension     string `query:"left_dimension" doc:"Left-side comparison dimension; omit all four sides for the default pair"`
	LeftValue         string `query:"left_value" doc:"Left-side comparison value; opaque project key for the project dimension"`
	RightDimension    string `query:"right_dimension" doc:"Right-side comparison dimension"`
	RightValue        string `query:"right_value" doc:"Right-side comparison value; opaque project key for the project dimension"`
	FallbackToDefault bool   `query:"fallback_to_default" doc:"Use the default pair if either supplied side is absent from the scope's cost ranking"`
}

// usageRequestFromInput maps the HTTP query-param struct to the
// transport-neutral service.UsageRequest.
func usageRequestFromInput(in UsageFilterInput) service.UsageRequest {
	return service.UsageRequest{
		From:              in.From,
		To:                in.To,
		Timezone:          in.Timezone,
		Agent:             in.Agent,
		Project:           in.Project,
		ProjectKey:        in.ProjectKey,
		Machine:           in.Machine,
		GitBranch:         in.GitBranch,
		SelectedGitBranch: in.SelectedGitBranch,
		ExcludeProject:    in.ExcludeProject,
		ExcludeProjectKey: in.ExcludeProjectKey,
		ExcludeAgent:      in.ExcludeAgent,
		ExcludeModel:      in.ExcludeModel,
		Model:             in.Model,
		MinUserMessages:   in.MinUserMessages,
		ActiveSince:       in.ActiveSince,
		Termination:       in.Termination,
		IncludeOneShot:    in.IncludeOneShot,
		IncludeAutomated:  in.IncludeAutomated,
		NoDefaultRange:    in.NoDefaultRange,
		Breakdowns:        &in.Breakdowns,
		BranchBreakdowns:  &in.BranchBreakdowns,
		SessionCounts:     &in.SessionCounts,
	}
}

func usagePairwiseRequestFromInput(
	in usagePairwiseComparisonInput,
) (service.UsagePairwiseComparisonRequest, error) {
	if in.LeftDimension == "" && in.LeftValue == "" && in.RightDimension == "" && in.RightValue == "" {
		return service.UsagePairwiseComparisonRequest{UsageRequest: usageSummaryRequestFromInput(in.UsageSummaryInput)}, nil
	}
	if in.LeftDimension == "" || in.LeftValue == "" {
		return service.UsagePairwiseComparisonRequest{}, &service.UsageInputError{
			Msg: "left side requires left_dimension and left_value",
		}
	}
	if in.RightDimension == "" || in.RightValue == "" {
		return service.UsagePairwiseComparisonRequest{}, &service.UsageInputError{
			Msg: "right side requires right_dimension and right_value",
		}
	}
	return service.UsagePairwiseComparisonRequest{
		UsageRequest:      usageSummaryRequestFromInput(in.UsageSummaryInput),
		LeftDimension:     in.LeftDimension,
		LeftValue:         in.LeftValue,
		RightDimension:    in.RightDimension,
		RightValue:        in.RightValue,
		FallbackToDefault: in.FallbackToDefault,
	}, nil
}

// usageFilterFromInput validates and builds a usagedb.UsageFilter via the
// shared service validator (the single source of truth, also used by the
// usage-summary seam method), mapping a validation failure to HTTP 400.
func (s *Server) usageFilterFromInput(
	ctx context.Context, in UsageFilterInput,
) (usagedb.UsageFilter, error) {
	machine, err := db.ResolveMachineFilter(ctx, s.db, in.Machine)
	if err != nil {
		return usagedb.UsageFilter{}, usageSummaryAPIError(err)
	}
	in.Machine = machine
	req := usageRequestFromInput(in)
	req, err = service.ResolveUsageProjectKeys(
		ctx, s.db, req,
	)
	if err == nil {
		var f usagedb.UsageFilter
		f, err = service.BuildUsageFilter(req, s.modelGroups)
		if err == nil {
			return f, nil
		}
	}
	if ue, ok := errors.AsType[*service.UsageInputError](err); ok {
		return usagedb.UsageFilter{}, usageInputAPIError(ue)
	}
	return usagedb.UsageFilter{}, err
}

func (s *Server) humaUsageHourly(
	ctx context.Context,
	in *UsageHourlyInput,
) (*jsonOutput[UsageHourlyResponse], error) {
	req := usageHourlyRequestFromInput(*in)
	res, err := s.sessions.UsageHourly(ctx, req)
	if err != nil {
		return nil, usageSummaryAPIError(err)
	}
	return &jsonOutput[UsageHourlyResponse]{
		Body: usageHourlyResponseFromService(res),
	}, nil
}

func (s *Server) humaUsageSummary(
	ctx context.Context,
	in *usagePartialSummaryInput,
) (*jsonOutput[UsageSummaryResponse], error) {
	req := usageSummaryRequestFromInput(in.UsageSummaryInput)
	req.Partial = in.Partial
	res, err := s.sessions.UsageSummary(ctx, req)
	if err != nil {
		return nil, usageSummaryAPIError(err)
	}
	return &jsonOutput[UsageSummaryResponse]{
		Body: usageSummaryResponseFromService(res),
	}, nil
}

func usageSummaryAPIError(err error) error {
	if ue, ok := errors.AsType[*service.UsageInputError](err); ok {
		return usageInputAPIError(ue)
	}
	if handled := handleHumaContextError(err); handled != nil {
		return handled
	}
	if handled := handleHumaReadOnly(err); handled != nil {
		return handled
	}
	return internalError("usage summary error", err)
}

func (s *Server) humaUsageSummaryStream(
	ctx context.Context, in *UsageSummaryInput,
) (*huma.StreamResponse, error) {
	// Resolve the machine and project keys before the stream starts so an
	// unknown selector is a 400 like /usage/summary, not a 200 followed by an
	// SSE error event. The resolved request has no keys left, so UsageSummary
	// skips them.
	req := usageSummaryRequestFromInput(*in)
	machine, err := db.ResolveMachineFilter(ctx, s.db, req.Machine)
	if err == nil {
		req.Machine = machine
		req, err = service.ResolveUsageProjectKeys(ctx, s.db, req)
	}
	if err == nil {
		_, err = service.BuildUsageFilter(req, s.modelGroups)
	}
	if err != nil {
		return nil, usageSummaryAPIError(err)
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		req.Progress = func(phase string) {
			if !stream.SendJSON("progress", map[string]string{"detail": phase}) {
				cancel()
			}
		}
		req.Progress("Preparing usage report from the archive")
		summary, err := s.sessions.UsageSummary(ctx, req)
		if err != nil {
			if err := usageSummaryAPIError(err); err != nil {
				stream.SendJSON("error", map[string]string{"error": err.Error()})
			}
			return
		}
		stream.SendJSON("done", usageSummaryResponseFromService(summary))
	}}, nil
}

func (s *Server) humaUsageComparison(
	ctx context.Context,
	in *usageComparisonInput,
) (*jsonOutput[Comparison], error) {
	f, err := s.usageFilterFromInput(ctx, in.UsageFilterInput)
	if err != nil {
		return nil, err
	}
	if in.NoDefaultRange && (f.From == "" || f.To == "") {
		return nil, apiError(
			http.StatusBadRequest,
			"usage comparison requires from and to when no_default_range is true",
		)
	}
	comparison, err := s.computeUsageComparison(ctx, f, money.Money{
		Microdollars: in.CurrentMicrodollars,
	})
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("usage comparison error", err)
	}
	return &jsonOutput[Comparison]{Body: *comparison}, nil
}

func (s *Server) humaUsagePairwiseComparison(
	ctx context.Context,
	in *usagePairwiseComparisonInput,
) (*jsonOutput[service.UsagePairwiseComparisonResponse], error) {
	req, err := usagePairwiseRequestFromInput(*in)
	if err != nil {
		if ue, ok := errors.AsType[*service.UsageInputError](err); ok {
			return nil, usageInputAPIError(ue)
		}
		return nil, err
	}
	comparison, err := s.sessions.UsagePairwiseComparison(ctx, req)
	if err != nil {
		if ue, ok := errors.AsType[*service.UsageInputError](err); ok {
			return nil, usageInputAPIError(ue)
		}
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("usage pairwise comparison error", err)
	}
	return &jsonOutput[service.UsagePairwiseComparisonResponse]{
		Body: *comparison,
	}, nil
}

func usageInputAPIError(err *service.UsageInputError) error {
	if err.Code != "" {
		return apiErrorWithCode(http.StatusBadRequest, err.Code, err.Msg)
	}
	return apiError(http.StatusBadRequest, err.Msg)
}

func (s *Server) computeUsageComparison(
	ctx context.Context,
	f usagedb.UsageFilter,
	currentCost money.Money,
) (*Comparison, error) {
	fromT, err := time.Parse("2006-01-02", f.From)
	if err != nil {
		return nil, err
	}
	toT, err := time.Parse("2006-01-02", f.To)
	if err != nil {
		return nil, err
	}
	days := int(toT.Sub(fromT).Hours()/24) + 1
	priorTo := fromT.AddDate(0, 0, -1)
	priorFrom := priorTo.AddDate(0, 0, -(days - 1))
	priorFilter := f
	priorFilter.From = priorFrom.Format("2006-01-02")
	priorFilter.To = priorTo.Format("2006-01-02")
	priorFilter.ProjectLabels = slices.Clone(f.ProjectLabels)
	priorFilter.ExcludeProjectLabels = slices.Clone(f.ExcludeProjectLabels)
	priorFilter.Breakdowns = false
	priorFilter.BranchBreakdowns = false
	priorFilter.SkipSessionCounts = true
	priorResult, err := s.db.GetDailyUsage(ctx, priorFilter)
	if err != nil {
		return nil, err
	}
	c := &Comparison{
		PriorFrom:      priorFilter.From,
		PriorTo:        priorFilter.To,
		PriorTotalCost: priorResult.Totals.TotalCost,
	}
	if c.PriorTotalCost.Microdollars > 0 {
		delta, err := money.Sub(currentCost, c.PriorTotalCost)
		if err != nil {
			return nil, fmt.Errorf("computing usage comparison delta: %w", err)
		}
		c.DeltaPct = float64(delta.Microdollars) /
			float64(c.PriorTotalCost.Microdollars)
	}
	return c, nil
}

func (s *Server) humaUsageTopSessions(
	ctx context.Context,
	in *usageTopSessionsInput,
) (*jsonOutput[[]usagedb.TopSessionEntry], error) {
	f, err := s.usageFilterFromInput(ctx, in.UsageFilterInput)
	if err != nil {
		return nil, err
	}
	f.TopSessionsByGroup = in.GroupBy == "group"
	f.Breakdowns = false
	f.BranchBreakdowns = false
	switch strings.ToLower(strings.TrimSpace(in.Sort)) {
	case "", usagedb.TopSessionsSortCost:
		f.TopSessionsSort = usagedb.TopSessionsSortCost
	case usagedb.TopSessionsSortTokens:
		f.TopSessionsSort = usagedb.TopSessionsSortTokens
	default:
		return nil, huma.Error400BadRequest("sort must be cost or tokens")
	}
	f.TopSessionsTokenTypes, err = usagedb.ParseUsageTokenTypes(in.TokenTypes)
	if err != nil {
		return nil, huma.Error400BadRequest(
			"invalid token_types: " + err.Error(),
		)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	entries, err := s.db.GetTopSessionsByCost(ctx, f, limit)
	if err != nil {
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		return nil, internalError("usage top sessions error", err)
	}
	return &jsonOutput[[]usagedb.TopSessionEntry]{Body: entries}, nil
}
