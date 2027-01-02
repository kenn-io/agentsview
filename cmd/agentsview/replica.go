package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/storage"
)

// ReplicaPushConfig includes the `<backend> push` flags and the watch loop's
// internal publication options.
type ReplicaPushConfig struct {
	NoSourceSync    bool
	Full            bool
	AllTargets      bool
	ProjectsFlag    string
	ExcludeProjects string
	AllProjects     bool
	Watch           bool
	NoStartDaemon   bool
	Debounce        time.Duration
	Interval        time.Duration
	NoVectors       bool
	// Embed builds pending embeddings in this process before each push
	// (pg push --embed). It requires the local archive writer.
	Embed bool
	// Health records each watch push's outcome for `<backend> status
	// --max-stale`. It is set internally for the watcher holding the watch
	// lock; it has no CLI flag.
	Health *replicaWatchHealth
	// OnPushSuccess refreshes serve-side capabilities after a watch push. It
	// is set only by the combined PG serve/watch owner.
	OnPushSuccess func(context.Context)
	// ScopeVectorsToChangedSessions is set internally by the watch
	// loop for change-triggered pushes; it has no CLI flag.
	ScopeVectorsToChangedSessions bool
	// LastReconciledVectorGeneration is set internally by the watch
	// loop so a scoped push can promote to generation-wide when the
	// active generation id has changed; it has no CLI flag.
	LastReconciledVectorGeneration int64
	// LifecycleWake carries nonblocking SessionStart notifications from the
	// process runtime owner into the existing debounced push loop.
	LifecycleWake <-chan struct{}
}

type ReplicaStatusConfig struct {
	AllTargets      bool
	ProjectsFlag    string
	ExcludeProjects string
	AllProjects     bool
	// MaxStale fails the status when the push watcher has stalled for
	// longer than this. Zero disables the check.
	MaxStale time.Duration
}

// replicaServeExtras is implemented by a replica registered in
// replicaBackends that contributes extra HTTP capabilities when it serves,
// such as PostgreSQL's raw-upload ingestion and vector search. A replica
// without extras serves the plain archivedb.Store surface.
type replicaServeExtras interface {
	serveOptions(
		ctx context.Context, appCfg config.Config,
		target storage.ReplicaTarget, store storage.ReplicaStore,
	) ([]server.Option, func() error, error)
}

// replicaVectorPushSource returns the vectors.db push source to attach for
// this target, or nil when the vector push phase is gated off: the target
// opts out via push_vectors=false, the caller passed --no-vectors, or
// [vector] is disabled (NewVectorPushSource itself returns nil then). A nil
// source leaves the pusher's vector phase skipped.
func replicaVectorPushSource(
	appCfg config.Config, target storage.ConfiguredReplica, cfg ReplicaPushConfig,
) storage.VectorPushSource {
	if !target.Target.PushVectors || cfg.NoVectors {
		return nil
	}
	return vectors.NewVectorPushSource(appCfg)
}

