// ABOUTME: Usage-summary request/response types, validation, and the
// ABOUTME: fold/cache aggregation shared by both SessionService backends.
package service

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

// UsageRequest is the transport-neutral usage-summary input. Fields use
// the include_* polarity of the HTTP query parameters; BuildUsageFilter
// inverts them to the db layer's exclude_* form.
type UsageRequest struct {
	Partial           bool   `json:"partial,omitempty"`
	From              string `json:"from,omitempty"`
	To                string `json:"to,omitempty"`
	Timezone          string `json:"timezone,omitempty"`
	Agent             string `json:"agent,omitempty"`
	Project           string `json:"project,omitempty"`
	Machine           string `json:"machine,omitempty"`
	GitBranch         string `json:"git_branch,omitempty"`
	ExcludeProject    string `json:"exclude_project,omitempty"`
	ProjectKey        string `json:"project_key,omitempty"`
	ExcludeProjectKey string `json:"exclude_project_key,omitempty"`
	ExcludeAgent      string `json:"exclude_agent,omitempty"`
	ExcludeModel      string `json:"exclude_model,omitempty"`
	Model             string `json:"model,omitempty"`
	GroupModels       bool   `json:"group_models,omitempty"`
	MinUserMessages   int    `json:"min_user_messages,omitempty"`
	ActiveSince       string `json:"active_since,omitempty"`
	Termination       string `json:"termination,omitempty"`
	IncludeOneShot    bool   `json:"include_one_shot,omitempty"`
	IncludeAutomated  bool   `json:"include_automated,omitempty"`
	NoDefaultRange    bool   `json:"no_default_range,omitempty"`
	Breakdowns        *bool  `json:"breakdowns,omitempty"`
	BranchBreakdowns  *bool  `json:"branch_breakdowns,omitempty"`
	SessionCounts     *bool  `json:"session_counts,omitempty"`
	// SelectedGitBranch is a second branch include list, ANDed with
	// GitBranch. The usage page sends its own branch selection here, apart
	// from the shared branch filter, so the server can match the two after it
	// resolves opaque project keys to the labels legacy values use.
	SelectedGitBranch string `json:"selected_git_branch,omitempty"`
	// ProjectLabels and ExcludeProjectLabels carry exact internal labels
	// resolved from opaque keys. Unlike the public string fields, they are
	// never parsed as comma-separated transport input.
	ProjectLabels        []string `json:"-"`
	ExcludeProjectLabels []string `json:"-"`

	// Progress is local to a streaming request and is never serialized.
	Progress func(string) `json:"-"`
}

// ResolveUsageProjectKeys translates opaque project-label keys back to the
// source labels understood by storage queries. The translation stays inside
// the local data boundary; callers never need the raw label carried by an
// unsafe path-like project name.
func ResolveUsageProjectKeys(
	ctx context.Context, store db.Store, req UsageRequest,
) (UsageRequest, error) {
	if req.ExcludeProjectKey == "" && req.ProjectKey == "" &&
		!strings.Contains(req.GitBranch, "pl1:sha256:") &&
		!strings.Contains(req.SelectedGitBranch, "pl1:sha256:") {
		return req, nil
	}
	byKey, err := projectKeyCatalog(ctx, store)
	if err != nil {
		return UsageRequest{}, err
	}
	if req.ProjectKey != "" {
		resolved, err := usageProjectKeyLabels(byKey, req.ProjectKey)
		if err != nil {
			return UsageRequest{}, err
		}
		if len(resolved) == 0 {
			return UsageRequest{}, &UsageInputError{Code: UsageErrorCodeUnknownProjectKey, Msg: "unknown project key"}
		}
		labels, ok := intersectValues(append(splitCSVTokens(req.Project), req.ProjectLabels...), resolved)
		if ok {
			req.ProjectLabels = labels
		} else {
			// Equal include and exclude lists intentionally match nothing.
			req.ProjectLabels = resolved
			req.ExcludeProjectLabels = append(req.ExcludeProjectLabels, resolved...)
		}
		req.Project = ""
		req.ProjectKey = ""
	}
	if req.ExcludeProjectKey != "" {
		resolved, err := usageProjectKeyLabels(byKey, req.ExcludeProjectKey)
		if err != nil {
			return UsageRequest{}, err
		}
		req.ExcludeProjectLabels = append(req.ExcludeProjectLabels, resolved...)
		req.ExcludeProjectKey = ""
	}
	req.GitBranch, err = resolveUsageBranchProjectKeys(req.GitBranch, byKey)
	if err != nil {
		return UsageRequest{}, err
	}
	req.SelectedGitBranch, err = resolveUsageBranchProjectKeys(
		req.SelectedGitBranch, byKey,
	)
	if err != nil {
		return UsageRequest{}, err
	}
	return req, nil
}

func resolveUsageProjectKeyLabels(
	ctx context.Context, store db.Store, keys string,
) ([]string, error) {
	byKey, err := projectKeyCatalog(ctx, store)
	if err != nil {
		return nil, err
	}
	return usageProjectKeyLabels(byKey, keys)
}

