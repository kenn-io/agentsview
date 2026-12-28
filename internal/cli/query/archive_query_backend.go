package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/sync"
)

type archiveQueryReadOnlyDaemonPolicy int

const (
	archiveQueryUseReadOnlyDaemon archiveQueryReadOnlyDaemonPolicy = iota
	archiveQuerySkipReadOnlyDaemon
	archiveQueryRejectReadOnlyDaemon
)

type ArchiveQueryPolicy struct {
	Command              *cobra.Command
	Offline              bool
	NoSync               bool
	AutoStart            bool
	SkipInitialSync      bool
	ReadOnlyDaemon       archiveQueryReadOnlyDaemonPolicy
	DirectReadOnlyAction string
}

type archiveQueryBackend interface {
	ActivityReport(context.Context, ActivityReportConfig) (activity.Report, error)
	DailyUsage(context.Context, DailyUsageQuery) (dailyUsageReport, error)
	SessionUsage(context.Context, SessionUsageQuery) (*sessionUsageOutput, int, error)
	MachineLabels(context.Context) (service.MachineLabelCatalog, error)
}

// SessionUsageQuery selects the session and the attribution scope for
// `session usage`. OwnOnly restores the pre-rollup behavior of reporting
// just the named transcript's own rows. NoSync skips source refreshes while
// preserving the selected attribution scope.
type SessionUsageQuery struct {
	SessionID  string
	OwnOnly    bool
	NoSync     bool
	Wait       bool
	APIVersion int
}

// dailyUsageReport is a daily usage result plus the sessions its token and
// cost totals leave out as billed to plan usage and the sessions whose
// token counts miss turns live capture did not see.
type dailyUsageReport struct {
	usagedb.DailyUsageResult
	PlanOnlySessions       int
	PartlyCapturedSessions int
}

type DailyUsageQuery struct {
	Progress       func(string)
	Filter         usagedb.UsageFilter
	NoDefaultRange bool
	Breakdowns     bool
	SessionCounts  bool
}

func resolveArchiveQueryBackend(
	ctx context.Context,
	policy ArchiveQueryPolicy,
) (archiveQueryBackend, func(), error) {
	if cmd := policy.Command; cmd != nil {
		explicit := cmd.Flags().Changed("server") || cmd.Flags().Changed("server-token-file")
		if !policy.Offline || explicit {
			if err := ApplySavedRemote(cmd); err != nil {
				return nil, nil, err
			}
		} else if local, _ := cmd.Flags().GetBool("local"); !local {
			NoticeLocalArchive(cmd)
		}
		server, token, err := selectedServer(cmd)
		if err != nil {
			return nil, nil, err
		}
		if server != "" {
			return DaemonArchiveQueryBackend{Tr: daemonctl.Transport{Mode: daemonctl.TransportHTTP, URL: server}, authToken: token}, func() {}, nil
		}
	}

	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	return ResolveArchiveQueryBackendWithConfig(ctx, cfg, policy)
}