func runReplicaPush(
	ctx context.Context, backend storage.Replica, cfg ReplicaPushConfig, targetName string,
) error {
	appCfg, err := config.LoadMinimalFor(replicaConfigScope(backend, &cfg))
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if err := os.MkdirAll(appCfg.DataDir, 0o755); err != nil {
		return fmt.Errorf("creating data dir: %w", err)
	}
	setupLogFile(appCfg.DataDir)

	targets, err := storage.SelectTargets(
		backend, appCfg, targetName, cfg.AllTargets,
	)
	if err != nil {
		return err
	}
	for _, ref := range targets {
		target, err := backend.ResolveTarget(appCfg, ref)
		if err != nil {
			// The per-target push loop reports these errors so --all can
			// attempt the remaining targets and aggregate their failures.
			continue
		}
		if err := validateReplicaPushVectors(appCfg, cfg, target.Target.PushVectors); err != nil {
			return err
		}
	}

	cli.ApplyClassifierConfig(appCfg)
	ctx, stop := signal.NotifyContext(
		ctx, os.Interrupt,
	)
	defer stop()

	// --embed builds in this process, so it never auto-starts a daemon; a
	// live daemon still wins the writer and rejects the request.
	appCfg.NoDaemonAutostart = cfg.Embed
	writer, cleanup, err := resolveArchiveWriteBackend(ctx, appCfg, daemonctl.IntentArchiveWrite)
	if err != nil {
		return fmt.Errorf("opening writer: %w", err)
	}
	defer cleanup()

	var failures []string
	for i, target := range targets {
		if len(targets) > 1 || target.Name != "" {
			if i > 0 {
				fmt.Println()
			}
			fmt.Printf("Target: %s\n", target.Label())
		}
		if err := runReplicaPushTarget(
			ctx, backend, writer, appCfg, cfg, target,
		); err != nil {
			if len(targets) == 1 {
				return err
			}
			failures = append(
				failures,
				fmt.Sprintf("%s: %v", target.Label(), err),
			)
			fmt.Fprintf(
				os.Stderr,
				"warning: %s push target %s failed: %v\n",
				backend.Name(), target.Label(), err,
			)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf(
			"%d %s target(s) failed: %s",
			len(failures), backend.Name(),
			strings.Join(failures, "; "),
		)
	}
	return nil
}

func replicaConfigScope(backend storage.Replica, push *ReplicaPushConfig) config.ValidationScope {
	scope := config.ScopeLocal
	if backend.Name() == "pg" {
		scope |= config.ScopePG
		if push != nil {
			scope |= config.ScopeDeployment
		}
	} else if backend.Name() == "clickhouse" {
		scope |= config.ScopeClickHouse
	}
	return scope
}

func validateReplicaPushVectors(appCfg config.Config, cfg ReplicaPushConfig, pushVectors bool) error {
	if cfg.Embed || (pushVectors && !cfg.NoVectors) {
		return appCfg.Vector.Validate()
	}
	return nil
}

func runReplicaPushTarget(
	ctx context.Context,
	backend storage.Replica,
	writer archiveWriteBackend,
	appCfg config.Config,
	cfg ReplicaPushConfig,
	ref storage.ReplicaTargetRef,
) error {
	if backend.Name() == "pg" {
		pg, err := appCfg.ResolvePGTarget(ref.Name)
		if err != nil {
			return err
		}
		if pg.RawTenant != "" || pg.RawDerivation {
			return errors.New("pg push cannot mutate a hosted-owned projection")
		}
	}
	target, err := backend.ResolveTarget(appCfg, ref)
	if err != nil {
		return err
	}
	if target.Target.URL == "" {
		return errors.New("url not configured")
	}
	if err := backend.ValidateTarget(target.Target); err != nil {
		return err
	}

	projects, excludeProjects, err := resolvePushProjects(target, cfg)
	if err != nil {
		return err
	}

	result, err := writer.ReplicaPush(
		ctx, backend, target, cfg, projects, excludeProjects,
	)
	if err == nil || result.SessionsPushed > 0 || result.MessagesPushed > 0 {
		writeReplicaPushSummary(os.Stdout, backend.DisplayName(), result)
		writeUnclearedVectorsWarning(os.Stdout, ref.Name, result.Vectors.SessionsUncleared)
	}
	if err != nil {
		return err
	}
	if result.Errors > 0 {
		return fmt.Errorf("%d session(s) failed", result.Errors)
	}
	return nil
}

// replicaPushProgressStage buckets progress reports into the display stages
// that each own one progress line: daemon-side setup, fingerprinting, the
// session push, and the vector push.
func replicaPushProgressStage(p storage.PushProgress) string {
	switch {
	case p.Phase == "preparing" && p.SessionsTotal == 0:
		return "setup"
	case p.Phase == "preparing":
		return "fingerprints"
	case p.Phase == "backfilling":
		return "backfilling"
	case p.Phase == "vectors":
		return "vectors"
	default:
		return "sessions"
	}
}

// newReplicaPushProgressPrinter returns a progress renderer that updates the
// current stage's line in place and finishes it with a newline when the push
// moves to the next stage, so each completed stage stays in the scrollback
// instead of being overwritten by the next one. Every render carries the
// elapsed time since the printer was created (push start), so long stages
// show how long the push has been running. Renders end with an
// erase-to-end-of-line so a shorter render fully replaces a longer one
// instead of leaving its tail behind.
func newReplicaPushProgressPrinter() func(storage.PushProgress) {
	lastStage := ""
	start := time.Now()
	return func(p storage.PushProgress) {
		stage := replicaPushProgressStage(p)
		if lastStage != "" && stage != lastStage {
			fmt.Println()
		}
		lastStage = stage
		fmt.Printf("\r%s (%s elapsed)\x1b[K",
			replicaPushProgressLine(p), time.Since(start).Round(time.Second))
	}
}

// replicaPushProgressLine renders one progress report as the visible line
// text for its stage; newReplicaPushProgressPrinter owns the in-place
// terminal handling.
func replicaPushProgressLine(p storage.PushProgress) string {
	if p.Phase == "preparing" {
		if p.SessionsTotal == 0 {
			return "Preparing push (sync state, metadata, fingerprints)..."
		}
		return fmt.Sprintf(
			"Preparing... %d/%d sessions fingerprinted",
			p.SessionsDone, p.SessionsTotal,
		)
	}
	if p.Phase == "backfilling" {
		if p.SessionsTotal == 0 {
			return "Backfilling metadata..."
		}
		return fmt.Sprintf(
			"Backfilling... %d/%d sessions",
			p.SessionsDone, p.SessionsTotal,
		)
	}
	if p.Phase == "vectors" {
		return fmt.Sprintf(
			"Pushing vectors... %d/%d sessions scanned, %d chunks",
			p.VectorSessionsDone, p.VectorSessionsTotal,
			p.VectorChunksPushed,
		)
	}
	if p.SkippedConflicts > 0 {
		return fmt.Sprintf(
			"Pushing... %d/%d sessions, %d messages, %d ownership conflicts skipped",
			p.SessionsDone, p.SessionsTotal,
			p.MessagesDone, p.SkippedConflicts,
		)
	}
	return fmt.Sprintf(
		"Pushing... %d/%d sessions, %d messages",
		p.SessionsDone, p.SessionsTotal,
		p.MessagesDone,
	)
}

func writeReplicaPushSummary(
	w io.Writer, displayName string, result storage.PushResult,
) {
	dur := result.Duration.Round(time.Millisecond)
	errSuffix := ""
	if result.Errors > 0 {
		errSuffix = fmt.Sprintf(", %d error(s)", result.Errors)
	}
	if result.SkippedConflicts > 0 {
		fmt.Fprintf(
			w,
			"Pushed %d sessions, %d messages, skipped %d ownership conflict(s)%s in %s\n",
			result.SessionsPushed,
			result.MessagesPushed,
			result.SkippedConflicts,
			errSuffix,
			dur,
		)
		fmt.Fprintf(
			w,
			"Warning: skipped %d session(s) owned by another %s push marker\n",
			result.SkippedConflicts, displayName,
		)
	} else {
		fmt.Fprintf(
			w,
			"Pushed %d sessions, %d messages%s in %s\n",
			result.SessionsPushed,
			result.MessagesPushed,
			errSuffix,
			dur,
		)
	}
	if result.FullReason != "" {
		fmt.Fprintf(w, "%s push mode: full (%s)\n", displayName, result.FullReason)
	}
	if result.SkippedUnchanged > 0 {
		fmt.Fprintf(w, "Skipped %d unchanged session(s)\n", result.SkippedUnchanged)
	}
	if result.SkippedResumed > 0 {
		fmt.Fprintf(w, "Skipped %d session(s) already pushed by the unfinished full push\n", result.SkippedResumed)
	}
	if result.SessionsAppended > 0 {
		fmt.Fprintf(w, "Kept the unchanged earlier messages of %d pushed session(s) and wrote the rest\n", result.SessionsAppended)
	}
	if result.SessionRowsOnly > 0 {
		fmt.Fprintf(w, "Rewrote only the session row of %d pushed session(s) whose messages were unchanged\n", result.SessionRowsOnly)
	}
	if result.CommitLinksOnly > 0 {
		fmt.Fprintf(w, "Rewrote only the commit links of %d session(s)\n", result.CommitLinksOnly)
	}
	if result.DeletedStale > 0 {
		fmt.Fprintf(w, "Removed %d stale session(s)\n", result.DeletedStale)
	}
	writeReplicaVectorPushSummary(w, displayName, result.Vectors)
}

// writeReplicaVectorPushSummary prints the vector push phase outcome: a skip
// reason when the phase did not run, otherwise per-session and per-doc
// counters. An ownership conflict count is surfaced separately, analogous to
// the session-level SkippedConflicts warning, since those sessions were left
// untouched on the replica because another machine's marker owns them.
func writeReplicaVectorPushSummary(
	w io.Writer, displayName string, v storage.VectorPushResult,
) {
	if v.Skipped {
		if v.SkippedReason != "" {
			fmt.Fprintf(w, "Vectors: skipped (%s)\n", v.SkippedReason)
		}
		return
	}
	fmt.Fprintf(
		w,
		"Vectors: %d session(s) pushed, %d unchanged, %d docs, %d chunks\n",
		v.SessionsPushed, v.SessionsUnchanged, v.DocsPushed, v.ChunksPushed,
	)
	if v.Conflicts > 0 {
		fmt.Fprintf(
			w,
			"Warning: skipped %d vector session(s) owned by another %s push marker\n",
			v.Conflicts, displayName,
		)
	}
	if v.SessionsDeferred > 0 {
		fmt.Fprintf(
			w,
			"Warning: deferred vectors for %d session(s); the next generation-wide reconciliation sends them\n",
			v.SessionsDeferred,
		)
	}
}

// writeUnclearedVectorsWarning says how to remove the vectors that a push had
// to leave behind. The drop command names the pushed target, because without one
// it acts on the default target. The message prints no push command: one without
// this push's project filters would publish the projects they exclude. Only
// PostgreSQL pushes report such sessions.
func writeUnclearedVectorsWarning(w io.Writer, target string, sessions int) {
	if sessions == 0 {
		return
	}
	drop := "`agentsview replica pg vectors drop <id>`"
	if target != "" {
		drop = "`agentsview replica pg vectors drop <id> --target " + target + "`"
	}
	fmt.Fprintf(w, "Warning: %s\n", unclearedVectorsMessage(sessions, drop))
}

func unclearedVectorsMessage(sessions int, drop string) string {
	return fmt.Sprintf(
		"no permission to clear vectors of %d session(s) deleted from the replica. To remove those of the active embedding model, repeat this push once with `--full`, vectors on, and the same project filters, using a role that can write the vector tables. %s removes an older model's",
		sessions, drop,
	)
}

func runReplicaStatus(
	ctx context.Context, backend storage.Replica, targetName string,
	cfg ReplicaStatusConfig,
) error {
	appCfg, err := config.LoadMinimalFor(replicaConfigScope(backend, nil))
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if err := os.MkdirAll(appCfg.DataDir, 0o755); err != nil {
		return fmt.Errorf("creating data dir: %w", err)
	}
	setupLogFile(appCfg.DataDir)

	targets, err := storage.SelectTargets(
		backend, appCfg, targetName, cfg.AllTargets,
	)
	if err != nil {
		return err
	}

	cli.ApplyClassifierConfig(appCfg)
	database, err := daemonctl.OpenReadOnlyDB(ctx, appCfg)
	if err != nil {
		log.Printf(
			"warning: reading local %s status watermark: %v",
			backend.Name(), err,
		)
		database = nil
	}
	if database != nil {
		defer database.Close()
	}

	var failures []string
	for i, target := range targets {
		if len(targets) > 1 || target.Name != "" {
			if i > 0 {
				fmt.Println()
			}
			fmt.Printf("Target: %s\n", target.Label())
		}
		if err := runReplicaStatusTarget(
			ctx, backend, database, appCfg, target, cfg,
		); err != nil {
			if len(targets) == 1 {
				return err
			}
			failures = append(
				failures,
				fmt.Sprintf("%s: %v", target.Label(), err),
			)
			fmt.Fprintf(
				os.Stderr,
				"warning: %s status target %s failed: %v\n",
				backend.Name(), target.Label(), err,
			)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf(
			"%d %s target(s) failed: %s",
			len(failures), backend.Name(),
			strings.Join(failures, "; "),
		)
	}
	return nil
}

// replicaStatusQueryTimeout bounds the replica's status query under
// --max-stale, so a monitor gets a failure instead of a hung check.
var replicaStatusQueryTimeout = time.Minute

func runReplicaStatusTarget(
	ctx context.Context,
	backend storage.Replica,
	database *archivedb.DB,
	appCfg config.Config,
	ref storage.ReplicaTargetRef,
	cfg ReplicaStatusConfig,
) error {
	target, err := backend.ResolveTarget(appCfg, ref)
	if err != nil {
		return err
	}
	if target.Target.URL == "" {
		return errors.New("url not configured")
	}
	projects, excludeProjects, err := resolvePushProjects(
		target,
		ReplicaPushConfig{
			ProjectsFlag:    cfg.ProjectsFlag,
			ExcludeProjects: cfg.ExcludeProjects,
			AllProjects:     cfg.AllProjects,
		},
	)
	if err != nil {
		return err
	}

	now := time.Now()
	path := replicaWatchHealthPath(appCfg.DataDir, backend.Name())
	rec, recErr := loadReplicaWatchRecord(path)
	if recErr == nil && !rec.matches(target) {
		recErr = fmt.Errorf("%s was written for another target or destination", path)
	}
	var watchRows []storage.StatusRow
	if recErr == nil {
		watchRows = replicaWatchRows(rec, now)
	}
	// A stuck push can hold locks that block the replica's status query, so
	// a stall the record already shows is reported without querying.
	if cfg.MaxStale > 0 && recErr == nil {
		if stall := replicaWatchStall(rec, now, cfg.MaxStale); stall != "" {
			writeReplicaStatus(os.Stdout, storage.ReplicaStatus{Rows: watchRows})
			return fmt.Errorf(
				"push watcher stalled for more than --max-stale %s: %s; run `agentsview replica %s service logs` for details",
				cfg.MaxStale, stall, backend.Name(),
			)
		}
	}

	ctx, stop := signal.NotifyContext(
		ctx, os.Interrupt,
	)
	defer stop()
	if cfg.MaxStale > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, replicaStatusQueryTimeout)
		defer cancel()
	}

	status, err := backend.Status(
		ctx, database, target, projects, excludeProjects,
	)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf(
				"%s did not answer the status query within %s: %w",
				backend.DisplayName(), replicaStatusQueryTimeout, err,
			)
		}
		return err
	}
	status.Rows = append(status.Rows, watchRows...)
	writeReplicaStatus(os.Stdout, status)
	if cfg.MaxStale > 0 && recErr != nil {
		return fmt.Errorf(
			"--max-stale needs a record from `agentsview replica %s push --watch` for this target: %w",
			backend.Name(), recErr,
		)
	}
	return nil
}

