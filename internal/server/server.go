package server

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	httppprof "net/http/pprof"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	gosync "sync"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/codexcloud"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/httputil"
	"go.kenn.io/agentsview/internal/insight"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/launch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricingrefresh"
	"go.kenn.io/agentsview/internal/publish"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/agentsview/internal/recall/extract"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/web"
	"go.kenn.io/kit/daemon"
)

// VersionInfo holds build-time version metadata.
type VersionInfo struct {
	DocbankEnabled             bool   `json:"docbank_enabled,omitempty"`
	Version                    string `json:"version"`
	Commit                     string `json:"commit"`
	BuildDate                  string `json:"build_date"`
	ReadOnly                   bool   `json:"read_only,omitempty"`
	ArchiveOnly                bool   `json:"archive_only,omitempty"`
	HostPathsDetached          bool   `json:"host_paths_detached,omitempty"`
	InsightGenerationAvailable bool   `json:"insight_generation_available"`
	SessionStatsAvailable      bool   `json:"session_stats_available"`
	FrictionAvailable          bool   `json:"friction_available"`
	FrictionCanEnable          bool   `json:"friction_can_enable,omitempty"`
	// FrictionReadable reports that this store serves the Friction Log
	// read routes; mirrors without friction tables omit it.
	FrictionReadable bool `json:"friction_readable,omitempty"`
	// FrictionBuildAllowed reports that this request may start a build:
	// the server has a friction runner and accepts runs from this caller.
	FrictionBuildAllowed bool `json:"friction_build_allowed"`
	// FrictionAutoFile reports that this hub files Friction Log patterns to
	// Kata automatically.
	FrictionAutoFile bool `json:"friction_auto_file,omitempty"`
	KataAvailable    bool `json:"kata_available"`
	APIVersion       int  `json:"api_version"`
	DataVersion      int  `json:"data_version"`
}

// APIVersion is shared by HTTP version reporting and local daemon discovery.
// See docs/internal/huma-api-routes.md for when to bump it.
const (
	APIVersion = 93
	// SyncPendingAPIVersion reports catch-up in sync status.
	SyncPendingAPIVersion = 15
	// UsageWaitAPIVersion supports bounded usage waits and safe refresh retries.
	UsageWaitAPIVersion = 26
	// ArchiveWatchPushAPIVersion accepts archive-notification pushes without
	// another source scan.
	ArchiveWatchPushAPIVersion = 27
	// KataAPIVersion is the first daemon API that serves /api/v1/kata/status.
	KataAPIVersion = 14
	// FrictionRunDateAPIVersion is the first daemon API whose settings update
	// accepts friction_run_date.
	FrictionRunDateAPIVersion = 64
	// FrictionAPIVersion is the first daemon API that serves
	// /api/v1/friction digests, findings, patterns and runs.
	FrictionAPIVersion = 13
	// ScopedWatchPushAPIVersion is the first daemon API that accepts bounded
	// watcher batches and their authoritative recovery scope on push requests.
	ScopedWatchPushAPIVersion = 7
	// SubagentUsageAPIVersion is the first daemon API that guarantees
	// combined session-usage scope and targeted descendant synchronization.
	SubagentUsageAPIVersion = 6
	// UsageRefreshAPIVersion supports usage refresh without waiting for ingestion.
	UsageRefreshAPIVersion = 12
)

const daemonService = "agentsview"

const (
	defaultInsightLogDrainTimeout    = 2 * time.Second
	defaultInsightLogStopWaitTimeout = 500 * time.Millisecond
	defaultHTTPReadTimeout           = 10 * time.Second
	corsAllowedRequestHeaders        = "Content-Type, Authorization, " +
		service.SemanticSearchIntentHeader + ", " + rawSyncDeviceIDHeader +
		", " + rawSyncUploadOffsetHeader
	corsExposedResponseHeaders = rawSyncUploadOffsetHeader + ", " +
		rawSyncUploadLengthHeader + ", " + rawSyncUploadCompleteHeader + ", Location, Retry-After, " + apiclient.ArchiveStaleHeader + ", " + apiclient.NotCollectingHeader
)

// Server is the HTTP server that serves the SPA and REST API.
type Server struct {
	instanceID              uuid.UUID
	modelGroups             service.ModelGroups
	detectOpeners           func() []launch.Opener
	mu                      gosync.RWMutex
	cfg                     config.Config
	activeDisabledAgents    []parser.AgentType
	activeArchiveContent    config.ArchiveContent
	activeNoTrailerScan     bool
	activeRecallExtract     config.RecallExtractConfig
	activeCwdPrefixes       []string
	activeBlockedCategories []string
	// ingestionReloader applies saved provider settings to the running
	// daemon; settingsApplyMu keeps saves and their reloads in order.
	ingestionReloader IngestionReloader
	settingsApplyMu   gosync.Mutex
	scanFolderCheck   func(context.Context, string) error
	// onDemandReconfigureMu serializes source updates to onDemandEngine.
	onDemandReconfigureMu gosync.Mutex
	// localGitHubLogin is the last answer githubConfigured got from the
	// environment or GitHub CLI. It never holds the token.
	localGitHubLogin struct {
		gosync.Mutex
		checkedAt time.Time
		found     bool
	}
	// pushTurn lets one archive push run at a time.
	pushTurn              pushTurn
	db                    archivedb.Store
	activityReports       *activityReportCache
	assetCache            *assetCache
	activityReportFlights *kept.Flights[activity.CandidateArtifacts]
	engine                *sync.Engine
	onDemandEngine        *sync.Engine
	onDemandSyncDone      func()
	onDemandClosed        bool
	sessions              service.SessionService
	broadcaster           *Broadcaster
	syncInterval          *filewatch.IntervalOverride
	mux                   *http.ServeMux
	api                   huma.API
	httpSrv               *http.Server
	restrictedListener    *RestrictedListener
	startupProbeKey       []byte
	version               VersionInfo
	chrome                chromeHost
	dataDir               string

	httpRemoteCleanupRegistry *remotesync.CleanupRegistry

	// baseCtx, when set, is used as the base context for all
	// incoming requests. Cancelling it causes SSE handlers to
	// exit promptly, which unblocks graceful shutdown.
	baseCtx context.Context

	generateStreamFunc insight.GenerateStreamFunc
	spaFS              fs.FS
	spaHandler         http.Handler

	insightLogDrainTimeout    time.Duration
	insightLogStopWaitTimeout time.Duration
	httpReadTimeout           time.Duration

	// handlerDelay is injected before each timeout-wrapped
	// handler, used only by tests to guarantee handlers
	// exceed a short timeout. Zero in production.
	handlerDelay time.Duration

	// updateCheckFn is the function called to check for
	// updates. Defaults to update.CheckForUpdate; tests
	// can override it via WithUpdateChecker.
	updateCheckFn UpdateCheckFunc

	// basePath is a URL prefix for reverse-proxy deployments
	// (e.g. "/agentsview"). When set, all routes are served
	// under this prefix and a <base href> tag is injected
	// into the SPA's index.html.
	basePath                       string
	idle                           *IdleTracker
	persistDaemon                  func() error
	projectIdentityBackfillFailure func() string
	restartDaemon                  func(context.Context, config.Config) error

	ingestionFreshness IngestionFreshness

	// sessionMutationNotify, when set, is called after a route changes a
	// session's lifecycle (trash, restore, permanent delete), so consumers
	// that reconcile against session state — the recall-extraction
	// scheduler's retraction pass — hear about changes that no sync
	// activity would otherwise surface. Called synchronously; it must not
	// block.
	sessionMutationNotify func()
	// recallCorpusMutationNotify, when set, is called after an import or
	// extraction-generation action changes accepted recall entries so semantic
	// mirrors can refresh.
	recallCorpusMutationNotify func()
	recallExtractionStatus     RecallExtractionStatusProvider

	// pprofEnabled registers net/http/pprof handlers under
	// /debug/pprof/ so a running daemon can be profiled. Off by
	// default; enabled by the hidden serve --pprof flag.
	pprofEnabled bool

	// embeddingsRuntime coordinates live setup and access to embedding managers.
	embeddingsRuntime EmbeddingsRuntime

	// embeddingsUnavailableReason, when non-empty, replaces the generic
	// "embeddings manager not available" 501 message on the embeddings
	// routes with a cause-specific one (e.g. vector serving disabled at
	// startup because vectors.write.lock was held).
	embeddingsUnavailableReason string

	// vectorPushSource, when set, supplies the local vectors.db active
	// generation to the daemon's pg push handler. Nil leaves the vector
	// push phase skipped, e.g. when [vector] is disabled.
	vectorPushSource storage.VectorPushSource

	// replicas and mirror are the push backends registered by the
	// composition root; each gets a daemon push route.
	replicas []storage.Replica

	// localSyncRunner, when set, backs the foreground local-sync HTTP handler
	// with the worker-backed pass instead of running SyncThenRun in process.
	localSyncRunner        LocalSyncRunner
	archiveSources         *archivesource.Manager
	onDemandArchiveSources *archivesource.Manager

	// localResyncRunner, when set, backs the foreground full-resync HTTP handler
	// with the worker-backed build-and-swap instead of an in-process resync.
	localResyncRunner LocalResyncRunner

	// memoryRefreshRequest queues a background reconciliation for the local
	// conversation-memory lifecycle hook. It must return immediately and
	// coalesce duplicate requests outside the HTTP handler.
	memoryRefreshRequest func()

	// localCompactRunner, when set, backs archive compaction with the daemon's
	// maintenance barrier instead of allowing a CLI to bypass the writer.
	localCompactRunner LocalCompactRunner

	// telemetryCapture receives UI telemetry events; nil leaves the route unregistered.
	telemetryCapture http.Handler

	artifactExchangeRunner ArtifactExchangeRunner
	sessionPushMu          gosync.Mutex
	rawSyncTenant          string
	frictionRunner         *review.Runner
	// The friction job runs its automatic filing passes sequentially.
	frictionEvaluatedOccurrences map[string]time.Time
	// kata is the optional Kata spoke connection; never nil after New.
	kata              *kata.Conn
	frictionExclusive func(func() error) error
	// constructed is set when New returns; see WithFriction.
	constructed       bool
	rawSyncDeviceAuth RawSyncDeviceAuth
	rawSyncCustody    RawSyncCustody
	rawSyncStatus     RawSyncStatusReader
	rawSyncDerivation bool
	rawCaptureStatus  *rawwatch.StatusBoard
	codexCloudStatus  *codexcloud.StatusBoard
	rawSyncSchemaOnly bool
	rawSyncUploads    RawSyncUploads
	rawSyncJobHealth  RawSyncJobHealth

	ensurePricing func(context.Context, *archivedb.DB) error
}