func projectKeyCatalog(ctx context.Context, store db.Store) (map[string]string, error) {
	labels, err := store.GetActiveProjectLabels(ctx)
	if err != nil {
		return nil, err
	}
	catalog, err := store.BuildProjectIdentityMap(ctx, labels)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]string, len(catalog))
	for label, entry := range catalog {
		if entry.ProjectKey != "" {
			byKey[entry.ProjectKey] = label
		}
	}
	return byKey, nil
}

func usageProjectKeyLabels(byKey map[string]string, keys string) ([]string, error) {
	resolved := make([]string, 0)
	for _, key := range splitCSVTokens(keys) {
		label, ok := byKey[key]
		if !ok {
			return nil, &UsageInputError{
				Code: UsageErrorCodeUnknownProjectKey,
				Msg:  "unknown project key",
			}
		}
		resolved = append(resolved, label)
	}
	return resolved, nil
}

func resolveUsageBranchProjectKeys(
	tokens string, byKey map[string]string,
) (string, error) {
	return db.RewriteQualifiedBranchFilterProjects(
		tokens,
		func(project string) (string, error) {
			if !strings.HasPrefix(project, "pl1:sha256:") {
				return project, nil
			}
			label, ok := byKey[project]
			if !ok {
				return "", &UsageInputError{
					Code: UsageErrorCodeUnknownProjectKey,
					Msg:  "unknown project key",
				}
			}
			return label, nil
		},
	)
}

func resolvePairwiseProjectLabels(
	ctx context.Context, store db.Store, dimension, value string,
) ([]string, error) {
	if dimension != "project" || !strings.HasPrefix(value, "pl1:sha256:") {
		return nil, nil
	}
	return resolveUsageProjectKeyLabels(ctx, store, value)
}

// UsageInputError flags an invalid usage filter (bad timezone, date, or
// range). Transports map it to a 400-style client error; it mirrors
// db.SearchInputError so handlers can errors.As it.
const UsageErrorCodeUnknownProjectKey = "unknown_project_key"

type UsageInputError struct {
	Code string
	Msg  string
}

func (e *UsageInputError) Error() string { return e.Msg }

// BuildUsageFilter validates a UsageRequest and maps it to a
// db.UsageFilter. It is the single source of truth for usage filter
// validation, shared by the usage summary seam method and the server's
// comparison/top-sessions handlers. Date defaulting matches the
// server's analytics range (last 30 days through today, UTC) unless
// NoDefaultRange is set.
func BuildUsageFilter(req UsageRequest, groups ModelGroups) (db.UsageFilter, error) {
	tz := req.Timezone
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return db.UsageFilter{}, &UsageInputError{Msg: "invalid timezone: " + tz}
	}
	from, to := req.From, req.To
	if !req.NoDefaultRange {
		from, to = defaultUsageDateRange(req.From, req.To)
	}
	if (from != "" && !timeutil.IsValidDate(from)) ||
		(to != "" && !timeutil.IsValidDate(to)) {
		return db.UsageFilter{}, &UsageInputError{
			Msg: "invalid date format: use YYYY-MM-DD",
		}
	}
	if from != "" && to != "" && from > to {
		return db.UsageFilter{}, &UsageInputError{Msg: "from must not be after to"}
	}
	if req.ActiveSince != "" && !timeutil.IsValidTimestamp(req.ActiveSince) {
		return db.UsageFilter{}, &UsageInputError{
			Msg: "invalid active_since: use RFC3339 timestamp",
		}
	}
	breakdowns := true
	if req.Breakdowns != nil {
		breakdowns = *req.Breakdowns
	}
	branchBreakdowns := false
	if req.BranchBreakdowns != nil {
		branchBreakdowns = *req.BranchBreakdowns
	}
	sessionCounts := true
	if req.SessionCounts != nil {
		sessionCounts = *req.SessionCounts
	}
	return db.UsageFilter{
		Partial: req.Partial,
		From:    from,
		To:      to,
		Agent:   req.Agent,
		Project: req.Project,
		ProjectLabels: mergeResolvedProjectLabels(
			req.Project, req.ProjectLabels,
		),
		Machine: req.Machine,
		GitBranch: db.IntersectBranchFilterTokens(
			req.GitBranch, req.SelectedGitBranch,
		),
		ExcludeProject: req.ExcludeProject,
		ExcludeProjectLabels: mergeResolvedProjectLabels(
			req.ExcludeProject, req.ExcludeProjectLabels,
		),
		ExcludeAgent:      req.ExcludeAgent,
		ExcludeModel:      groups.Expand(req.ExcludeModel),
		Model:             groups.Expand(req.Model),
		Timezone:          tz,
		MinUserMessages:   req.MinUserMessages,
		ExcludeOneShot:    !req.IncludeOneShot,
		ExcludeAutomated:  !req.IncludeAutomated,
		ActiveSince:       req.ActiveSince,
		Termination:       req.Termination,
		Breakdowns:        breakdowns,
		BranchBreakdowns:  branchBreakdowns,
		SkipSessionCounts: !sessionCounts,
		Progress:          req.Progress,
	}, nil
}

// defaultUsageDateRange fills an empty from/to with the last 30 days
// through today (UTC). It mirrors the server's defaultDateRange so the
// seam and the analytics handlers default identically.
func defaultUsageDateRange(from, to string) (string, string) {
	now := time.Now().UTC()
	if to == "" {
		to = now.Format("2006-01-02")
	}
	if from == "" {
		t, err := time.Parse("2006-01-02", to)
		if err != nil {
			t = now
		}
		from = t.AddDate(0, 0, -30).Format("2006-01-02")
	}
	return from, to
}

