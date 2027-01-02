package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	gosync "sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

// pushProgressStreamInterval bounds how often a push handler forwards progress
// reports onto its SSE stream: the session loop reports per session, which
// would otherwise emit one event per row. A package var so tests can shrink it.
var pushProgressStreamInterval = 200 * time.Millisecond

// newPushProgressStreamSender wraps send so it forwards at most one progress
// report per pushProgressStreamInterval.
func newPushProgressStreamSender[P any](send func(P)) func(P) {
	var last time.Time
	return func(p P) {
		if time.Since(last) < pushProgressStreamInterval {
			return
		}
		last = time.Now()
		send(p)
	}
}

// registerPushRoutes exposes one daemon-delegated push route per registered
// replica: /api/v1/push/<replica name>. A server built without backends has no
// push routes.
func (s *Server) registerPushRoutes() {
	group := huma.NewGroup(s.api, "/api/v1/push")
	configureRouteGroup(group, "Push")

	for _, replica := range s.replicas {
		s.stream(group, http.MethodPost, "/"+replica.Name(),
			"Push to "+replica.DisplayName(),
			s.replicaPushHandler(replica), streamJSONResponse(),
		)
	}
}

// runPushStream executes run once and writes its outcome to the client: SSE
// progress/done/error events when the request negotiated an event stream
// (the CLI's daemon-delegated push renders these live), a single JSON body
// otherwise. run receives two senders, both nil in JSON mode: progress, a
// throttled sender to thread into the push, and phase, an unthrottled sender
// for the waiting and rebuilt reports a client must not miss. The
// daemon-side debug.log progress logger is composed by the caller. An error
// body carries push_started, so a watch client can keep a --full request
// that no push started.
func runPushStream(
	hctx huma.Context,
	run func(progress, phase func(storage.PushProgress)) (storage.PushResult, error),
) {
	if strings.Contains(hctx.Header("Accept"), "text/event-stream") {
		if sse, ok := newHumaSSEStream(hctx); ok {
			send := newPushProgressStreamSender(func(p storage.PushProgress) {
				sse.SendJSON("progress", p)
			})
			result, err := run(send, func(p storage.PushProgress) {
				sse.SendJSON("progress", p)
			})
			if err != nil {
				sse.SendJSON("error", pushErrorBody(err.Error(), err))
				return
			}
			sse.SendJSON("done", result)
			return
		}
	}
	result, err := run(nil, nil)
	if err != nil {
		if errors.Is(err, db.ErrWriterClosed) {
			server, ok := hctx.Context().Value(ctxKeyHumaServer).(*Server)
			response := writerClosedResponse(hctx.AppendHeader, ok && server.archiveStale())
			writeHumaJSON(hctx, response.Status, pushErrorBody(response.Message, err))
			return
		}
		writeHumaJSON(hctx, http.StatusInternalServerError,
			pushErrorBody(err.Error(), err))
		return
	}
	writeHumaJSON(hctx, http.StatusOK, result)
}

// pushErrorResponse is the error body of a push route.
type pushErrorResponse struct {
	Error string `json:"error"`
	// PushStarted is false when the client should ask for --full again: the
	// push failed before it recorded a full push the replica could resume, and
	// the request did not rebuild the archive, which makes every replica push
	// in full on its own.
	PushStarted bool `json:"push_started"`
	// DataVersionTooNew is populated when the archive or target database
	// requires a newer agentsview binary than the running daemon.
	DataVersionTooNew *pushDataVersionTooNew `json:"data_version_too_new,omitempty"`
}

type pushDataVersionTooNew struct {
	DatabaseVersion int `json:"database_version"`
	BinaryVersion   int `json:"binary_version"`
}