type insightGenerationOptionsContextKey struct{}

func (s *Server) currentInsightGenerateOptions(
	ctx context.Context,
) insight.GenerateOptions {
	if options, ok := ctx.Value(insightGenerationOptionsContextKey{}).(insight.GenerateOptions); ok {
		return options
	}
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	return insightGenerateOptions(cfg)
}

func (s *Server) defaultInsightGenerateStream(
	ctx context.Context, agent, prompt string, onLog insight.LogFunc,
) (insight.Result, error) {
	return insight.GenerateStreamWithOptions(
		ctx, agent, prompt, onLog, s.currentInsightGenerateOptions(ctx),
	)
}

// New creates a new Server.
func New(
	cfg config.Config, database archivedb.Store, engine *sync.Engine,
	opts ...Option,
) *Server {
	dist, err := web.Assets()
	if err != nil {
		log.Fatalf("embedded frontend not found: %v", err)
	}

	// Pick the backend that matches the concrete store. A local *archivedb.DB uses
	// the direct backend even when the sync engine is nil; direct Sync already
	// returns db.ErrReadOnly without an engine, while read APIs such as stats
	// still need the local handle. Non-SQLite stores use the generic read-only
	// backend.
	modelGroups := service.NewModelGroups(cfg.ModelAliases)
	backendOptions := []service.DirectBackendOption{
		service.WithModelGroups(modelGroups), service.WithConfiguredDocbank(cfg),
		service.WithLocalMachine(cfg.LocalSessionMachine()),
	}
	var sessions service.SessionService
	if local, ok := database.(*archivedb.DB); ok {
		local.SetArchiveContent(cfg.ArchiveContent)
		sessions = service.NewDirectBackend(
			local, engine, append(backendOptions, service.WithT3Code(cfg.T3StateDB))...,
		)
	} else {
		sessions = service.NewReadOnlyBackend(database, backendOptions...)
	}

	s := &Server{
		instanceID:                uuid.New(),
		cfg:                       cfg,
		modelGroups:               modelGroups,
		activeDisabledAgents:      append([]parser.AgentType(nil), cfg.DisabledAgents...),
		activeArchiveContent:      cfg.ArchiveContent,
		activeNoTrailerScan:       cfg.NoTrailerScan,
		activeRecallExtract:       cloneRecallExtract(cfg.Recall.Extract),
		activeCwdPrefixes:         append([]string{}, cfg.SyncIncludeCwdPrefixes...),
		activeBlockedCategories:   append([]string{}, cfg.ResultContentBlockedCategories...),
		db:                        database,
		activityReports:           newActivityReportCache(),
		detectOpeners:             launch.DetectOpeners,
		activityReportFlights:     &kept.Flights[activity.CandidateArtifacts]{},
		engine:                    engine,
		sessions:                  sessions,
		mux:                       http.NewServeMux(),
		httpRemoteCleanupRegistry: new(remotesync.CleanupRegistry),
		insightLogDrainTimeout:    defaultInsightLogDrainTimeout,
		insightLogStopWaitTimeout: defaultInsightLogStopWaitTimeout,
		httpReadTimeout:           defaultHTTPReadTimeout,
		ensurePricing:             pricingrefresh.EnsureCurrent,
		spaFS:                     dist,
		spaHandler:                http.FileServerFS(dist),
	}
	s.generateStreamFunc = s.defaultInsightGenerateStream
	for _, opt := range opts {
		opt(s)
	}
	if s.kata == nil {
		// Only a local SQLite archive with no PG push target is its own hub.
		// pg serve passes its own hub Conn; read-only replicas are not hubs.
		_, local := database.(*archivedb.DB)
		hub := local && filing.EligibleHost(false, cfg.HasPGPushTarget())
		s.kata = kata.NewConn(kata.ConfigFrom(cfg.Kata, hub))
	}
	eligibility := "disabled"
	if kataCfg := s.kata.Config(); kataCfg.Enabled {
		if kataCfg.Hub {
			eligibility = "hub"
		} else {
			eligibility = "not_hub"
		}
	}
	log.Printf("kata: hub eligibility %s", eligibility)
	if s.version.APIVersion == 0 {
		s.version.APIVersion = APIVersion
	}
	if s.version.DataVersion == 0 {
		s.version.DataVersion = db.CurrentDataVersion()
	}
	s.assetCache = newAssetCache()
	s.routes()
	s.constructed = true
	s.installAutoFile()
	return s
}

func insightGenerateOptions(cfg config.Config) insight.GenerateOptions {
	opts := insight.GenerateOptions{Agents: insightAgentConfig(cfg.Agent)}
	if strings.TrimSpace(cfg.Insights.Endpoint) != "" &&
		strings.TrimSpace(cfg.Insights.Model) != "" {
		opts.Endpoint = &insight.EndpointConfig{
			Endpoint:  cfg.Insights.Endpoint,
			Model:     cfg.Insights.Model,
			APIKey:    cfg.Insights.APIKey(),
			AllowHTTP: cfg.Insights.AllowHTTP,
		}
	}
	return opts
}

// resolvedInsightDefaultAgent reports the agent insight generation falls back
// to when a request does not choose one: the configured [insights]
// default_agent, or the built-in default. Config loading normalizes and
// validates the configured name.
func resolvedInsightDefaultAgent(cfg config.Config) string {
	if cfg.Insights.DefaultAgent != "" {
		return cfg.Insights.DefaultAgent
	}
	return config.DefaultInsightAgent
}

// insightDefaultAgent reports the default agent for generation requests on
// this server's current configuration.
func (s *Server) insightDefaultAgent() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return resolvedInsightDefaultAgent(s.cfg)
}

// ingestionConfig returns the configuration for local filesystem provider
// selection as the running daemon applies it. Without an IngestionReloader,
// settings updates are persisted and reflected by GET immediately, but the
// running local engine, watchers, and polling keep the startup provider set.
// Privacy settings remain at their startup values until restart.
// Remote import and export ignore DisabledAgents.
func (s *Server) ingestionConfig() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ingestionConfigLocked()
}

// ingestionConfigLocked returns the running settings while s.mu is held.
func (s *Server) ingestionConfigLocked() config.Config {
	cfg := s.cfg
	cfg.ArchiveContent = s.activeArchiveContent
	cfg.NoTrailerScan = s.activeNoTrailerScan
	cfg.SyncIncludeCwdPrefixes = append([]string(nil), s.activeCwdPrefixes...)
	cfg.ResultContentBlockedCategories = append([]string(nil), s.activeBlockedCategories...)
	cfg.DisabledAgents = append(
		[]parser.AgentType(nil), s.activeDisabledAgents...,
	)
	return cfg
}

// Option configures a Server.
type Option func(*Server)

