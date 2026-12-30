package postgres

import (
	"context"
	"fmt"
	"io"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
)

func (h *HostedStore) HasFTS(ctx context.Context) bool { return h.physical.HasFTS(ctx) }
func (h *HostedStore) HasSemantic() bool               { return h.physical.HasSemantic() }
func (h *HostedStore) GetStats(ctx context.Context, excludeOneShot, excludeAutomated bool) (analyticsdb.Stats, error) {
	return h.physical.GetStats(ctx, excludeOneShot, excludeAutomated)
}

func (h *HostedStore) GetProjects(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]listingdb.ProjectInfo, error) {
	return h.physical.GetProjects(ctx, excludeOneShot, excludeAutomated)
}

func (h *HostedStore) GetActiveProjectLabels(ctx context.Context) ([]string, error) {
	return h.physical.GetActiveProjectLabels(ctx)
}

func (h *HostedStore) GetAgents(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]listingdb.AgentInfo, error) {
	return h.physical.GetAgents(ctx, excludeOneShot, excludeAutomated)
}

func (h *HostedStore) GetMachineAliases(ctx context.Context) (map[string]string, error) {
	return h.physical.GetMachineAliases(ctx)
}

func (h *HostedStore) GetBranches(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]db.BranchInfo, error) {
	return h.physical.GetBranches(ctx, excludeOneShot, excludeAutomated)
}

func (h *HostedStore) SearchBranchNames(ctx context.Context, query listingdb.BranchQuery) (listingdb.BranchResult, error) {
	return h.physical.SearchBranchNames(ctx, query)
}

func (h *HostedStore) ListProjectIdentityObservations(ctx context.Context, labels []string) ([]export.ProjectIdentityObservation, error) {
	return h.physical.ListProjectIdentityObservations(ctx, labels)
}

func (h *HostedStore) BuildProjectIdentityMap(ctx context.Context, labels []string) (map[string]export.ProjectMapEntry, error) {
	return h.physical.BuildProjectIdentityMap(ctx, labels)
}

func (h *HostedStore) GetProjectInventory(ctx context.Context, filter projectdb.ProjectDateFilter) (projectdb.ProjectInventory, error) {
	return h.physical.GetProjectInventory(ctx, filter)
}

func (h *HostedStore) ListProjectRules(ctx context.Context, machine string) (projectdb.ProjectRules, error) {
	return h.physical.ListProjectRules(ctx, machine)
}

func (h *HostedStore) GetAnalyticsSummary(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.AnalyticsSummary, error) {
	return h.physical.GetAnalyticsSummary(ctx, f)
}

func (h *HostedStore) GetAnalyticsActivity(ctx context.Context, f db.AnalyticsFilter, granularity string) (analyticsdb.ActivityResponse, error) {
	return h.physical.GetAnalyticsActivity(ctx, f, granularity)
}

func (h *HostedStore) GetAnalyticsHeatmap(ctx context.Context, f db.AnalyticsFilter, metric string) (analyticsdb.HeatmapResponse, error) {
	return h.physical.GetAnalyticsHeatmap(ctx, f, metric)
}

func (h *HostedStore) GetAnalyticsProjects(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.ProjectsAnalyticsResponse, error) {
	return h.physical.GetAnalyticsProjects(ctx, f)
}

func (h *HostedStore) GetAnalyticsHourOfWeek(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.HourOfWeekResponse, error) {
	return h.physical.GetAnalyticsHourOfWeek(ctx, f)
}

func (h *HostedStore) GetAnalyticsSessionShape(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.SessionShapeResponse, error) {
	return h.physical.GetAnalyticsSessionShape(ctx, f)
}

func (h *HostedStore) GetAnalyticsTools(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.ToolsAnalyticsResponse, error) {
	return h.physical.GetAnalyticsTools(ctx, f)
}

func (h *HostedStore) GetAnalyticsSkills(ctx context.Context, f db.AnalyticsFilter, granularity string) (analyticsdb.SkillsAnalyticsResponse, error) {
	return h.physical.GetAnalyticsSkills(ctx, f, granularity)
}

func (h *HostedStore) GetAnalyticsVelocity(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.VelocityResponse, error) {
	return h.physical.GetAnalyticsVelocity(ctx, f)
}

func (h *HostedStore) GetAnalyticsSignals(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.SignalsAnalyticsResponse, error) {
	return h.physical.GetAnalyticsSignals(ctx, f)
}

func (h *HostedStore) GetTrendsTerms(ctx context.Context, f db.AnalyticsFilter, terms []analyticsdb.TrendTermInput, granularity string) (analyticsdb.TrendsTermsResponse, error) {
	version := func(ctx context.Context, _ string) string {
		if h.readTx != nil {
			return ""
		}
		r, err := h.revision(ctx)
		if err != nil || r == (hostedRevision{}) {
			return ""
		}
		return fmt.Sprintf("hosted|%d|%d|%d", r.Identity, r.Selection, r.Corpus)
	}
	variant, err := analyticsdb.TrendsKeptVariant(terms, granularity)
	if err != nil {
		return analyticsdb.TrendsTermsResponse{}, err
	}
	return keptAnalyticsWith(ctx, h.physical, "trends|"+variant, f, version, func(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.TrendsTermsResponse, error) {
		return h.physical.loadTrendsTerms(ctx, f, terms, granularity)
	})
}

