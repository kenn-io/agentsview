package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/remotesource"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/service"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func (s *Server) registerSyncRoutes() {
	group := huma.NewGroup(s.api, "/api/v1")
	configureRouteGroup(group, "Sync")
	s.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[remoteSyncResponse](), true, "")

	s.stream(group, http.MethodPost, "/sync", "Trigger sync", s.humaTriggerSync, syncEventDescription)
	s.stream(group, http.MethodPost, "/resync", "Trigger full resync", s.humaTriggerResync, syncEventDescription)
	s.get(group, "/sync/status", "Get sync status", s.humaSyncStatus)
	s.stream(group, http.MethodPost, "/sync/remotes",
		"Sync remote hosts", s.humaSyncRemotes, streamJSONResponseSchema("RemoteSyncResponse"),
	)
	registerRoute(group, http.MethodPost, "/sessions/sync", "Sync a session", s.humaSyncSession, func(op *huma.Operation) {
		op.Description = "A usage refresh refused before acquiring the parent sync lock returns HTTP 409 with code session_refresh_not_started. A session with no transcript, or one that is excluded or trashed, returns HTTP 409 with code session_not_found. Other conflicts carry neither code."
	})
}

func syncEventDescription(op *huma.Operation) {
	op.Description = "Streams progress and done events. An error event preserves the error text and may include code sync_running when a sync is already running, or archive_busy when another connection holds a read transaction on the archive. Other errors omit code."
}

type remoteHostStatus struct {
	Host      string `json:"host"`
	LastSync  string `json:"last_sync"`
	LastError string `json:"last_error"`
}

type syncStatusResponse struct {
	RemoteHosts    []remoteHostStatus `json:"remote_hosts"`
	CollectionOff  bool               `json:"collection_off" doc:"Local session collection is off"`
	SyncPending    bool               `json:"sync_pending" doc:"Local ingestion is catching up after an idle period"`
	ArchiveStale   bool               `json:"archive_stale" doc:"Results may reflect the archive before a required parser rebuild"`
	UpgradePending bool               `json:"upgrade_pending" doc:"Some session results may be out of date after a scoped parser upgrade"`
	WritesPaused   bool               `json:"writes_paused" doc:"Archive changes are paused during a maintenance pass"`
	StartupPending bool               `json:"startup_pending" doc:"Startup ingestion has not completed successfully"`
	LastSync       string             `json:"last_sync"`
	Stats          *syncpkg.SyncStats `json:"stats"`
	Progress       *syncpkg.Progress  `json:"progress,omitempty"`
}

type sessionSyncInput struct {
	Body service.SyncInput
}

type syncInput struct {
	Wait        bool `query:"wait" default:"false" doc:"Wait for an active sync or maintenance pass before starting this sync"`
	StartupOnly bool `query:"startup_only" default:"false" doc:"Complete deferred startup ingestion without repeating a completed startup sync"`
	ChangesOnly bool `query:"changes_only" default:"false" doc:"Sync only the changes the daemon's file watchers collected. The daemon runs a full discovery pass instead when its watchers cannot cover the archive, such as before its startup sync."`
}

type remoteSyncInput struct {
	Body remoteSyncRequest
}

type remoteSyncRequest struct {
	Full         bool `json:"full"`
	IncludeLocal bool `json:"include_local"`
	// LocalChangesOnly limits the local part of an include_local request to
	// the changes the daemon's file watchers collected, as changes_only does
	// for /sync.
	LocalChangesOnly bool                `json:"local_changes_only,omitempty"`
	Hosts            []config.RemoteHost `json:"hosts"`
}

// archiveBusyCode marks a sync error caused by another connection holding a
// read transaction on the archive, so the WAL checkpoint could not finish.
const archiveBusyCode = "archive_busy"

const S3ListingFailedCode = "s3_listing_failed"

func manualSyncError(stats syncpkg.SyncStats, err error) error {
	return errors.Join(err, stats.S3ListingError())
}

func syncErrorPayload(err error) map[string]string {
	payload := map[string]string{"error": err.Error()}
	_, listingOnly := syncpkg.AsListingError(err)
	switch {
	case listingOnly:
		payload["code"] = S3ListingFailedCode
	case errors.Is(err, syncpkg.ErrSyncInProgress):
		payload["code"] = "sync_running"
	case errors.Is(err, db.ErrWALCheckpointBusy):
		payload["code"] = archiveBusyCode
	}
	return payload
}

func requireProcessingComplete(stats syncpkg.SyncStats) error {
	if stats.ProcessingComplete() {
		return nil
	}
	return stats.ProcessingError()
}

// requireArchiveRebuilt fails a sync that left the archive stale. When a
// required rebuild aborts, the sync runners fall back to an incremental pass,
// so without this check the caller would see success while sessions that need
// the new parsers stay missing.
func (s *Server) requireArchiveRebuilt() error {
	if !s.archiveStale() {
		return nil
	}
	return errors.New("the required archive rebuild did not complete, so " +
		"sessions that need the new parsers may be missing; check the " +
		"server log for the reason, then run Sync again")
}

type remoteSyncFailure struct {
	Host config.RemoteHost `json:"host"`
	Err  string            `json:"error"`
}

type remoteSyncResponse struct {
	cause      error
	LocalStats *syncpkg.SyncStats  `json:"local_stats,omitempty"`
	Failures   []remoteSyncFailure `json:"failures,omitempty"`
	Error      string              `json:"error,omitempty"`
	ErrorCode  string              `json:"error_code,omitempty"`
}

var runRemoteHostSync = func(
	ctx context.Context,
	cfg config.Config,
	version string,
	local *archivedb.DB,
	rh config.RemoteHost,
	full bool,
	progress func(syncpkg.Progress),
) (remotesync.SyncStats, error) {
	source, err := remotesource.For(rh, remotesource.Options{
		Version: version, DataDir: cfg.DataDir,
	})
	if err != nil {
		return remotesync.SyncStats{}, err
	}
	fullReason := remotesync.FullImportReason("")
	if full {
		fullReason = remotesync.FullImportExplicit
	}
	return remotesync.RemoteSync{
		Host:                    rh.Host,
		Source:                  source,
		Full:                    full,
		FullReason:              fullReason,
		DataDir:                 cfg.DataDir,
		DB:                      local,
		BlockedResultCategories: cfg.ResultContentBlockedCategories,
		Progress:                progress,
	}.Run(ctx)
}

type preparedHTTPRebuild interface {
	BorrowRebuildOptions(ctx context.Context) (syncpkg.RebuildOptions, func(), error)
	Close() error
}