func mergeResolvedProjectLabels(raw string, resolved []string) []string {
	if resolved == nil {
		return nil
	}
	return append(splitCSVTokens(raw), resolved...)
}

// ProjectTotal holds range-wide token and cost totals per project.
type ProjectTotal struct {
	ProjectKey          string      `json:"project_key"`
	Project             string      `json:"project"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// ModelTotal holds range-wide token and cost totals per model.
// PlanOnlySessions counts the model's sessions billed as plan usage, which
// the token and cost figures leave out; a model used only in such sessions
// has a row with zero tokens and cost and a nonzero PlanOnlySessions.
type ModelTotal struct {
	Model               string      `json:"model"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
	PlanOnlySessions    int         `json:"planOnlySessions,omitempty"`
}

// AgentTotal holds range-wide token and cost totals per agent.
type AgentTotal struct {
	Agent               string      `json:"agent"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// BranchTotal holds range-wide token and cost totals per (project, branch).
type BranchTotal struct {
	ProjectKey          string      `json:"project_key"`
	Project             string      `json:"project"`
	Branch              string      `json:"branch"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// CacheStats summarizes cache hit/miss for the period.
type CacheStats struct {
	CacheReadTokens     int         `json:"cacheReadTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	UncachedInputTokens int         `json:"uncachedInputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	HitRate             float64     `json:"hitRate"`
	SavingsVsUncached   money.Money `json:"savingsVsUncached"`
}

const (
	UnsupportedUsageKindNoTokenData        = "no-token-data"
	UnsupportedUsageKindCopilotNoTokenData = "copilot-no-token-data"
)

// UnsupportedUsageKindForAgentFilter returns the unsupported-usage
// kind for an agent filter whose agents record no per-message token
// data: the Copilot-specific kind when the filter selects only
// Copilot-family agents, and the generic kind otherwise. Copilot
// branding keys on agent identity, not on the AI-credits capability,
// so another credits-denominated agent degrades to the generic kind
// instead of being described as Copilot.
func UnsupportedUsageKindForAgentFilter(agentFilter string) string {
	if parser.AgentFilterIsCopilot(agentFilter) {
		return UnsupportedUsageKindCopilotNoTokenData
	}
	return UnsupportedUsageKindNoTokenData
}

type UnsupportedUsage struct {
	Kind string `json:"kind"`
}

// MaxHourlyUsageDays caps the inclusive calendar-day span of a single
// GET /api/v1/usage/hourly request to bound per-fact reads.
const MaxHourlyUsageDays = 31

// BuildHourlyUsageFilter validates a UsageRequest for hourly aggregation and
// maps it to a bounded db.UsageFilter. Omitted from/to default to today in the
// requested timezone; ranges exceeding MaxHourlyUsageDays return UsageInputError.
func BuildHourlyUsageFilter(req UsageRequest, groups ModelGroups) (db.UsageFilter, error) {
	tz := req.Timezone
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return db.UsageFilter{}, &UsageInputError{Msg: "invalid timezone: " + tz}
	}
	from, to := req.From, req.To
	if from == "" && to == "" {
		today := time.Now().In(loc).Format(time.DateOnly)
		from, to = today, today
	} else if from == "" {
		from = to
	} else if to == "" {
		to = from
	}
	if !timeutil.IsValidDate(from) || !timeutil.IsValidDate(to) {
		return db.UsageFilter{}, &UsageInputError{
			Msg: "invalid date format: use YYYY-MM-DD",
		}
	}
	if from > to {
		return db.UsageFilter{}, &UsageInputError{Msg: "from must not be after to"}
	}
	fromT, err := time.Parse(time.DateOnly, from)
	if err != nil {
		return db.UsageFilter{}, &UsageInputError{Msg: "invalid date format: use YYYY-MM-DD"}
	}
	toT, err := time.Parse(time.DateOnly, to)
	if err != nil {
		return db.UsageFilter{}, &UsageInputError{Msg: "invalid date format: use YYYY-MM-DD"}
	}
	days := int(toT.Sub(fromT).Hours()/24) + 1
	if days > MaxHourlyUsageDays {
		return db.UsageFilter{}, &UsageInputError{
			Msg: fmt.Sprintf("hourly usage range cannot exceed %d days", MaxHourlyUsageDays),
		}
	}
	normalized := req
	normalized.From = from
	normalized.To = to
	normalized.Timezone = tz
	normalized.NoDefaultRange = true
	normalized.Breakdowns = new(true)
	normalized.BranchBreakdowns = new(false)
	normalized.SessionCounts = new(false)
	return BuildUsageFilter(normalized, groups)
}

// UsageHourlyResult is the transport-neutral hourly-usage response, the
// JSON shape served by GET /api/v1/usage/hourly.
type UsageHourlyResult struct {
	SchemaVersion int                   `json:"schema_version,omitempty"`
	Pricing       *export.PricingBlock  `json:"pricing,omitempty"`
	From          string                `json:"from"`
	To            string                `json:"to"`
	Timezone      string                `json:"timezone"`
	Totals        db.UsageTotals        `json:"totals"`
	Hourly        []db.HourlyUsageEntry `json:"hourly"`
	AgentTotals   []AgentTotal          `json:"agentTotals"`
}