// IngestionReloader loads saved session settings and applies them to the
// daemon's sync engine, watchers, and polling in the background.
type IngestionReloader func(ctx context.Context) (config.Config, error)

// WithIngestionReloader applies provider settings changes without a daemon
// restart.
func WithIngestionReloader(r IngestionReloader) Option {
	return func(s *Server) { s.ingestionReloader = r }
}

// RawSyncDeviceAuth exchanges device credentials and authenticates scoped
// raw-transport tokens.
type RawSyncDeviceAuth interface {
	AuthenticateCredential(
		context.Context, string, string,
	) (rawsync.AuthIdentity, error)
	IssueToken(
		context.Context, string, string, rawsync.DeviceTokenScope,
	) (rawsync.IssuedDeviceToken, error)
	AuthenticateToken(
		context.Context, string, rawsync.DeviceTokenScope,
	) (rawsync.AuthIdentity, error)
}

// RawSyncCustody exposes authenticated raw-custody control-plane operations.
type RawSyncCustody interface {
	MissingObjects(
		context.Context,
		rawsync.AuthIdentity,
		parser.AgentType,
		[]rawsync.ObjectRef,
	) ([]rawsync.ObjectRef, error)
	CommitManifest(
		context.Context,
		rawsync.AuthIdentity,
		rawsync.Manifest,
	) (rawsync.CommitResult, error)
}

// RawSyncStatusReader reads authenticated tenant-scoped raw-sync status.
type RawSyncStatusReader interface {
	ReadRawSyncStatus(
		context.Context,
		rawsync.AuthIdentity,
	) (rawsync.Status, error)
}

// RawSyncUploads exposes authenticated resumable raw-object transfers.
type RawSyncUploads interface {
	Start(
		context.Context,
		rawsync.AuthIdentity,
		parser.AgentType,
		rawsync.ObjectRef,
	) (rawsync.UploadSession, bool, error)
	Status(
		context.Context,
		rawsync.AuthIdentity,
		string,
	) (rawsync.UploadSession, error)
	Append(
		context.Context,
		rawsync.AuthIdentity,
		string,
		int64,
		[]byte,
	) (rawsync.UploadSession, error)
}

// RawSyncJobHealth exposes read-only tenant-scoped raw parse-job health.
type RawSyncJobHealth interface {
	RawJobHealth(
		context.Context,
		rawsync.AuthIdentity,
		rawsync.JobHealthQuery,
	) (rawsync.JobHealthReport, error)
}

// WithRawSyncServices enables authenticated raw-sync machine routes.
func WithRawSyncServices(auth RawSyncDeviceAuth, custody RawSyncCustody) Option {
	return func(s *Server) {
		s.rawSyncDeviceAuth = auth
		s.rawSyncCustody = custody
	}
}

// WithRawSyncUploads enables the scoped resumable raw-object data plane.
func WithRawSyncUploads(uploads RawSyncUploads) Option {
	return func(s *Server) {
		s.rawSyncUploads = uploads
	}
}

// WithRawSyncStatus enables the authenticated raw-sync status route.
func WithRawSyncStatus(status RawSyncStatusReader) Option {
	return func(s *Server) {
		s.rawSyncStatus = status
	}
}

// WithRawSyncDerivation reports the hosted raw derivation configuration.
func WithRawSyncDerivation(enabled bool) Option {
	return func(s *Server) { s.rawSyncDerivation = enabled }
}

// WithRawSyncJobHealth enables the scoped raw parse-job health read.
func WithRawSyncJobHealth(health RawSyncJobHealth) Option {
	return func(s *Server) {
		s.rawSyncJobHealth = health
	}
}

func insightAgentConfig(
	cfg map[string]config.AgentConfig,
) map[string]insight.AgentConfig {
	if len(cfg) == 0 {
		return nil
	}
	agents := make(map[string]insight.AgentConfig, len(cfg))
	for name, agentCfg := range cfg {
		agents[name] = insight.AgentConfig{
			Binary:      agentCfg.Binary,
			Sandbox:     agentCfg.Sandbox,
			AllowUnsafe: agentCfg.AllowUnsafe,
		}
	}
	return agents
}

// WithVersion sets the build-time version metadata. Zero-valued fields are
// filled with defaults in New after all options have been applied.
func WithVersion(v VersionInfo) Option {
	return func(s *Server) {
		s.version = v
	}
}

// WithDataDir sets the data directory used for update caching.
func WithDataDir(dir string) Option {
	return func(s *Server) { s.dataDir = dir }
}

// WithBaseContext sets the base context for all incoming HTTP
// requests. When this context is cancelled, request contexts
// are also cancelled, causing long-lived handlers (SSE) to
// exit and unblocking graceful shutdown.
func WithBaseContext(ctx context.Context) Option {
	return func(s *Server) { s.baseCtx = ctx }
}

// WithHTTPRemoteCleanupRegistry shares cleanup ownership with other HTTP sync
// entry points in the same process, such as scheduled daemon syncs.
func WithHTTPRemoteCleanupRegistry(registry *remotesync.CleanupRegistry) Option {
	return func(s *Server) {
		if registry != nil {
			s.httpRemoteCleanupRegistry = registry
		}
	}
}

// WithBroadcaster wires an event broadcaster into the server so the
// /api/v1/events handler has something to subscribe to. Required for
// live-refresh SSE; absent in PG serve mode where the engine is nil.
func WithBroadcaster(b *Broadcaster) Option {
	return func(s *Server) { s.broadcaster = b }
}

// WithSyncIntervalOverride lets connected change-stream subscribers and open
// web UIs shorten the minimum interval between watcher-triggered syncs that
// share override.
func WithSyncIntervalOverride(override *filewatch.IntervalOverride) Option {
	return func(s *Server) { s.syncInterval = override }
}

// holdSyncInterval keeps watcher-triggered syncs at most d apart until the
// returned release runs; filewatch.LiveInterval asks for each watcher's live
// interval. A server without a shared override holds nothing.
func (s *Server) holdSyncInterval(d time.Duration) (release func()) {
	if s.syncInterval == nil {
		return func() {}
	}
	return s.syncInterval.Hold(d)
}

// WithUpdateChecker overrides the update check function,
// allowing tests to substitute a deterministic stub.
func WithUpdateChecker(f UpdateCheckFunc) Option {
	return func(s *Server) { s.updateCheckFn = f }
}

// WithBasePath sets a URL prefix for reverse-proxy deployments.
// The path must start with "/" and not end with "/" (e.g.
// "/agentsview"). When set, the server strips this prefix from
// incoming requests and injects a <base href> tag into the SPA.
func WithBasePath(path string) Option {
	return func(s *Server) {
		s.basePath = strings.TrimRight(path, "/")
	}
}

// WithGenerateFunc overrides the insight generation function,
// allowing tests to substitute a stub. Nil is ignored.
func WithGenerateFunc(f insight.GenerateFunc) Option {
	return func(s *Server) {
		if f != nil {
			s.generateStreamFunc = func(
				ctx context.Context, agent, prompt string,
				_ insight.LogFunc,
			) (insight.Result, error) {
				return f(ctx, agent, prompt)
			}
		}
	}
}

// WithGenerateStreamFunc overrides the streaming insight
// generation function used by the SSE handler. Nil is ignored.
func WithGenerateStreamFunc(f insight.GenerateStreamFunc) Option {
	return func(s *Server) {
		if f != nil {
			s.generateStreamFunc = f
		}
	}
}

// WithFriction attaches the Friction Log review runner. A nil runner leaves
// the feature unavailable. exclusive serializes on-demand runs with the
// scheduled catch-up job; nil runs them directly.
func WithFriction(runner *review.Runner, exclusive func(func() error) error) Option {
	return func(s *Server) {
		s.frictionRunner = runner
		s.frictionExclusive = exclusive
		// Within New the job may already be running, so New installs
		// automatic filing once the Kata connection exists.
		if s.constructed {
			s.installAutoFile()
		}
	}
}

// installAutoFile gives the friction job its automatic filing pass. Every
// field the pass reads must be set first.
func (s *Server) installAutoFile() {
	if s.frictionRunner != nil {
		s.frictionRunner.SetAfterCatchUp(s.autoFileFriction)
	}
}

// WithInsightLogDrainTimeouts overrides SSE insight log stream drain timeouts.
// Zero or negative values keep the production defaults.
func WithInsightLogDrainTimeouts(drain, stopWait time.Duration) Option {
	return func(s *Server) {
		if drain > 0 {
			s.insightLogDrainTimeout = drain
		}
		if stopWait > 0 {
			s.insightLogStopWaitTimeout = stopWait
		}
	}
}