// writeReplicaStatus prints one label/value row per line with the values
// aligned one column past the widest label.
func writeReplicaStatus(w io.Writer, status storage.ReplicaStatus) {
	width := 0
	for _, row := range status.Rows {
		width = max(width, len(row.Label))
	}
	for _, row := range status.Rows {
		fmt.Fprintf(w, "%-*s %s\n", width, row.Label, row.Value)
	}
}

func loadReplicaServeConfig(cmd *cobra.Command) (config.Config, string, error) {
	basePath, err := cmd.Flags().GetString("base-path")
	if err != nil {
		return config.Config{}, "", fmt.Errorf("reading base-path: %w", err)
	}
	cfg, err := config.LoadRemoteServePFlags(cmd.Flags())
	if err != nil {
		return config.Config{}, "", fmt.Errorf("loading config: %w", err)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return config.Config{}, "", fmt.Errorf("creating data dir: %w", err)
	}
	return cfg, basePath, nil
}

type replicaServeStartup struct {
	cfg                  config.Config
	ctx                  context.Context
	warmer               *vectors.QueryWarmer
	rtOpts               daemonctl.ServeRuntimeOptions
	srv                  *server.Server
	cleanup              func()
	startStoreBackground func()
	startWorker          func()
	joinWorker           func() error
}