func buildUsageHourly(
	f db.UsageFilter, result db.HourlyUsageResult,
) (*UsageHourlyResult, error) {
	hourly := result.Hourly
	if hourly == nil {
		hourly = []db.HourlyUsageEntry{}
	}
	agentTotals, err := foldHourlyAgentTotals(hourly)
	if err != nil {
		return nil, err
	}
	return &UsageHourlyResult{
		SchemaVersion: result.SchemaVersion,
		Pricing:       result.Pricing,
		From:          f.From,
		To:            f.To,
		Timezone:      f.Timezone,
		Totals:        result.Totals,
		Hourly:        hourly,
		AgentTotals:   agentTotals,
	}, nil
}

func foldHourlyAgentTotals(hourly []db.HourlyUsageEntry) ([]AgentTotal, error) {
	m := make(map[string]*AgentTotal)
	for _, h := range hourly {
		for _, ab := range h.AgentBreakdowns {
			at, ok := m[ab.Agent]
			if !ok {
				at = &AgentTotal{Agent: ab.Agent}
				m[ab.Agent] = at
			}
			at.InputTokens += ab.InputTokens
			at.OutputTokens += ab.OutputTokens
			at.CacheCreationTokens += ab.CacheCreationTokens
			at.CacheReadTokens += ab.CacheReadTokens
			var err error
			at.Cost, err = money.Add(at.Cost, ab.Cost)
			if err != nil {
				return nil, fmt.Errorf("summing hourly agent totals: %w", err)
			}
		}
	}
	out := make([]AgentTotal, 0, len(m))
	for _, at := range m {
		out = append(out, *at)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost.Microdollars != out[j].Cost.Microdollars {
			return out[i].Cost.Microdollars > out[j].Cost.Microdollars
		}
		return out[i].Agent < out[j].Agent
	})
	return out, nil
}

// UsageSummaryResult is the transport-neutral usage-summary response, the
// JSON shape served by GET /api/v1/usage/summary. The prior-period
// comparison is a separate endpoint, so it is intentionally absent here.
type UsageSummaryResult struct {
	CatchingUp       bool                              `json:"catchingUp,omitempty,omitzero"`
	SchemaVersion    int                               `json:"schema_version,omitempty"`
	Pricing          *export.PricingBlock              `json:"pricing,omitempty"`
	Projects         map[string]export.ProjectMapEntry `json:"projects"`
	From             string                            `json:"from"`
	To               string                            `json:"to"`
	Totals           db.UsageTotals                    `json:"totals"`
	Daily            []db.DailyUsageEntry              `json:"daily"`
	ProjectTotals    []ProjectTotal                    `json:"projectTotals"`
	ModelTotals      []ModelTotal                      `json:"modelTotals"`
	AgentTotals      []AgentTotal                      `json:"agentTotals"`
	BranchTotals     []BranchTotal                     `json:"branchTotals"`
	SessionCounts    db.UsageSessionCounts             `json:"sessionCounts"`
	CacheStats       CacheStats                        `json:"cacheStats"`
	UnsupportedUsage *UnsupportedUsage                 `json:"unsupportedUsage,omitempty"`
	ModelAliases     map[string]string                 `json:"model_aliases,omitempty"`
	// PlanOnlySessions counts matching sessions billed as plan usage, which
	// the token and cost figures leave out.
	PlanOnlySessions int `json:"planOnlySessions,omitempty"`
	// PartlyCapturedSessions counts matching sessions whose token counts
	// miss turns live capture did not see.
	PartlyCapturedSessions int `json:"partlyCapturedSessions,omitempty"`
}

// UsagePairwiseComparisonSide holds aggregate and derived
// metrics for one side of a pairwise comparison.
type UsagePairwiseComparisonSide struct {
	Dimension           string       `json:"dimension,omitempty"`
	Value               string       `json:"value,omitempty"`
	TotalCost           money.Money  `json:"totalCost"`
	InputTokens         int          `json:"inputTokens"`
	OutputTokens        int          `json:"outputTokens"`
	CacheCreationTokens int          `json:"cacheCreationTokens"`
	CacheReadTokens     int          `json:"cacheReadTokens"`
	TotalTokens         int          `json:"totalTokens"`
	SessionCount        int          `json:"sessionCount"`
	CostPerSession      *money.Money `json:"costPerSession,omitempty"`
	TokensPerSession    *float64     `json:"tokensPerSession,omitempty"`
}

