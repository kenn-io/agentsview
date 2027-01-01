package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
	"go.kenn.io/agentsview/internal/rawderive"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/storage"
)

// Friction rules are part of the version so a rules change reaches existing
// hosted sessions through the same reparse rollout as a parser change.
func rawProcessingVersion() string {
	return fmt.Sprintf("parser-data-%d+%s/runtime-%d", db.CurrentDataVersion(), friction.RulesVersion, rawderive.ParserRuntimeVersion)
}

type hostedRawParser interface {
	rawderive.SourceParser
	Preflight(context.Context) error
}

var newHostedRawParser = func(timeout time.Duration) (hostedRawParser, error) {
	return rawderive.NewSubprocessParser(timeout)
}

// pgRawRuntime owns one bounded sequential worker/maintenance loop. Stop joins
// all materialization/parser work before custody and database owners may close.
type pgRawRuntime struct {
	mu               sync.Mutex
	stopped, started bool
	cancel           context.CancelFunc
	done             chan struct{}
	ctx              context.Context
	batch            func(context.Context)
	interval         time.Duration
}

func newPGRawRuntime(parent context.Context, interval time.Duration, batch func(context.Context)) *pgRawRuntime {
	ctx, cancel := context.WithCancel(parent)
	return &pgRawRuntime{ctx: ctx, cancel: cancel, done: make(chan struct{}), batch: batch, interval: interval}
}