var prepareReplicaServe = prepareReplicaServeImpl

func prepareReplicaServeImpl(
	ctx context.Context, backend storage.Replica, appCfg config.Config, basePath string,
	watch *ReplicaPushConfig, pprof bool,
) (replicaServeStartup, error) {
	name := backend.Name()
	if err := managedcaddy.ValidateServeConfig(appCfg); err != nil {
		return replicaServeStartup{}, fmt.Errorf("invalid serve config: %w", err)
	}

	target, err := storage.DefaultTarget(backend, appCfg)
	if err != nil {
		return replicaServeStartup{}, fmt.Errorf("%s serve: %w", name, err)
	}
	if target.Target.URL == "" {
		return replicaServeStartup{}, fmt.Errorf("%s serve: url not configured", name)
	}
	if name == "pg" {
		pg, err := appCfg.ResolvePG()
		if err != nil {
			return replicaServeStartup{}, err
		}
		if err := pg.ValidateRawDerivation(appCfg.RequireAuth); err != nil {
			return replicaServeStartup{}, err
		}
		if pg.RawTenant != "" {
			return prepareHostedPGServe(ctx, appCfg, pg, basePath, pprof)
		}
	}

	cli.ApplyClassifierConfig(appCfg)
	ctx, stop := signal.NotifyContext(ctx, shutdownSignals()...)
	store, err := backend.OpenServeStore(ctx, target.Target)
	if err != nil {
		stop()
		return replicaServeStartup{}, fmt.Errorf("%s serve: %w", name, err)
	}
	cleanupStore := func() { _ = store.Close() }
	if err := daemonctl.ApplyRequiredCursorSecret(store, appCfg); err != nil {
		stop()
		cleanupStore()
		return replicaServeStartup{}, fmt.Errorf("%s serve: %w", name, err)
	}
	if len(appCfg.CustomModelPricing) > 0 {
		store.SetCustomPricing(appCfg.CustomModelPricing)
	}
	warmer := vectors.NewQueryWarmer(ctx)
	// Defer store background work (schema maintenance, concurrent index
	// builds, and usage warm-up) until after HTTP binds and passes readiness.
	var startStoreBackground func()
	if starter, ok := store.(interface{ StartBackground(context.Context) }); ok {
		startStoreBackground = func() { starter.StartBackground(ctx) }
	}

	var closeExtras func() error
	var listener net.Listener
	cleanup := func() {
		stop()
		warmer.Wait()
		// The server closes the listener when it shuts down; this covers a
		// startup that fails before serving.
		if listener != nil {
			if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				log.Printf("warning: closing %s serve listener: %v", name, err)
			}
		}
		if closeExtras != nil {
			if err := closeExtras(); err != nil {
				log.Printf("warning: closing %s serve extras: %v", name, err)
			}
		}
		cleanupStore()
	}
	if err := vectors.WireReplicaVectorSearch(ctx, appCfg, backend, store, name+" serve", warmer); err != nil {
		cleanup()
		return replicaServeStartup{}, fmt.Errorf("%s serve: %w", name, err)
	}

	rtOpts := daemonctl.ServeRuntimeOptions{
		Mode:          name + "-serve",
		BasePath:      basePath,
		RequestedPort: appCfg.Port,
	}
	appCfg, listener, err = daemonctl.ClaimServeRuntimeConfig(ctx, appCfg, rtOpts)
	if err != nil {
		cleanup()
		return replicaServeStartup{}, fmt.Errorf("%s serve: %w", name, err)
	}
	rtOpts.Listener = listener

	opts := []server.Option{
		server.WithVersion(server.VersionInfo{
			Version:                    buildinfo.Version,
			Commit:                     buildinfo.Commit,
			BuildDate:                  buildinfo.BuildDate,
			ReadOnly:                   true,
			InsightGenerationAvailable: supportsInsightGeneration(store),
		}),
		server.WithDataDir(appCfg.DataDir),
		server.WithBaseContext(ctx),
		server.WithPprof(pprof),
	}
	if extras, ok := backend.(replicaServeExtras); ok {
		extraOpts, closeFn, err := extras.serveOptions(ctx, appCfg, target.Target, store)
		if err != nil {
			cleanup()
			return replicaServeStartup{}, fmt.Errorf("%s serve: %w", name, err)
		}
		closeExtras = closeFn
		opts = append(opts, extraOpts...)
	}
	if basePath != "" {
		opts = append(opts, server.WithBasePath(rtOpts.BasePath))
	}
	startup := replicaServeStartup{
		cfg: appCfg, ctx: ctx, warmer: warmer, rtOpts: rtOpts,
		srv: server.New(appCfg, store, nil, opts...), cleanup: cleanup,
		startStoreBackground: startStoreBackground,
	}
	if watch != nil {
		if err := attachReplicaServeWatch(&startup, stop, backend, store, watch); err != nil {
			cleanup()
			return replicaServeStartup{}, err
		}
	}
	return startup, nil
}