// IngestionFreshness tracks the local archive catch-up obligation.
type IngestionFreshness interface {
	EnsureFresh(context.Context) bool
	RecordFullSync()
	RefreshSessionDuringStartupCatchup(context.Context, string)
	QueueRestoredSession(context.Context, string)
	Pending() bool
	// FlushChanges syncs what the file watchers collected. It reports false
	// when only a full discovery pass can bring the archive up to date.
	FlushChanges(context.Context) (bool, error)
}

// WithIngestionFreshness waits for local ingestion before archive operations.
func WithIngestionFreshness(f IngestionFreshness) Option {
	return func(s *Server) { s.ingestionFreshness = f }
}

// WithProjectIdentityBackfillFailure reports worker failures independently of the archive.
func WithProjectIdentityBackfillFailure(f func() string) Option {
	return func(s *Server) { s.projectIdentityBackfillFailure = f }
}

func WithIdleTracker(t *IdleTracker) Option {
	return func(s *Server) { s.idle = t }
}

// WithOnDemandSyncDone signals manual sync completion.
// fn must be thread-safe and non-blocking.
func WithOnDemandSyncDone(fn func()) Option {
	return func(s *Server) { s.onDemandSyncDone = fn }
}

// OnDemandSyncEngine returns the engine for background reviews, creating it
// on first use, or nil where this server never syncs sources.
func (s *Server) OnDemandSyncEngine() *sync.Engine {
	return s.frictionSyncEngine()
}

// WithSessionMutationNotifier registers fn to run after a route changes a
// session's lifecycle (trash, restore, permanent delete). Multiple options
// fan out in registration order so independent lifecycle consumers do not
// suppress one another. Each fn is called synchronously on the request path
// and must not block; a non-blocking scheduler signal is the intended shape.
func WithSessionMutationNotifier(fn func()) Option {
	return func(s *Server) {
		if fn == nil {
			return
		}
		previous := s.sessionMutationNotify
		if previous == nil {
			s.sessionMutationNotify = fn
			return
		}
		s.sessionMutationNotify = func() {
			previous()
			fn()
		}
	}
}

// WithRecallCorpusMutationNotifier registers fn to run after a successful
// import or generation action changes the accepted recall corpus. fn must not
// block; a scheduler's coalescing Notify method is the intended shape.
func WithRecallCorpusMutationNotifier(fn func()) Option {
	return func(s *Server) { s.recallCorpusMutationNotify = fn }
}

// RecallExtractionStatusProvider supplies read-only extraction coverage for
// the Recall page. The model-backed manager satisfies this interface directly.
type RecallExtractionStatusProvider interface {
	Status(context.Context) (extract.Status, error)
}

// RecallExtractionLifecycleController supplies the guarded generation
// mutations exposed by the Recall page. The model-backed manager implements
// this interface without exposing force retirement.
type RecallExtractionLifecycleController interface {
	Activate(context.Context) error
	Retire(context.Context, string) error
}

// WithRecallExtractionStatusProvider exposes extraction coverage through the
// HTTP API. A nil provider leaves the endpoint available but unconfigured.
func WithRecallExtractionStatusProvider(
	provider RecallExtractionStatusProvider,
) Option {
	return func(s *Server) { s.recallExtractionStatus = provider }
}

// WithPprof enables the net/http/pprof handlers under
// /debug/pprof/ for live profiling of a running daemon.
func WithPprof(enabled bool) Option {
	return func(s *Server) { s.pprofEnabled = enabled }
}

// LocalSyncRunner runs the daemon's foreground local sync, streaming progress
// to the optional callback and returning the resulting stats. When injected,
// the sync HTTP handler routes through it (the worker-backed path) instead of
// running the archive-scale sync in the daemon process.
type LocalSyncRunner func(
	ctx context.Context, progress func(sync.Progress),
) (sync.SyncStats, error)

// WithLocalSyncRunner injects the worker-backed foreground sync runner. Nil (the
// default) keeps the in-process SyncThenRun path, which server tests rely on.
func WithLocalSyncRunner(r LocalSyncRunner) Option {
	return func(s *Server) { s.localSyncRunner = r }
}

// WithArchiveSources shares the daemon's attached-archive manager with manual
// sync requests that include local sources.
func WithArchiveSources(manager *archivesource.Manager) Option {
	return func(s *Server) { s.archiveSources = manager }
}

// LocalResyncRunner runs the daemon's foreground full resync, streaming progress
// to the optional callback and returning the resulting stats. When injected, the
// resync HTTP handler routes through it (the worker-backed build-and-swap)
// instead of running the archive-scale resync in the daemon process.
type LocalResyncRunner func(
	ctx context.Context, progress func(sync.Progress),
) (sync.SyncStats, error)

// WithLocalResyncRunner injects the worker-backed foreground resync runner. Nil
// (the default) keeps the in-process SyncThenRun resync path.
func WithLocalResyncRunner(r LocalResyncRunner) Option {
	return func(s *Server) { s.localResyncRunner = r }
}

// WithMemoryRefreshRequester enables the narrow SessionStart refresh route.
// fn must only enqueue work; the request path must never run reconciliation.
func WithMemoryRefreshRequester(fn func()) Option {
	return func(s *Server) { s.memoryRefreshRequest = fn }
}

// LocalCompactRunner runs staged maintenance against the local SQLite archive.
// The daemon injects this runner so the command shares the archive-wide
// maintenance barrier with sync and resync.
type LocalCompactRunner func(
	ctx context.Context, options rebuilddb.CompactOptions,
) (rebuilddb.CompactResult, error)

// WithLocalCompactRunner injects the daemon-managed compact runner.
func WithLocalCompactRunner(r LocalCompactRunner) Option {
	return func(s *Server) { s.localCompactRunner = r }
}

func (s *Server) humaConfig() huma.Config {
	version := s.version.Version
	if version == "" {
		version = "dev"
	}
	cfg := huma.DefaultConfig("AgentsView API", version)
	jsonFormat := huma.Format{
		Marshal: func(w io.Writer, value any) error {
			return json.MarshalWrite(w, value)
		},
		Unmarshal: func(data []byte, value any) error {
			return json.Unmarshal(data, value)
		},
	}
	cfg.Formats = map[string]huma.Format{
		"application/json": jsonFormat,
		"json":             jsonFormat,
	}
	cfg.Info.Description = "HTTP API for browsing, searching, syncing, and managing local agent sessions. Responses carry X-Agentsview-Archive-Stale: true while a required archive rebuild is incomplete, or when a catch-up of changes held back by the background sync interval or an idle pause did not finish within the read's wait. A read within two minutes of another read starts no catch-up, because the watcher keeps syncing at sync_interval; it shares the remaining wait of a catch-up already running and is otherwise not marked. Responses carry X-Agentsview-Not-Collecting: true when local collection is off. GET /api/v1/sync/status reports its state."
	cfg.OpenAPIPath = "/api/openapi"
	cfg.DocsPath = ""
	cfg.SchemasPath = ""
	cfg.CreateHooks = nil
	cfg.Components.Schemas = huma.NewMapRegistry(
		"#/components/schemas/",
		agentsViewSchemaNamer,
	)
	cfg.Components.Schemas.RegisterTypeAlias(
		reflect.TypeFor[jsontext.Value](),
		reflect.TypeFor[humaArbitraryJSON](),
	)
	cfg.Components.Schemas.RegisterTypeAlias(
		reflect.TypeFor[config.ZoomLevel](),
		reflect.TypeFor[humaZoomLevel](),
	)
	if s.basePath != "" {
		cfg.Servers = []*huma.Server{{
			URL:         s.basePath,
			Description: "Configured reverse-proxy base path",
		}}
	}
	return cfg
}

// humaArbitraryJSON gives Huma the OpenAPI shape for jsontext.Value. Runtime
// encoding still uses jsontext.Value directly through JSON v2.
type humaArbitraryJSON []byte

func (humaArbitraryJSON) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{}
}