var prepareHTTPRebuild = func(
	ctx context.Context,
	syncs []remotesync.RemoteSync,
) (preparedHTTPRebuild, error) {
	return remotesync.PrepareAvailableRemoteSyncs(ctx, syncs)
}

type preparedHTTPRebuildLease struct {
	prepared  preparedHTTPRebuild
	release   func()
	committed bool
}

func (l *preparedHTTPRebuildLease) Close() error {
	if l == nil {
		return nil
	}
	if l.release != nil {
		l.release()
		l.release = nil
	}
	return l.prepared.Close()
}

func (l *preparedHTTPRebuildLease) Commit() error {
	if l == nil || l.prepared == nil || l.committed {
		return nil
	}
	committer, ok := l.prepared.(syncpkg.RebuildCommitter)
	if !ok {
		return nil
	}
	if err := committer.Commit(); err != nil {
		return err
	}
	l.committed = true
	return nil
}

func (s *Server) humaSyncStatus(
	ctx context.Context,
	_ *emptyInput,
) (*jsonOutput[syncStatusResponse], error) {
	remoteHosts := make([]remoteHostStatus, 0, len(s.cfg.RemoteHosts))
	if local, ok := s.db.(*archivedb.DB); ok && len(s.cfg.RemoteHosts) > 0 {
		statuses, err := local.RemoteSyncStatuses(ctx)
		if err != nil {
			return nil, internalError("reading remote sync status", err)
		}
		seen := make(map[string]bool, len(s.cfg.RemoteHosts))
		for _, host := range s.cfg.RemoteHosts {
			if host.Host == "" || seen[host.Host] {
				continue
			}
			seen[host.Host] = true
			status := statuses[host.Host]
			remoteHosts = append(remoteHosts, remoteHostStatus{Host: host.Host, LastSync: status.LastSync, LastError: status.LastError})
		}
	}
	engine := s.syncStatusEngine()
	upgradePending := s.scopedUpgradePending(ctx)
	writesPaused := s.archiveWritesPaused()
	if engine == nil {
		return &jsonOutput[syncStatusResponse]{Body: syncStatusResponse{
			RemoteHosts:    remoteHosts,
			CollectionOff:  s.collectionOff(),
			ArchiveStale:   s.archiveStale(),
			SyncPending:    s.syncPending(),
			UpgradePending: upgradePending,
			WritesPaused:   writesPaused,
		}}, nil
	}
	startupPending := s.engine != nil && !s.engine.StartupReconciled()
	lastSync := engine.LastSync()
	stats := engine.LastSyncStats()
	if stats.FileFailure != "" {
		stats.Warnings = append(slices.Clone(stats.Warnings), "first failed file: "+stats.FileFailure)
	}
	var lastSyncStr string
	if !lastSync.IsZero() {
		lastSyncStr = lastSync.Format(time.RFC3339)
	}
	var progress *syncpkg.Progress
	if p, ok := engine.CurrentProgress(); ok {
		progress = &p
	}
	return &jsonOutput[syncStatusResponse]{
		Body: syncStatusResponse{
			RemoteHosts:    remoteHosts,
			CollectionOff:  s.collectionOff(),
			ArchiveStale:   s.archiveStale(),
			SyncPending:    s.syncPending(),
			UpgradePending: upgradePending,
			WritesPaused:   writesPaused,
			StartupPending: startupPending,
			LastSync:       lastSyncStr,
			Stats:          &stats,
			Progress:       progress,
		},
	}, nil
}

func (s *Server) notifyOnDemandSyncDone() {
	if s.onDemandSyncDone != nil {
		s.onDemandSyncDone()
	}
}

func (s *Server) notifyAfterSync(stats syncpkg.SyncStats, err error) {
	if err == nil || stats.ChangedArchive() {
		s.notifyOnDemandSyncDone()
	}
}