func pushErrorBody(message string, err error) pushErrorResponse {
	_, notStarted := errors.AsType[storage.PushNotStartedError](err)
	_, rebuilt := errors.AsType[archiveRebuiltError](err)
	resp := pushErrorResponse{Error: message, PushStarted: !notStarted || rebuilt}
	if tooNew, ok := errors.AsType[*db.DataVersionTooNewError](err); ok {
		resp.DataVersionTooNew = &pushDataVersionTooNew{
			DatabaseVersion: tooNew.DatabaseVersion,
			BinaryVersion:   tooNew.BinaryVersion,
		}
	}
	return resp
}

// logPushPhase logs a daemon push that has to wait for another push.
func logPushPhase(name, phase string) {
	if phase == storage.PushPhaseWaiting {
		log.Printf("%s push: waiting for another push to finish", name)
	}
}

// composePushProgress fans one progress report out to each non-nil callback.
func composePushProgress(fns ...func(storage.PushProgress)) func(storage.PushProgress) {
	return func(p storage.PushProgress) {
		for _, fn := range fns {
			if fn != nil {
				fn(p)
			}
		}
	}
}

type daemonPushInput struct {
	Body daemonPushRequest
}

type daemonPushRequest struct {
	Full            bool     `json:"full"`
	NoSourceSync    bool     `json:"no_source_sync,omitzero" doc:"Copy committed archive changes without scanning source files. Full pushes and stale archives still synchronise sources."`
	Projects        []string `json:"projects,omitempty"`
	ExcludeProjects []string `json:"exclude_projects,omitempty"`
	// Replica is the remote target a replica push writes to. Omitted, the
	// daemon pushes to its own default configured target for that backend.
	Replica *daemonReplicaTarget `json:"replica,omitempty"`
	// SyncStateTarget and MigrateLegacySyncState scope the archive-side push
	// watermarks; see storage.ReplicaTargetRef.
	SyncStateTarget        string `json:"sync_state_target,omitempty"`
	MigrateLegacySyncState bool   `json:"migrate_legacy_sync_state,omitzero"`
	// NoVectors carries the CLI --no-vectors flag, which has no daemon-side
	// flag of its own, into the push handler's vector-source gate.
	NoVectors bool `json:"no_vectors,omitzero"`
	// ScopeVectorsToChangedSessions is set by change-triggered watch
	// pushes so the vector phase reads state only for the changed
	// relational sessions (see storage.PushOptions).
	ScopeVectorsToChangedSessions bool `json:"scope_vectors_to_changed_sessions,omitzero"`
	// LastReconciledVectorGeneration travels with a scoped push so this
	// request's fresh pusher can promote to generation-wide when the active
	// generation id has changed (see storage.PushOptions).
	LastReconciledVectorGeneration int64                       `json:"last_reconciled_vector_generation,omitzero"`
	WatchBatch                     *filewatch.WatchBatch       `json:"watch_batch,omitempty"`
	WatchRecovery                  *syncpkg.WatchRecoveryScope `json:"watch_recovery,omitempty"`
}

// daemonReplicaTarget is the wire shape of a delegated push's remote target.
// push_vectors is optional: omitted means the target accepts the vector
// phase, matching the config default, and an explicit false opts out.
type daemonReplicaTarget struct {
	URL           string `json:"url"`
	Schema        string `json:"schema,omitempty"`
	MachineName   string `json:"machine_name"`
	AllowInsecure bool   `json:"allow_insecure,omitzero"`
	PushVectors   *bool  `json:"push_vectors,omitempty"`
	// PushBatchSize is the ClickHouse sessions-per-batch setting; zero or
	// omitted selects the push default.
	PushBatchSize int `json:"push_batch_size,omitzero"`
}

func (t daemonReplicaTarget) target() storage.ReplicaTarget {
	return storage.ReplicaTarget{
		URL:           t.URL,
		Schema:        t.Schema,
		MachineName:   t.MachineName,
		AllowInsecure: t.AllowInsecure,
		PushVectors:   t.PushVectors == nil || *t.PushVectors,
		PushBatchSize: t.PushBatchSize,
	}
}

