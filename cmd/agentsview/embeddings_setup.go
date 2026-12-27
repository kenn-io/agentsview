package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/power"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
)

// sharedServerApp is the name a shared embedding server lists to let
// AgentsView use it.
const sharedServerApp = "agentsview"

var (
	inspectLocalEmbeddings = embedlocal.Inspect
	currentEmbeddingBundle = embedassets.CurrentBundle
	onBattery              = power.OnBattery
)

// liveVectorServing enables browser setup over the daemon's open indexes.
type liveVectorServing struct {
	mu                  sync.Mutex
	serving             vectorServing
	cfg                 config.Config
	database            *db.DB
	ctx                 context.Context
	idle                *server.IdleTracker
	cancel              context.CancelFunc
	done                chan struct{}
	startupDone         chan struct{}
	startupPending      bool
	startupStarted      bool
	pendingSyncNotify   bool
	pendingRecallNotify bool
	unavailableReason   string
	setup               server.EmbeddingsSetupStatus
	paused              bool
	switchLockRelease   func()
	reload              func() (config.Config, error)
	push                *vectorPushSource
	shared              sharedChoice
	repairDone          chan struct{}
	repairError         string
}

// sharedChoice records what the shared embeddings choice decided at startup.
type sharedChoice struct {
	automatic bool
	server    bool
}

func resolveSharedVectorConfig(ctx context.Context, cfg config.Config, database *db.DB) (config.Config, sharedChoice) {
	var shared sharedChoice
	if !cfg.HostedRawMode() && !cfg.Vector.Enabled && cfg.DeploymentEmbeddings == nil && !cfg.ArchiveContent.UsageOnly() && !database.ArchiveContent().UsageOnly() {
		// An unreadable server record leaves that server off.
		named, listed, err := embedlocal.ServerFor(sharedServerApp)
		if err != nil {
			log.Printf("search by meaning: read shared server: %v", err)
		}
		if listed {
			cfg, shared.automatic = sharedVectorSetup(cfg, &named)
			if shared.automatic {
				shared.server = true
				cfg.Vector.Embeddings.RequestDimensions = sharedDimensionsField(ctx, cfg.Vector.Embeddings)
			}
		} else if chosen, err := embedlocal.ChoiceRecorded(); err != nil {
			log.Printf("search by meaning: read shared choice: %v", err)
		} else if chosen {
			models := []string{embedlocal.Granite30MModel, embedlocal.TextModel}
			if cfg.Vector.Embeddings.Model == embedlocal.TextModel {
				// A Nomic recipe can't run on Granite 30M files.
				models = models[1:]
			}
			_, bundleErr := currentEmbeddingBundle()
			for _, model := range models {
				if bundleErr == nil || localModelUsable(ctx, model) == nil {
					cfg, shared.automatic = sharedVectorSetup(cfg, nil)
					break
				}
			}
		}
	}
	return cfg, shared
}

// localModelUsable checks files and a usable cached bundle without downloading.
func localModelUsable(ctx context.Context, model string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := checkLocalInstallation(ctx, model, false)
	return err
}

// sharedDimensionsField reports whether requests to a shared server carry the
// dimensions field. It asks once at startup, and the answer joins the
// generation's identity, so every build and search of a generation use the
// same requests. A server that rejects the field goes without it only if it
// answers without it, correctly or with a wrong size that builds then report.
func sharedDimensionsField(ctx context.Context, c config.VectorEmbeddingsConfig) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	probe := func(c config.VectorEmbeddingsConfig) error {
		encoder, err := newVectorQueryEncoder(c, "")
		if err == nil {
			_, err = encoder.Encode(ctx, []string{"search by meaning"})
		}
		return err
	}
	apiErr, ok := errors.AsType[*embedclient.APIError](probe(c))
	if !ok || (apiErr.StatusCode != http.StatusBadRequest && apiErr.StatusCode != http.StatusUnprocessableEntity) {
		return true
	}
	c.RequestDimensions = false
	err := probe(c)
	return err != nil && !errors.Is(err, embedclient.ErrInvalidVector)
}

func sharedVectorSetup(cfg config.Config, named *embedlocal.Server) (config.Config, bool) {
	candidate, eligible, err := cfg.SharedVectorSetup(named)
	if err != nil {
		log.Printf("search by meaning: shared setup: %v", err)
		return cfg, false
	}
	if eligible {
		cfg.Vector = candidate.Vector
	}
	return cfg, eligible
}