func (s *Server) syncStatusEngine() *syncpkg.Engine {
	if s.engine != nil {
		return s.engine
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onDemandEngine
}

// requireSourceSync also covers --no-sync daemons, which otherwise create an
// on-demand engine for a manual request. Archive custody has no such override.
func (s *Server) requireSourceSync(ctx context.Context) error {
	if s.cfg.HostedRawMode() {
		return apiError(http.StatusForbidden, config.ErrHostedRawMode.Error())
	}
	if local, ok := s.db.(*archivedb.DB); ok {
		if err := local.RequireSourceSync(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			if errors.Is(err, db.ErrArchiveOnly) {
				return apiError(http.StatusForbidden, err.Error())
			}
			return apiError(http.StatusInternalServerError, err.Error())
		}
	}
	return nil
}

func (s *Server) syncEngineForRequest(ctx context.Context) (*syncpkg.Engine, error) {
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	if s.engine != nil {
		return s.engine, nil
	}
	local, ok := s.db.(*archivedb.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	return s.syncEngineForLocal(ctx, local), nil
}

func (s *Server) syncEngineForLocal(ctx context.Context, local *archivedb.DB) *syncpkg.Engine {
	if s.engine != nil {
		return s.engine
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onDemandEngineLocked(ctx, local)
}

// frictionSyncEngine returns the engine the background friction reviewer
// drains through, creating it on first use, or nil where this server never
// syncs sources or has shut down.
func (s *Server) frictionSyncEngine() *syncpkg.Engine {
	local, ok := s.db.(*archivedb.DB)
	if !ok || local.ReadOnly() || s.cfg.HostedRawMode() {
		return nil
	}
	ctx := s.baseCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if local.RequireSourceSync(ctx) != nil {
		return nil
	}
	if s.engine != nil {
		return s.engine
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onDemandClosed {
		return nil
	}
	return s.onDemandEngineLocked(ctx, local)
}

func (s *Server) onDemandEngineLocked(ctx context.Context, local *archivedb.DB) *syncpkg.Engine {
	if s.onDemandEngine != nil {
		return s.onDemandEngine
	}
	cfg := s.ingestionConfigLocked()
	var emitter syncpkg.Emitter
	if s.broadcaster != nil {
		emitter = s.broadcaster
	}
	if s.onDemandSyncDone != nil {
		emitter = syncpkg.NotifyTeeEmitter{Primary: emitter, Notify: s.onDemandSyncDone}
	}
	// Initialization belongs to the cached engine, not its first request.
	initCtx := s.baseCtx
	if initCtx == nil {
		initCtx = context.WithoutCancel(ctx)
	}
	s.onDemandEngine = syncpkg.NewEngine(initCtx, local, syncpkg.EngineConfig{
		RebuildSources: func(ctx context.Context) (syncpkg.RebuildOptions, error) {
			return archivesource.RebuildContributors(ctx, s.ingestionConfig())
		},
		AgentDirs:               cfg.AgentDirs,
		SourceMachines:          cfg.SourceMachines,
		SourceIdentities:        cfg.SourceIdentities,
		ProviderMetadata:        cfg.ProviderMetadata,
		DisabledAgents:          cfg.DisabledAgents,
		IncludeCwdPrefixes:      cfg.SyncIncludeCwdPrefixes,
		ScanProtectedPaths:      cfg.ScanProtectedPaths,
		Machine:                 cfg.LocalSessionMachine(),
		BlockedResultCategories: cfg.ResultContentBlockedCategories,
		ArchiveContent:          cfg.ArchiveContent,
		FrictionEnabled:         cfg.Friction.Enabled,
		NoTrailerScan:           cfg.NoTrailerScan,
		Emitter:                 emitter,
	})
	return s.onDemandEngine
}

// replayT3Delegations links T3 delegated runs after a manual local sync on a
// daemon with no collector, which registers no background T3 job. Callers
// have already passed requireSourceSync, so archive-only archives never read
// T3 state.
func (s *Server) replayT3Delegations(ctx context.Context) {
	local, ok := s.db.(*archivedb.DB)
	if !ok || s.engine != nil {
		return
	}
	moved, err := service.ReplayT3Delegations(ctx, config.T3StateDBPath(), s.dataDir, local)
	if err != nil {
		log.Printf("link T3 delegated runs: %v", err)
	}
	if moved && s.broadcaster != nil {
		s.broadcaster.Emit("sessions")
	}
}

func (s *Server) humaTriggerSync(
	ctx context.Context,
	in *syncInput,
) (*huma.StreamResponse, error) {
	engine := s.engine
	if !in.StartupOnly {
		var err error
		engine, err = s.syncEngineForRequest(ctx)
		if err != nil {
			return nil, err
		}
		if err := s.rejectStaleArchiveForSync(); err != nil {
			return nil, err
		}
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			stats, err := s.runSyncWhenReady(ctx, engine, *in, nil)
			s.notifyAfterSync(stats, err)
			if err != nil {
				writeHumaJSON(hctx, http.StatusInternalServerError,
					syncErrorPayload(err))
				return
			}
			writeHumaJSON(hctx, http.StatusOK, stats)
			return
		}
		stats, err := s.runSyncWhenReady(ctx, engine, *in, func(p syncpkg.Progress) {
			stream.SendJSON("progress", p)
		})
		s.notifyAfterSync(stats, err)
		if err != nil {
			stream.SendJSON("error", syncErrorPayload(err))
			return
		}
		stream.SendJSON("done", stats)
	}}, nil
}

// runSyncWhenReady lets CLI callers wait without changing the fail-fast
// behavior for other clients. ErrSyncInProgress means the runner never acquired
// the engine lock; retrying it cannot repeat a partially completed sync.
func (s *Server) runSyncWhenReady(
	ctx context.Context, engine *syncpkg.Engine, in syncInput,
	progress func(syncpkg.Progress),
) (syncpkg.SyncStats, error) {
	for {
		if err := ctx.Err(); err != nil {
			return syncpkg.SyncStats{}, err
		}
		if in.StartupOnly && (s.archiveStale() || engine == nil || engine.StartupReconciled()) {
			return syncpkg.SyncStats{}, nil
		}
		if in.ChangesOnly {
			if flushed, err := s.flushLocalChanges(ctx); flushed {
				stats := syncpkg.SyncStats{ChangesOnly: true}
				if err != nil {
					return stats, err
				}
				return s.finishLocalSync(ctx, engine, stats, progress, false)
			}
		}
		stats, err := s.runSyncWithResyncFallback(ctx, engine, progress)
		if !in.Wait || !errors.Is(err, syncpkg.ErrSyncInProgress) {
			if !in.StartupOnly {
				err = manualSyncError(stats, err)
			}
			return stats, err
		}
		if progress != nil {
			progress(syncpkg.Progress{
				Detail: "Waiting for the daemon's active sync or maintenance to finish",
				Hint:   "Ctrl+C to cancel; agentsview daemon status to inspect",
			})
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return syncpkg.SyncStats{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// ResyncRequiredHeader marks a /sync rejection that requires a full resync, so
// the CLI can retry through /api/v1/resync instead of surfacing a raw HTTP
// error. The body remains the human-readable explanation.
const ResyncRequiredHeader = "X-Agentsview-Resync-Required"

// flushLocalChanges syncs what the daemon's file watchers collected instead of
// running a discovery pass. It reports false when the watchers cannot cover the
// archive: no daemon ingestion runs them, or the archive needs a rebuild that
// only a full pass performs. Attached archives still need finishLocalSync.
func (s *Server) flushLocalChanges(ctx context.Context) (bool, error) {
	if s.ingestionFreshness == nil || s.archiveStale() || s.ingestionConfig().HasEnabledS3Root() {
		return false, nil
	}
	return s.ingestionFreshness.FlushChanges(ctx)
}

func (s *Server) syncPending() bool {
	return s.ingestionFreshness != nil && s.ingestionFreshness.Pending()
}

func (s *Server) archiveStale() bool {
	local, ok := s.db.(*archivedb.DB)
	return ok && local.NeedsResync()
}

func (s *Server) scopedUpgradePending(ctx context.Context) bool {
	local, ok := s.db.(*archivedb.DB)
	if !ok {
		return false
	}
	pending, err := local.ScopedUpgradePending(ctx)
	if err != nil {
		log.Printf("checking pending scoped upgrade: %v", err)
		return true
	}
	return pending
}

func (s *Server) archiveWritesPaused() bool {
	local, ok := s.db.(*archivedb.DB)
	return ok && local.WriterClosed()
}

// rejectStaleArchiveForSync fails a worker-backed /sync when the archive's data
// version changed, because the worker sync pass refuses to swap a stale archive
// under the live daemon. It points the caller at /resync, which rebuilds through
// the resync-build flow; it deliberately does not auto-trigger a resync. The
// in-process path (no worker runner) safely resyncs a stale archive itself, so
// the gate only applies when the worker-backed runner is wired.
func (s *Server) rejectStaleArchiveForSync() error {
	if s.localSyncRunner == nil {
		return nil
	}
	local, ok := s.db.(*archivedb.DB)
	if !ok || !local.NeedsResync() {
		return nil
	}
	return huma.ErrorWithHeaders(
		apiError(
			http.StatusConflict,
			"archive data version changed; POST /api/v1/resync to rebuild the "+
				"archive before syncing",
		),
		http.Header{ResyncRequiredHeader: []string{"true"}},
	)
}

func (s *Server) runSyncWithResyncFallback(
	ctx context.Context, engine *syncpkg.Engine,
	progress func(syncpkg.Progress),
) (syncpkg.SyncStats, error) {
	if s.localSyncRunner != nil {
		// The worker-backed "sync" runner refuses a stale-version archive rather
		// than swap it under the live daemon (see runSyncWorkerStartup); callers
		// gate on NeedsResync before reaching here and route rebuilds through the
		// resync-build flow. It only returns an error when the worker ran and
		// reported failure, so propagate it to the caller instead of reporting
		// the failed pass as a successful sync.
		stats, err := s.localSyncRunner(ctx, progress)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, syncpkg.ErrSyncInProgress) {
				log.Printf("foreground local sync: %v", err)
			}
			return stats, err
		}
		return stats, requireProcessingComplete(stats)
	}
	stats, err := engine.SyncThenRun(
		ctx, false, progress, func(bool) error { return nil },
	)
	if err != nil {
		return stats, err
	}
	stats, err = s.finishLocalSync(ctx, engine, stats, progress, false)
	if err != nil {
		return stats, err
	}
	return stats, s.requireArchiveRebuilt()
}

func (s *Server) humaTriggerResync(
	ctx context.Context,
	_ *emptyInput,
) (*huma.StreamResponse, error) {
	engine, err := s.syncEngineForRequest(ctx)
	if err != nil {
		return nil, err
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		stream, ok := newHumaSSEStream(hctx)
		if !ok {
			stats, err := s.runResyncRoute(ctx, engine, nil)
			if err != nil {
				writeHumaJSON(hctx, http.StatusInternalServerError,
					syncErrorPayload(err))
				return
			}
			writeHumaJSON(hctx, http.StatusOK, stats)
			return
		}
		stats, err := s.runResyncRoute(ctx, engine, func(p syncpkg.Progress) {
			stream.SendJSON("progress", p)
		})
		if err != nil {
			stream.SendJSON("error", syncErrorPayload(err))
			return
		}
		stream.SendJSON("done", stats)
	}}, nil
}

func (s *Server) runResyncWithFallback(
	ctx context.Context, engine *syncpkg.Engine,
	progress func(syncpkg.Progress),
) (syncpkg.SyncStats, error) {
	if s.localResyncRunner != nil {
		// The worker-backed runner builds the replacement archive in a child
		// process behind a write barrier and swaps it in. It only returns an
		// error when the worker ran and reported failure, so propagate it to
		// the caller instead of reporting the failed pass as a success.
		stats, err := s.localResyncRunner(ctx, progress)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("foreground resync: %v", err)
			}
			return stats, err
		}
		if !stats.ProcessingCompleteOrRetrying() {
			return stats, requireProcessingComplete(stats)
		}
		return stats, nil
	}
	stats, err := engine.SyncThenRun(
		ctx, true, progress, func(bool) error { return nil },
	)
	if err != nil {
		return stats, err
	}
	return s.finishLocalSync(ctx, engine, stats, progress, false)
}

// Manual sync creates attachment state lazily in --no-sync mode. Startup-only
// requests never reach this path, and the manager starts no automatic scans.
// Scheduled callers, such as pushes, leave recently failed sources in backoff.
func (s *Server) finishLocalSync(
	ctx context.Context, engine *syncpkg.Engine, stats syncpkg.SyncStats,
	progress func(syncpkg.Progress), scheduled bool,
) (syncpkg.SyncStats, error) {
	if !stats.ProcessingCompleteOrRetrying() {
		return stats, requireProcessingComplete(stats)
	}
	if !scheduled {
		s.replayT3Delegations(ctx)
	}
	manager := s.archiveSources
	if manager == nil {
		cfg := s.ingestionConfig()
		if len(cfg.ArchiveSources) == 0 {
			return stats, nil
		}
		local, ok := s.db.(*archivedb.DB)
		if !ok {
			return stats, errors.New("archive sources require a local archive")
		}
		s.mu.Lock()
		if s.onDemandArchiveSources == nil {
			// The cached manager outlives this request.
			ownerCtx := s.baseCtx
			if ownerCtx == nil {
				ownerCtx = context.WithoutCancel(ctx)
			}
			var err error
			s.onDemandArchiveSources, err = archivesource.NewManager(ownerCtx, cfg, local, engine, nil)
			if err != nil {
				s.mu.Unlock()
				return stats, err
			}
		}
		manager = s.onDemandArchiveSources
		s.mu.Unlock()
	}
	var archiveStats syncpkg.SyncStats
	var err error
	if scheduled {
		archiveStats, err = manager.DrainScheduled(ctx)
	} else {
		archiveStats, err = manager.Drain(ctx, progress)
	}
	stats.Merge(archiveStats)
	return stats, err
}

// runResyncRoute runs a /resync request. Both resync runners fall back to an
// incremental pass when the rebuild safety-aborts and report that pass as
// success, so the route checks the archive itself. Push shares
// runResyncWithFallback but keeps pushing after such a fallback.
func (s *Server) runResyncRoute(
	ctx context.Context, engine *syncpkg.Engine,
	progress func(syncpkg.Progress),
) (syncpkg.SyncStats, error) {
	stats, err := s.runResyncWithFallback(ctx, engine, progress)
	if err == nil {
		err = s.requireArchiveRebuilt()
	}
	if refused := stats.RebuildError(); refused != nil && err != nil {
		err = errors.Join(refused, err)
	}
	s.notifyAfterSync(stats, err)
	return stats, manualSyncError(stats, err)
}

func (s *Server) humaSyncRemotes(
	ctx context.Context,
	in *remoteSyncInput,
) (*huma.StreamResponse, error) {
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	local, ok := s.db.(*archivedb.DB)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "not available in remote mode")
	}
	engine := s.syncEngineForLocal(ctx, local)
	hosts, err := s.resolveRemoteSyncHosts(in.Body.Hosts)
	if err != nil {
		return nil, err
	}
	req := in.Body
	req.Hosts = hosts
	// A remote import is shared daemon work that can take many minutes. A
	// requester that disconnects, such as a CLI killed by its caller's
	// timeout, must not cancel it: a canceled import keeps the host at its
	// old data version, so every retry repeats the whole download and
	// reparse. The server's base context still bounds the run at shutdown.
	runCtx := s.baseCtx
	if runCtx == nil {
		runCtx = context.WithoutCancel(ctx)
	}

	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		if strings.Contains(hctx.Header("Accept"), "text/event-stream") {
			stream, ok := newHumaSSEStream(hctx)
			if ok {
				response := s.runRemoteSyncRequest(
					runCtx, local, engine, req,
					func(progress syncpkg.Progress) {
						if ctx.Err() == nil {
							stream.SendJSON("progress", progress)
						}
					},
				)
				if ctx.Err() == nil {
					stream.SendJSON("done", response)
				}
				return
			}
		}
		writeHumaJSON(
			hctx, http.StatusOK,
			s.runRemoteSyncRequest(runCtx, local, engine, req, nil),
		)
	}}, nil
}