// WithVectorPushSource wires the local vectors.db push source used by the
// daemon's replica push handlers. Nil (the default) leaves the vector push
// phase disabled; a live source can also skip export while vectors are off.
func WithVectorPushSource(src storage.VectorPushSource) Option {
	return func(s *Server) { s.vectorPushSource = src }
}

// WithReplicas registers the remote replica backends the daemon can push to.
// Each gets a /api/v1/push/<name> route.
func WithReplicas(replicas ...storage.Replica) Option {
	return func(s *Server) { s.replicas = append(s.replicas, replicas...) }
}

func (s *Server) localPushTarget(ctx context.Context) (*archivedb.DB, error) {
	if err := s.requireSourceSync(ctx); err != nil {
		return nil, err
	}
	local, ok := s.db.(*archivedb.DB)
	if !ok {
		return nil, apiError(
			http.StatusNotImplemented,
			"not available in remote mode",
		)
	}
	return local, nil
}

// replicaPushVectorSource returns the vector push source to attach for this
// push, or nil when the phase is gated off: no source is wired, the target
// opts out via push_vectors=false, or the caller passed
// --no-vectors. A nil source leaves the pusher's vector phase skipped.
func (s *Server) replicaPushVectorSource(
	target storage.ReplicaTarget, noVectors bool,
) storage.VectorPushSource {
	if s.vectorPushSource == nil || !target.PushVectors || noVectors {
		return nil
	}
	return s.vectorPushSource
}

// replicaPushTarget resolves the target a replica push writes to: the one in
// the request, else the daemon's own default configured target. Project filters
// in the request replace the ones configured for that target, as the CLI's
// flags do; for ClickHouse, blank-only filter entries are ignored to match
// ClickHouse's direct push normalization while preserving PostgreSQL's literal
// empty-project filter behavior.
func (s *Server) replicaPushTarget(
	replica storage.Replica, req daemonPushRequest,
) (storage.ConfiguredReplica, error) {
	reqProjects := normalizeReplicaProjectFilters(replica, req.Projects)
	reqExclude := normalizeReplicaProjectFilters(replica, req.ExcludeProjects)
	requested := storage.ConfiguredReplica{
		Projects: reqProjects, ExcludeProjects: reqExclude,
	}
	if req.Replica != nil {
		requested.Target = req.Replica.target()
		return requested, nil
	}
	configured, err := storage.DefaultTarget(replica, s.cfg)
	if err != nil {
		return storage.ConfiguredReplica{}, err
	}
	if len(reqProjects) > 0 || len(reqExclude) > 0 {
		configured.Projects, configured.ExcludeProjects = reqProjects, reqExclude
	}
	return configured, nil
}

func normalizeReplicaProjectFilters(replica storage.Replica, values []string) []string {
	if replica.Name() == "clickhouse" {
		return nonBlankFilterValues(values)
	}
	return values
}

