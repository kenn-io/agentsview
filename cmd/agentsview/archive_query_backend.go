package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/apiclient"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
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

type archiveQueryPolicy struct {
	Command              *cobra.Command
	Offline              bool
	NoSync               bool
	AutoStart            bool
	SkipInitialSync      bool
	ReadOnlyDaemon       archiveQueryReadOnlyDaemonPolicy
	DirectReadOnlyAction string
}

type archiveReportBackend interface {
	ActivityReport(context.Context, ActivityReportConfig) (activity.Report, error)
	DailyUsage(context.Context, dailyUsageQuery) (dailyUsageReport, error)
	MachineLabels(context.Context) (service.MachineLabelCatalog, error)
}

type archiveQueryBackend interface {
	archiveReportBackend
	SessionUsage(context.Context, sessionUsageQuery) (*sessionUsageOutput, int, error)
}

// sessionUsageQuery selects the session and the attribution scope for
// `session usage`. OwnOnly restores the pre-rollup behavior of reporting
// just the named transcript's own rows. NoSync skips source refreshes while
// preserving the selected attribution scope.
type sessionUsageQuery struct {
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
	db.DailyUsageResult
	PlanOnlySessions       int
	PartlyCapturedSessions int
}

type dailyUsageQuery struct {
	Progress       func(string)
	Filter         db.UsageFilter
	NoDefaultRange bool
	Breakdowns     bool
	SessionCounts  bool
}

func resolveArchiveQueryBackend(
	ctx context.Context,
	policy archiveQueryPolicy,
) (archiveReportBackend, func(), error) {
	if cmd := policy.Command; cmd != nil {
		// --offline keeps its local meaning over a saved default, but an
		// explicit target, or an orphaned --server-token-file the saved
		// default would refuse, still goes through the shared selector.
		explicit := cmd.Flags().Changed("server") || cmd.Flags().Changed("server-token-file") || cmd.Flags().Changed("pg")
		if !policy.Offline || explicit {
			if err := applySavedRemote(cmd); err != nil {
				return nil, nil, err
			}
		} else if local, _ := cmd.Flags().GetBool("local"); !local {
			// --offline bypasses a saved remote; say so on stderr only.
			noticeLocalArchive(cmd)
		}
		server, token, err := selectedServer(cmd)
		if err != nil {
			return nil, nil, err
		}
		if server != "" {
			backend := daemonArchiveQueryBackend{tr: transport{Mode: transportHTTP, URL: server}, authToken: token}
			if remote, ok := savedRemote(cmd); ok {
				backend.saved = &remote
			}
			return backend, func() {}, nil
		}
		if pgReadRequested(cmd) {
			store, cleanup, err := openReportPGStore(ctx, cmd)
			if err != nil {
				return nil, nil, err
			}
			return pgArchiveQueryBackend{store: store}, cleanup, nil
		}
	}

	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	return resolveArchiveQueryBackendWithConfig(ctx, cfg, policy)
}