func ResolveArchiveQueryBackendWithConfig(
	ctx context.Context,
	cfg config.Config,
	policy ArchiveQueryPolicy,
) (archiveQueryBackend, func(), error) {
	hosted := cfg.HostedRawMode()
	if hosted {
		fmt.Fprintln(os.Stderr, daemonctl.HostedLocalHistoryWarning)
	}
	if !policy.Offline {
		tr, err := resolveArchiveQueryTransport(ctx, &cfg, policy)
		if err != nil {
			return nil, nil, fmt.Errorf("detecting daemon: %w", err)
		}
		if tr.Mode == daemonctl.TransportHTTP {
			switch {
			case !tr.ReadOnly,
				policy.ReadOnlyDaemon == archiveQueryUseReadOnlyDaemon:
				if policy.AutoStart && !policy.SkipInitialSync && !policy.NoSync && !hosted && !tr.ReadOnly {
					progress := syncutil.NewResyncProgressPrinter(os.Stderr, time.Now)
					_, err := PostDaemonPush[sync.SyncStats](ctx, tr, cfg.AuthToken,
						startupSyncOperation, apiclient.DaemonPushRequest{}, progress.Print)
					progress.Finish()
					if err != nil {
						return nil, nil, fmt.Errorf("waiting for startup sync: %w", err)
					}
				}
				return DaemonArchiveQueryBackend{Tr: tr, authToken: cfg.AuthToken, NoSync: policy.NoSync || hosted, Hosted: hosted},
					func() {}, nil
			case policy.ReadOnlyDaemon == archiveQueryRejectReadOnlyDaemon:
				return nil, nil, readOnlySessionUsageDaemonError(tr.URL)
			case policy.ReadOnlyDaemon == archiveQuerySkipReadOnlyDaemon:
				return nil, nil, readOnlyArchiveQueryDaemonError(
					tr.URL, policy.DirectReadOnlyAction,
				)
			default:
				return nil, nil, fmt.Errorf(
					"unknown read-only daemon policy %d",
					policy.ReadOnlyDaemon,
				)
			}
		}
		if tr.DirectReadOnly {
			return nil, nil, directReadOnlyArchiveQueryError(tr, policy)
		}
	}

	database, writeLock, err := openArchiveQueryDB(ctx, cfg, policy.Offline)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { daemonctl.CloseWriteDB(database, writeLock) }
	archiveOnly, err := database.IsArchiveOnly(ctx)
	if err != nil {
		cleanup()
		return nil, nil, err
	}

	return LocalArchiveQueryBackend{
		cfg:           cfg,
		Database:      database,
		Offline:       policy.Offline,
		SkipFreshData: policy.NoSync || hosted || policy.Offline || archiveOnly,
	}, cleanup, nil
}

func resolveArchiveQueryTransport(
	ctx context.Context,
	cfg *config.Config,
	policy ArchiveQueryPolicy,
) (daemonctl.Transport, error) {
	hosted := cfg.HostedRawMode()
	if !hosted {
		cfg.CollectOnNoSync = true
	}
	if policy.AutoStart && !policy.NoSync && !hosted {
		// Queries that skip startup ingestion can read committed data
		// while the daemon syncs after readiness.
		cfg.SkipInitialSync = policy.SkipInitialSync
		return daemonctl.EnsureTransport(ctx, cfg, daemonctl.IntentArchiveWrite, 0)
	}
	if policy.NoSync {
		cfg.NoSync = false
		cfg.SkipInitialSync = true
	}
	return daemonctl.EnsureTransport(ctx, cfg, daemonctl.IntentRead, 0)
}

func directReadOnlyArchiveQueryError(
	tr daemonctl.Transport,
	policy ArchiveQueryPolicy,
) error {
	reason := tr.DirectReason
	if reason == "" {
		reason = cli.ErrLocalDaemonUnreachable.Error()
	}
	action := policy.DirectReadOnlyAction
	if action == "" {
		action = "query directly"
	}
	return fmt.Errorf("%s; refusing to %s", reason, action)
}

func readOnlyArchiveQueryDaemonError(url string, action string) error {
	if action == "" {
		action = "query directly"
	}
	return fmt.Errorf(
		"daemon at %s is read-only; stop it to %s",
		url, action,
	)
}

func openArchiveQueryDB(
	ctx context.Context,
	cfg config.Config,
	readOnly bool,
) (*archivedb.DB, *runtimestate.WriteOwnerLock, error) {
	if readOnly || cfg.HostedRawMode() {
		database, err := daemonctl.OpenReadOnlyDBAllowScoped(ctx, cfg)
		if err != nil {
			return nil, nil, fmt.Errorf("opening database: %w", err)
		}
		return database, nil, nil
	}
	database, writeLock, err := daemonctl.OpenWriteDB(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("opening database: %w", err)
	}
	return database, writeLock, nil
}

type DaemonArchiveQueryBackend struct {
	Tr        daemonctl.Transport
	authToken string
	NoSync    bool
	Hosted    bool
}

func (b DaemonArchiveQueryBackend) ActivityReport(
	ctx context.Context,
	cfg ActivityReportConfig,
) (activity.Report, error) {
	if cfg.Timezone == "" {
		cfg.Timezone = cli.LocalTimezone()
	}
	if cfg.Preset != "custom" && cfg.From == "" && cfg.Date == "" {
		cfg.Date = todayIn(cfg.Timezone)
	}
	return fetchHTTPActivityReport(ctx, b.Tr, b.authToken, cfg)
}