func (s *Server) resolveRemoteSyncHosts(
	hosts []config.RemoteHost,
) ([]config.RemoteHost, error) {
	if len(hosts) == 0 {
		return nil, apiError(http.StatusBadRequest, "at least one remote host is required")
	}
	configured := make(map[string]config.RemoteHost, len(s.cfg.RemoteHosts))
	for _, h := range s.cfg.RemoteHosts {
		configured[h.Host] = h
	}
	resolved := make([]config.RemoteHost, 0, len(hosts))
	for _, h := range hosts {
		stored, ok := configured[h.Host]
		if !ok {
			return nil, apiError(
				http.StatusForbidden,
				fmt.Sprintf("remote host %q is not configured in remote_hosts", h.Host),
			)
		}
		resolved = append(resolved, stored)
	}
	if err := (config.Config{RemoteHosts: resolved}).ValidateRemoteHosts(); err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	return resolved, nil
}

func (s *Server) runRemoteSyncRequest(
	ctx context.Context,
	local *archivedb.DB,
	engine *syncpkg.Engine,
	req remoteSyncRequest,
	progress func(syncpkg.Progress),
) (response remoteSyncResponse) {
	ingestionCfg := s.ingestionConfig()
	started := time.Now()
	var remoteStats remotesync.SyncStats
	log.Printf(
		"remote sync request started: include_local=%t full=%t hosts=%d",
		req.IncludeLocal, req.Full, len(req.Hosts),
	)
	defer func() {
		outcome := remoteSyncRequestLifecycleOutcome(ctx, response)
		aggregateSynced, aggregateTotal, aggregateSkipped, aggregateFailed := 0, 0, 0, 0
		if stats := response.LocalStats; stats != nil {
			aggregateSynced = stats.Synced
			aggregateTotal = stats.TotalSessions
			aggregateSkipped = stats.Skipped
			aggregateFailed = stats.Failed
		}
		aggregateSynced += remoteStats.SessionsSynced
		aggregateTotal += remoteStats.SessionsTotal
		aggregateSkipped += remoteStats.Skipped
		aggregateFailed += remoteStats.Failed
		duration := time.Since(started).Round(time.Millisecond)
		if response.Error != "" {
			log.Printf(
				"remote sync request finished: include_local=%t full=%t duration=%s aggregate_synced=%d aggregate_total=%d aggregate_skipped=%d aggregate_failed=%d failures=%d outcome=%s error=%q",
				req.IncludeLocal, req.Full, duration,
				aggregateSynced, aggregateTotal, aggregateSkipped, aggregateFailed,
				len(response.Failures), outcome, response.Error,
			)
			return
		}
		log.Printf(
			"remote sync request finished: include_local=%t full=%t duration=%s aggregate_synced=%d aggregate_total=%d aggregate_skipped=%d aggregate_failed=%d failures=%d outcome=%s",
			req.IncludeLocal, req.Full, duration,
			aggregateSynced, aggregateTotal, aggregateSkipped, aggregateFailed,
			len(response.Failures), outcome,
		)
	}()

	var localStats *syncpkg.SyncStats
	failures := make([]remoteSyncFailure, 0)
	var blocked error
	var rebuildFailure error
	fullLocal, skipUnavailable := req.IncludeLocal, false
	var flushErr error
	if req.IncludeLocal && req.LocalChangesOnly && !req.Full {
		flushed, err := s.flushLocalChanges(ctx)
		if flushed {
			localStats = &syncpkg.SyncStats{ChangesOnly: true}
			flushErr = err
			// The remote hosts sync on their own, and an offline host is
			// skipped as it is when they run after a local pass.
			fullLocal, skipUnavailable = false, true
		}
	}
	if fullLocal {
		fullReason := remotesync.FullImportDataRebuild
		if req.Full {
			fullReason = remotesync.FullImportExplicit
		}
		var httpContributorsStarted time.Time
		coordinatedRun := func() (remotesync.SyncStats, error) {
			var pullRemotes bool
			stats, err := engine.SyncThenRunWithRebuild(
				ctx, req.Full, progress,
				func() (
					syncpkg.RebuildOptions,
					syncpkg.RebuildCleanup,
					error,
				) {
					httpContributorsStarted = time.Now()
					log.Printf(
						"remote sync contributors started: hosts=%d mode=unified_rebuild",
						len(req.Hosts),
					)
					prepared, err := prepareRemoteHosts(
						ctx, ingestionCfg, s.version.Version, local, req.Hosts,
						fullReason, progress,
					)
					if err != nil {
						return syncpkg.RebuildOptions{}, prepared, err
					}
					if prepared == nil {
						return syncpkg.RebuildOptions{}, nil, nil
					}
					options, release, err := prepared.BorrowRebuildOptions(ctx)
					if err != nil {
						return syncpkg.RebuildOptions{}, prepared, err
					}
					return options,
						&preparedHTTPRebuildLease{
							prepared: prepared,
							release:  release,
						}, nil
				},
				func(stats syncpkg.SyncStats, err error) {
					if !httpContributorsStarted.IsZero() {
						logRemoteHTTPContributorsFinished(
							ctx, httpContributorsStarted, len(req.Hosts), stats, err,
						)
					}
				},
				func(_, rebuilt bool) error {
					// The callback runs under the local sync lock. A rebuild
					// already imported its contributors under that lock.
					pullRemotes = !rebuilt
					return nil
				},
			)
			if err == nil && pullRemotes {
				failures, remoteStats, err = s.runRemoteSyncHosts(
					ctx, local, engine, req.Hosts, false, progress, true,
				)
			}
			localStats = &stats
			// A scheduled retry doesn't make the rebuild complete.
			rebuildFailure = stats.RebuildFileError()
			if err == nil && rebuildFailure == nil && !stats.Aborted && !stats.ProcessingCompleteOrRetrying() {
				err = stats.ProcessingError()
			}
			return remotesync.SyncStats{}, err
		}
		_, coordinatorErr := s.httpRemoteCleanupRegistry.Run(coordinatedRun)
		if coordinatorErr != nil {
			if failure, ok := httpCoordinatorFailure(req.Hosts, coordinatorErr); ok {
				log.Printf(
					"remote sync %s failed: error=%q",
					failure.Host.Host, failure.Err,
				)
				failures = append(failures, failure)
				blocked = nil
			} else {
				blocked = coordinatorErr
			}
		} else if localStats != nil && localStats.Aborted {
			if ctxErr := ctx.Err(); ctxErr != nil {
				blocked = ctxErr
			} else {
				blocked = syncpkg.ErrUnifiedRebuildAborted
			}
		} else if localStats != nil && localStats.ProcessingCompleteOrRetrying() {
			// The manager takes the engine lock per source, after coordination releases it.
			*localStats, blocked = s.finishLocalSync(ctx, engine, *localStats, progress, false)
			if blocked == nil && localStats.ProcessingComplete() && s.ingestionFreshness != nil {
				s.ingestionFreshness.RecordFullSync()
			}
		}
	} else {
		_, coordinatorErr := s.httpRemoteCleanupRegistry.Run(func() (remotesync.SyncStats, error) {
			failures, remoteStats, blocked = s.runRemoteSyncHosts(
				ctx, local, engine, req.Hosts, req.Full, progress, skipUnavailable,
			)
			return remotesync.SyncStats{}, blocked
		})
		if coordinatorErr != nil {
			if failure, ok := httpCoordinatorFailure(req.Hosts, coordinatorErr); ok {
				log.Printf(
					"remote sync %s failed: error=%q",
					failure.Host.Host, failure.Err,
				)
				failures = append(failures, failure)
				blocked = nil
			} else {
				blocked = coordinatorErr
			}
		}
	}
	// As after a full local pass, the hosts sync first, then attached archives
	// drain, so a local failure does not keep reachable hosts unsynced.
	if localStats != nil && !fullLocal {
		switch {
		case flushErr != nil:
			blocked = errors.Join(blocked, flushErr)
		case blocked == nil:
			*localStats, blocked = s.finishLocalSync(ctx, engine, *localStats, progress, false)
		}
	}
	s.emitRemoteSyncChanged(remoteStats)

	response = remoteSyncResponse{
		LocalStats: localStats,
		Failures:   failures,
		Error:      remoteSyncTopLevelError(blocked),
	}
	if rebuildFailure != nil {
		response.Error = strings.TrimSuffix(rebuildFailure.Error()+"\n"+response.Error, "\n")
		blocked = errors.Join(rebuildFailure, blocked)
	}
	response.cause = blocked
	if (blocked == nil && ctx.Err() == nil) || remoteStats.SessionsSynced > 0 || (localStats != nil && localStats.ChangedArchive()) {
		s.notifyOnDemandSyncDone()
	}
	if localStats != nil {
		if err := localStats.S3ListingError(); err != nil {
			response.cause = errors.Join(blocked, err)
			if blocked == nil {
				response.ErrorCode = S3ListingFailedCode
				response.Error = err.Error()
			} else {
				response.Error += "; " + err.Error()
			}
		}
	}
	if errors.Is(blocked, syncpkg.ErrUnifiedRebuildAborted) {
		response.ErrorCode = "unified_rebuild_aborted"
	}
	return response
}