func resolveArchiveQueryBackendWithConfig(
	ctx context.Context,
	cfg config.Config,
	policy archiveQueryPolicy,
) (archiveQueryBackend, func(), error) {
	hosted := cfg.HostedRawMode()
	if hosted {
		fmt.Fprintln(os.Stderr, hostedLocalHistoryWarning)
	}
	if !policy.Offline {
		tr, err := resolveArchiveQueryTransport(ctx, &cfg, policy)
		if err != nil {
			return nil, nil, fmt.Errorf("detecting daemon: %w", err)
		}
		if tr.Mode == transportHTTP {
			switch {
			case !tr.ReadOnly,
				policy.ReadOnlyDaemon == archiveQueryUseReadOnlyDaemon:
				if policy.AutoStart && !policy.SkipInitialSync && !policy.NoSync && !hosted && !tr.ReadOnly {
					progress := newResyncProgressPrinter(os.Stderr, time.Now)
					_, err := postDaemonPush[sync.SyncStats](ctx, tr, cfg.AuthToken,
						startupSyncOperation, apiclient.DaemonPushRequest{}, progress.Print)
					progress.Finish()
					if err != nil {
						return nil, nil, fmt.Errorf("waiting for startup sync: %w", err)
					}
				}
				return daemonArchiveQueryBackend{tr: tr, authToken: cfg.AuthToken, noSync: policy.NoSync || hosted, hosted: hosted},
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
	cleanup := func() { closeWriteDB(database, writeLock) }
	archiveOnly, err := database.IsArchiveOnly(ctx)
	if err != nil {
		cleanup()
		return nil, nil, err
	}

	return localArchiveQueryBackend{
		cfg:           cfg,
		database:      database,
		offline:       policy.Offline,
		skipFreshData: policy.NoSync || hosted || policy.Offline || archiveOnly,
	}, cleanup, nil
}

func resolveArchiveQueryTransport(
	ctx context.Context,
	cfg *config.Config,
	policy archiveQueryPolicy,
) (transport, error) {
	hosted := cfg.HostedRawMode()
	if !hosted {
		cfg.CollectOnNoSync = true
	}
	if policy.AutoStart && !policy.NoSync && !hosted {
		// Queries that skip startup ingestion can read committed data
		// while the daemon syncs after readiness.
		cfg.SkipInitialSync = policy.SkipInitialSync
		return ensureTransportContext(ctx, cfg, transportIntentArchiveWrite, 0)
	}
	if policy.NoSync {
		cfg.NoSync = false
		cfg.SkipInitialSync = true
	}
	return ensureTransportContext(ctx, cfg, transportIntentRead, 0)
}

func directReadOnlyArchiveQueryError(
	tr transport,
	policy archiveQueryPolicy,
) error {
	reason := tr.DirectReason
	if reason == "" {
		reason = errLocalDaemonUnreachable.Error()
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
) (*db.DB, *writeOwnerLock, error) {
	if readOnly || cfg.HostedRawMode() {
		database, err := openReadOnlyDBAllowScoped(ctx, cfg)
		if err != nil {
			return nil, nil, fmt.Errorf("opening database: %w", err)
		}
		return database, nil, nil
	}
	database, writeLock, err := openWriteDB(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("opening database: %w", err)
	}
	return database, writeLock, nil
}

type daemonArchiveQueryBackend struct {
	tr        transport
	authToken string
	noSync    bool
	hosted    bool
	// saved is the selected [remote] target. Its requests carry it on their
	// context so they use the same-origin client and saved-target errors.
	saved *config.RemoteConfig
}

func (b daemonArchiveQueryBackend) requestContext(ctx context.Context) context.Context {
	if b.saved == nil {
		return ctx
	}
	return context.WithValue(ctx, savedRemoteKey{}, *b.saved)
}

func (b daemonArchiveQueryBackend) ActivityReport(
	ctx context.Context,
	cfg ActivityReportConfig,
) (activity.Report, error) {
	if cfg.Timezone == "" {
		cfg.Timezone = localTimezone()
	}
	if cfg.Preset != "custom" && cfg.From == "" && cfg.Date == "" {
		cfg.Date = todayIn(cfg.Timezone)
	}
	return fetchHTTPActivityReport(b.requestContext(ctx), b.tr, b.authToken, cfg)
}

func (b daemonArchiveQueryBackend) DailyUsage(
	ctx context.Context,
	query dailyUsageQuery,
) (dailyUsageReport, error) {
	return fetchHTTPDailyUsage(b.requestContext(ctx), b.tr, b.authToken, query)
}

func (b daemonArchiveQueryBackend) SessionUsage(
	ctx context.Context,
	query sessionUsageQuery,
) (*sessionUsageOutput, int, error) {
	query.NoSync = query.NoSync || b.noSync
	// A hosted daemon cannot ingest or rebuild locally, so waiting for it
	// would only run to the deadline.
	query.Wait = query.Wait && !b.hosted
	return httpSessionUsageData(ctx, b.tr.URL, b.authToken, query)
}

func (b daemonArchiveQueryBackend) MachineLabels(
	ctx context.Context,
) (service.MachineLabelCatalog, error) {
	ctx = b.requestContext(ctx)
	return service.MachineLabels(
		ctx,
		servicehttp.NewHTTPBackend(b.tr.URL, b.authToken, b.tr.ReadOnly, "", savedRemoteOptions(ctx)...),
	)
}

type localArchiveQueryBackend struct {
	cfg           config.Config
	database      *db.DB
	offline       bool
	skipFreshData bool
}

func (b localArchiveQueryBackend) ActivityReport(
	ctx context.Context,
	cfg ActivityReportConfig,
) (activity.Report, error) {
	ensureFreshData(ctx, b.cfg, b.database, b.skipFreshData)
	if b.offline {
		pending, err := b.database.ScopedUpgradePending(ctx)
		if err != nil || pending {
			fmt.Fprintln(os.Stderr, apiclient.ArchiveStaleWarning)
		}
	}
	if b.cfg.HostedRawMode() {
		return resolveActivityReport(ctx, cfg, b.database)
	}
	return resolveActivityReportPriced(
		ctx, cfg, b.database, b.cfg.CustomModelPricing,
	)
}

func (b localArchiveQueryBackend) DailyUsage(
	ctx context.Context,
	query dailyUsageQuery,
) (dailyUsageReport, error) {
	ensureFreshData(ctx, b.cfg, b.database, b.skipFreshData)
	upgradePending, err := b.database.ScopedUpgradePending(ctx)
	if err != nil || upgradePending {
		fmt.Fprintln(os.Stderr, apiclient.ArchiveStaleWarning)
	}
	if !b.cfg.HostedRawMode() {
		ensureUsagePricing(
			ctx, b.database, b.offline, b.cfg.CustomModelPricing,
		)
	}
	return storeDailyUsage(ctx, b.database, query)
}

func storeDailyUsage(ctx context.Context, store db.Store, query dailyUsageQuery) (dailyUsageReport, error) {
	filter := localDailyUsageFilter(query)
	var err error
	filter.Machine, err = db.ResolveMachineFilter(ctx, store, filter.Machine)
	if err != nil {
		return dailyUsageReport{}, err
	}
	result, err := store.GetDailyUsage(ctx, filter)
	if err != nil {
		return dailyUsageReport{}, err
	}
	planUsage, err := store.GetPlanUsageSessionCounts(ctx, filter)
	if err != nil {
		return dailyUsageReport{}, err
	}
	return dailyUsageReport{
		DailyUsageResult:       result,
		PlanOnlySessions:       planUsage.PlanOnly,
		PartlyCapturedSessions: planUsage.PartlyCaptured,
	}, nil
}

func (b localArchiveQueryBackend) MachineLabels(
	ctx context.Context,
) (service.MachineLabelCatalog, error) {
	return storeMachineLabels(ctx, b.database)
}

func storeMachineLabels(ctx context.Context, store db.Store) (service.MachineLabelCatalog, error) {
	labels, err := store.GetMachineLabels(ctx)
	if err != nil {
		return nil, err
	}
	return service.MachineLabelCatalog(labels), nil
}

func localDailyUsageFilter(query dailyUsageQuery) db.UsageFilter {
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
	filter.From, filter.To = defaultUsageDateRange(
		filter.From, filter.To, time.Now(),
	)
	return filter
}

func (b localArchiveQueryBackend) SessionUsage(
	ctx context.Context,
	query sessionUsageQuery,
) (*sessionUsageOutput, int, error) {
	hosted := b.cfg.HostedRawMode()
	applyCustomPricing(b.database, b.cfg)
	if !hosted {
		ensureUsagePricing(ctx, b.database, b.offline, b.cfg.CustomModelPricing)
	}

	agentDirs := b.cfg.AgentDirs
	if hosted {
		agentDirs = nil
	}
	resolvedID, known := resolveRawSessionID(
		ctx, b.database, agentDirs, query.SessionID,
	)

	stale := b.database.NeedsResync()
	upgradePending, upgradeErr := b.database.ScopedUpgradePending(ctx)
	refreshIncomplete := stale && !b.skipFreshData && !query.NoSync
	if known && !b.skipFreshData && !query.NoSync && !stale {
		engine := sync.NewEngine(ctx, b.database, sync.EngineConfig{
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
		return service.LoadSessionUsage(ctx, b.database, service.SessionUsageRequest{
			ID: resolvedID, OwnOnly: query.OwnOnly,
		})
	}

	u, err := load()
	if err != nil {
		return nil, tokenUseExitErr,
			fmt.Errorf("querying session usage: %w", err)
	}
	if u == nil {
		if stale && known && !b.skipFreshData && !query.NoSync {
			return nil, tokenUseExitErr, errors.New(
				"session usage is not yet available; retry after the archive rebuild finishes",
			)
		}
		return nil, tokenUseExitNotFound, nil
	}
	if stale && !b.skipFreshData && !query.NoSync {
		fmt.Fprintln(os.Stderr, "warning: archive data version changed; showing stored usage until the archive is rebuilt")
	} else if upgradeErr != nil || upgradePending {
		fmt.Fprintln(os.Stderr, apiclient.ArchiveStaleWarning)
	}
	if len(u.UnpricedModels) > 0 && !b.offline && !hosted {
		refreshed, refErr := pricingrefresh.RefreshIfStale(
			ctx, b.database, pricing.FetchCatalogContext,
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

// transportAPIClient connects a report fetcher to tr. A saved target on ctx
// gets the same-origin client, whose responses report themselves through
// apiclient.SameOriginResponse so the fetcher never echoes their body.
func transportAPIClient(ctx context.Context, tr transport, token string, client *http.Client) (*apiclient.Client, error) {
	if _, ok := savedRemoteFromContext(ctx); ok {
		return apiclient.NewSameOriginHTTPClient(tr.URL, token, client)
	}
	return apiclient.NewHTTPClient(tr.URL, token, client)
}

// Displays for a saved target's report failures whose error text the hub
// chose: a stream's error event, or a 200 body or Content-Type the client
// could not decode.
const (
	savedReportStreamFailed = "server reported an error while streaming the report"
	savedReportUnreadable   = "server sent a report this client cannot read"
)

// savedReportError keeps a saved target's report failure text off the
// terminal. The hub wrote that text, so the CLI shows display and keeps the
// cause wrapped. Explicit and local targets pass through unchanged, and so
// does an error that wraps cancellation, whose text is local. Once the context
// is done, any other error may still carry hub text from a frame that raced
// the cancellation, so the context's own error replaces it.
func savedReportError(ctx context.Context, err error, display string) error {
	if _, saved := savedRemoteFromContext(ctx); !saved || err == nil ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return &cliDiagnosticError{
		err: err, kind: "error", display: display,
		hint: "retry the command and inspect the hub logs, or pass --local",
	}
}

// savedReportNewer is the display for a saved target whose report carries a
// schema version above this client's.
const savedReportNewer = "server sent a newer report format than this client reads"

// rejectNewerSavedReport refuses a saved target's report whose schema version
// got is above current, the newest this client reads. An absent or older
// version is legacy and stays accepted, and explicit and local targets never
// carry the saved marker. The text names neither version, as the hub chose it.
func rejectNewerSavedReport(ctx context.Context, got, current int) error {
	if _, saved := savedRemoteFromContext(ctx); !saved || got <= current {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return &cliDiagnosticError{
		err: errors.New(savedReportNewer), kind: "error", display: savedReportNewer,
		hint: "update agentsview, or pass --local",
	}
}

// openReportPGStore opens the configured PostgreSQL store under ctx, so a
// report's timeout and interrupt bound the connection setup too.
func openReportPGStore(ctx context.Context, cmd *cobra.Command) (db.Store, func(), error) {
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, nil, err
	}
	pgCfg, _, err := resolvePGReadConfig(cmd, cfg)
	if err != nil {
		return nil, nil, err
	}
	return openPricedPGReadStore(ctx, cfg, pgCfg)
}

type pgArchiveQueryBackend struct {
	store db.Store
}

func (b pgArchiveQueryBackend) DailyUsage(ctx context.Context, query dailyUsageQuery) (dailyUsageReport, error) {
	return storeDailyUsage(ctx, b.store, query)
}

func (b pgArchiveQueryBackend) ActivityReport(ctx context.Context, cfg ActivityReportConfig) (activity.Report, error) {
	store, ok := b.store.(activityCLIStore)
	if !ok {
		return activity.Report{}, errors.New("activity reports not available from this PostgreSQL store")
	}
	return resolveActivityReport(ctx, cfg, store)
}

func (b pgArchiveQueryBackend) MachineLabels(ctx context.Context) (service.MachineLabelCatalog, error) {
	return storeMachineLabels(ctx, b.store)
}