func (s *Server) routes() {
	configureHuma()
	s.api = humago.New(s.mux, s.humaConfig())
	s.registerTypedAPIRoutes()
	s.registerMemoryRefreshRoute()
	s.registerTelemetryCaptureRoute()
	s.registerDesktopBetaNoticeRoute()

	if s.pprofEnabled {
		s.handleHTTP(&huma.Operation{Method: http.MethodGet, Path: "/debug/pprof/", Hidden: true}, httppprof.Index)
		s.handleHTTP(&huma.Operation{Method: http.MethodGet, Path: "/debug/pprof/cmdline", Hidden: true}, httppprof.Cmdline)
		s.handleHTTP(&huma.Operation{Method: http.MethodGet, Path: "/debug/pprof/profile", Hidden: true}, httppprof.Profile)
		s.handleHTTP(&huma.Operation{Method: http.MethodGet, Path: "/debug/pprof/symbol", Hidden: true}, httppprof.Symbol)
		s.handleHTTP(&huma.Operation{Method: http.MethodPost, Path: "/debug/pprof/symbol", Hidden: true}, httppprof.Symbol)
		s.handleHTTP(&huma.Operation{Method: http.MethodGet, Path: "/debug/pprof/trace", Hidden: true}, httppprof.Trace)
	}

	s.registerEvalIngestRoutes()

	// SPA fallback: serve embedded frontend
	// Do not use timeout handler for static assets to avoid buffering.
	s.handleHTTP(&huma.Operation{Method: http.MethodGet, Path: "/", Hidden: true}, s.handleSPA)
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	// Try to serve the exact file
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}

	f, err := s.spaFS.Open(path)
	if err == nil {
		f.Close()
		if path == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control",
				"public, max-age=31536000, immutable")
		}
		// For index.html with a base path, inject <base href>.
		if s.basePath != "" && path == "index.html" {
			s.serveIndexWithBase(w, r)
			return
		}
		s.spaHandler.ServeHTTP(w, r)
		return
	}

	// Fingerprinted frontend assets are files, not client-side routes.
	// Returning index.html here disguises stale asset URLs as successful
	// JavaScript or CSS responses after an upgrade.
	if strings.HasPrefix(path, "assets/") {
		http.NotFound(w, r)
		return
	}

	// SPA fallback: serve index.html for all routes
	w.Header().Set("Cache-Control", "no-cache")
	if s.basePath != "" {
		s.serveIndexWithBase(w, r)
		return
	}
	r.URL.Path = "/"
	s.spaHandler.ServeHTTP(w, r)
}

// serveIndexWithBase reads the embedded index.html, injects a
// <base href> tag, and rewrites root-relative asset paths so
// everything resolves correctly behind a reverse proxy subpath.
func (s *Server) serveIndexWithBase(
	w http.ResponseWriter, _ *http.Request,
) {
	f, err := s.spaFS.Open("index.html")
	if err != nil {
		http.Error(w, "index.html not found",
			http.StatusInternalServerError)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		http.Error(w, "reading index.html",
			http.StatusInternalServerError)
		return
	}
	html := string(data)

	// Rewrite root-relative asset paths (href="/...", src="/...")
	// to include the base path prefix so the browser fetches
	// assets through the reverse proxy.
	bp := s.basePath
	html = strings.ReplaceAll(html, `href="/`, `href="`+bp+`/`)
	html = strings.ReplaceAll(html, `src="/`, `src="`+bp+`/`)

	// Inject <base href> AFTER rewriting paths so it doesn't
	// get double-prefixed by the replacement above.
	baseTag := fmt.Sprintf(
		`<base href="%s/">`, bp,
	)
	html = strings.Replace(
		html, "<head>", "<head>\n    "+baseTag, 1,
	)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(html))
}

// SetPort updates the listen port (for testing).
func (s *Server) SetPort(port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Port = port
}

// SetGithubToken updates the GitHub token for testing.
func (s *Server) SetGithubToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.GithubToken = token
}

// githubToken returns the configured GitHub token or a fallback token
// from the process environment / GitHub CLI (thread-safe).
func (s *Server) githubToken(ctx context.Context, host string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return publish.ResolveGitHubToken(ctx, s.cfg.GithubToken, host, isLocalhostContext(ctx))
}

// githubLoginTTL is how long githubConfigured keeps an answer.
const githubLoginTTL = 5 * time.Minute

// githubConfigured reports whether githubToken would find a github.com token
// for this caller, given the saved one. Every page load asks, so it keeps the
// local answer for githubLoginTTL instead of running gh each time. Code that
// uses the token calls githubToken, which always looks it up.
func (s *Server) githubConfigured(ctx context.Context, saved string) bool {
	if strings.TrimSpace(saved) != "" {
		return true
	}
	if !isLocalhostContext(ctx) {
		return false
	}
	login := &s.localGitHubLogin
	login.Lock()
	defer login.Unlock()
	if login.checkedAt.IsZero() || time.Since(login.checkedAt) >= githubLoginTTL {
		// Other requests share the answer, so a caller that disconnects must
		// not turn it into "no token". ResolveGitHubToken bounds the lookup.
		login.found = publish.ResolveGitHubToken(
			context.WithoutCancel(ctx), "", "github.com", true) != ""
		login.checkedAt = time.Now()
	}
	return login.found
}

// Handler returns the http.Handler with middleware applied.
func (s *Server) Handler() http.Handler {
	allowedOrigins := buildAllowedOrigins(
		s.cfg.Host, s.cfg.Port, s.cfg.PublicOrigins,
	)
	allowedHosts := buildAllowedHosts(
		s.cfg.Host, s.cfg.Port,
		s.cfg.PublicURL, s.cfg.PublicOrigins,
	)
	bindAll := isBindAll(s.cfg.Host)
	bindAllIPs := map[string]bool(nil)
	if bindAll {
		bindAllIPs = localInterfaceIPs()
	}
	h := cspMiddleware(
		s.cfg.Host, s.cfg.Port, s.basePath,
		s.cfg.PublicURL, s.cfg.PublicOrigins,
		s.authMiddleware(
			hostCheckMiddleware(
				allowedHosts, bindAll, s.cfg.Port, bindAllIPs,
				s.protectedPath,
				corsMiddleware(
					allowedOrigins, bindAll, s.cfg.Port, bindAllIPs,
					httputil.GzipMiddleware(logMiddleware(s.archiveStaleMiddleware(s.mux))),
				),
			),
		),
	)
	if s.basePath != "" {
		inner := h
		prefix := s.basePath
		h = http.HandlerFunc(func(
			w http.ResponseWriter, r *http.Request,
		) {
			p := r.URL.Path
			// Redirect /basepath to /basepath/ for the SPA.
			if p == prefix {
				http.Redirect(w, r,
					prefix+"/", http.StatusMovedPermanently)
				return
			}
			// Only match full path-segment prefixes to
			// prevent /basepathFOO from being handled.
			if !strings.HasPrefix(p, prefix+"/") {
				http.NotFound(w, r)
				return
			}
			http.StripPrefix(prefix, inner).
				ServeHTTP(w, r)
		})
	}
	h = s.idle.Wrap(h, s.basePath)
	return h
}

// Archive probes report readiness rather than archive results.
func archiveFreshnessProbe(path string) bool {
	switch path {
	case "/api/ping", "/api/v1/version", "/api/v1/sync/status", "/api/v1/daemon/raw-sync":
		return true
	}
	return false
}

// archiveFreshnessExempt reports requests that do not read the archive and so
// must not make it catch up first. Remote sync serves session files from disk
// to another machine; syncing them into this archive first helps nobody.
func archiveFreshnessExempt(r *http.Request) bool {
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/v1/remote-sync/") {
		return true
	}
	return r.Method == http.MethodPost &&
		(path == "/api/v1/daemon/restart" || path == "/api/v1/resync" ||
			(path == "/api/v1/sync" && archiveWriteRequest(r)))
}

func archiveSessionRead(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return r.URL.Path == "/api/v1/commits/sessions" ||
			strings.HasPrefix(r.URL.Path, "/api/v1/sessions/") && strings.HasSuffix(r.URL.Path, "/messages/changes")
	}
	if r.Method != http.MethodGet {
		return false
	}
	switch r.URL.Path {
	case "/api/v1/recent-edits", "/api/v1/session-ids/resolve", "/api/v1/session-stats", "/api/v1/sessions", "/api/v1/search",
		"/api/v1/usage/summary", "/api/v1/usage/summary/stream", "/api/v1/usage/pairwise-comparison", "/api/v1/activity/report":
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/api/v1/sessions/") || strings.HasPrefix(r.URL.Path, "/api/v1/search/") ||
		strings.HasPrefix(r.URL.Path, "/api/v1/activity/report/") && strings.HasSuffix(r.URL.Path, "/sessions")
}

// CollectionOff reports whether a writable local archive has no collector.
func CollectionOff(noSync, readOnly bool) bool {
	return noSync && !readOnly
}

func (s *Server) collectionOff() bool {
	return s.db != nil && CollectionOff(s.cfg.NoSync, s.db.ReadOnly())
}