func (b DaemonArchiveQueryBackend) DailyUsage(
	ctx context.Context,
	query DailyUsageQuery,
) (dailyUsageReport, error) {
	return fetchHTTPDailyUsage(ctx, b.Tr, b.authToken, query)
}

func (b DaemonArchiveQueryBackend) SessionUsage(
	ctx context.Context,
	query SessionUsageQuery,
) (*sessionUsageOutput, int, error) {
	query.NoSync = query.NoSync || b.NoSync
	// A hosted daemon cannot ingest or rebuild locally, so waiting for it
	// would only run to the deadline.
	query.Wait = query.Wait && !b.Hosted
	return HTTPSessionUsageData(ctx, b.Tr.URL, b.authToken, query)
}

func (b DaemonArchiveQueryBackend) MachineLabels(
	ctx context.Context,
) (service.MachineLabelCatalog, error) {
	return service.MachineLabels(
		ctx,
		servicehttp.NewHTTPBackend(b.Tr.URL, b.authToken, b.Tr.ReadOnly, ""),
	)
}

type LocalArchiveQueryBackend struct {
	cfg           config.Config
	Database      *archivedb.DB
	Offline       bool
	SkipFreshData bool
}

func (b LocalArchiveQueryBackend) ActivityReport(
	ctx context.Context,
	cfg ActivityReportConfig,
) (activity.Report, error) {
	EnsureFreshData(ctx, b.cfg, b.Database, b.SkipFreshData)
	if b.Offline {
		pending, err := b.Database.ScopedUpgradePending(ctx)
		if err != nil || pending {
			fmt.Fprintln(os.Stderr, apiclient.ArchiveStaleWarning)
		}
	}
	if b.cfg.HostedRawMode() {
		return resolveActivityReport(ctx, cfg, b.Database)
	}
	return resolveActivityReportPriced(
		ctx, cfg, b.Database, b.cfg.CustomModelPricing,
	)
}

func (b LocalArchiveQueryBackend) DailyUsage(
	ctx context.Context,
	query DailyUsageQuery,
) (dailyUsageReport, error) {
	EnsureFreshData(ctx, b.cfg, b.Database, b.SkipFreshData)
	upgradePending, err := b.Database.ScopedUpgradePending(ctx)
	if err != nil || upgradePending {
		fmt.Fprintln(os.Stderr, apiclient.ArchiveStaleWarning)
	}
	if !b.cfg.HostedRawMode() {
		ensureUsagePricing(
			ctx, b.Database, b.Offline, b.cfg.CustomModelPricing,
		)
	}
	filter := localDailyUsageFilter(query)
	filter.Machine, err = db.ResolveMachineFilter(ctx, b.Database, filter.Machine)
	if err != nil {
		return dailyUsageReport{}, err
	}
	result, err := b.Database.GetDailyUsage(ctx, filter)
	if err != nil {
		return dailyUsageReport{}, err
	}
	planUsage, err := b.Database.GetPlanUsageSessionCounts(ctx, filter)
	if err != nil {
		return dailyUsageReport{}, err
	}
	return dailyUsageReport{
		DailyUsageResult:       result,
		PlanOnlySessions:       planUsage.PlanOnly,
		PartlyCapturedSessions: planUsage.PartlyCaptured,
	}, nil
}

func (b LocalArchiveQueryBackend) MachineLabels(
	ctx context.Context,
) (service.MachineLabelCatalog, error) {
	labels, err := b.Database.GetMachineLabels(ctx)
	if err != nil {
		return nil, err
	}
	return service.MachineLabelCatalog(labels), nil
}

func localDailyUsageFilter(query DailyUsageQuery) usagedb.UsageFilter {
	filter := query.Filter
	filter.Progress = query.Progress
	filter.Breakdowns = query.Breakdowns
	filter.SkipSessionCounts = !query.SessionCounts
	if filter.Timezone == "" {
		filter.Timezone = "UTC"
	}
	if query.NoDefaultRange {
		return filter
	}
	loc := db.LoadLocationOr(filter.Timezone, time.UTC)
	filter.From, filter.To = service.DefaultDateRange(
		filter.From, filter.To, time.Now().In(loc),
	)
	return filter
}