// supportsInsightGeneration reports whether a replica store proved at startup
// that it can persist generated insights.
func supportsInsightGeneration(store storage.ReplicaStore) bool {
	capable, ok := store.(interface{ InsightGenerationAvailable() bool })
	return ok && capable.InsightGenerationAvailable()
}

func runReplicaServe(ctx context.Context, backend storage.Replica, appCfg config.Config, basePath string, watch *ReplicaPushConfig, pprof bool) {
	name := backend.Name()
	setupLogFile(appCfg.DataDir)
	if appCfg.RequireAuth {
		if err := appCfg.EnsureAuthToken(); err != nil {
			cli.Fatal("%s serve: generating auth token: %v", name, err)
		}
	}

	startup, err := prepareReplicaServe(ctx, backend, appCfg, basePath, watch, pprof)
	if err != nil {
		cli.Fatal("%v", err)
	}
	if err := runPreparedReplicaServe(name, startup); err != nil {
		cli.Fatal("%v", err)
	}
}

// Return through cleanup before the outer CLI may call os.Exit, including
// readiness failures and unexpected server/proxy exits.
func runPreparedReplicaServe(name string, startup replicaServeStartup) error {
	defer startup.cleanup()
	appCfg := startup.cfg
	ctx := startup.ctx
	rtOpts := startup.rtOpts
	srv := startup.srv

	rt, err := daemonctl.StartServerWithOptionalCaddy(
		ctx,
		appCfg,
		srv,
		rtOpts,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("%s serve: %w", name, err)
	}

	if startup.startStoreBackground != nil {
		startup.startStoreBackground()
	}
	if startup.startWorker != nil {
		startup.startWorker()
	}
	// Write the kit runtime record so CLI commands can discover this
	// daemon. ReadOnly=true marks it as a replica serve (read-only)
	// so clients can select an appropriate transport.
	if writeReplicaServeRuntimeRecord(name, rt) {
		defer runtimestate.RemoveDaemonRuntime(rt.Cfg.DataDir)
	}

	if rt.Cfg.RequireAuth && rt.Cfg.AuthToken != "" {
		fmt.Println("Auth enabled. Token is configured.")
	}
	mode := name + " read-only"
	if startup.joinWorker != nil {
		mode = name + " read-only API, push-watch on"
	}
	if rt.PublicURL == rt.LocalURL {
		fmt.Printf(
			"agentsview %s (%s) at %s\n",
			buildinfo.Version, mode,
			rt.LocalURL,
		)
	} else {
		fmt.Printf(
			"agentsview %s (%s) listening at %s, browser URL: %s\n",
			buildinfo.Version, mode,
			rt.LocalURL,
			rt.PublicURL,
		)
	}

	if err := daemonctl.WaitForServerRuntime(ctx, srv, rt); err != nil {
		return fmt.Errorf("%s serve: %w", name, err)
	}
	if startup.joinWorker != nil {
		return startup.joinWorker()
	}
	return nil
}