func (s *Server) archiveStaleMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A session push reads no local sources and returns no archive rows;
		// its handler reports pending rebuilds in its own error contract.
		if r.URL.Path == sessionPushPath {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			probe := archiveFreshnessProbe(r.URL.Path)
			if archiveSessionRead(r) && s.collectionOff() {
				w.Header().Set(apiclient.NotCollectingHeader, "true")
			}
			pending := false
			scopedPending := false
			if !probe {
				scopedPending = s.scopedUpgradePending(r.Context())
			}
			if !probe && (!scopedPending || s.archiveStale() || !s.archiveWritesPaused()) && s.ingestionFreshness != nil && !archiveFreshnessExempt(r) {
				pending = !s.ingestionFreshness.EnsureFresh(r.Context())
			}
			if !probe && (s.archiveStale() || pending || scopedPending) {
				w.Header().Set(apiclient.ArchiveStaleHeader, "true")
				// Session sync returns its stale-archive conflict through the route.
				if archiveWriteRequest(r) && (s.archiveStale() && r.URL.Path != "/api/v1/sessions/sync" || scopedPending && !s.archiveStale()) {
					if local, ok := s.db.(*archivedb.DB); ok && local.WriterClosed() {
						response := writerClosedResponse(w.Header().Add, true)
						writeError(w, response.Status, response.Message)
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Read-style POSTs and writes outside SQLite remain available during a rebuild.
func archiveWriteRequest(r *http.Request) bool {
	if archiveSessionRead(r) {
		return false
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	path := r.URL.Path
	switch path {
	case "/api/v1/sync":
		query := r.URL.Query()
		value := query.Get("startup_only")
		startupOnly, _ := strconv.ParseBool(value)
		startupOnly = startupOnly || query.Has("startup_only") && value == ""
		return !startupOnly
	case "/api/v1/recall/import":
		return r.URL.Query().Get("dry_run") != "true"
	case "/api/v1/daemon/persist", "/api/v1/daemon/restart", "/api/v1/settings", "/api/v1/recall/query", "/api/v1/settings/worktree-mappings/preview", "/api/v1/data/strip-images/preview", "/api/v1/memory/refresh", "/api/v1/raw-sync/tokens":
		return false
	}
	for _, prefix := range []string{"/api/v1/config/", "/api/v1/telemetry/", "/api/v1/remote-sync/", "/api/v1/embeddings/", "/api/v1/raw-sync/uploads", "/api/v1/import/claude-ai/sync/results/"} {
		if strings.HasPrefix(path, prefix) {
			return false
		}
	}
	if strings.HasSuffix(path, "/publish") && (strings.HasPrefix(path, "/api/v1/sessions/") || strings.HasPrefix(path, "/api/v1/insights/")) {
		return false
	}
	return !strings.HasPrefix(path, "/api/v1/sessions/") || (!strings.HasSuffix(path, "/resume") && !strings.HasSuffix(path, "/open"))
}

// cspMiddleware sets a Content-Security-Policy header on non-API
// responses. The policy pins the exact host:port origin so that
// even if Tauri's compile-time CSP uses a wildcard port, the
// intersection narrows to the actual runtime port.
func cspMiddleware(
	host string,
	port int,
	basePath string,
	publicURL string,
	publicOrigins []string,
	next http.Handler,
) http.Handler {
	policy := buildCSPPolicy(host, port, basePath, publicURL, publicOrigins)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Security-Policy", policy)
			w.Header().Set("X-Frame-Options", "DENY")
		}
		next.ServeHTTP(w, r)
	})
}

// holdFirstPaintScriptHash allows the one inline script in the SPA's
// index.html: frontend/src/hold-first-paint.js, which the Vite build inlines
// verbatim so the page stays hidden until its stylesheets and fonts load.
// The fallback page for backend-only builds inlines the same bytes. It is the
// base64 SHA-256 of that file's bytes.
const holdFirstPaintScriptHash = "'sha256-Eym3PxQdYuGzQsfi2PA2bxFhXVJD9GuQ/Ig3m6m3of8='"

// buildCSPPolicy constructs the Content-Security-Policy string.
//
// The server's own origin (host:port) is pinned in the resource
// directives (default/script/img/style/font) because WebKitGTK in a
// Tauri webview may not resolve 'self' to the Go server origin after
// navigating from tauri://localhost.
//
// connect-src is intentionally widened to any http/https/ws/wss
// origin. The "Connect to Remote Server" feature (see
// frontend/src/lib/api/client.ts) lets the user point the SPA at an
// arbitrary remote agentsview API origin stored client-side, which
// this server cannot know when the policy is built. This mirrors the
// backend, where authenticated remote requests already bypass the
// host-check and CORS restrictions (see isRemoteAuth in auth.go and
// corsMiddleware). Security tradeoff: a broad connect-src means that
// if an XSS ever executed in the app, exfiltration would be easier;
// the other directives stay pinned so script execution remains gated
// to 'self'.
func buildCSPPolicy(
	host string,
	port int,
	basePath string,
	publicURL string,
	publicOrigins []string,
) string {
	// serverOrigins are the pinned origins used in the resource
	// directives so resources load correctly regardless of how the
	// webview resolves 'self'. Public origins are included for
	// reverse-proxy deployments; concrete local origins are preserved
	// for desktop webviews that need the backend socket pinned.
	serverOrigins := cspPinnedOrigins(host, port, publicURL, publicOrigins)
	resourceSrc := "'self' " + strings.Join(serverOrigins, " ")

	baseURI := "'none'"
	if basePath != "" {
		baseURI = "'self'"
	}

	return fmt.Sprintf(
		"default-src %[1]s; "+
			"script-src %[1]s %[3]s; "+
			"connect-src 'self' http: https: ws: wss:; "+
			"img-src %[1]s data: blob:; "+
			"style-src %[1]s 'unsafe-inline' https://fonts.googleapis.com; "+
			"font-src %[1]s data: https://fonts.gstatic.com; "+
			"object-src 'none'; "+
			"base-uri %[2]s; "+
			"frame-ancestors 'none'",
		resourceSrc, baseURI, holdFirstPaintScriptHash,
	)
}

func cspPinnedOrigins(
	host string,
	port int,
	publicURL string,
	publicOrigins []string,
) []string {
	origins := make([]string, 0, 1+len(publicOrigins)+1)
	seen := make(map[string]bool)
	add := func(origin string) {
		if origin == "" || seen[origin] {
			return
		}
		seen[origin] = true
		origins = append(origins, origin)
	}
	for _, raw := range append([]string{publicURL}, publicOrigins...) {
		add(normalizedOrigin(raw))
	}
	if !isUnspecifiedHost(host) {
		add("http://" + net.JoinHostPort(host, strconv.Itoa(port)))
	}
	if len(origins) == 0 {
		add("http://" + net.JoinHostPort(host, strconv.Itoa(port)))
	}
	return origins
}

func isUnspecifiedHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func normalizedOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// buildAllowedHosts returns the set of Host header values that
// are legitimate for this server. This defends against DNS
// rebinding attacks where an attacker's domain resolves to
// 127.0.0.1 — the browser sends the attacker's domain as the
// Host header, which we reject.
func buildAllowedHosts(
	host string, port int,
	publicURL string, publicOrigins []string,
) map[string]bool {
	hosts := make(map[string]bool)
	add := func(h string) {
		hosts[net.JoinHostPort(h, strconv.Itoa(port))] = true
		// Browsers may omit port 80 from the Host header.
		// IPv6 literals need brackets (e.g., [::1]).
		if port == 80 {
			if strings.Contains(h, ":") {
				hosts["["+h+"]"] = true
			} else {
				hosts[h] = true
			}
		}
	}
	add(host)
	switch host {
	case "127.0.0.1":
		add("localhost")
	case "localhost":
		add("127.0.0.1")
	case "0.0.0.0", "::":
		add("127.0.0.1")
		add("localhost")
		add("::1")
	case "::1":
		add("127.0.0.1")
		add("localhost")
	}
	if publicURL != "" {
		addHostHeadersFromOrigin(hosts, publicURL)
	}
	for _, origin := range publicOrigins {
		addHostHeadersFromOrigin(hosts, origin)
	}
	return hosts
}

// hostCheckMiddleware validates the Host header against expected
// values to prevent DNS rebinding attacks. Only applied to paths the
// protected predicate matches (API routes, and pprof when enabled) —
// the SPA fallback is left accessible for flexibility.
func hostCheckMiddleware(
	allowedHosts map[string]bool, bindAll bool, port int, allowedIPs map[string]bool,
	protected func(path string) bool, next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if protected(r.URL.Path) {
			// Authenticated remote requests bypass host checks.
			if isRemoteAuth(r) {
				next.ServeHTTP(w, r)
				return
			}
			hostAllowed := allowedHosts[r.Host]
			// In bind-all mode, also allow local-interface IP-literal
			// hosts on the configured port so LAN clients can reach the
			// API while still rejecting rebinding via attacker-controlled
			// domains.
			if !hostAllowed && bindAll {
				hostAllowed = isAllowedBindAllHost(r.Host, port, allowedIPs)
			}
			if !hostAllowed {
				allowed := sortedHosts(allowedHosts)
				log.Printf(
					"host check rejected %s %s: Host %q not in allowed "+
						"set %v; if reaching agentsview through a forwarded "+
						"port or remote host, restart with --public-url "+
						"<origin> matching your browser URL",
					r.Method, r.URL.Path, r.Host, allowed,
				)
				http.Error(
					w, hostRejectionMessage(r.Host, allowed),
					http.StatusForbidden,
				)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// sortedHosts returns the allowed Host header values as a sorted
// slice for deterministic log and error output.
func sortedHosts(hosts map[string]bool) []string {
	out := make([]string, 0, len(hosts))
	for h := range hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// hostRejectionMessage builds a self-explaining 403 body for a
// rejected Host header. It names the offending Host, lists the
// allowed values, and points at --public-url so users behind SSH
// port-forwarding, reverse proxies, or remote dev environments
// (exe.dev, Codespaces, Coder, WSL2) can diagnose without devtools.
func hostRejectionMessage(host string, allowed []string) string {
	return fmt.Sprintf(
		"Forbidden: request Host %q is not in the allowed set %v. "+
			"If you are reaching agentsview through SSH port-forwarding, "+
			"a reverse proxy, or a remote dev environment, restart the "+
			"server with --public-url <origin> matching the URL in your "+
			"browser (for example --public-url http://%s).",
		host, allowed, host,
	)
}

// httpOrigin formats an HTTP origin string. It uses
// net.JoinHostPort to handle IPv6 bracket formatting correctly
// (e.g., [::1]:8080). Browsers omit the port from the Origin
// header for default ports (80 for HTTP), so for port 80 both
// forms are returned.
func httpOrigin(host string, port int) []string {
	hp := net.JoinHostPort(host, strconv.Itoa(port))
	origin := "http://" + hp
	if port == 80 {
		// net.JoinHostPort brackets IPv6, so use it for the
		// portless form too: JoinHostPort("::1","") is not
		// valid, so bracket manually when needed.
		bare := host
		if strings.Contains(host, ":") {
			bare = "[" + host + "]"
		}
		return []string{origin, "http://" + bare}
	}
	return []string{origin}
}

// buildAllowedOrigins returns the set of origins that should be
// permitted by CORS. For loopback addresses, both "127.0.0.1"
// and "localhost" are allowed because browsers treat them as
// distinct origins.
func buildAllowedOrigins(host string, port int, publicOrigins []string) map[string]bool {
	origins := make(map[string]bool)
	add := func(h string) {
		for _, o := range httpOrigin(h, port) {
			origins[o] = true
		}
	}
	add(host)
	// When binding to a loopback address, also allow the other
	// loopback variants because browsers treat them as distinct
	// origins. When binding to 0.0.0.0 or :: (all interfaces),
	// allow all loopback origins since that's how browsers will
	// access a bind-all server.
	switch host {
	case "127.0.0.1":
		add("localhost")
	case "localhost":
		add("127.0.0.1")
	case "0.0.0.0", "::":
		add("127.0.0.1")
		add("localhost")
		add("::1")
	case "::1":
		add("127.0.0.1")
		add("localhost")
	}
	for _, origin := range publicOrigins {
		origins[origin] = true
	}
	return origins
}

func addHostHeadersFromOrigin(hosts map[string]bool, origin string) {
	u, err := url.Parse(origin)
	if err != nil || u == nil || u.Host == "" {
		return
	}
	hosts[u.Host] = true
	if u.Port() != "" {
		return
	}
	defaultPort := "80"
	if u.Scheme == "https" {
		defaultPort = "443"
	}
	hosts[net.JoinHostPort(u.Hostname(), defaultPort)] = true
}

// isBindAll returns true when the server is listening on all
// interfaces (0.0.0.0 or ::), meaning LAN clients may connect
// via the machine's real IP.
func isBindAll(host string) bool {
	return host == "0.0.0.0" || host == "::"
}

// isAllowedBindAllHost returns true for Host header values that are
// local-interface IP literals on the server's configured port.
func isAllowedBindAllHost(
	hostHeader string, port int, allowedIPs map[string]bool,
) bool {
	host, ok := parseHostHeader(hostHeader, port)
	if !ok {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return allowedIPs[ip.String()]
}

// parseHostHeader validates and normalizes an HTTP Host header for
// the configured server port, returning the host portion.
func parseHostHeader(hostHeader string, port int) (string, bool) {
	if hostHeader == "" {
		return "", false
	}
	host, gotPort, err := net.SplitHostPort(hostHeader)
	if err == nil {
		return host, gotPort == strconv.Itoa(port)
	}
	// Browsers may omit :80 from Host for default HTTP port.
	if port != 80 {
		return "", false
	}
	host = hostHeader
	// Strip IPv6 brackets for ParseIP.
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return host, true
}

// localInterfaceIPs returns canonical IP strings assigned to local
// network interfaces (including loopback).
func localInterfaceIPs() map[string]bool {
	ips := map[string]bool{
		"127.0.0.1": true,
		"::1":       true,
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ips
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			default:
				continue
			}
			if ip == nil {
				continue
			}
			ips[ip.String()] = true
		}
	}
	return ips
}

// ListenAndServe starts the HTTP server.
func (s *Server) ListenAndServe() error {
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	listenCtx := context.Background()
	if s.baseCtx != nil {
		listenCtx = s.baseCtx
	}
	ln, err := daemon.Listen(
		listenCtx,
		daemon.Endpoint{
			Network: daemon.NetworkTCP,
			Address: addr,
		},
		daemon.WithRuntimeStore(daemon.RuntimeStore{Dir: config.RuntimeDir(s.dataDir)}),
	)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve starts the HTTP server on an existing listener.
func (s *Server) Serve(ln net.Listener) error {
	addr := ln.Addr().String()
	srv := &http.Server{
		Addr:        addr,
		Handler:     s.Handler(),
		ReadTimeout: s.httpReadTimeout,
		IdleTimeout: 120 * time.Second,
	}
	if s.baseCtx != nil {
		ctx := s.baseCtx
		srv.BaseContext = func(_ net.Listener) context.Context {
			return ctx
		}
	}
	s.mu.Lock()
	s.httpSrv = srv
	s.mu.Unlock()
	if cache := s.activityReports; cache != nil {
		cacheCtx := context.Background()
		if s.baseCtx != nil {
			cacheCtx = s.baseCtx
		}
		cacheCtx, stopCache := context.WithCancel(cacheCtx)
		go cache.Run(cacheCtx)
		defer stopCache()
	}
	if cache := s.assetCache; cache != nil {
		cacheCtx := context.Background()
		if s.baseCtx != nil {
			cacheCtx = s.baseCtx
		}
		cacheCtx, stopCache := context.WithCancel(cacheCtx)
		cacheDone := make(chan struct{})
		go func() {
			cache.Run(cacheCtx)
			close(cacheDone)
		}()
		defer func() {
			stopCache()
			<-cacheDone
		}()
	}
	log.Printf("Starting server at http://%s", addr)
	return srv.Serve(ln)
}

// Shutdown gracefully shuts down the HTTP server, stops its on-demand archive
// drain, then closes its on-demand engine so pending signal recomputes flush
// while the DB is still open. Injected managers and engines keep their owner.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.RLock()
	srv := s.httpSrv
	ingress := s.restrictedListener
	s.mu.RUnlock()
	var err error
	shutdownErrors := make(chan error, 2)
	shutdownCount := 0
	if ingress != nil {
		shutdownCount++
		go func() { shutdownErrors <- ingress.shutdown(ctx) }()
	}
	if srv != nil {
		shutdownCount++
		go func() {
			err := srv.Shutdown(ctx)
			if err != nil {
				err = errors.Join(err, srv.Close())
			}
			shutdownErrors <- err
		}()
	}
	for range shutdownCount {
		err = errors.Join(err, <-shutdownErrors)
	}
	s.chrome.shutdown()
	s.mu.Lock()
	engine := s.onDemandEngine
	s.onDemandEngine = nil
	s.onDemandClosed = true
	attachments := s.onDemandArchiveSources
	s.onDemandArchiveSources = nil
	s.mu.Unlock()
	if attachments != nil {
		attachments.Close()
	}
	if engine != nil {
		engine.Close()
	}
	return err
}

// ListenAvailablePort binds host at the first available port from start and
// returns the listener. Serving on that listener keeps the port the search
// found; probing a port, releasing it, and binding it again later lets another
// process take it in between. A start of 0 asks the system for an ephemeral
// port. The search returns an error instead of an occupied port when the
// candidate range is exhausted.
func ListenAvailablePort(ctx context.Context, host string, start int) (net.Listener, error) {
	return listenAvailablePort(ctx, host, start, selectEphemeralPort, listenProbesFree, listenTCP)
}

// FindAvailablePort reports the port ListenAvailablePort would bind without
// keeping it. Another process can take the port once this returns, so use it
// only to check that a port is free; a server should serve the listener from
// ListenAvailablePort.
func FindAvailablePort(ctx context.Context, host string, start int) (int, error) {
	ln, err := ListenAvailablePort(ctx, host, start)
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, fmt.Errorf("release port %d on %s: %w", port, host, err)
	}
	return port, nil
}

func listenTCP(ctx context.Context, host string, port int) (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

func listenAvailablePort(ctx context.Context,
	host string,
	start int,
	selectEphemeral func(context.Context, string) (int, error),
	portFree func(context.Context, []listenProbe, int) bool,
	listen func(context.Context, string, int) (net.Listener, error),
) (net.Listener, error) {
	if start == 0 && !isWildcardListenHost(host) {
		ln, err := listen(ctx, host, 0)
		if err != nil {
			return nil, fmt.Errorf("select ephemeral port on %s: %w", host, err)
		}
		return ln, nil
	}

	probes := listenProbes(ctx, host)
	// claim binds a port the probes found free. The bind can still fail when
	// another listener takes the port after the probe; the search then moves
	// on as it does for any occupied port.
	claim := func(port int) net.Listener {
		if !portFree(ctx, probes, port) {
			return nil
		}
		ln, err := listen(ctx, host, port)
		if err != nil {
			return nil
		}
		return ln
	}
	if start == 0 {
		for range 100 {
			port, err := selectEphemeral(ctx, host)
			if err != nil {
				return nil, err
			}
			if ln := claim(port); ln != nil {
				return ln, nil
			}
		}
		return nil, fmt.Errorf(
			"no available ephemeral port on %s after 100 attempts", host,
		)
	}

	last := min(start+99, 65535)
	for port := start; port <= last; port++ {
		if ln := claim(port); ln != nil {
			return ln, nil
		}
	}
	return nil, fmt.Errorf(
		"no available port on %s in range %d-%d", host, start, last,
	)
}

func selectEphemeralPort(ctx context.Context, host string) (int, error) {
	addr := net.JoinHostPort(host, "0")
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return 0, fmt.Errorf("select ephemeral port on %s: %w", host, err)
	}
	defer ln.Close()
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		return tcpAddr.Port, nil
	}
	return 0, fmt.Errorf("listener on %s did not return a TCP address", host)
}

type listenProbe struct {
	network string
	host    string
}

func isWildcardListenHost(host string) bool {
	return host == "" || host == "0.0.0.0" || host == "::"
}

// listenProbes returns the bind attempts that must all succeed before a
// port counts as available on host. Wildcard hosts probe the IPv4 and IPv6
// wildcard addresses separately: a combined dual-stack listen can succeed
// on one family while an unrelated process still owns the port on the
// other (observed on macOS), handing out a port the server cannot fully
// claim. A family that cannot bind at all (for example IPv6-disabled
// hosts) is excluded from the check rather than treated as occupied.
func listenProbes(ctx context.Context, host string) []listenProbe {
	if !isWildcardListenHost(host) {
		return []listenProbe{{network: "tcp", host: host}}
	}
	var probes []listenProbe
	for _, probe := range []listenProbe{
		{network: "tcp4", host: "0.0.0.0"},
		{network: "tcp6", host: "::"},
	} {
		ln, err := (&net.ListenConfig{}).Listen(ctx, probe.network, net.JoinHostPort(probe.host, "0"))
		if err != nil {
			continue
		}
		ln.Close()
		probes = append(probes, probe)
	}
	if len(probes) == 0 {
		return []listenProbe{{network: "tcp", host: host}}
	}
	return probes
}

func listenProbesFree(ctx context.Context, probes []listenProbe, port int) bool {
	for _, probe := range probes {
		addr := net.JoinHostPort(probe.host, strconv.Itoa(port))
		ln, err := (&net.ListenConfig{}).Listen(ctx, probe.network, addr)
		if err != nil {
			return false
		}
		ln.Close()
	}
	return true
}

// isMutating returns true for HTTP methods that change state.
func isMutating(method string) bool {
	return method == http.MethodPost ||
		method == http.MethodPut ||
		method == http.MethodPatch ||
		method == http.MethodDelete
}

func corsMiddleware(
	allowedOrigins map[string]bool, bindAll bool, port int, allowedIPs map[string]bool, next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			origin := r.Header.Get("Origin")

			// Authenticated remote requests: allow any origin.
			if isRemoteAuth(r) {
				if origin != "" {
					w.Header().Set(
						"Access-Control-Allow-Origin", origin,
					)
				}
				ensureVaryHeader(w.Header(), "Origin")
				w.Header().Set(
					"Access-Control-Allow-Methods",
					"GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS",
				)
				w.Header().Set(
					"Access-Control-Allow-Headers",
					corsAllowedRequestHeaders,
				)
				w.Header().Set("Access-Control-Expose-Headers", corsExposedResponseHeaders)
				if r.Method == http.MethodOptions {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			// For reads (GET/HEAD), allow empty Origin (same-origin
			// requests often omit it). For mutating methods and
			// preflights, require Origin to be present and allowed.
			originAllowed := allowedOrigins[origin]
			// In bind-all mode, allow local-interface IP-literal
			// origins on the configured port so LAN UI access works
			// without opening wildcard cross-origin access.
			if !originAllowed && bindAll {
				originAllowed = isAllowedBindAllOrigin(origin, port, allowedIPs)
			}
			safeForReads := origin == "" || originAllowed

			if originAllowed {
				w.Header().Set(
					"Access-Control-Allow-Origin", origin,
				)
			}
			// Always set Vary so caches don't serve a
			// response without CORS headers to a
			// legitimate origin.
			ensureVaryHeader(w.Header(), "Origin")
			w.Header().Set(
				"Access-Control-Allow-Methods",
				"GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS",
			)
			w.Header().Set(
				"Access-Control-Allow-Headers",
				corsAllowedRequestHeaders,
			)
			w.Header().Set("Access-Control-Expose-Headers", corsExposedResponseHeaders)
			if r.Method == http.MethodOptions {
				if !safeForReads {
					http.Error(
						w, "Forbidden", http.StatusForbidden,
					)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// Block state-changing requests unless Origin
			// is present and recognized. This prevents
			// CSRF via simple requests (e.g., <form> POST)
			// and DNS rebinding where Origin is absent.
			if !originAllowed && isMutating(r.Method) {
				http.Error(
					w, "Forbidden", http.StatusForbidden,
				)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// isAllowedBindAllOrigin returns true when Origin is an http://
// local-interface IP-literal origin using the configured server port.
func isAllowedBindAllOrigin(origin string, port int, allowedIPs map[string]bool) bool {
	u, err := url.Parse(origin)
	if err != nil || u == nil {
		return false
	}
	if u.Scheme != "http" || u.Host == "" {
		return false
	}
	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return false
	}
	gotPort := u.Port()
	var portOK bool
	if port == 80 {
		portOK = gotPort == "" || gotPort == "80"
	} else {
		portOK = gotPort == strconv.Itoa(port)
	}
	if !portOK {
		return false
	}
	return allowedIPs[ip.String()]
}

// ensureVaryHeader appends token to Vary if not already present,
// preserving any existing Vary values.
func ensureVaryHeader(h http.Header, token string) {
	if token == "" {
		return
	}
	seen := make(map[string]bool)
	values := make([]string, 0, 4)
	for _, vary := range h.Values("Vary") {
		for part := range strings.SplitSeq(vary, ",") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			key := strings.ToLower(p)
			if seen[key] {
				continue
			}
			seen[key] = true
			values = append(values, p)
		}
	}
	tokenKey := strings.ToLower(token)
	if !seen[tokenKey] {
		values = append(values, token)
	}
	if len(values) == 0 {
		return
	}
	h.Set("Vary", strings.Join(values, ", "))
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			log.Printf("%s %s", r.Method, r.URL.Path)
		}
		next.ServeHTTP(w, r)
	})
}

// WithRawSyncTenant binds every raw credential/token identity before route work.
func WithRawSyncTenant(tenant string) Option { return func(s *Server) { s.rawSyncTenant = tenant } }

// WithDaemonPersistence installs the writable local daemon's lifetime publisher.
func WithDaemonPersistence(publish func() error) Option {
	return func(s *Server) { s.persistDaemon = publish }
}

// WithChromeSetup installs the Chrome setup that the Import window runs. It
// writes Chrome's files and returns the extension folder.
func WithChromeSetup(setup func() (folder string, err error)) Option {
	return func(s *Server) { s.chrome.setup = setup }
}

// WithDaemonRestart installs the background daemon's restart launcher.
func WithDaemonRestart(restart func(context.Context, config.Config) error) Option {
	return func(s *Server) { s.restartDaemon = restart }
}