func (b LocalArchiveQueryBackend) SessionUsage(
	ctx context.Context,
	query SessionUsageQuery,
) (*sessionUsageOutput, int, error) {
	hosted := b.cfg.HostedRawMode()
	daemonctl.ApplyCustomPricing(b.Database, b.cfg)
	if !hosted {
		ensureUsagePricing(ctx, b.Database, b.Offline, b.cfg.CustomModelPricing)
	}

	agentDirs := b.cfg.AgentDirs
	if hosted {
		agentDirs = nil
	}
	resolvedID, known := resolveRawSessionID(
		ctx, b.Database, agentDirs, query.SessionID,
	)

	stale := b.Database.NeedsResync()
	upgradePending, upgradeErr := b.Database.ScopedUpgradePending(ctx)
	refreshIncomplete := stale && !b.SkipFreshData && !query.NoSync
	if known && !b.SkipFreshData && !query.NoSync && !stale {
		engine := sync.NewEngine(ctx, b.Database, sync.EngineConfig{
			AgentDirs:               b.cfg.AgentDirs,
			SourceMachines:          b.cfg.SourceMachines,
			SourceIdentities:        b.cfg.SourceIdentities,
			ProviderMetadata:        b.cfg.ProviderMetadata,
			DisabledAgents:          b.cfg.DisabledAgents,
			IncludeCwdPrefixes:      b.cfg.SyncIncludeCwdPrefixes,
			ScanProtectedPaths:      b.cfg.ScanProtectedPaths,
			Machine:                 b.cfg.LocalSessionMachine(),
			BlockedResultCategories: b.cfg.ResultContentBlockedCategories,
			ArchiveContent:          b.cfg.ArchiveContent,
		})
		var syncErr error
		if query.OwnOnly {
			syncErr = engine.SyncSingleSessionContext(ctx, resolvedID)
		} else {
			syncErr = engine.SyncSessionWithSubagentsContext(ctx, resolvedID)
		}
		if syncErr != nil {
			refreshIncomplete = true
			fmt.Fprintf(os.Stderr,
				"warning: couldn't refresh usage; saved totals may be out of date: %v\n", syncErr)
		}
		// Flush pending debounced signal recomputes before the
		// usage query reads the session.
		engine.Close()
	}

	load := func() (*service.SessionUsageReport, error) {
		return service.LoadSessionUsage(ctx, b.Database, service.SessionUsageRequest{
			ID: resolvedID, OwnOnly: query.OwnOnly,
		})
	}

	u, err := load()
	if err != nil {
		return nil, cli.TokenUseExitErr,
			fmt.Errorf("querying session usage: %w", err)
	}
	if u == nil {
		if stale && known && !b.SkipFreshData && !query.NoSync {
			return nil, cli.TokenUseExitErr, errors.New(
				"session usage is not yet available; retry after the archive rebuild finishes",
			)
		}
		return nil, cli.TokenUseExitNotFound, nil
	}
	if stale && !b.SkipFreshData && !query.NoSync {
		fmt.Fprintln(os.Stderr, "warning: archive data version changed; showing stored usage until the archive is rebuilt")
	} else if upgradeErr != nil || upgradePending {
		fmt.Fprintln(os.Stderr, apiclient.ArchiveStaleWarning)
	}
	if len(u.UnpricedModels) > 0 && !b.Offline && !hosted {
		refreshed, refErr := pricingrefresh.RefreshIfStale(
			ctx, b.Database, pricing.FetchCatalogContext,
			pricingrefresh.RefreshCooldown, time.Now(),
		)
		if refErr != nil {
			fmt.Fprintf(os.Stderr,
				"warning: pricing refresh failed: %v\n", refErr)
		}
		// A degraded refresh (see pricing.FetchCatalogContext) stores rows and
		// reports an error at once, so re-read whenever rows changed.
		if refreshed {
			if u2, e := load(); e == nil && u2 != nil {
				u = u2
			}
		}
	}
	out := &sessionUsageOutput{
		SessionUsageReport: *u, RefreshIncomplete: refreshIncomplete,
	}
	return out, usageExitCode(out), nil
}

func closeArchiveQueryBackend(cleanup func()) {
	if cleanup != nil {
		cleanup()
	}
}