func remoteSyncRequestLifecycleOutcome(
	ctx context.Context, response remoteSyncResponse,
) string {
	if ctx.Err() != nil || errors.Is(response.cause, context.Canceled) ||
		errors.Is(response.cause, context.DeadlineExceeded) {
		return "canceled"
	}
	if response.Error != "" || len(response.Failures) > 0 {
		return "failed"
	}
	return "completed"
}

func logRemoteHTTPContributorsFinished(
	ctx context.Context,
	started time.Time,
	hosts int,
	stats syncpkg.SyncStats,
	err error,
) {
	outcome := remoteSyncLifecycleOutcome(ctx, err)
	if stats.Aborted && outcome == "completed" {
		outcome = "failed"
	}
	log.Printf(
		"remote sync contributors finished: hosts=%d mode=unified_rebuild duration=%s aggregate_synced=%d aggregate_total=%d aggregate_skipped=%d aggregate_failed=%d outcome=%s",
		hosts, time.Since(started).Round(time.Millisecond),
		stats.Synced, stats.TotalSessions, stats.Skipped, stats.Failed, outcome,
	)
}

func newUnifiedHTTPHostLifecycle(
	ctx context.Context,
	host config.RemoteHost,
) *remotesync.RemoteSyncLifecycle {
	var preparationStarted time.Time
	var rebuildStarted time.Time
	return &remotesync.RemoteSyncLifecycle{
		PrepareStarted: func() {
			preparationStarted = time.Now()
			log.Printf(
				"remote sync host preparation started: host=%s",
				host.Host,
			)
		},
		PrepareFinished: func(err error) {
			outcome := remoteSyncLifecycleOutcome(ctx, err)
			duration := time.Since(preparationStarted).Round(time.Millisecond)
			if err != nil && ctx.Err() == nil &&
				remotesync.IsHostUnavailable(err) {
				log.Printf(
					"remote sync host preparation finished: host=%s duration=%s outcome=skipped",
					host.Host, duration,
				)
				return
			}
			if err != nil {
				log.Printf(
					"remote sync host preparation finished: host=%s duration=%s outcome=%s error=%q",
					host.Host, duration, outcome,
					remoteSyncLifecycleError(ctx, err),
				)
				return
			}
			log.Printf(
				"remote sync host preparation finished: host=%s duration=%s outcome=%s",
				host.Host, duration, outcome,
			)
		},
		RebuildStarted: func() {
			rebuildStarted = time.Now()
			log.Printf(
				"remote sync host started: host=%s transport=%s full=true mode=unified_rebuild",
				host.Host, remoteTransportLabel(host),
			)
		},
		RebuildFinished: func(stats syncpkg.SyncStats, err error) {
			outcome := remoteSyncLifecycleOutcome(ctx, err)
			if stats.Aborted && outcome == "completed" {
				outcome = "failed"
			}
			duration := time.Since(rebuildStarted).Round(time.Millisecond)
			if err != nil {
				log.Printf(
					"remote sync host finished: host=%s transport=%s mode=unified_rebuild duration=%s sessions_synced=%d sessions_total=%d skipped=%d failed=%d outcome=%s error=%q",
					host.Host, remoteTransportLabel(host), duration, stats.Synced, stats.TotalSessions,
					stats.Skipped, stats.Failed, outcome,
					remoteSyncLifecycleError(ctx, err),
				)
				return
			}
			log.Printf(
				"remote sync host finished: host=%s transport=%s mode=unified_rebuild duration=%s sessions_synced=%d sessions_total=%d skipped=%d failed=%d outcome=%s",
				host.Host, remoteTransportLabel(host), duration, stats.Synced, stats.TotalSessions,
				stats.Skipped, stats.Failed, outcome,
			)
		},
	}
}