// UsagePairwiseComparisonDelta reports absolute and relative differences
// for each metric between right and left sides.
type UsagePairwiseComparisonDelta struct {
	TotalCostDelta          money.Money  `json:"totalCostDelta"`
	TotalCostDeltaRatio     *float64     `json:"totalCostDeltaRatio"`
	InputTokensDelta        int          `json:"inputTokensDelta"`
	InputTokensDeltaRatio   *float64     `json:"inputTokensDeltaRatio"`
	OutputTokensDelta       int          `json:"outputTokensDelta"`
	OutputTokensDeltaRatio  *float64     `json:"outputTokensDeltaRatio"`
	CacheCreationDelta      int          `json:"cacheCreationDelta"`
	CacheCreationDeltaRatio *float64     `json:"cacheCreationDeltaRatio"`
	CacheReadDelta          int          `json:"cacheReadDelta"`
	CacheReadDeltaRatio     *float64     `json:"cacheReadDeltaRatio"`
	TotalTokensDelta        int          `json:"totalTokensDelta"`
	TotalTokensDeltaRatio   *float64     `json:"totalTokensDeltaRatio"`
	SessionCountDelta       int          `json:"sessionCountDelta"`
	SessionCountDeltaRatio  *float64     `json:"sessionCountDeltaRatio"`
	CostPerSessionDelta     *money.Money `json:"costPerSessionDelta"`
	CostPerSessionRatio     *float64     `json:"costPerSessionRatio"`
	TokensPerSessionDelta   *float64     `json:"tokensPerSessionDelta"`
	TokensPerSessionRatio   *float64     `json:"tokensPerSessionRatio"`
}

// UsagePairwiseComparisonResponse is the backend-computed response
// for model/project pairwise usage comparisons.
type UsagePairwiseComparisonResponse struct {
	Left   UsagePairwiseComparisonSide  `json:"left"`
	Right  UsagePairwiseComparisonSide  `json:"right"`
	Deltas UsagePairwiseComparisonDelta `json:"deltas"`
}

// UsagePairwiseComparisonRequest holds shared usage filters plus one
// extra include filter per side.
type UsagePairwiseComparisonRequest struct {
	UsageRequest
	LeftDimension     string `json:"left_dimension,omitempty"`
	LeftValue         string `json:"left_value,omitempty"`
	RightDimension    string `json:"right_dimension,omitempty"`
	RightValue        string `json:"right_value,omitempty"`
	FallbackToDefault bool   `json:"fallback_to_default,omitempty"`
	// Project label slices are populated only after resolving opaque keys and
	// preserve exact labels that cannot round-trip through CSV strings.
	LeftProjectLabels  []string `json:"-"`
	RightProjectLabels []string `json:"-"`
}

func usagePairwiseSideInRanking(summary *UsageSummaryResult, dimension, value string, expandModels bool) bool {
	switch dimension {
	case "model":
		values := []string{value}
		if expandModels {
			values = splitCSVTokens(value)
		}
		return slices.ContainsFunc(summary.ModelTotals, func(total ModelTotal) bool { return slices.Contains(values, total.Model) })
	case "project":
		return slices.ContainsFunc(summary.ProjectTotals, func(total ProjectTotal) bool { return total.ProjectKey == value })
	}
	return false
}

func defaultUsagePairwiseSelection(summary *UsageSummaryResult) (leftDimension, leftValue, rightDimension, rightValue string) {
	var models, projects []string
	for _, total := range summary.ModelTotals {
		// A model with only plan usage has no token data to compare, so the
		// default pair skips it. Picking it explicitly still works.
		planOnly := total.PlanOnlySessions > 0 && total.Cost.Microdollars == 0 &&
			total.InputTokens+total.OutputTokens+total.CacheCreationTokens+total.CacheReadTokens == 0
		if total.Model != "" && !planOnly {
			models = append(models, total.Model)
		}
	}
	for _, total := range summary.ProjectTotals {
		if total.ProjectKey != "" {
			projects = append(projects, total.ProjectKey)
		}
	}
	switch {
	case len(models) >= 2:
		return "model", models[0], "model", models[1]
	case len(projects) >= 2:
		return "project", projects[0], "project", projects[1]
	case len(models) > 0 && len(projects) > 0:
		return "model", models[0], "project", projects[0]
	default:
		return "", "", "", ""
	}
}

// buildUsageSummary assembles a UsageSummaryResult from a daily-usage
// query result over the [from, to] range.
func buildUsageSummary(
	f db.UsageFilter, result db.DailyUsageResult,
	planUsage db.PlanUsageSessionCounts,
) (*UsageSummaryResult, error) {
	out := &UsageSummaryResult{
		CatchingUp:             result.CatchingUp,
		PlanOnlySessions:       planUsage.PlanOnly,
		PartlyCapturedSessions: planUsage.PartlyCaptured,
		SchemaVersion:          result.SchemaVersion,
		Pricing:                result.Pricing,
		Projects:               result.Projects,
		From:                   f.From,
		To:                     f.To,
		Totals:                 result.Totals,
		Daily:                  result.Daily,
		SessionCounts:          result.SessionCounts,
		CacheStats:             computeCacheStats(result.Totals),
	}
	if f.Breakdowns {
		var err error
		out.ProjectTotals, err = foldProjectTotals(result.Daily)
		if err != nil {
			return nil, err
		}
		out.ModelTotals, err = foldModelTotals(result.Daily, planUsage.PlanOnlyByModel)
		if err != nil {
			return nil, err
		}
		out.AgentTotals, err = foldAgentTotals(result.Daily)
		if err != nil {
			return nil, err
		}
	} else {
		out.ProjectTotals = []ProjectTotal{}
		out.ModelTotals = []ModelTotal{}
		out.AgentTotals = []AgentTotal{}
	}
	if f.BranchBreakdowns {
		var err error
		out.BranchTotals, err = foldBranchTotals(result.Daily)
		if err != nil {
			return nil, err
		}
	} else {
		out.BranchTotals = []BranchTotal{}
	}
	return out, nil
}