func writeReplicaServeRuntimeRecord(name string, rt *daemonctl.ServeRuntime) bool {
	if _, sfErr := daemonctl.WriteDaemonRuntimeWithAuth(
		rt.Cfg.DataDir, rt.Cfg.Host, rt.Cfg.Port, buildinfo.Version, rt.PublicURL, true,
		rt.Cfg.RequireAuth,
		rt.Caddy.Pid(),
	); sfErr != nil {
		daemonctl.ReportRuntimeRecordWrite(
			os.Stdout, sfErr,
			name+" serve daemon may not be discoverable by CLI", "",
		)
		return false
	}
	return true
}

// resolvePushProjects merges the target's configured project scope with the
// command's flags. --projects and --exclude-projects each replace the
// configured scope; --all-projects clears it.
func resolvePushProjects(
	target storage.ConfiguredReplica, cfg ReplicaPushConfig,
) (projects, exclude []string, err error) {
	overrideProjects := cli.SplitProjectList(cfg.ProjectsFlag)
	overrideExclude := cli.SplitProjectList(cfg.ExcludeProjects)
	if len(overrideProjects) > 0 && len(overrideExclude) > 0 {
		return nil, nil, errors.New("--projects and --exclude-projects are mutually exclusive")
	}
	if cfg.AllProjects &&
		(len(overrideProjects) > 0 || len(overrideExclude) > 0) {
		return nil, nil, errors.New("--all-projects cannot be combined with " +
			"--projects or --exclude-projects",
		)
	}
	projects = target.Projects
	exclude = target.ExcludeProjects
	if cfg.AllProjects {
		projects = nil
		exclude = nil
	}
	if len(overrideProjects) > 0 {
		projects = overrideProjects
		exclude = nil
	}
	if len(overrideExclude) > 0 {
		exclude = overrideExclude
		projects = nil
	}
	if err := storage.ValidateProjectFilters(projects, exclude); err != nil {
		return nil, nil, err
	}
	return projects, exclude, nil
}