func newLiveVectorServing(ctx context.Context, cfg config.Config, database *db.DB, idle *server.IdleTracker, reload func() (config.Config, error)) (*liveVectorServing, error) {
	ctx, cancel := context.WithCancel(ctx)
	cfg, shared := resolveSharedVectorConfig(ctx, cfg, database)
	serving, err := setupVectorServing(ctx, cfg, database, idle)
	if err != nil {
		cancel()
		return nil, err
	}
	v := &liveVectorServing{
		serving: serving, cfg: cfg, database: database,
		ctx: ctx, cancel: cancel, idle: idle, reload: reload,
		push: &vectorPushSource{cfg: cfg}, shared: shared,
	}
	v.startSchedulers()
	if shared.automatic && serving.Scheduler != nil {
		serving.Scheduler.Notify()
	}
	return v, nil
}

// newDeferredLiveVectorServing creates a liveVectorServing without touching
// vectors.db, acquiring vectors.write.lock, or probing local embedding files
// before HTTP listen. Pure config validation (such as backstop_interval) still
// fails fast here. Call Start after the HTTP server is ready.
func newDeferredLiveVectorServing(ctx context.Context, cfg config.Config, database *db.DB, idle *server.IdleTracker, reload func() (config.Config, error)) (*liveVectorServing, error) {
	if cfg.HostedRawMode() {
		ctx, cancel := context.WithCancel(ctx)
		reason := config.ErrHostedRawMode.Error()
		database.SetVectorUnavailableError(db.NewSemanticUnavailableError(reason))
		return &liveVectorServing{
			cfg:               cfg,
			database:          database,
			ctx:               ctx,
			cancel:            cancel,
			idle:              idle,
			reload:            reload,
			unavailableReason: reason,
			push:              &vectorPushSource{cfg: cfg},
		}, nil
	}
	if cfg.Vector.Enabled && !cfg.ArchiveContent.UsageOnly() && !database.ArchiveContent().UsageOnly() {
		if _, err := config.ParseBackstopInterval(cfg.Vector.Embed.BackstopInterval); err != nil {
			return nil, fmt.Errorf(
				"parsing [vector.embed] backstop_interval %q: %w",
				cfg.Vector.Embed.BackstopInterval, err,
			)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	v := &liveVectorServing{
		cfg:      cfg,
		database: database,
		ctx:      ctx,
		cancel:   cancel,
		idle:     idle,
		reload:   reload,
		push:     &vectorPushSource{cfg: cfg},
	}
	if !cfg.ArchiveContent.UsageOnly() && !database.ArchiveContent().UsageOnly() {
		v.startupPending = true
		v.startupDone = make(chan struct{})
		if cfg.Vector.Enabled {
			const startingMsg = "search by meaning is still starting; try again in a few seconds"
			v.unavailableReason = startingMsg
			database.SetVectorUnavailableError(fmt.Errorf("%w: %s", db.ErrSemanticTransient, startingMsg))
		}
	}
	return v, nil
}

// Start opens vectors.db and starts background embedding schedulers off the
// daemon HTTP startup critical path. Safe to call at most once.
func (v *liveVectorServing) Start() {
	v.mu.Lock()
	if v.startupStarted || v.startupDone == nil {
		v.mu.Unlock()
		return
	}
	v.startupStarted = true
	done := v.startupDone
	cfg := v.cfg
	finish, ok := v.idle.BeginWork()
	if !ok {
		v.startupPending = false
		v.mu.Unlock()
		close(done)
		return
	}
	v.mu.Unlock()

	go func() {
		defer finish()
		defer close(done)
		if v.ctx.Err() != nil {
			v.mu.Lock()
			v.startupPending = false
			v.mu.Unlock()
			return
		}
		resolvedCfg, shared := resolveSharedVectorConfig(v.ctx, cfg, v.database)
		serving, err := setupVectorServing(v.ctx, resolvedCfg, v.database, v.idle)
		v.mu.Lock()
		defer v.mu.Unlock()
		v.startupPending = false
		v.shared = shared
		if shared.server {
			// A retry needs the config the shared server chose.
			v.cfg = resolvedCfg
		}
		if err != nil {
			if v.ctx.Err() == nil {
				reason := fmt.Sprintf("search by meaning could not start: %v. Fix the cause, then restart agentsview", err)
				log.Printf("setting up vector index in background: %v", err)
				fmt.Fprintf(os.Stderr, "warning: %s\n", reason)
				v.setup.Error = err.Error()
				v.unavailableReason = reason
				v.database.SetVectorUnavailableError(db.NewSemanticUnavailableError(reason))
			}
			return
		}
		if v.ctx.Err() != nil {
			if serving.Close != nil {
				_ = serving.Close()
			}
			return
		}
		v.serving = serving
		v.cfg = resolvedCfg
		v.push.reconfigure(resolvedCfg)
		v.unavailableReason = ""
		if serving.manager == nil && len(serving.ServerOpts) > 0 && resolvedCfg.Vector.Enabled {
			v.unavailableReason = "search by meaning is disabled for this daemon run: another " +
				"process (typically a direct 'agentsview index embeddings build') " +
				"held vectors.write.lock at startup; wait for it to finish, " +
				"then restart agentsview"
			v.database.SetVectorUnavailableError(db.NewSemanticUnavailableError(v.unavailableReason))
		} else {
			v.database.SetVectorUnavailableError(nil)
		}
		v.startSchedulers()
		pendingSync := v.pendingSyncNotify
		pendingRecall := v.pendingRecallNotify
		v.pendingSyncNotify = false
		v.pendingRecallNotify = false
		if serving.Scheduler != nil && (shared.automatic || (pendingSync && resolvedCfg.Vector.Embed.RunAfterSyncEnabled())) {
			serving.Scheduler.Notify()
		}
		if pendingRecall && serving.RecallMutationNotify != nil {
			serving.RecallMutationNotify()
		}
	}()
}

// waitStartup blocks until asynchronous startup initialization finishes, if any.
func (v *liveVectorServing) waitStartup() {
	v.mu.Lock()
	done := v.startupDone
	started := v.startupStarted
	v.mu.Unlock()
	if done != nil && started {
		<-done
	}
}

// UnavailableReason returns the live reason embeddings are unavailable, such
// as while vectors.db is initializing or when another process held the lock.
func (v *liveVectorServing) UnavailableReason() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.serving.manager != nil {
		return ""
	}
	return v.unavailableReason
}

func (v *liveVectorServing) startSchedulers() {
	if v.serving.Scheduler == nil {
		return
	}
	v.runSchedulers()
	v.startModelMaintenance()
}

func (v *liveVectorServing) startModelMaintenance() {
	if v.cfg.CanMigrateStockOllama() {
		v.repairDone = make(chan struct{})
		go v.migrateOllama()
		return
	}
	v.startLocalRepair()
}

func (v *liveVectorServing) runSchedulers() {
	v.serving.Scheduler.onBattery = onBattery
	v.serving.RecallScheduler.onBattery = onBattery
	go v.serving.Scheduler.Run(v.ctx)
	go v.serving.RecallScheduler.Run(v.ctx)
}

func (v *liveVectorServing) migrateOllama() {
	if !v.downloadAndSwitch() {
		close(v.repairDone)
		return
	}
	v.repairLocalModel(embedlocal.Options{Model: embedlocal.Granite30MModel, SkipOllama: true})
}

// downloadAndSwitch retries until Granite has replaced Ollama search or the
// daemon stops.
func (v *liveVectorServing) downloadAndSwitch() bool {
	for downloadGranite(v.ctx, v.idle, time.Minute, v.setRepairError) {
		if v.switchToGranite() {
			return true
		}
		select {
		case <-v.ctx.Done():
			return false
		case <-time.After(time.Minute):
		}
	}
	return false
}

func (v *liveVectorServing) switchToGranite() bool {
	release, err := v.pauseBuildsWhenFree()
	if err != nil {
		return false
	}
	defer release()
	v.mu.Lock()
	defer v.mu.Unlock()
	next, err := v.openGranite()
	if err != nil {
		v.reportSwitchError(err)
		return false
	}
	rebuildRecall := v.retireOllama()
	v.serving = next
	v.push.reconfigure(v.cfg)
	v.runSchedulers()
	next.Scheduler.Notify()
	if rebuildRecall {
		next.RecallScheduler.Notify()
	}
	return true
}

// reportSwitchError records a failed switch for Settings and search notes.
// The caller holds v.mu.
func (v *liveVectorServing) reportSwitchError(err error) {
	log.Printf("search by meaning: switch to Granite: %v", err)
	v.repairError, _, _ = strings.Cut("AgentsView couldn't switch to the built-in search model and will keep trying: "+err.Error(), "\n")
}

// retireOllama stops and closes the Ollama indexes. It reports whether Recall
// was built, so a hand-built index gets rebuilt even with automatic Recall off.
// The caller holds v.mu.
func (v *liveVectorServing) retireOllama() bool {
	v.stopBuilders()
	generations, err := v.serving.recallManager.GenerationsWithoutEndpoint(v.ctx)
	if err != nil {
		log.Printf("search by meaning: read Recall index: %v", err)
	}
	if err := v.serving.closeIndexes(); err != nil {
		log.Printf("search by meaning: close Ollama indexes: %v", err)
	}
	return slices.ContainsFunc(generations, func(g vector.GenerationInfo) bool { return g.State == "active" })
}

// pauseBuildsWhenFree waits out a manual server switch, which releases its
// pause without restarting the daemon when saving fails.
func (v *liveVectorServing) pauseBuildsWhenFree() (func(), error) {
	for {
		release, _, err := v.PauseBuilds(v.ctx, nil)
		if !errors.Is(err, vector.ErrBuildRunning) {
			return release, err
		}
		select {
		case <-v.ctx.Done():
			return nil, v.ctx.Err()
		case <-time.After(time.Minute):
		}
	}
}

// openGranite saves the Granite setup before opening it, so a later config load
// can't return to Ollama. A retry only reopens. The caller holds v.mu.
func (v *liveVectorServing) openGranite() (vectorServing, error) {
	if v.cfg.CanMigrateStockOllama() {
		if err := v.cfg.SaveInstalledGranite(); err != nil {
			return vectorServing{}, err
		}
	}
	return openVectorServing(v.ctx, v.cfg, v.database, v.idle, v.serving.lock, true)
}

// setRepairError records the last download attempt for Settings and search notes.
func (v *liveVectorServing) setRepairError(err error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.repairError = ""
	if err != nil {
		v.repairError, _, _ = strings.Cut("AgentsView couldn't check or download the search model and will keep trying: "+err.Error(), "\n")
	}
	return err
}

func (v *liveVectorServing) startLocalRepair() {
	embeddings := v.cfg.Vector.Embeddings
	_, deployment, err := embeddings.Server("")
	if err != nil || deployment.Endpoint != "" {
		return
	}
	if _, err := currentEmbeddingBundle(); err != nil {
		return
	}
	v.repairDone = make(chan struct{})
	go v.repairLocalModel(embedlocal.Options{Model: embeddings.BuiltinModel(), SkipOllama: deployment.Local})
}

// Check the disk even when automatic indexing is off. Another app can
// restore the files between a skipped build and our next check.
func (v *liveVectorServing) repairLocalModel(opts embedlocal.Options) {
	defer close(v.repairDone)
	messages, recall := v.serving.Scheduler, v.serving.RecallScheduler
	messageAuto := v.cfg.Vector.Embed.RunAfterSyncEnabled() || messages.backstop > 0 || v.shared.automatic
	recallAuto := v.cfg.Vector.Embed.Recall
	missing := false
	for first := true; v.ctx.Err() == nil; first = false {
		if !first {
			select {
			case <-v.ctx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
		status, err := inspectLocalEmbeddings(v.ctx, opts)
		if err == nil && status.DownloadBytes > 0 && !status.OllamaAvailable {
			err = localModelUsable(v.ctx, opts.Model)
			if errors.Is(err, context.DeadlineExceeded) {
				// An installer may still hold the lock. Check again next minute.
				continue
			}
			if errors.Is(err, errLocalModelMissing) {
				missing = true
				err = installLocalModel(v.ctx, v.idle, opts.Model, true)
			}
		}
		if v.ctx.Err() != nil {
			return
		}
		if v.setRepairError(err) != nil {
			log.Printf("search by meaning: check or download model: %v", err)
		} else {
			if messages.skippedModel.Swap(false) || (missing && messageAuto) {
				messages.Notify()
			}
			if recall.skippedModel.Swap(false) || (missing && recallAuto) {
				recall.Notify()
			}
			missing = false
		}
	}
}

func (v *liveVectorServing) stopBuilders() {
	if v.serving.Scheduler == nil {
		return
	}
	v.serving.Scheduler.Stop()
	v.serving.RecallScheduler.Stop()
}

func (v *liveVectorServing) Close() error {
	v.cancel()
	v.mu.Lock()
	startupDone := v.startupDone
	if startupDone != nil && !v.startupStarted {
		// Deferred startup was never launched (e.g., startup exited early before
		// HTTP listen); close the channel ourselves so Close never hangs.
		v.startupPending = false
		v.database.SetVectorUnavailableError(nil)
		close(startupDone)
		v.startupDone = nil
		startupDone = nil
	}
	setupDone := v.done
	v.mu.Unlock()
	if startupDone != nil {
		<-startupDone
	}
	if setupDone != nil {
		<-setupDone
	}
	if v.repairDone != nil {
		<-v.repairDone
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.stopBuilders()
	var err error
	if v.serving.Close != nil {
		err = v.serving.Close()
	}
	if v.switchLockRelease != nil {
		v.switchLockRelease()
		v.switchLockRelease = nil
	}
	return errors.Join(err, v.push.Close())
}

func (v *liveVectorServing) Notify(recall bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if recall {
		if v.serving.RecallMutationNotify != nil {
			v.serving.RecallMutationNotify()
		} else if v.startupPending || v.setup.Busy {
			v.pendingRecallNotify = true
		}
	} else if v.serving.Scheduler != nil {
		if v.cfg.Vector.Embed.RunAfterSyncEnabled() {
			v.serving.Scheduler.Notify()
		}
	} else if v.startupPending || v.setup.Busy {
		v.pendingSyncNotify = true
	}
}

func (v *liveVectorServing) Manager(store string) server.EmbeddingsManager {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.serving.manager == nil {
		return nil
	}
	if store == "" || store == vector.MessageIndexSpec().Name {
		return v.serving.manager
	}
	if store == vector.RecallIndexSpec().Name {
		return v.serving.recallManager
	}
	return nil
}

func (v *liveVectorServing) ServerOptions() []server.Option {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cfg.HostedRawMode() {
		return []server.Option{server.WithEmbeddingsUnavailableReason(config.ErrHostedRawMode.Error())}
	}
	return append([]server.Option{
		server.WithEmbeddingsRuntime(v),
		server.WithVectorPushSource(v.push),
		server.WithSessionMutationNotifier(func() { v.Notify(false); v.Notify(true) }),
		server.WithRecallCorpusMutationNotifier(func() { v.Notify(true) }),
	}, v.serving.ServerOpts...)
}

func (v *liveVectorServing) IncludeAutomated() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.cfg.Vector.IncludeAutomated
}

// RepairError returns the last download failure without probing the installer again.
func (v *liveVectorServing) RepairError() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.repairError
}

func (v *liveVectorServing) modelSetupError(ctx context.Context, status server.EmbeddingsSetupStatus, model string) string {
	if failure := v.RepairError(); failure != "" {
		return failure
	}
	// The panel may open before the daemon notices a deletion. Pending bytes
	// alone can mean an optional upgrade to an otherwise usable installation.
	if status.Enabled && status.Provider == "built-in" && status.MissingBytes > 0 && !status.Installing {
		if _, err := checkLocalInstallation(ctx, model, true); errors.Is(err, errLocalModelMissing) {
			return errLocalModelMissing.Error()
		}
	}
	return ""
}

func (v *liveVectorServing) SetupStatus(ctx context.Context) (server.EmbeddingsSetupStatus, error) {
	v.mu.Lock()
	status, cfg, missingManager, startupPending, shared := v.setup, v.cfg, v.serving.manager == nil, v.startupPending, v.shared
	v.mu.Unlock()
	status.RecallAutoEnabled = cfg.Vector.Embed.Recall
	if status.Busy || startupPending {
		status.Enabled = cfg.Vector.Enabled
		if startupPending && cfg.Vector.Enabled {
			status.Busy = true
		}
		if !status.Enabled && cfg.DeploymentEmbeddings == nil {
			status.Action = "turn-on"
		}
		return status, nil
	}
	status.Action = ""
	if missingManager && cfg.DeploymentEmbeddings == nil {
		status.Action = "turn-on"
		var err error
		cfg.Vector.Embeddings, err = v.setupEmbeddings(cfg, shared)
		if err != nil {
			return status, setupRequestError(err)
		}
	}
	status, err := embeddingsSetupStatus(ctx, status, cfg)
	if status.Action == "" {
		status.Error = v.modelSetupError(ctx, status, cfg.Vector.Embeddings.BuiltinModel())
	}
	if shared.server {
		status.Provider, status.Server = "configured", sharedServerHost(cfg.Vector.Embeddings)
	}
	return status, err
}

func sharedServerHost(embeddings config.VectorEmbeddingsConfig) string {
	_, server, err := embeddings.Server("")
	if err != nil {
		return ""
	}
	u, err := url.Parse(server.Endpoint)
	if err != nil {
		return ""
	}
	return u.Host
}

// setupEmbeddings returns the embeddings a turn-on would use: the shared
// server in use, else the saved setup.
func (v *liveVectorServing) setupEmbeddings(cfg config.Config, shared sharedChoice) (config.VectorEmbeddingsConfig, error) {
	if shared.server {
		return cfg.Vector.Embeddings, nil
	}
	return cfg.VectorSetupEmbeddings()
}

func embeddingsSetupStatus(ctx context.Context, status server.EmbeddingsSetupStatus, cfg config.Config) (server.EmbeddingsSetupStatus, error) {
	status.Enabled = cfg.Vector.Enabled
	if cfg.DeploymentEmbeddings != nil {
		status.Action = ""
		status.Provider = "configured"
		return status, nil
	}
	if status.Action == "" && !status.Enabled {
		status.Action = "turn-on"
	}
	_, deployment, err := cfg.Vector.Embeddings.Server("")
	if err != nil && cfg.Vector.Embeddings.Model != "" {
		return status, err
	}
	status.Provider = "built-in"
	if deployment.Endpoint != "" {
		status.Provider = "configured"
		if config.IsOllamaDefaultPort(deployment.Endpoint) || deployment.OllamaCPUFallback {
			status.Provider = "ollama"
		}
		return status, nil
	}
	inspected, err := inspectLocalEmbeddings(ctx, embedlocal.Options{Model: cfg.Vector.Embeddings.BuiltinModel(), SkipOllama: deployment.Local})
	if err != nil {
		return status, err
	}
	status.MissingBytes = max(status.MissingBytes, inspected.DownloadBytes)
	if inspected.OllamaAvailable {
		status.Provider = "ollama"
	}
	status.Installing = inspected.Installing && status.Provider != "ollama"
	return status, nil
}

// setupRequestError reports rejected candidate settings as a bad request and
// leaves config read failures internal.
func setupRequestError(err error) error {
	if errors.Is(err, config.ErrInvalidVectorSetup) {
		return fmt.Errorf("%w: %w", vector.ErrInvalidBuildRequest, err)
	}
	return err
}

func (v *liveVectorServing) waitStartupBeforeOp(ctx context.Context, onWait func()) (bool, error) {
	v.mu.Lock()
	pending := v.startupPending
	started := v.startupStarted
	done := v.startupDone
	v.mu.Unlock()
	if !pending {
		return false, nil
	}
	if !started || done == nil {
		return false, vector.ErrBuildRunning
	}
	if onWait != nil {
		onWait()
	}
	select {
	case <-done:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (v *liveVectorServing) Setup(approvedBytes int64) error {
	return v.setupWithWait(approvedBytes, nil)
}

func (v *liveVectorServing) setupWithWait(_ int64, onWait func()) error {
	waitedForStartup, err := v.waitStartupBeforeOp(v.ctx, onWait)
	if err != nil {
		return err
	}
	status, err := v.SetupStatus(v.ctx)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.startupPending || v.setup.Busy || v.paused {
		return vector.ErrBuildRunning
	}
	if waitedForStartup && status.Action != "turn-on" && v.serving.manager != nil && v.cfg.Vector.Enabled {
		return nil
	}
	embeddings := v.cfg.Vector.Embeddings
	if v.serving.manager == nil {
		embeddings, err = v.setupEmbeddings(v.cfg, v.shared)
		if err != nil {
			return setupRequestError(err)
		}
	}
	_, deployment, err := embeddings.Server("")
	if err != nil {
		return setupRequestError(err)
	}
	if status.Action != "turn-on" {
		return fmt.Errorf("%w: setup action is unavailable for the current embeddings provider", vector.ErrInvalidBuildRequest)
	}
	if status.Provider == "built-in" {
		deployment.Local = true
	}
	release, ok := v.idle.BeginWork()
	if !ok {
		return errors.New("server is shutting down")
	}
	v.setup = server.EmbeddingsSetupStatus{Busy: true, Action: "turn-on"}
	done := make(chan struct{})
	v.done = done
	go func() {
		defer release()
		err := v.activate(deployment, status.Provider == "built-in")
		v.mu.Lock()
		v.setup.Busy = false
		if err != nil {
			v.setup.Error = err.Error()
		} else {
			v.setup.Action = ""
		}
		manager := v.serving.manager
		close(done)
		v.mu.Unlock()
		if err == nil && manager != nil {
			manager.Wait()
		}
	}()
	return nil
}

// PauseBuilds blocks new setup and builds while a server switch is in progress.
func (v *liveVectorServing) PauseBuilds(ctx context.Context, onWait func()) (func(), <-chan struct{}, error) {
	for {
		if _, err := v.waitStartupBeforeOp(ctx, onWait); err != nil {
			return nil, nil, err
		}
		v.mu.Lock()
		if v.paused {
			v.mu.Unlock()
			return nil, nil, vector.ErrBuildRunning
		}
		if v.startupPending {
			v.mu.Unlock()
			continue
		}
		if !v.setup.Busy {
			v.paused = true
			managers := []*vector.Manager{v.serving.manager, v.serving.recallManager}
			v.mu.Unlock()
			var releases []func()
			release := sync.OnceFunc(func() {
				for _, fn := range releases {
					fn()
				}
				v.mu.Lock()
				v.switchLockRelease = nil
				v.paused = false
				v.mu.Unlock()
			})
			if managers[0] == nil && managers[1] == nil {
				lock, err := waitForEmbeddingsWriteLockWithWait(ctx, v.cfg.DataDir, onWait)
				if err != nil {
					release()
					return nil, nil, err
				}
				lockRelease := sync.OnceFunc(func() { _ = lock.Close() })
				v.mu.Lock()
				if err := v.ctx.Err(); err != nil {
					v.mu.Unlock()
					lockRelease()
					release()
					return nil, nil, err
				}
				v.switchLockRelease = lockRelease
				v.mu.Unlock()
				releases = append(releases, lockRelease)
			}
			for _, manager := range managers {
				if manager == nil {
					continue
				}
				fn, err := manager.Pause(ctx, onWait)
				if err != nil {
					release()
					return nil, nil, err
				}
				releases = append(releases, fn)
			}
			return release, v.ctx.Done(), nil
		}
		done := v.done
		v.mu.Unlock()
		if onWait != nil {
			onWait()
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func (v *liveVectorServing) activate(deployment config.VectorEmbeddingsServerConfig, builtin bool) error {
	cfg := v.cfg
	_, err := resolveLocalEmbeddings(v.ctx, cfg.Vector.Embeddings.BuiltinModel(), deployment, embedconfig.RoleDocument,
		func(context.Context, int64) (bool, error) { return true, nil },
		func(done, total int64) {
			v.mu.Lock()
			v.setup.DownloadedBytes, v.setup.TotalBytes = done, total
			v.mu.Unlock()
		},
	)
	if err != nil {
		return err
	}
	if v.serving.manager == nil {
		v.mu.Lock()
		shared := v.shared.server
		v.mu.Unlock()
		// A shared server stays in memory; saving would replace it.
		if !shared {
			if err := cfg.SaveVectorSetup(); err != nil {
				return err
			}
			cfg, err = v.reload()
			if err != nil {
				return err
			}
		}
		status, err := embeddingsSetupStatus(v.ctx, server.EmbeddingsSetupStatus{}, cfg)
		builtin = builtin && err == nil && status.Provider == "built-in"
		// Opening can wait on another process's write lock; status stays available.
		serving, err := setupVectorServing(v.ctx, cfg, v.database, v.idle)
		if err != nil {
			return err
		}
		v.mu.Lock()
		v.serving, v.cfg = serving, cfg
		v.push.reconfigure(cfg)
		if serving.manager == nil {
			v.mu.Unlock()
			return errors.New("Another process may be using search. Close it and retry.") //nolint:staticcheck // ST1005: This recovery message appears directly in the UI.
		}
		v.startSchedulers()
		v.mu.Unlock()
	}
	err = v.serving.manager.StartBuild(vector.BuildRequest{IncludeAutomated: cfg.Vector.IncludeAutomated})
	if errors.Is(err, vector.ErrBuildRunning) {
		err = nil
	}
	if err == nil && builtin {
		if err := embedlocal.RecordChoice(); err != nil {
			log.Printf("search by meaning: record shared choice: %v", err)
		}
	}
	return err
}