func remoteTransportLabel(rh config.RemoteHost) string {
	if rh.Transport == "" {
		return string(config.RemoteTransportHTTP)
	}
	return string(rh.Transport)
}

func remoteSyncTopLevelError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded.Error()
	}
	if errors.Is(err, syncpkg.ErrUnifiedRebuildAborted) {
		return syncpkg.ErrUnifiedRebuildAborted.Error()
	}
	if fileErr, ok := errors.AsType[*syncpkg.FileReadError](err); ok {
		return fileErr.Error()
	}
	if vaultErr, ok := errors.AsType[archivesource.MissingVaultError](err); ok {
		return vaultErr.Error()
	}
	if isHTTPRemoteCoordinatorError(err) {
		return remotesync.FailureSummary(err)
	}
	return "local sync failed"
}

func prepareRemoteHosts(
	ctx context.Context,
	cfg config.Config,
	version string,
	local *archivedb.DB,
	hosts []config.RemoteHost,
	fullReason remotesync.FullImportReason,
	progress func(syncpkg.Progress),
) (preparedHTTPRebuild, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	syncs := make([]remotesync.RemoteSync, 0, len(hosts))
	for _, host := range hosts {
		source, err := remotesource.For(host, remotesource.Options{
			Version: version, DataDir: cfg.DataDir,
		})
		if err != nil {
			return nil, &remotesync.HostError{Host: host.Host, Operation: "configure", Err: err}
		}
		syncs = append(syncs, remotesync.RemoteSync{
			Host:                    host.Host,
			Source:                  source,
			Full:                    true,
			FullReason:              fullReason,
			DataDir:                 cfg.DataDir,
			DB:                      local,
			BlockedResultCategories: cfg.ResultContentBlockedCategories,
			Progress:                progress,
			Lifecycle:               newUnifiedHTTPHostLifecycle(ctx, host),
		})
	}
	return prepareHTTPRebuild(ctx, syncs)
}