func (h *HostedStore) GetDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	return h.physical.GetDailyUsage(ctx, f)
}

func (h *HostedStore) GetHourlyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.HourlyUsageResult, error) {
	return h.physical.GetHourlyUsage(ctx, f)
}

func (h *HostedStore) GetUsageSessionCounts(ctx context.Context, f usagedb.UsageFilter) (usagedb.UsageSessionCounts, error) {
	return h.physical.GetUsageSessionCounts(ctx, f)
}

func (h *HostedStore) GetUsageMatchingSessionCount(ctx context.Context, f usagedb.UsageFilter) (int, error) {
	return h.physical.GetUsageMatchingSessionCount(ctx, f)
}

func (h *HostedStore) GetPlanUsageSessionCounts(ctx context.Context, f usagedb.UsageFilter) (usagedb.PlanUsageSessionCounts, error) {
	return h.physical.GetPlanUsageSessionCounts(ctx, f)
}

func (h *HostedStore) ListInsights(ctx context.Context, f annotationdb.InsightFilter) ([]annotationdb.Insight, error) {
	return h.physical.ListInsights(ctx, f)
}

func (h *HostedStore) GetInsight(ctx context.Context, id int64) (*annotationdb.Insight, error) {
	return h.physical.GetInsight(ctx, id)
}

func (h *HostedStore) GetCachedInsight(ctx context.Context, cacheKey string) (*annotationdb.Insight, error) {
	return h.physical.GetCachedInsight(ctx, cacheKey)
}

func (h *HostedStore) InsertInsight(ctx context.Context, s annotationdb.Insight) (int64, error) {
	return h.physical.InsertInsight(ctx, s)
}

func (h *HostedStore) DeleteInsight(ctx context.Context, id int64) error {
	return h.physical.DeleteInsight(ctx, id)
}

func (h *HostedStore) ListRecallEntries(ctx context.Context, q recalldb.RecallQuery) ([]recalldb.RecallEntry, error) {
	return h.physical.ListRecallEntries(ctx, q)
}

func (h *HostedStore) GetRecallEntry(ctx context.Context, id string) (*recalldb.RecallEntry, error) {
	return h.physical.GetRecallEntry(ctx, id)
}

func (h *HostedStore) ReviewRecallEntry(
	ctx context.Context, id string, action recalldb.RecallReviewAction,
) (recalldb.RecallEntry, error) {
	return h.physical.ReviewRecallEntry(ctx, id, action)
}

func (h *HostedStore) QueryRecallEntries(ctx context.Context, q recalldb.RecallQuery) (recalldb.RecallPage, error) {
	return h.physical.QueryRecallEntries(ctx, q)
}

func (h *HostedStore) RecordRecallQueryEvent(
	ctx context.Context, event recalldb.RecallQueryEvent,
) (string, error) {
	return h.physical.RecordRecallQueryEvent(ctx, event)
}

func (h *HostedStore) InsertRecallEntry(ctx context.Context, m recalldb.RecallEntry) (string, error) {
	return h.physical.InsertRecallEntry(ctx, m)
}

func (h *HostedStore) ImportAcceptedRecallEntriesJSONL(ctx context.Context, r io.Reader) (recalldb.RecallImportResult, error) {
	return h.physical.ImportAcceptedRecallEntriesJSONL(ctx, r)
}

func (h *HostedStore) ImportAcceptedRecallEntriesJSONLWithOptions(
	ctx context.Context, r io.Reader, opts recalldb.RecallImportOptions,
) (recalldb.RecallImportResult, error) {
	return h.physical.ImportAcceptedRecallEntriesJSONLWithOptions(ctx, r, opts)
}

func (h *HostedStore) IngestEvalTrajectory(
	ctx context.Context, in recalldb.EvalTrajectoryIngest,
) (recalldb.EvalTrajectoryIngestResult, error) {
	return h.physical.IngestEvalTrajectory(ctx, in)
}

func (h *HostedStore) UpsertSession(ctx context.Context, s db.Session) error {
	return h.physical.UpsertSession(ctx, s)
}

func (h *HostedStore) UpsertSessionWithMessages(ctx context.Context, s db.Session, msgs []db.Message) error {
	return h.physical.UpsertSessionWithMessages(ctx, s, msgs)
}

func (h *HostedStore) ReplaceSessionMessages(ctx context.Context, sessionID string, msgs []db.Message) error {
	return h.physical.ReplaceSessionMessages(ctx, sessionID, msgs)
}

func (h *HostedStore) WriteSessionBatchAtomic(ctx context.Context,
	writes []db.SessionBatchWrite,
	beforeCommit ...func() error,
) (db.SessionBatchResult, error) {
	return h.physical.WriteSessionBatchAtomic(ctx, writes, beforeCommit...)
}
func (h *HostedStore) ReadOnly() bool { return h.physical.ReadOnly() }