func nonBlankFilterValues(values []string) []string {
	var out []string
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func (req daemonPushRequest) validateArchiveCopyScope() error {
	if req.NoSourceSync && (req.WatchBatch != nil || req.WatchRecovery != nil) {
		return errors.New("no_source_sync cannot be combined with a watch scope")
	}
	return nil
}

func validatePushWatchScope(
	ctx context.Context, req daemonPushRequest, cfg config.Config,
) error {
	if err := req.validateArchiveCopyScope(); err != nil {
		return err
	}
	if req.WatchBatch == nil {
		if req.WatchRecovery != nil {
			return errors.New("watch recovery requires a watch batch")
		}
		return nil
	}
	if err := syncpkg.ValidateWatchBatch(*req.WatchBatch, req.WatchRecovery); err != nil {
		return err
	}
	roots, err := pushWatchScopeRoots(ctx, cfg)
	if err != nil {
		return err
	}
	validate := func(kind, path string) error {
		if path == "" {
			return nil
		}
		if unsafeWindowsWatchPath(path) || !watchPathWithinRoots(path, roots) {
			return fmt.Errorf("%s %q is outside configured provider roots", kind, path)
		}
		return nil
	}
	for _, path := range req.WatchBatch.Paths {
		if err := validate("watch path", path); err != nil {
			return err
		}
	}
	for _, root := range req.WatchBatch.ReconcileRoots {
		if err := validate("watch reconciliation root", root); err != nil {
			return err
		}
	}
	for _, rename := range req.WatchBatch.Renames {
		if err := validate("watch rename path", rename.Path); err != nil {
			return err
		}
		if err := validate("watch rename root", rename.Root); err != nil {
			return err
		}
	}
	if req.WatchRecovery != nil {
		for _, root := range req.WatchRecovery.AvailableRoots {
			if err := validate("watch recovery root", root); err != nil {
				return err
			}
		}
		for _, root := range req.WatchRecovery.DeferredRoots {
			if err := validate("watch recovery root", root); err != nil {
				return err
			}
		}
	}
	return nil
}

func pushWatchScopeRoots(
	ctx context.Context, cfg config.Config,
) ([]string, error) {
	seen := make(map[string]struct{})
	var roots []string
	add := func(root string) {
		if root == "" || unsafeWindowsWatchPath(root) {
			return
		}
		root = filepath.Clean(root)
		if _, ok := seen[root]; ok {
			return
		}
		seen[root] = struct{}{}
		roots = append(roots, root)
	}
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		agent := factory.Definition().Type
		configured := cfg.ResolveDirs(agent)
		if len(configured) == 0 {
			continue
		}
		for _, root := range configured {
			add(root)
		}
		provider := factory.NewProvider(parser.ProviderConfig{
			Roots: configured,
		})
		planned, err := parser.ResolveWatchRoots(ctx, provider)
		if err != nil {
			return nil, fmt.Errorf("resolve %s watch roots: %w", agent, err)
		}
		for _, root := range planned {
			add(root.Path)
		}
	}
	return roots, nil
}

