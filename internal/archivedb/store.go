package archivedb

import (
	"context"
	"io"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
)

// Store is the interface the HTTP server uses for all data access.
// Any new server-visible query or mutation belongs here, not only on
// the SQLite *DB, so PostgreSQL and ClickHouse fail compilation until
// they implement the same capability surface. The backendcontract package
// centralizes compile-time assertions for every concrete provider.
type Store interface {
	// Cursor pagination.
	SetCursorSecret(secret []byte)
	EncodeCursor(c db.SessionCursor) (string, error)
	DecodeCursor(s string) (db.SessionCursor, error)

	// Sessions.
	ListSessions(ctx context.Context, f db.SessionFilter) (listingdb.SessionPage, error)
	GetSidebarSessionIndex(ctx context.Context, f db.SessionFilter) (listingdb.SidebarSessionIndex, error)
	GetSession(ctx context.Context, id string) (*db.Session, error)
	GetSessionFull(ctx context.Context, id string) (*db.Session, error)
	// FindSessionIDsByPartial uses literal, case-sensitive substring matching.
	FindSessionIDsByPartial(ctx context.Context, partial string, limit int) ([]string, error)
	// FindSessionIDsByRawSuffix matches an exact stored ID or a literal
	// colon/tilde-delimited suffix before applying limit.
	FindSessionIDsByRawSuffix(ctx context.Context, raw string, limit int) ([]string, error)
	GetChildSessions(ctx context.Context, parentID string) ([]db.Session, error)

	// Messages.
	GetMessages(ctx context.Context, sessionID string, from, limit int, asc bool) ([]db.Message, error)
	GetMessagesWindow(ctx context.Context, sessionID string, w db.MessageWindow) ([]db.Message, error)
	GetAllMessages(ctx context.Context, sessionID string) ([]db.Message, error)
	GetResumeModelCounts(ctx context.Context, sessionID string) ([]db.ModelCount, error)
	GetSessionActivity(ctx context.Context, sessionID string) (*analyticsdb.SessionActivityResponse, error)

	// Timing.
	GetSessionTiming(ctx context.Context, sessionID string) (*db.SessionTiming, error)

	// Search.
	HasFTS(ctx context.Context) bool
	HasSemantic() bool
	// Search pages may be shared; callers must not modify them.
	Search(ctx context.Context, f db.SearchFilter) (searchdb.SearchPage, error)
	SearchSession(ctx context.Context, sessionID, query string) ([]int, error)
	SearchContent(ctx context.Context, f db.ContentSearchFilter) (db.ContentSearchPage, error)
	ListSecretFindings(ctx context.Context, f annotationdb.SecretFindingFilter) (annotationdb.SecretFindingPage, error)
	SecretFindingSource(ctx context.Context, f db.SecretFinding) (string, bool, error)

	// SSE change detection.
	GetSessionVersion(ctx context.Context, id string) (count int, version int64, ok bool)
	GetSessionTreeMarker(ctx context.Context, id string) (db.SessionTreeSnapshot, error)

	// Metadata.
	GetStats(ctx context.Context, excludeOneShot, excludeAutomated bool) (analyticsdb.Stats, error)
	GetProjects(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]listingdb.ProjectInfo, error)
	GetActiveProjectLabels(ctx context.Context) ([]string, error)
	GetAgents(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]listingdb.AgentInfo, error)
	GetMachines(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]string, error)
	GetMatchingMachineIDs(ctx context.Context, candidates []string) ([]string, error)
	GetMachineLabels(ctx context.Context) (map[string]string, error)
	GetMachineAliases(ctx context.Context) (map[string]string, error)
	GetBranches(ctx context.Context, excludeOneShot, excludeAutomated bool) ([]db.BranchInfo, error)
	SearchBranchNames(ctx context.Context, q listingdb.BranchQuery) (listingdb.BranchResult, error)
	ListProjectIdentityObservations(ctx context.Context, labels []string) ([]export.ProjectIdentityObservation, error)
	BuildProjectIdentityMap(ctx context.Context, labels []string) (map[string]export.ProjectMapEntry, error)

	// Data (archive inventory).
	GetProjectInventory(ctx context.Context, filter projectdb.ProjectDateFilter) (projectdb.ProjectInventory, error)
	ListProjectRules(ctx context.Context, machine string) (projectdb.ProjectRules, error)
	ListArchiveWorktreeCandidates(
		ctx context.Context, request projectdb.ArchiveWorktreeCandidateRequest,
	) ([]projectdb.WorktreeReclassificationCandidate, error)

	// Analytics.
	GetAnalyticsSummary(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.AnalyticsSummary, error)
	GetAnalyticsActivity(ctx context.Context, f db.AnalyticsFilter, granularity string) (analyticsdb.ActivityResponse, error)
	GetAnalyticsHeatmap(ctx context.Context, f db.AnalyticsFilter, metric string) (analyticsdb.HeatmapResponse, error)
	GetAnalyticsProjects(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.ProjectsAnalyticsResponse, error)
	GetAnalyticsHourOfWeek(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.HourOfWeekResponse, error)
	GetAnalyticsSessionShape(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.SessionShapeResponse, error)
	// Tools, Velocity, Signals, and Trends reports may be shared; callers must not modify them.
	GetAnalyticsTools(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.ToolsAnalyticsResponse, error)
	GetAnalyticsSkills(ctx context.Context, f db.AnalyticsFilter, granularity string) (analyticsdb.SkillsAnalyticsResponse, error)
	GetAnalyticsVelocity(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.VelocityResponse, error)
	GetAnalyticsTopSessions(ctx context.Context, f db.AnalyticsFilter, metric string) (analyticsdb.TopSessionsResponse, error)
	GetAnalyticsSignals(ctx context.Context, f db.AnalyticsFilter) (analyticsdb.SignalsAnalyticsResponse, error)
	GetAnalyticsSignalSessions(ctx context.Context, f db.AnalyticsFilter, signal string, limit int) (analyticsdb.SignalSessionsResponse, error)
	GetTrendsTerms(ctx context.Context, f db.AnalyticsFilter, terms []analyticsdb.TrendTermInput, granularity string) (analyticsdb.TrendsTermsResponse, error)
	GetActivityReport(ctx context.Context, f db.AnalyticsFilter, q activity.Query) (activity.Report, error)
	RecentFileActivity(ctx context.Context, p analyticsdb.RecentFileActivityParams) (analyticsdb.RecentFileActivityResult, error)

	// Usage (token cost).
	GetDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error)
	GetHourlyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.HourlyUsageResult, error)
	GetTopSessionsByCost(ctx context.Context, f usagedb.UsageFilter, limit int) ([]usagedb.TopSessionEntry, error)
	GetUsageSessionCounts(ctx context.Context, f usagedb.UsageFilter) (usagedb.UsageSessionCounts, error)
	GetUsageMatchingSessionCount(ctx context.Context, f usagedb.UsageFilter) (int, error)
	GetPlanUsageSessionCounts(ctx context.Context, f usagedb.UsageFilter) (usagedb.PlanUsageSessionCounts, error)
	GetSessionUsage(ctx context.Context, sessionID string, includeBreakdown bool) (*usagedb.SessionUsage, error)
	GetSessionPlanUsage(ctx context.Context, sessionID string) (*db.SessionPlanUsage, error)

	// Stars.
	StarSession(ctx context.Context, sessionID string) (bool, error)
	UnstarSession(ctx context.Context, sessionID string) error
	ListStarredSessionIDs(ctx context.Context) ([]string, error)
	BulkStarSessions(ctx context.Context, sessionIDs []string) error

	// Pins.
	PinMessage(ctx context.Context, sessionID string, messageID int64, note *string) (int64, error)
	UnpinMessage(ctx context.Context, sessionID string, messageID int64) error
	ListPinnedMessages(ctx context.Context, sessionID string, project string) ([]db.PinnedMessage, error)

	// Insights.
	ListInsights(ctx context.Context, f annotationdb.InsightFilter) ([]annotationdb.Insight, error)
	GetInsight(ctx context.Context, id int64) (*annotationdb.Insight, error)
	GetCachedInsight(ctx context.Context, cacheKey string) (*annotationdb.Insight, error)
	InsertInsight(ctx context.Context, s annotationdb.Insight) (int64, error)
	DeleteInsight(ctx context.Context, id int64) error

	// RecallEntries.
	ListRecallEntries(ctx context.Context, q recalldb.RecallQuery) ([]recalldb.RecallEntry, error)
	GetRecallEntry(ctx context.Context, id string) (*recalldb.RecallEntry, error)
	ReviewRecallEntry(
		ctx context.Context, id string, action recalldb.RecallReviewAction,
	) (recalldb.RecallEntry, error)
	QueryRecallEntries(ctx context.Context, q recalldb.RecallQuery) (recalldb.RecallPage, error)
	RecordRecallQueryEvent(
		ctx context.Context, event recalldb.RecallQueryEvent,
	) (string, error)
	InsertRecallEntry(ctx context.Context, m recalldb.RecallEntry) (string, error)
	ImportAcceptedRecallEntriesJSONL(ctx context.Context, r io.Reader) (recalldb.RecallImportResult, error)
	ImportAcceptedRecallEntriesJSONLWithOptions(
		ctx context.Context, r io.Reader, opts recalldb.RecallImportOptions,
	) (recalldb.RecallImportResult, error)
	IngestEvalTrajectory(
		ctx context.Context, in recalldb.EvalTrajectoryIngest,
	) (recalldb.EvalTrajectoryIngestResult, error)

	// Session management.
	RenameSession(ctx context.Context, id string, displayName *string) error
	SoftDeleteSession(ctx context.Context, id string) error
	SoftDeleteSessions(ctx context.Context, ids []string) (int, error)
	RestoreSession(ctx context.Context, id string) (int64, error)
	DeleteSessionIfTrashed(ctx context.Context, id string) (int64, error)
	ListTrashedSessions(ctx context.Context) ([]db.Session, error)
	EmptyTrash(ctx context.Context) (int, error)

	// Upload (local-only; PG returns ErrReadOnly).
	UpsertSession(ctx context.Context, s db.Session) error
	UpsertSessionWithMessages(ctx context.Context, s db.Session, msgs []db.Message) error
	ReplaceSessionMessages(ctx context.Context, sessionID string, msgs []db.Message) error
	WriteSessionBatchAtomic(ctx context.Context,
		writes []db.SessionBatchWrite,
		beforeCommit ...func() error,
	) (db.SessionBatchResult, error)

	// ReadOnly returns true for remote/PG-backed stores.
	ReadOnly() bool
}

// BatchChildUsageStore loads direct children for multiple parent session IDs
// in one batched read using only the columns needed for usage rollups.
type BatchChildUsageStore interface {
	GetChildSessionsForUsage(
		ctx context.Context, parentIDs []string,
	) (map[string][]listingdb.UsageDescendant, error)
}

// ActivityReportArtifactStore is the scalable Activity report extension used
// by the server and direct CLI. Keeping it separate lets narrow test stores
// continue implementing Store while all production stores provide artifacts.
type ActivityReportArtifactStore interface {
	BuildActivityReportArtifacts(
		ctx context.Context,
		f db.AnalyticsFilter,
		q activity.Query,
		onProgress activity.ProgressFunc,
	) (activity.CandidateArtifacts, error)
}

type ActivityReportProbeStore interface {
	ActivityReportSourceProbe(ctx context.Context) (activity.SourceProbe, error)
}

type ActivityReportTokenStore interface {
	EncodeActivityReportToken(payload []byte) (string, error)
	DecodeActivityReportToken(token string) ([]byte, error)
}

// Compile-time checks: *DB satisfies Store and BatchChildUsageStore.
var (
	_ Store                = (*DB)(nil)
	_ BatchChildUsageStore = (*DB)(nil)
)