// foldProjectTotals sums daily project breakdowns into range-wide totals
// sorted by cost descending.
func foldProjectTotals(daily []db.DailyUsageEntry) ([]ProjectTotal, error) {
	m := make(map[string]*ProjectTotal)
	for _, d := range daily {
		for _, pb := range d.ProjectBreakdowns {
			pt, ok := m[pb.ProjectKey]
			if !ok {
				pt = &ProjectTotal{
					ProjectKey: pb.ProjectKey,
					Project:    pb.Project,
				}
				m[pb.ProjectKey] = pt
			}
			pt.InputTokens += pb.InputTokens
			pt.OutputTokens += pb.OutputTokens
			pt.CacheCreationTokens += pb.CacheCreationTokens
			pt.CacheReadTokens += pb.CacheReadTokens
			var err error
			pt.Cost, err = money.Add(pt.Cost, pb.Cost)
			if err != nil {
				return nil, fmt.Errorf("summing usage project cost: %w", err)
			}
		}
	}
	out := make([]ProjectTotal, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost.Microdollars != out[j].Cost.Microdollars {
			return out[i].Cost.Microdollars > out[j].Cost.Microdollars
		}
		if out[i].ProjectKey != out[j].ProjectKey {
			return out[i].ProjectKey < out[j].ProjectKey
		}
		return out[i].Project < out[j].Project
	})
	return out, nil
}

// foldModelTotals sums daily model breakdowns into range-wide totals
// sorted by cost descending, and marks each model's plan-only sessions,
// adding a row for a model used only in them.
func foldModelTotals(
	daily []db.DailyUsageEntry, planOnlyByModel map[string]int,
) ([]ModelTotal, error) {
	m := make(map[string]*ModelTotal)
	for model, sessions := range planOnlyByModel {
		m[model] = &ModelTotal{Model: model, PlanOnlySessions: sessions}
	}
	for _, d := range daily {
		for _, mb := range d.ModelBreakdowns {
			mt, ok := m[mb.ModelName]
			if !ok {
				mt = &ModelTotal{Model: mb.ModelName}
				m[mb.ModelName] = mt
			}
			mt.InputTokens += mb.InputTokens
			mt.OutputTokens += mb.OutputTokens
			mt.CacheCreationTokens += mb.CacheCreationTokens
			mt.CacheReadTokens += mb.CacheReadTokens
			var err error
			mt.Cost, err = money.Add(mt.Cost, mb.Cost)
			if err != nil {
				return nil, fmt.Errorf("summing usage model cost: %w", err)
			}
		}
	}
	out := make([]ModelTotal, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost.Microdollars != out[j].Cost.Microdollars {
			return out[i].Cost.Microdollars > out[j].Cost.Microdollars
		}
		return out[i].Model < out[j].Model
	})
	return out, nil
}

// foldAgentTotals sums daily agent breakdowns into range-wide totals
// sorted by cost descending.
func foldAgentTotals(daily []db.DailyUsageEntry) ([]AgentTotal, error) {
	m := make(map[string]*AgentTotal)
	for _, d := range daily {
		for _, ab := range d.AgentBreakdowns {
			at, ok := m[ab.Agent]
			if !ok {
				at = &AgentTotal{Agent: ab.Agent}
				m[ab.Agent] = at
			}
			at.InputTokens += ab.InputTokens
			at.OutputTokens += ab.OutputTokens
			at.CacheCreationTokens += ab.CacheCreationTokens
			at.CacheReadTokens += ab.CacheReadTokens
			var err error
			at.Cost, err = money.Add(at.Cost, ab.Cost)
			if err != nil {
				return nil, fmt.Errorf("summing usage agent cost: %w", err)
			}
		}
	}
	out := make([]AgentTotal, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost.Microdollars != out[j].Cost.Microdollars {
			return out[i].Cost.Microdollars > out[j].Cost.Microdollars
		}
		return out[i].Agent < out[j].Agent
	})
	return out, nil
}

// foldBranchTotals sums daily (project, branch) breakdowns into range-wide
// totals sorted by cost descending.
func foldBranchTotals(daily []db.DailyUsageEntry) ([]BranchTotal, error) {
	type key struct{ projectKey, branch string }
	m := make(map[key]*BranchTotal)
	for _, d := range daily {
		for _, bb := range d.BranchBreakdowns {
			k := key{projectKey: bb.ProjectKey, branch: bb.Branch}
			bt, ok := m[k]
			if !ok {
				bt = &BranchTotal{
					ProjectKey: bb.ProjectKey,
					Project:    bb.Project,
					Branch:     bb.Branch,
				}
				m[k] = bt
			}
			bt.InputTokens += bb.InputTokens
			bt.OutputTokens += bb.OutputTokens
			bt.CacheCreationTokens += bb.CacheCreationTokens
			bt.CacheReadTokens += bb.CacheReadTokens
			var err error
			bt.Cost, err = money.Add(bt.Cost, bb.Cost)
			if err != nil {
				return nil, fmt.Errorf("summing usage branch cost: %w", err)
			}
		}
	}
	out := make([]BranchTotal, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	// BranchTotal is not db.BranchBreakdown, so this comparator is a copy;
	// keep its ordering in sync with db.SortBranchBreakdowns.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost.Microdollars != out[j].Cost.Microdollars {
			return out[i].Cost.Microdollars > out[j].Cost.Microdollars
		}
		if out[i].ProjectKey != out[j].ProjectKey {
			return out[i].ProjectKey < out[j].ProjectKey
		}
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		return out[i].Branch < out[j].Branch
	})
	return out, nil
}