func unsafeWindowsWatchPath(path string) bool {
	slash := strings.ReplaceAll(strings.TrimSpace(path), `\`, "/")
	lower := strings.ToLower(slash)
	return strings.HasPrefix(slash, "//") ||
		strings.HasPrefix(lower, "/device/") ||
		strings.HasPrefix(lower, "/??/")
}

func watchPathWithinRoots(path string, roots []string) bool {
	path, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	for _, root := range roots {
		root, err := filepath.Abs(filepath.Clean(root))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// pushTurn lets one daemon push run at a time. Without it, two pushes to the
// same destination could overlap: the slower one could write an older copy of
// a session after the newer one recorded its cutoff, and later incremental
// pushes would skip that session. The zero value is ready to use.
type pushTurn struct {
	once gosync.Once
	turn chan struct{}
}

// take waits for this push's turn and returns the func that ends it. It calls
// onWait, when set, if the push must wait for another push. It returns ctx's
// error if ctx ends first.
func (p *pushTurn) take(ctx context.Context, onWait func()) (func(), error) {
	p.once.Do(func() { p.turn = make(chan struct{}, 1) })
	end := func() { <-p.turn }
	select {
	case p.turn <- struct{}{}:
		return end, nil
	default:
	}
	if onWait != nil {
		onWait()
	}
	select {
	case p.turn <- struct{}{}:
		return end, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pushSyncScope struct {
	full         bool
	noSourceSync bool
	batch        *filewatch.WatchBatch
	recovery     *syncpkg.WatchRecoveryScope
}

// syncThenRunForPush brings the local archive current and then runs the push
// work. The push runs after the sync, not under its lock: watcher and periodic
// syncs keep writing the archive while a long push copies it, and each push
// takes its cutoff under the archive write lock so later pushes pick those
// writes up. Pushes take turns (see pushTurn), and a push takes its turn
// before its own sync, so its archive rebuild never replaces the archive
// while another push reads it. onPhase, when set, is called with
// storage.PushPhaseWaiting if the push must wait for its turn, and with
// storage.PushPhaseRebuilt as soon as its sync has rebuilt the archive.
// Every replica pushes in full after a rebuild, so a client whose stream drops
// after that report need not ask for --full again. Before the work it
// waits for any running sync and flushes deferred signal recomputes, so the
// push copies settled sessions.
// connect, when set, runs once the push has its turn and before its sync, so
// an unreachable replica fails before discovery and the file scan, and a push
// waiting for its turn holds no replica connection.
// An error from before work runs is a storage.PushNotStartedError.
//
// Full and stale-archive pushes are archive-scale: with the worker-backed
// resync runner wired they route the rebuild through the worker (matching
// /api/v1/resync and the pre-session-sync resync) instead of running an
// in-process resync in the long-lived daemon. A validated batch on a current
// archive applies only its bounded changed scope. Archive notifications copy
// committed rows without scanning sources. Other requests without a batch
// run a normal sync. Without a runner (tests, remote-mode-less setups), full
// and stale cases keep the in-process resync.
func (s *Server) syncThenRunForPush(
	ctx context.Context,
	engine *syncpkg.Engine,
	local *archivedb.DB,
	scope pushSyncScope,
	connect func(context.Context) error,
	onPhase func(phase string),
	work func(forceFull bool) error,
) error {
	if onPhase == nil {
		onPhase = func(string) {}
	}
	endTurn, err := s.pushTurn.take(ctx, func() { onPhase(storage.PushPhaseWaiting) })
	if err != nil {
		return storage.PushNotStartedError{Err: err}
	}
	defer endTurn()
	if connect != nil {
		if err := connect(ctx); err != nil {
			return storage.PushNotStartedError{Err: err}
		}
	}
	startDatabaseID, err := local.GetDatabaseID(ctx)
	if err != nil {
		return storage.PushNotStartedError{Err: err}
	}
	forceFull, incomplete, err := s.syncForPush(ctx, engine, local, scope)
	rebuilt, idErr := archiveRebuiltSince(ctx, local, startDatabaseID)
	if idErr != nil {
		return storage.PushNotStartedError{Err: errors.Join(err, idErr)}
	}
	if rebuilt {
		onPhase(storage.PushPhaseRebuilt)
	}
	// Attachment retries do not prevent copying a current local archive.
	// Keep local sync and rebuild failures fatal.
	if _, pending := errors.AsType[archivesource.DrainError](err); pending && ctx.Err() == nil && !local.NeedsResync() {
		incomplete = errors.Join(incomplete, err)
		err = nil
	}
	if err == nil {
		err = local.RestoreClaudeFastPricing(ctx)
	}
	if err == nil {
		err = engine.SettleForPush(ctx)
	}
	if err != nil {
		return markArchiveRebuilt(ctx, local, startDatabaseID, storage.PushNotStartedError{Err: err})
	}
	pushErr := markArchiveRebuilt(ctx, local, startDatabaseID, work(forceFull))
	if incomplete == nil {
		return pushErr
	}
	if pushErr != nil {
		return errors.Join(incomplete, pushErr)
	}
	log.Printf("local ingestion warning during archive push: %v", incomplete)
	return nil
}

// archiveRebuiltError marks a push error from a request that rebuilt the
// archive. Every replica pushes in full after a rebuild, so the client need
// not ask for --full again; asking would rebuild the archive on every retry.
type archiveRebuiltError struct{ err error }

func (e archiveRebuiltError) Error() string { return e.err.Error() }
func (e archiveRebuiltError) Unwrap() error { return e.err }

// markArchiveRebuilt marks err when the archive's database ID changed since
// startDatabaseID, which a rebuild does.
func markArchiveRebuilt(
	ctx context.Context, local *archivedb.DB, startDatabaseID string, err error,
) error {
	if err == nil {
		return nil
	}
	rebuilt, idErr := archiveRebuiltSince(ctx, local, startDatabaseID)
	if idErr != nil {
		return errors.Join(err, idErr)
	}
	if rebuilt {
		return archiveRebuiltError{err}
	}
	return err
}

// archiveRebuiltSince reports whether the archive's database ID changed since
// startDatabaseID, which a rebuild does. It reads the ID after ctx ends too,
// so a canceled push still learns whether it rebuilt the archive.
func archiveRebuiltSince(
	ctx context.Context, local *archivedb.DB, startDatabaseID string,
) (bool, error) {
	id, err := local.GetDatabaseID(context.WithoutCancel(ctx))
	if err != nil {
		return false, fmt.Errorf("reading archive database id: %w", err)
	}
	return id != startDatabaseID, nil
}

// syncForPush runs the sync a push needs and reports whether the push must
// resend every session. incomplete is set when some sources failed but the
// archive is still current, so the push may copy it.
func (s *Server) syncForPush(
	ctx context.Context,
	engine *syncpkg.Engine,
	local *archivedb.DB,
	scope pushSyncScope,
) (forceFull bool, incomplete, err error) {
	if scope.noSourceSync && !scope.full && !local.NeedsResync() {
		return false, nil, nil
	}
	if scope.batch != nil && !scope.full && !local.NeedsResync() {
		stats, err := engine.SyncWatchBatchThenRun(
			ctx, *scope.batch, scope.recovery, func() error { return nil },
		)
		if err == nil {
			err = requireProcessingComplete(stats)
		}
		return false, nil, err
	}
	if s.localResyncRunner == nil || (!scope.full && !local.NeedsResync()) {
		currentArchive := !scope.full && !local.NeedsResync()
		stats, err := engine.SyncThenRun(ctx, scope.full, nil,
			func(f bool) error {
				forceFull = f
				return nil
			})
		if err != nil {
			return forceFull, nil, err
		}
		if stats.ProcessingComplete() {
			_, err = s.finishLocalSync(ctx, engine, stats, nil, true)
			return forceFull, nil, err
		}
		// Local sync owns retries for failed sources. An unscoped push must
		// still report its own outcome, so the client does not repeat a
		// completed copy or lose row-level errors from its result.
		incomplete := requireProcessingComplete(stats)
		if !currentArchive || local.NeedsResync() {
			return false, nil, incomplete
		}
		return false, incomplete, nil
	}
	stats, err := s.runResyncWithFallback(ctx, engine, nil)
	// /resync accepts an installed rebuild that still has deferred forks.
	// A push must not publish them or their copied parent usage. Check this
	// before any drain error, and do not wrap that error: the caller
	// tolerates attachment failures it can find in the chain.
	if stats.Deferred > 0 && ctx.Err() == nil {
		if err != nil {
			log.Printf("push resync: %v", err)
		}
		return true, nil, requireProcessingComplete(stats)
	}
	if err != nil {
		return true, nil, err
	}
	return true, nil, ctx.Err()
}

// replicaPushHandler builds the daemon-delegated push handler for one
// replica backend. The handler validates the request before the stream body
// flushes a 200, brings the archive current, then runs the backend's pusher
// against the daemon's archive while local sync keeps running.
func (s *Server) replicaPushHandler(
	replica storage.Replica,
) func(context.Context, *daemonPushInput) (*huma.StreamResponse, error) {
	return func(
		ctx context.Context, in *daemonPushInput,
	) (*huma.StreamResponse, error) {
		return s.humaReplicaPush(ctx, replica, in)
	}
}

func (s *Server) humaReplicaPush(
	ctx context.Context,
	replica storage.Replica,
	in *daemonPushInput,
) (*huma.StreamResponse, error) {
	name := replica.Name()
	if err := storage.ValidateProjectFilters(
		normalizeReplicaProjectFilters(replica, in.Body.Projects),
		normalizeReplicaProjectFilters(replica, in.Body.ExcludeProjects),
	); err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	local, err := s.localPushTarget(ctx)
	if err != nil {
		return nil, err
	}
	// Reject before the stream body flushes a 200: SSE clients (the daemon
	// CLI always negotiates SSE) must see the 503 + Retry-After, not a
	// generic error event.
	if local.WriterClosed() {
		return nil, writerClosedError(s.archiveStale())
	}
	configured, err := s.replicaPushTarget(replica, in.Body)
	if err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}
	target := configured.Target
	if target.URL == "" {
		return nil, apiError(http.StatusBadRequest, name+" push: url not configured")
	}
	// Reject a target the backend would refuse before the stream flushes a
	// 200 and before the local sync pass runs.
	if err := replica.ValidateTarget(target); err != nil {
		return nil, apiError(http.StatusBadRequest, name+" push: "+err.Error())
	}
	if err := validatePushWatchScope(ctx, in.Body, s.ingestionConfig()); err != nil {
		return nil, apiError(http.StatusBadRequest, err.Error())
	}

	engine := s.syncEngineForLocal(ctx, local)
	vectorSource := s.replicaPushVectorSource(target, in.Body.NoVectors)
	body := in.Body
	syncStateTarget, migrateLegacy := body.SyncStateTarget, body.MigrateLegacySyncState
	if body.Replica == nil && syncStateTarget == "" {
		// Share the watermarks with the CLI's pushes to the same target.
		syncStateTarget, migrateLegacy = configured.SyncStateTarget(), configured.MigrateLegacySyncState()
	}
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		runPushStream(hctx, func(
			streamProgress, streamPhase func(storage.PushProgress),
		) (storage.PushResult, error) {
			onProgress := composePushProgress(
				archivepush.NewProgressLogger(name), streamProgress,
			)
			reportPhase := func(phase string) {
				logPushPhase(name, phase)
				if streamPhase != nil {
					streamPhase(storage.PushProgress{Phase: phase})
				}
			}
			pushCtx := db.WithWriterWaitNotice(ctx, func() {
				reportPhase(storage.PushPhaseWaitingForSync)
			})
			session := &archivepush.ReplicaSession{
				Connect: func(c context.Context) (storage.Pusher, error) {
					return replica.NewPusher(c, target, local, storage.PusherOptions{
						Projects:               configured.Projects,
						ExcludeProjects:        configured.ExcludeProjects,
						SyncStateTarget:        syncStateTarget,
						MigrateLegacySyncState: migrateLegacy,
						VectorSource:           vectorSource,
					})
				},
				EnsurePricing: func(c context.Context) error {
					return s.ensurePricing(c, local)
				},
			}
			if storage.StoresFriction(replica) {
				session.FrictionReview = engine
			}
			var stage archivepush.Stage
			session.OnStage = func(s archivepush.Stage) func() {
				stage = s
				return nil
			}
			defer session.Close()
			var result storage.PushResult
			// The push reuses the connection session.Open makes.
			err := s.syncThenRunForPush(pushCtx, engine, local, pushSyncScope{
				full: body.Full, noSourceSync: body.NoSourceSync,
				batch: body.WatchBatch, recovery: body.WatchRecovery,
			}, session.Open, reportPhase, func(forceFull bool) error {
				var err error
				result, err = session.Push(pushCtx, storage.PushOptions{
					Full:             forceFull,
					RewriteUnchanged: body.Full,
					// Only a push for a change the watcher saw carries a
					// batch or a copy-only request; its startup and
					// interval pushes do not.
					SkipIfUnchanged: body.WatchBatch != nil || body.NoSourceSync,
					ScopeVectorsToChangedSessions: body.
						ScopeVectorsToChangedSessions,
					LastReconciledVectorGeneration: body.
						LastReconciledVectorGeneration,
				}, onProgress)
				// The replica records a full push only once the copy starts.
				if err != nil && stage != archivepush.StagePush {
					return storage.PushNotStartedError{Err: err}
				}
				return err
			})
			return result, err
		})
	}}, nil
}