func (r *pgRawRuntime) Start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started || r.stopped {
		return
	}
	r.started = true
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		for {
			if r.ctx.Err() != nil {
				return
			}
			r.batch(r.ctx)
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (r *pgRawRuntime) Stop() {
	r.mu.Lock()
	r.stopped = true
	r.cancel()
	started := r.started
	r.mu.Unlock()
	if started {
		<-r.done
	}
}

func prepareHostedPGServe(ctx context.Context, app config.Config, pg config.PGConfig, basePath string, pprof bool) (replicaServeStartup, error) {
	if err := pg.ValidateRawDerivation(app.RequireAuth); err != nil {
		return replicaServeStartup{}, err
	}
	if pg.RawDerivation && app.ToolResultImages == config.ToolResultImagesOffload {
		return replicaServeStartup{}, errors.New("tool_result_images = offload is not supported for hosted raw derivation; use keep or drop")
	}
	cli.ApplyClassifierConfig(app)
	store, err := postgres.NewHostedServeStore(ctx, pg.URL, pg.Schema, pg.RawTenant, pg.AllowInsecure)
	if err != nil {
		return replicaServeStartup{}, err
	}
	if err := configureFrictionSeatPatterns(app, store); err != nil {
		log.Printf("friction seat patterns disabled: %v", err)
	}
	database := store.DB()
	if database == nil {
		_ = store.Close()
		return replicaServeStartup{}, errors.New("hosted store has no database")
	}
	ctx, stop := signal.NotifyContext(ctx, shutdownSignals()...)
	warmer := vectors.NewQueryWarmer(ctx)
	var runtime *pgRawRuntime
	var embeddingRuntime *pgRawRuntime
	var pricingRuntime *poller.Scheduler
	var closeUploads func() error
	var listener net.Listener
	custody := &pgRawSyncCustody{dataDir: app.DataDir, tenant: pg.RawTenant, limits: rawsync.DefaultManifestLimits(), version: rawProcessingVersion()}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			stop()
			warmer.Wait()
			if runtime != nil {
				runtime.Stop()
			}
			if embeddingRuntime != nil {
				embeddingRuntime.Stop()
			}
			if pricingRuntime != nil {
				pricingRuntime.Wait()
			}
			// The server closes the listener when it shuts down; this covers
			// a startup that fails before serving.
			if listener != nil {
				if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					log.Print("hosted serve listener cleanup failed")
				}
			}
			if closeUploads != nil {
				if err := closeUploads(); err != nil {
					log.Print("hosted raw upload cleanup failed")
				}
			}
			if err := custody.Close(); err != nil {
				log.Print("hosted raw custody cleanup failed")
			}
			if err := store.Close(); err != nil {
				log.Print("hosted raw database cleanup failed")
			}
		})
	}
	fail := func(err error) (replicaServeStartup, error) { cleanup(); return replicaServeStartup{}, err }
	if err = daemonctl.ApplyRequiredCursorSecret(store, app); err != nil {
		return fail(err)
	}
	store.SetCustomPricing(app.CustomModelPricing)
	if err = postgres.CheckHostedRuntimeWritable(ctx, database, pg.Schema, app.ArchiveContent); err != nil {
		return fail(err)
	}
	if err = store.DetectInsightGenerationAvailability(ctx); err != nil {
		return fail(err)
	}
	metadata, err := postgres.NewHostedRawIngestStore(database, pg.RawTenant, custody.version)
	if err != nil {
		return fail(err)
	}
	custody.metadata = metadata
	authStore, err := postgres.NewTenantRawDeviceAuthStore(database, pg.RawTenant)
	if err != nil {
		return fail(err)
	}
	auth, err := rawsync.NewDeviceAuthService(authStore, pgRawSyncTokenTTL)
	if err != nil {
		return fail(err)
	}
	if pg.RawDerivation && app.Vector.Enabled && !app.ArchiveContent.UsageOnly() {
		fingerprint := vectors.VectorGeneration(app.Vector.Embeddings).Fingerprint()
		if err = postgres.CheckHostedVectorPrivileges(ctx, database, pg.Schema, fingerprint); err != nil {
			return fail(err)
		}
	}
	if err = vectors.WireReplicaVectorSearch(ctx, app, pgReplica{}, store, "hosted pg serve", warmer); err != nil {
		return fail(err)
	}
	if pg.RawDerivation {
		poll, attempt, maxAttempts := pg.RawWorkerBounds()
		isolated, err := newHostedRawParser(time.Duration(attempt) * time.Second)
		if err != nil {
			return fail(err)
		}
		if err = isolated.Preflight(ctx); err != nil {
			return fail(err)
		}
		retry := rawderive.RetryPolicy{Base: time.Second, Maximum: time.Minute, MaxAttempts: maxAttempts}
		sink, err := postgres.NewRawProjectionStore(ctx, database, hostedRawProjectionOptions(app, pg.RawTenant, retry))
		if err != nil {
			return fail(err)
		}
		worker, err := rawderive.NewWorker(rawderive.WorkerConfig{
			Queue: metadata, Manifests: rawderive.ManifestLoader{Store: custody, Limits: custody.limits},
			Materializer: rawderive.Materializer{Store: custody, BaseDir: os.TempDir(), MaxTotalBytes: rawderive.MaxMaterializedBytes}, Parser: isolated, Projection: sink,
			Owner: fmt.Sprintf("hosted-%d", os.Getpid()), BatchSize: 1, LeaseDuration: time.Minute, HeartbeatInterval: 10 * time.Second, AttemptTimeout: time.Duration(attempt) * time.Second,
			RetryBase: retry.Base, RetryMax: retry.Maximum, MaxAttempts: retry.MaxAttempts,
		})
		if err != nil {
			return fail(err)
		}
		runtime = newPGRawRuntime(ctx, time.Duration(poll)*time.Second, func(ctx context.Context) {
			result, err := worker.RunBatch(ctx)
			if err != nil && ctx.Err() == nil {
				log.Printf("hosted raw worker: claimed=%d succeeded=%d retried=%d failed=%d; batch failed", result.Claimed, result.Succeeded, result.Retried, result.Failed)
			}
			if ctx.Err() != nil {
				return
			}
			maintenance, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if _, err = sink.SettlePendingSignals(maintenance, 64); err != nil && ctx.Err() == nil {
				log.Print("hosted raw pending-signal maintenance failed")
			}
		})
		embeddingRuntime, err = prepareHostedEmbeddings(ctx, app, store, time.Duration(poll)*time.Second)
		if err != nil {
			return fail(err)
		}
	}
	rtOpts := daemonctl.ServeRuntimeOptions{Mode: "pg-serve", BasePath: basePath, RequestedPort: app.Port}
	app, listener, err = daemonctl.ClaimServeRuntimeConfig(ctx, app, rtOpts)
	if err != nil {
		return fail(err)
	}
	rtOpts.Listener = listener
	uploadOption, closeUploadStore, err := preparePGRawSyncUploads(ctx, app.DataDir, database, custody)
	if err != nil {
		return fail(err)
	}
	closeUploads = closeUploadStore
	opts := []server.Option{server.WithVersion(server.VersionInfo{Version: buildinfo.Version, Commit: buildinfo.Commit, BuildDate: buildinfo.BuildDate, ReadOnly: true, InsightGenerationAvailable: store.InsightGenerationAvailable()}), server.WithDataDir(app.DataDir), server.WithBaseContext(ctx), server.WithPprof(pprof), server.WithRawSyncServices(auth, custody), server.WithRawSyncStatus(metadata), server.WithRawSyncDerivation(pg.RawDerivation), server.WithRawSyncJobHealth(metadata), server.WithRawSyncTenant(pg.RawTenant), uploadOption, pgKataConn(app)}
	if basePath != "" {
		opts = append(opts, server.WithBasePath(basePath))
	}
	startup := replicaServeStartup{cfg: app, ctx: ctx, rtOpts: rtOpts, srv: server.New(app, store, nil, opts...), cleanup: cleanup}
	startup.startWorker = func() {
		pricingRuntime = poller.Start(ctx, poller.Job{
			Name: pricingRefreshJobName, Interval: pricingRefreshInterval,
			Jitter: pricingRefreshJitter, Cooldown: pricingrefresh.RefreshCooldown,
			RunAtStart: true, Run: func(ctx context.Context) error {
				return pricingrefresh.RefreshStore(ctx, postgres.NewPricingStore(database), pricing.FetchCatalogContext)
			},
		})
		if runtime != nil {
			runtime.Start()
		}
		if embeddingRuntime != nil {
			embeddingRuntime.Start()
		}
	}
	return startup, nil
}