// computeCacheStats derives cache hit/miss metrics from totals.
// SavingsVsUncached passes through totals.CacheSavings, which the DB
// layer computes per-message using each row's actual per-model rates,
// so mixed-model periods report the right net delta instead of a single
// hard-coded proxy rate.
func computeCacheStats(t db.UsageTotals) CacheStats {
	// Anthropic reports input_tokens as the NON-cached portion of the
	// input (cache_read and cache_creation are separate fields), so
	// UncachedInputTokens is just t.InputTokens directly.
	cs := CacheStats{
		CacheReadTokens:     t.CacheReadTokens,
		CacheCreationTokens: t.CacheCreationTokens,
		UncachedInputTokens: t.InputTokens,
		OutputTokens:        t.OutputTokens,
		SavingsVsUncached:   t.CacheSavings,
	}
	denominator := t.CacheReadTokens + t.InputTokens
	if denominator > 0 {
		cs.HitRate = float64(t.CacheReadTokens) / float64(denominator)
	}
	return cs
}

func BuildUsagePairwiseComparisonResult(
	left db.DailyUsageResult,
	right db.DailyUsageResult,
) (UsagePairwiseComparisonResponse, error) {
	leftSide, err := usagePairwiseSideFromResult(left)
	if err != nil {
		return UsagePairwiseComparisonResponse{}, err
	}
	rightSide, err := usagePairwiseSideFromResult(right)
	if err != nil {
		return UsagePairwiseComparisonResponse{}, err
	}
	deltas, err := pairwiseDeltas(leftSide, rightSide)
	if err != nil {
		return UsagePairwiseComparisonResponse{}, err
	}
	return UsagePairwiseComparisonResponse{
		Left:   leftSide,
		Right:  rightSide,
		Deltas: deltas,
	}, nil
}

func buildUsagePairwiseFilters(
	req UsagePairwiseComparisonRequest, base db.UsageFilter,
) (db.UsageFilter, bool, db.UsageFilter, bool, error) {
	left, err := applyPairwiseDimension(
		base,
		req.LeftDimension,
		req.LeftValue,
		req.LeftProjectLabels,
		"left",
	)
	if err != nil {
		return db.UsageFilter{}, false, db.UsageFilter{}, false, err
	}
	right, err := applyPairwiseDimension(
		base,
		req.RightDimension,
		req.RightValue,
		req.RightProjectLabels,
		"right",
	)
	if err != nil {
		return db.UsageFilter{}, false, db.UsageFilter{}, false, err
	}
	return left.filter, left.empty, right.filter, right.empty, nil
}

func intersectCSV(base, add string) (string, bool) {
	out, ok := intersectValues(splitCSVTokens(base), splitCSVTokens(add))
	return joinCSVTokens(out), ok
}