func httpCoordinatorFailure(
	hosts []config.RemoteHost,
	err error,
) (remoteSyncFailure, bool) {
	if _, ok := errors.AsType[*remotesync.PendingCleanupError](err); ok {
		return remoteSyncFailure{}, false
	}
	primary := primaryRemoteCoordinatorError(err)
	var hostName string
	summaryErr := primary
	if contributorErr, ok := errors.AsType[*syncpkg.RebuildContributorError](primary); ok {
		hostName = contributorErr.Contributor
		summaryErr = contributorErr.Err
	} else {
		if hostErr, ok := errors.AsType[*remotesync.HostError](primary); ok {
			hostName = hostErr.Host
		}
	}
	for _, host := range hosts {
		if host.Host == hostName {
			return remoteSyncFailure{
				Host: remoteSyncFailureHost(host),
				Err:  remotesync.FailureSummary(summaryErr),
			}, true
		}
	}
	return remoteSyncFailure{}, false
}

func primaryRemoteCoordinatorError(err error) error {
	for err != nil {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			var first error
			for _, child := range joined.Unwrap() {
				if child != nil {
					first = child
					break
				}
			}
			if first == nil {
				return err
			}
			err = first
			continue
		}
		{
			_, hasErrCase0 := errors.AsType[*syncpkg.RebuildContributorError](err)
			_, hasErrCase1 := errors.AsType[*remotesync.HostError](err)
			switch {
			case hasErrCase0, hasErrCase1:
				return err
			}
		}
		unwrapped := errors.Unwrap(err)
		if unwrapped == nil {
			return err
		}
		err = unwrapped
	}
	return nil
}

func isHTTPRemoteCoordinatorError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*remotesync.PendingCleanupError](err); ok {
		return true
	}
	primary := primaryRemoteCoordinatorError(err)
	if _, ok := errors.AsType[*syncpkg.RebuildContributorError](primary); ok {
		return true
	}
	_, hasHost := errors.AsType[*remotesync.HostError](primary)
	return hasHost
}

type httpCleanupRetrier interface {
	RetryCleanup() error
}