func newPGHostedProvisionCommand() *cobra.Command {
	return &cobra.Command{Use: "hosted-provision [target]", Short: "Explicitly provision one hosted tenant schema using the configured owner connection", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.LoadMinimalFor(config.ScopePG | config.ScopeVector)
		if err != nil {
			return err
		}
		target := ""
		if len(args) > 0 {
			target = args[0]
		}
		pg, err := cfg.ResolvePGTarget(target)
		if err != nil {
			return err
		}
		if pg.RawTenant == "" {
			return errors.New("hosted-provision requires raw_tenant in the selected PG target")
		}
		cli.ApplyClassifierConfig(cfg)
		database, err := postgres.Open(cmd.Context(), pg.URL, pg.Schema, pg.AllowInsecure)
		if err != nil {
			return errors.New("opening hosted owner connection failed")
		}
		defer database.Close()
		if err = postgres.EnsureHostedTenant(cmd.Context(), database, pg.Schema, pg.RawTenant); err != nil {
			return fmt.Errorf("hosted provisioning failed: %w", err)
		}
		if cfg.Vector.Enabled && !cfg.ArchiveContent.UsageOnly() {
			gen := vectors.VectorGeneration(cfg.Vector.Embeddings)
			info := storage.VectorGenerationInfo{Fingerprint: gen.Fingerprint(), Model: gen.Model, Dimension: gen.Dimensions, Params: gen.Params}
			if err = postgres.ProvisionHostedVector(cmd.Context(), database, pg.Schema, pg.RawTenant, info); err != nil {
				return fmt.Errorf("hosted provisioning failed: %w", err)
			}
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Hosted tenant schema provisioned. Use a restricted tenant runtime connection to serve.")
		return nil
	}}
}

func newPGRawReparseCommand() *cobra.Command {
	var runID string
	var batch int
	var repair bool
	cmd := &cobra.Command{Use: "raw-reparse [target]", Short: "Schedule current raw heads or repair failed jobs in one bounded batch for this parser version", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !repair && strings.TrimSpace(runID) == "" {
			return errors.New("raw-reparse requires --run-id")
		}
		cfg, err := config.LoadMinimalFor(config.ScopePG)
		if err != nil {
			return err
		}
		target := ""
		if len(args) > 0 {
			target = args[0]
		}
		pg, err := cfg.ResolvePGTarget(target)
		if err != nil {
			return err
		}
		if err = cfg.ValidatePGRawDerivation(pg); err != nil {
			return err
		}
		if pg.RawTenant == "" {
			return errors.New("raw-reparse requires raw_tenant")
		}
		store, err := postgres.NewHostedStore(cmd.Context(), pg.URL, pg.Schema, pg.RawTenant, pg.AllowInsecure)
		if err != nil {
			return err
		}
		defer store.Close()
		sink, err := postgres.NewRawProjectionStore(cmd.Context(), store.DB(), postgres.RawProjectionOptions{Tenant: pg.RawTenant})
		if err != nil {
			return err
		}
		if repair {
			count, err := sink.RepairFailedJobs(cmd.Context(), rawProcessingVersion(), batch)
			if err != nil {
				return err
			}
			jobs := "jobs"
			if count == 1 {
				jobs = "job"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Rescheduled %d failed %s\n", count, jobs)
			return nil
		}
		result, err := sink.ScheduleCurrentHeads(cmd.Context(), runID, rawProcessingVersion(), batch)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Selected %d current heads; complete=%t\n", result.Selected, result.Done)
		return nil
	}}
	cmd.Flags().StringVar(&runID, "run-id", "", "Durable rollout checkpoint ID; reuse to resume")
	cmd.Flags().IntVar(&batch, "batch-size", 64, "Maximum current heads to schedule or failed jobs to repair in this invocation (1-256)")
	cmd.Flags().BoolVar(&repair, "repair", false, "Reschedule failed jobs for this parser version")
	cmd.MarkFlagsMutuallyExclusive("repair", "run-id")
	cmd.MarkFlagsOneRequired("repair", "run-id")
	return cmd
}

func hostedRawProjectionOptions(app config.Config, tenant string, retry rawderive.RetryPolicy) postgres.RawProjectionOptions {
	blocked := ingest.BlockedCategorySet(app.ResultContentBlockedCategories)
	return postgres.RawProjectionOptions{Tenant: tenant, RetryPolicy: retry, Content: ingest.ContentOptions{ArchiveContent: app.ArchiveContent, ToolResultImages: app.ToolResultImages, BlockedResultCategories: blocked}}
}
