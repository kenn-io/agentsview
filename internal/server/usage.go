package server

import (
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
)

// Comparison holds the prior-period cost comparison returned by
// GET /api/v1/usage/comparison.
type Comparison struct {
	PriorFrom      string      `json:"priorFrom"`
	PriorTo        string      `json:"priorTo"`
	PriorTotalCost money.Money `json:"priorTotalCost"`
	DeltaPct       float64     `json:"deltaPct"`
}

// ProjectTotal holds range-wide token and cost totals per project.
type ProjectTotal struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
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
// the token and cost figures leave out.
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
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
	Agent               string      `json:"agent"`
	InputTokens         int         `json:"inputTokens"`
	OutputTokens        int         `json:"outputTokens"`
	CacheCreationTokens int         `json:"cacheCreationTokens"`
	CacheReadTokens     int         `json:"cacheReadTokens"`
	Cost                money.Money `json:"cost"`
}

// BranchTotal holds range-wide token and cost totals per (project, branch).
type BranchTotal struct {
	Unpriced            bool        `json:"unpriced,omitempty,omitzero"`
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

type UnsupportedUsage struct {
	Kind string `json:"kind"`
}

// UsageHourlyResponse is the public OpenAPI schema for GET /api/v1/usage/hourly.
type UsageHourlyResponse struct {
	SchemaVersion int                        `json:"schema_version,omitempty,omitzero"`
	Pricing       *export.PricingBlock       `json:"pricing,omitempty"`
	From          string                     `json:"from"`
	To            string                     `json:"to"`
	Timezone      string                     `json:"timezone"`
	Totals        usagedb.UsageTotals        `json:"totals"`
	Hourly        []usagedb.HourlyUsageEntry `json:"hourly"`
	AgentTotals   []AgentTotal               `json:"agentTotals"`
}

func usageHourlyResponseFromService(
	res *service.UsageHourlyResult,
) UsageHourlyResponse {
	return UsageHourlyResponse{
		SchemaVersion: res.SchemaVersion,
		Pricing:       res.Pricing,
		From:          res.From,
		To:            res.To,
		Timezone:      res.Timezone,
		Totals:        res.Totals,
		Hourly:        res.Hourly,
		AgentTotals:   agentTotalsFromService(res.AgentTotals),
	}
}

// UsageSummaryResponse preserves the public OpenAPI schema for
// GET /api/v1/usage/summary while the handler delegates assembly to
// the transport-neutral service layer.
type UsageSummaryResponse struct {
	CatchingUp       bool                              `json:"catchingUp,omitempty,omitzero"`
	SchemaVersion    int                               `json:"schema_version,omitempty,omitzero"`
	Pricing          *export.PricingBlock              `json:"pricing,omitempty"`
	Projects         map[string]export.ProjectMapEntry `json:"projects"`
	From             string                            `json:"from"`
	To               string                            `json:"to"`
	Totals           usagedb.UsageTotals               `json:"totals"`
	Daily            []usagedb.DailyUsageEntry         `json:"daily"`
	ProjectTotals    []ProjectTotal                    `json:"projectTotals"`
	ModelTotals      []ModelTotal                      `json:"modelTotals"`
	AgentTotals      []AgentTotal                      `json:"agentTotals"`
	BranchTotals     []BranchTotal                     `json:"branchTotals"`
	SessionCounts    usagedb.UsageSessionCounts        `json:"sessionCounts"`
	CacheStats       CacheStats                        `json:"cacheStats"`
	UnsupportedUsage *UnsupportedUsage                 `json:"unsupportedUsage,omitempty"`
	Comparison       *Comparison                       `json:"comparison,omitempty"`
	ModelAliases     map[string]string                 `json:"model_aliases,omitempty"`
	UnpricedModels   []string                          `json:"unpricedModels,omitempty"`
	// PlanOnlySessions counts matching sessions billed as plan usage, which
	// the token and cost figures leave out.
	PlanOnlySessions int `json:"planOnlySessions,omitempty"`
	// PartlyCapturedSessions counts matching sessions whose token counts
	// miss turns live capture did not see.
	PartlyCapturedSessions int `json:"partlyCapturedSessions,omitempty"`
}

func usageSummaryResponseFromService(
	res *service.UsageSummaryResult,
) UsageSummaryResponse {
	return UsageSummaryResponse{
		CatchingUp:             res.CatchingUp,
		ModelAliases:           res.ModelAliases,
		SchemaVersion:          res.SchemaVersion,
		Pricing:                res.Pricing,
		Projects:               res.Projects,
		From:                   res.From,
		To:                     res.To,
		Totals:                 res.Totals,
		Daily:                  res.Daily,
		ProjectTotals:          projectTotalsFromService(res.ProjectTotals),
		ModelTotals:            modelTotalsFromService(res.ModelTotals),
		AgentTotals:            agentTotalsFromService(res.AgentTotals),
		BranchTotals:           branchTotalsFromService(res.BranchTotals),
		SessionCounts:          res.SessionCounts,
		CacheStats:             cacheStatsFromService(res.CacheStats),
		UnsupportedUsage:       unsupportedUsageFromService(res.UnsupportedUsage),
		UnpricedModels:         res.UnpricedModels,
		PlanOnlySessions:       res.PlanOnlySessions,
		PartlyCapturedSessions: res.PartlyCapturedSessions,
	}
}

func unsupportedUsageFromService(
	in *service.UnsupportedUsage,
) *UnsupportedUsage {
	if in == nil {
		return nil
	}
	return &UnsupportedUsage{Kind: in.Kind}
}

func projectTotalsFromService(in []service.ProjectTotal) []ProjectTotal {
	out := make([]ProjectTotal, 0, len(in))
	for _, total := range in {
		out = append(out, ProjectTotal{
			Unpriced:            total.Unpriced,
			ProjectKey:          total.ProjectKey,
			Project:             total.Project,
			InputTokens:         total.InputTokens,
			OutputTokens:        total.OutputTokens,
			CacheCreationTokens: total.CacheCreationTokens,
			CacheReadTokens:     total.CacheReadTokens,
			Cost:                total.Cost,
		})
	}
	return out
}

func modelTotalsFromService(in []service.ModelTotal) []ModelTotal {
	out := make([]ModelTotal, 0, len(in))
	for _, total := range in {
		out = append(out, ModelTotal{
			Model:               total.Model,
			InputTokens:         total.InputTokens,
			OutputTokens:        total.OutputTokens,
			CacheCreationTokens: total.CacheCreationTokens,
			CacheReadTokens:     total.CacheReadTokens,
			Cost:                total.Cost,
			PlanOnlySessions:    total.PlanOnlySessions,
		})
	}
	return out
}

func agentTotalsFromService(in []service.AgentTotal) []AgentTotal {
	out := make([]AgentTotal, 0, len(in))
	for _, total := range in {
		out = append(out, AgentTotal{
			Unpriced:            total.Unpriced,
			Agent:               total.Agent,
			InputTokens:         total.InputTokens,
			OutputTokens:        total.OutputTokens,
			CacheCreationTokens: total.CacheCreationTokens,
			CacheReadTokens:     total.CacheReadTokens,
			Cost:                total.Cost,
		})
	}
	return out
}

func branchTotalsFromService(in []service.BranchTotal) []BranchTotal {
	out := make([]BranchTotal, 0, len(in))
	for _, total := range in {
		out = append(out, BranchTotal{
			Unpriced:            total.Unpriced,
			ProjectKey:          total.ProjectKey,
			Project:             total.Project,
			Branch:              total.Branch,
			InputTokens:         total.InputTokens,
			OutputTokens:        total.OutputTokens,
			CacheCreationTokens: total.CacheCreationTokens,
			CacheReadTokens:     total.CacheReadTokens,
			Cost:                total.Cost,
		})
	}
	return out
}

func cacheStatsFromService(in service.CacheStats) CacheStats {
	return CacheStats{
		CacheReadTokens:     in.CacheReadTokens,
		CacheCreationTokens: in.CacheCreationTokens,
		UncachedInputTokens: in.UncachedInputTokens,
		OutputTokens:        in.OutputTokens,
		HitRate:             in.HitRate,
		SavingsVsUncached:   in.SavingsVsUncached,
	}
}