// runRemoteSyncHosts runs while the caller owns the HTTP cleanup registry.
// Retryable cleanup errors return immediately so that owner can retain them.
func (s *Server) runRemoteSyncHosts(
	ctx context.Context,
	local *archivedb.DB,
	engine *syncpkg.Engine,
	hosts []config.RemoteHost,
	full bool,
	progress func(syncpkg.Progress),
	skipUnavailable bool,
) ([]remoteSyncFailure, remotesync.SyncStats, error) {
	ingestionCfg := s.ingestionConfig()
	failures := make([]remoteSyncFailure, 0)
	var totals remotesync.SyncStats
	for _, rh := range hosts {
		started := time.Now()
		log.Printf(
			"remote sync host started: host=%s transport=%s full=%t",
			rh.Host, remoteTransportLabel(rh), full,
		)
		// Share the scheduled pull's write discipline. Each host owns
		// its own turn so an acquisition failure stays local to that host.
		stats, err := runRemoteHostSync(
			syncpkg.WithWriteTurn(engine.WithRemoteSignals(ctx), engine.HoldExclusiveCtx),
			ingestionCfg, s.version.Version, local, rh, full, progress,
		)
		totals.SessionsSynced += stats.SessionsSynced
		totals.SessionsTotal += stats.SessionsTotal
		totals.Skipped += stats.Skipped
		totals.Failed += stats.Failed
		unavailable := err != nil && skipUnavailable &&
			ctx.Err() == nil && remotesync.IsHostUnavailable(err)
		if unavailable {
			log.Printf(
				"remote sync host finished: host=%s transport=%s duration=%s sessions_synced=%d sessions_total=%d skipped=%d failed=%d outcome=skipped",
				rh.Host, remoteTransportLabel(rh), time.Since(started).Round(time.Millisecond),
				stats.SessionsSynced, stats.SessionsTotal, stats.Skipped,
				stats.Failed,
			)
			log.Printf(
				"remote sync %s skipped: host is offline", rh.Host,
			)
			if progress != nil {
				progress(syncpkg.Progress{
					Detail: "Skipped offline remote host " + rh.Host,
				})
			}
			continue
		}
		outcome := remoteSyncLifecycleOutcome(ctx, err)
		if err != nil {
			log.Printf(
				"remote sync host finished: host=%s transport=%s duration=%s sessions_synced=%d sessions_total=%d skipped=%d failed=%d outcome=%s error=%q",
				rh.Host, remoteTransportLabel(rh), time.Since(started).Round(time.Millisecond),
				stats.SessionsSynced, stats.SessionsTotal, stats.Skipped,
				stats.Failed, outcome, remoteSyncLifecycleError(ctx, err),
			)
		} else {
			log.Printf(
				"remote sync host finished: host=%s transport=%s duration=%s sessions_synced=%d sessions_total=%d skipped=%d failed=%d outcome=%s",
				rh.Host, remoteTransportLabel(rh), time.Since(started).Round(time.Millisecond),
				stats.SessionsSynced, stats.SessionsTotal, stats.Skipped,
				stats.Failed, outcome,
			)
		}
		if err != nil {
			if pending, ok := errors.AsType[*remotesync.PendingCleanupError](err); ok {
				return failures, totals, pending
			}
			// The raw error can embed the remote URL and response bodies,
			// so the lifecycle log and API response both use a sanitized
			// summary.
			log.Printf(
				"remote sync %s failed: error=%q",
				rh.Host, remoteSyncLifecycleError(ctx, err),
			)
			if _, ok := errors.AsType[interface {
				error
				httpCleanupRetrier
			}](err); ok {
				return failures, totals, &remotesync.HostError{
					Host: rh.Host, Operation: "sync", Err: err,
				}
			}
			failures = append(failures, remoteSyncFailure{
				Host: remoteSyncFailureHost(rh),
				Err:  remotesync.FailureSummary(err),
			})
		}
	}
	return failures, totals, nil
}

func remoteSyncLifecycleOutcome(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	if err != nil {
		return "failed"
	}
	return "completed"
}

func remoteSyncLifecycleError(
	ctx context.Context, err error,
) string {
	if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
		return context.Canceled.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		ctx.Err() == context.DeadlineExceeded {
		return context.DeadlineExceeded.Error()
	}
	return remotesync.FailureSummary(err)
}

func remoteSyncFailureHost(rh config.RemoteHost) config.RemoteHost {
	return config.RemoteHost{Host: rh.Host}
}

func (s *Server) emitRemoteSyncChanged(stats remotesync.SyncStats) {
	if s.broadcaster == nil || stats.SessionsSynced == 0 {
		return
	}
	s.broadcaster.Emit("sessions")
}

func (s *Server) sessionSyncService(ctx context.Context) service.SessionService {
	if s.engine == nil {
		if local, ok := s.db.(*archivedb.DB); ok {
			var opts []service.DirectBackendOption
			if s.collectionOff() {
				// A server that doesn't collect indexes only sessions it
				// already holds, as before lookups could index new ones.
				opts = append(opts, service.WithoutUnindexedSync())
			}
			return service.NewDirectBackend(
				local, s.syncEngineForLocal(ctx, local), opts...,
			)
		}
	}
	return s.sessions
}

func (s *Server) humaSyncSession(
	ctx context.Context,
	in *sessionSyncInput,
) (*jsonOutput[*service.SessionDetail], error) {
	if err := s.requireSourceSync(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, nil
		}
		return nil, err
	}
	if (in.Body.Path == "" && in.Body.ID == "") ||
		(in.Body.Path != "" && in.Body.ID != "") {
		return nil, apiError(http.StatusBadRequest, "exactly one of 'path' or 'id' is required")
	}
	if in.Body.Subagents && in.Body.ID == "" {
		return nil, apiError(http.StatusBadRequest, "'subagents' requires 'id'")
	}
	if err := service.ValidateUsageRefresh(in.Body); err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	if local, ok := s.db.(*archivedb.DB); ok && local.NeedsResync() {
		return nil, huma.ErrorWithHeaders(
			apiError(http.StatusConflict,
				"archive is stale; wait for the rebuild or run 'agentsview source sync --full' before syncing this session"),
			http.Header{ResyncRequiredHeader: []string{"true"}},
		)
	}
	if in.Body.UsageRefresh && s.engine != nil && !s.engine.StartupReconciled() {
		return nil, apiError(http.StatusConflict,
			"startup ingestion is incomplete; wait for scheduled ingestion or run 'agentsview source sync'")
	}
	detail, err := s.sessionSyncService(ctx).Sync(ctx, in.Body)
	if err != nil {
		if errors.Is(err, service.ErrInvalidUsageRefresh) {
			return nil, apiError(http.StatusBadRequest, err.Error())
		}
		if errors.Is(err, context.Canceled) {
			return nil, nil
		}
		if handled := handleHumaContextError(err); handled != nil {
			return nil, handled
		}
		if handled := handleHumaReadOnly(err); handled != nil {
			return nil, handled
		}
		if in.Body.UsageRefresh && errors.Is(err, syncpkg.ErrSessionRefreshNotStarted) {
			return nil, apiErrorWithCode(http.StatusConflict, service.SessionRefreshNotStartedCode, err.Error())
		}
		if errors.Is(err, db.ErrSessionExcluded) ||
			errors.Is(err, db.ErrSessionTrashed) ||
			errors.Is(err, service.ErrSessionNotFound) ||
			errors.Is(err, syncpkg.ErrSourceFileNotFound) {
			return nil, apiErrorWithCode(http.StatusConflict, service.SessionNotFoundCode, err.Error())
		}
		if in.Body.Path != "" && errors.Is(err, fs.ErrPermission) {
			return nil, apiError(http.StatusConflict, err.Error())
		}
		if errors.Is(err, syncpkg.ErrSyncInProgress) || errors.Is(err, syncpkg.ErrRemoteSessionSync) {
			return nil, apiError(http.StatusConflict, err.Error())
		}
		return nil, apiError(http.StatusInternalServerError, err.Error())
	}
	s.notifyOnDemandSyncDone()
	return &jsonOutput[*service.SessionDetail]{Body: detail}, nil
}