func intersectValues(base, add []string) ([]string, bool) {
	if len(add) == 0 {
		return base, len(base) > 0
	}
	if len(base) == 0 {
		return append([]string(nil), add...), true
	}
	addSet := map[string]struct{}{}
	for _, token := range add {
		addSet[token] = struct{}{}
	}
	out := make([]string, 0)
	seen := map[string]struct{}{}
	for _, token := range base {
		if _, ok := addSet[token]; !ok {
			continue
		}
		if _, seenOk := seen[token]; seenOk {
			continue
		}
		seen[token] = struct{}{}
		out = append(out, token)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func splitCSVTokens(raw string) []string {
	out := make([]string, 0)
	for token := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(token)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

func joinCSVTokens(tokens []string) string {
	return strings.Join(tokens, ",")
}

type pairwiseFilterResult struct {
	filter db.UsageFilter
	empty  bool
}

func validatePairwiseDimension(dimension, value, label string) error {
	if value == "" {
		return &UsageInputError{Msg: label + "_value is required"}
	}
	switch dimension {
	case "model", "project":
		return nil
	case "":
		return &UsageInputError{Msg: label + "_dimension is required"}
	default:
		return &UsageInputError{Msg: label + "_dimension must be model or project"}
	}
}

func applyPairwiseDimension(
	base db.UsageFilter, dimension, value string, projectLabels []string,
	label string,
) (pairwiseFilterResult, error) {
	if err := validatePairwiseDimension(dimension, value, label); err != nil {
		return pairwiseFilterResult{}, err
	}
	filter := base
	var ok bool
	if dimension == "model" {
		filter.Model, ok = intersectCSV(filter.Model, value)
		return pairwiseFilterResult{filter: filter, empty: !ok}, nil
	}
	if projectLabels == nil {
		projectLabels = splitCSVTokens(value)
	}
	filter.ProjectLabels, ok = intersectValues(
		filter.ProjectFilterLabels(), projectLabels,
	)
	filter.Project = joinCSVTokens(filter.ProjectLabels)
	return pairwiseFilterResult{filter: filter, empty: !ok}, nil
}

func safePerTurnDenominator(count int) bool {
	return count > 0
}

func maybeFloatRatio(left, delta float64) *float64 {
	if left == 0 {
		return nil
	}
	r := delta / left
	return &r
}

func usagePairwiseSideFromResult(
	r db.DailyUsageResult,
) (UsagePairwiseComparisonSide, error) {
	total := r.Totals
	side := UsagePairwiseComparisonSide{
		TotalCost:           total.TotalCost,
		InputTokens:         total.InputTokens,
		OutputTokens:        total.OutputTokens,
		CacheCreationTokens: total.CacheCreationTokens,
		CacheReadTokens:     total.CacheReadTokens,
		SessionCount:        r.SessionCounts.Total,
	}
	side.TotalTokens = side.InputTokens + side.OutputTokens +
		side.CacheCreationTokens + side.CacheReadTokens
	if safePerTurnDenominator(r.SessionCounts.Total) {
		costPerSession, err := money.Divide(side.TotalCost, int64(r.SessionCounts.Total))
		if err != nil {
			return UsagePairwiseComparisonSide{},
				fmt.Errorf("computing usage cost per session: %w", err)
		}
		tokensPerSession := float64(side.TotalTokens) / float64(r.SessionCounts.Total)
		side.CostPerSession = &costPerSession
		side.TokensPerSession = &tokensPerSession
	}
	return side, nil
}

func pairwiseDeltas(
	left, right UsagePairwiseComparisonSide,
) (UsagePairwiseComparisonDelta, error) {
	costPerSessionDelta, costPerSessionRatio, err := deltaWithMoneyRatio(
		left.CostPerSession, right.CostPerSession,
	)
	if err != nil {
		return UsagePairwiseComparisonDelta{}, err
	}
	tokensPerSessionDelta, tokensPerSessionRatio := deltaWithRatio(
		left.TokensPerSession, right.TokensPerSession,
	)
	totalCostDelta, err := money.Sub(right.TotalCost, left.TotalCost)
	if err != nil {
		return UsagePairwiseComparisonDelta{},
			fmt.Errorf("computing total usage cost delta: %w", err)
	}
	inputTokensDelta := right.InputTokens - left.InputTokens
	outputTokensDelta := right.OutputTokens - left.OutputTokens
	cacheCreationDelta := right.CacheCreationTokens - left.CacheCreationTokens
	cacheReadDelta := right.CacheReadTokens - left.CacheReadTokens
	totalTokensDelta := right.TotalTokens - left.TotalTokens
	sessionCountDelta := right.SessionCount - left.SessionCount
	return UsagePairwiseComparisonDelta{
		TotalCostDelta:          totalCostDelta,
		TotalCostDeltaRatio:     maybeMoneyRatio(left.TotalCost, totalCostDelta),
		InputTokensDelta:        inputTokensDelta,
		InputTokensDeltaRatio:   maybeFloatRatio(float64(left.InputTokens), float64(inputTokensDelta)),
		OutputTokensDelta:       outputTokensDelta,
		OutputTokensDeltaRatio:  maybeFloatRatio(float64(left.OutputTokens), float64(outputTokensDelta)),
		CacheCreationDelta:      cacheCreationDelta,
		CacheCreationDeltaRatio: maybeFloatRatio(float64(left.CacheCreationTokens), float64(cacheCreationDelta)),
		CacheReadDelta:          cacheReadDelta,
		CacheReadDeltaRatio:     maybeFloatRatio(float64(left.CacheReadTokens), float64(cacheReadDelta)),
		TotalTokensDelta:        totalTokensDelta,
		TotalTokensDeltaRatio:   maybeFloatRatio(float64(left.TotalTokens), float64(totalTokensDelta)),
		SessionCountDelta:       sessionCountDelta,
		SessionCountDeltaRatio:  maybeFloatRatio(float64(left.SessionCount), float64(sessionCountDelta)),
		CostPerSessionDelta:     costPerSessionDelta,
		CostPerSessionRatio:     costPerSessionRatio,
		TokensPerSessionDelta:   tokensPerSessionDelta,
		TokensPerSessionRatio:   tokensPerSessionRatio,
	}, nil
}

func deltaWithRatio(left, right *float64) (*float64, *float64) {
	if left == nil || right == nil {
		return nil, nil
	}
	delta := *right - *left
	return &delta, maybeFloatRatio(*left, delta)
}

func maybeMoneyRatio(left, delta money.Money) *float64 {
	if left.Microdollars == 0 {
		return nil
	}
	ratio := float64(delta.Microdollars) / float64(left.Microdollars)
	return &ratio
}

func deltaWithMoneyRatio(
	left, right *money.Money,
) (*money.Money, *float64, error) {
	if left == nil || right == nil {
		return nil, nil, nil
	}
	delta, err := money.Sub(*right, *left)
	if err != nil {
		return nil, nil, fmt.Errorf("computing per-session cost delta: %w", err)
	}
	return &delta, maybeMoneyRatio(*left, delta), nil
}
