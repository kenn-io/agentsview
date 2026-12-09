package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawupload"
	"go.kenn.io/agentsview/internal/rawwatch"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

const (
	defaultRawSyncDebounce   = 2 * time.Second
	defaultRawSyncAudit      = 15 * time.Minute
	defaultRawSyncRetry      = time.Minute
	defaultRawSyncAuditLimit = 128
)

var (
	errNoRawCaptureProviders     = errors.New("no configured provider supports raw capture")
	errRawSyncServerRequired     = errors.New("--server or AGENTSVIEW_RAW_SYNC_URL is required")
	errRawSyncServerInvalid      = errors.New("raw-sync server URL is invalid")
	errRawSyncServerCredentials  = errors.New("raw-sync server URL must not contain credentials")
	errRawSyncServerHTTPS        = errors.New("raw-sync server URL must use HTTPS")
	errRawSyncServerLoopback     = errors.New("insecure raw-sync HTTP is limited to loopback")
	errRawSyncDeviceIDRequired   = errors.New("--device-id or AGENTSVIEW_RAW_SYNC_DEVICE_ID is required")
	errRawSyncCredentialRequired = errors.New("AGENTSVIEW_RAW_SYNC_CREDENTIAL or [raw_sync] credential_file is required")
)

type rawSyncWatchConfig struct {
	Server            string
	DeviceID          string
	AllowInsecureHTTP bool
	Debounce          time.Duration
	Interval          time.Duration
	AuditLimit        int
}

type rawSyncRootRegistrar interface {
	RegisterRoots([]syncpkg.WatchRoot, int) []syncpkg.RecursiveWatchResult
}

type rawSyncLoopWorker interface {
	AuditAll(context.Context) error
	Drain(context.Context) error
}

func newRawSyncCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "raw-sync",
		Short:        "Capture and upload provider-owned raw session sources",
		Long:         "Capture and upload provider-owned source artifacts to the configured raw-sync server, keeping durable local progress.",
		GroupID:      groupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newRawSyncWatchCommand())
	cmd.AddCommand(newRawSyncBackfillCommand())
	cmd.AddCommand(newRawSyncStatusCommand())
	cmd.AddCommand(newRawSyncCleanUploadsCommand())
	cmd.AddCommand(newRawSyncServerStatusCommand())
	return cmd
}

func newRawSyncWatchCommand() *cobra.Command {
	cfg := rawSyncWatchConfig{}
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Continuously capture and upload raw session sources",
		Long: "Continuously capture and upload raw session sources.\n\n" +
			"The device credential is read from AGENTSVIEW_RAW_SYNC_CREDENTIAL or " +
			"[raw_sync] credential_file; it cannot be passed as an argument.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(
				cmd.Context(), os.Interrupt, syscall.SIGTERM,
			)
			defer stop()
			if err := runRawSyncWatch(ctx, cfg); err != nil {
				return fmt.Errorf("raw-sync watch: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&cfg.Server, "server", "", "Raw-sync server URL (or AGENTSVIEW_RAW_SYNC_URL)")
	cmd.Flags().StringVar(&cfg.DeviceID, "device-id", "", "Provisioned device ID (or AGENTSVIEW_RAW_SYNC_DEVICE_ID)")
	cmd.Flags().BoolVar(&cfg.AllowInsecureHTTP, "allow-insecure-http", false, "Allow HTTP only for a loopback raw-sync server")
	cmd.Flags().DurationVar(&cfg.Debounce, "debounce", defaultRawSyncDebounce, "Coalesce window for filesystem changes")
	cmd.Flags().DurationVar(&cfg.Interval, "interval", defaultRawSyncAudit, "Bounded full-source audit interval")
	cmd.Flags().IntVar(&cfg.AuditLimit, "audit-limit", defaultRawSyncAuditLimit, "Maximum source work per provider audit")
	return cmd
}

func newRawSyncStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "status",
		Short:        "Show durable laptop raw-sync status",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := runRawSyncStatus(cmd.Context(), cmd.OutOrStdout()); err != nil {
				return fmt.Errorf("raw-sync status: %w", err)
			}
			return nil
		},
	}
}

type rawSyncConnection struct {
	Server            string
	DeviceID          string
	Credential        string
	AllowInsecureHTTP bool
}

type rawSyncRuntime struct {
	store     *rawcheckpoint.Store
	auditor   *rawwatch.Auditor
	worker    *rawwatch.Worker
	providers []parser.Provider
	roots     []syncpkg.WatchRoot
}

func (r *rawSyncRuntime) Close() error {
	if r == nil {
		return nil
	}
	if r.auditor != nil {
		r.auditor.Close()
	}
	if r.store == nil {
		return nil
	}
	return r.store.Close()
}

func resolveRawSyncConnection(
	appCfg config.Config,
	flagServer, flagDeviceID string,
	flagAllowInsecure bool,
) (rawSyncConnection, error) {
	conn := rawSyncConnection{
		Server: firstNonempty(
			flagServer, os.Getenv("AGENTSVIEW_RAW_SYNC_URL"), appCfg.RawSync.Server,
		),
		DeviceID: firstNonempty(
			flagDeviceID, os.Getenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID"), appCfg.RawSync.DeviceID,
		),
		AllowInsecureHTTP: flagAllowInsecure || appCfg.RawSync.AllowInsecureHTTP,
	}
	credential, err := appCfg.RawSync.ResolveCredential()
	if err != nil {
		return rawSyncConnection{}, err
	}
	conn.Credential = credential
	if err := validateRawSyncConnection(
		conn.Server, conn.DeviceID, conn.Credential, conn.AllowInsecureHTTP,
	); err != nil {
		return rawSyncConnection{}, err
	}
	return conn, nil
}

func openRawSyncRuntime(
	ctx context.Context,
	appCfg config.Config,
	conn rawSyncConnection,
	auditLimit int,
) (*rawSyncRuntime, error) {
	providers, roots, err := rawSyncProvidersAndRoots(ctx, appCfg)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, errNoRawCaptureProviders
	}
	checkpointPath := rawSyncCheckpointPath(appCfg.DataDir)
	store, err := rawcheckpoint.Open(ctx, checkpointPath)
	if err != nil {
		return nil, err
	}
	if err := store.EnsureDevice(ctx, conn.DeviceID); err != nil {
		_ = store.Close()
		return nil, err
	}
	if err := store.EnsureDestination(ctx, conn.Server); err != nil {
		_ = store.Close()
		return nil, err
	}
	client, err := rawclient.NewClient(rawclient.Config{
		BaseURL: conn.Server, DeviceID: conn.DeviceID, Credential: conn.Credential,
	})
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	capturer := rawcapture.New(store)
	auditor := rawwatch.NewAuditor(store, capturer, auditLimit)
	worker := rawwatch.NewWorker(
		providers,
		capturer,
		auditor,
		rawupload.New(store, client, conn.DeviceID),
	)
	return &rawSyncRuntime{
		store:     store,
		auditor:   auditor,
		worker:    worker,
		providers: providers,
		roots:     roots,
	}, nil
}

// classifyDaemonRawSyncConfigError maps connection/credential config errors to
// fixed, path-free, flag-free messages safe for daemon status, HTTP API, UI,
// and logs.
func classifyDaemonRawSyncConfigError(err error) string {
	switch {
	case errors.Is(err, config.ErrRawSyncCredentialFile):
		return "credential_file is unreadable or not owner-only (0600)"
	case errors.Is(err, errRawSyncServerRequired):
		return "[raw_sync] server is required"
	case errors.Is(err, errRawSyncServerInvalid):
		return "raw-sync server URL is invalid"
	case errors.Is(err, errRawSyncServerCredentials):
		return "raw-sync server URL must not contain credentials"
	case errors.Is(err, errRawSyncServerHTTPS):
		return "raw-sync server URL must use HTTPS"
	case errors.Is(err, errRawSyncServerLoopback):
		return "insecure raw-sync HTTP is limited to loopback"
	case errors.Is(err, errRawSyncDeviceIDRequired):
		return "[raw_sync] device_id is required"
	case errors.Is(err, errRawSyncCredentialRequired):
		return "[raw_sync] credential_file or AGENTSVIEW_RAW_SYNC_CREDENTIAL is required"
	default:
		return "raw-sync configuration is invalid"
	}
}

func rawSyncStoreLockedError() error {
	return fmt.Errorf("%w: another raw-sync process (such as the daemon with [raw_sync] upload = true) holds the checkpoint lock; stop the daemon, or set upload = false and restart it, first", rawcheckpoint.ErrStoreLocked)
}

func rawSyncErrorSuffix(err error) string {
	reason := rawwatch.ClassifyError(err)
	if reason == "" {
		return ""
	}
	return ": " + reason
}

func runRawSyncWatch(ctx context.Context, watchCfg rawSyncWatchConfig) error {
	appCfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if err != nil {
		return err
	}
	conn, err := resolveRawSyncConnection(
		appCfg, watchCfg.Server, watchCfg.DeviceID, watchCfg.AllowInsecureHTTP,
	)
	if err != nil {
		return err
	}
	watchCfg.Server = conn.Server
	watchCfg.DeviceID = conn.DeviceID
	watchCfg.AllowInsecureHTTP = conn.AllowInsecureHTTP
	if err := validateRawSyncWatchConfig(watchCfg, conn.Credential); err != nil {
		return err
	}
	archiveOnly, err := archiveModeAfterRecovery(ctx, appCfg)
	if err != nil {
		return err
	}
	if archiveOnly {
		return db.ErrArchiveOnly
	}
	rt, err := openRawSyncRuntime(ctx, appCfg, conn, watchCfg.AuditLimit)
	if err != nil {
		if errors.Is(err, rawcheckpoint.ErrStoreLocked) {
			return rawSyncStoreLockedError()
		}
		return err
	}
	defer rt.Close()
	watcher, err := syncpkg.NewWatcherWithCallback(
		watchCfg.Debounce,
		watchCfg.Debounce,
		rawSyncWatchCallback(rt.worker.HandleBatch),
		appCfg.WatchExcludePatterns,
		syncpkg.WatcherOptions{},
	)
	if err != nil {
		return err
	}
	defer watcher.Stop()
	pendingRoots, uncovered := registerRawSyncRoots(watcher, rt.roots)
	if uncovered != 0 {
		log.Printf("warning: raw-sync watcher has %d uncovered roots; registration retry and periodic audit remain active", uncovered)
	}
	if err := watcher.StartCollecting(); err != nil {
		return err
	}
	if err := rt.worker.AuditAll(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		log.Printf("warning: initial raw-sync audit failed%s; periodic repair remains active", rawSyncErrorSuffix(err))
	}
	watcher.OpenDispatch()
	refreshRoots := func() error {
		var err error
		pendingRoots, err = refreshRawSyncRoots(watcher, pendingRoots)
		return err
	}
	return runRawSyncLoop(
		ctx, rt.worker, watchCfg.Interval, defaultRawSyncRetry, refreshRoots,
	)
}

func runRawSyncLoop(
	ctx context.Context,
	worker rawSyncLoopWorker,
	auditInterval time.Duration,
	retryInterval time.Duration,
	refreshRoots func() error,
) error {
	audit := time.NewTicker(auditInterval)
	retry := time.NewTicker(retryInterval)
	defer audit.Stop()
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-audit.C:
			if err := worker.AuditAll(ctx); err != nil && ctx.Err() == nil {
				log.Printf("warning: raw-sync audit failed%s", rawSyncErrorSuffix(err))
			}
		case <-retry.C:
			if refreshRoots != nil {
				if err := refreshRoots(); err != nil && ctx.Err() == nil {
					log.Printf("warning: raw-sync watcher registration retry failed%s", rawSyncErrorSuffix(err))
				}
			}
			if err := worker.Drain(ctx); err != nil && ctx.Err() == nil {
				log.Printf("warning: raw-sync upload retry failed%s", rawSyncErrorSuffix(err))
			}
		}
	}
}

func registerRawSyncRoots(
	registrar rawSyncRootRegistrar,
	roots []syncpkg.WatchRoot,
) ([]syncpkg.WatchRoot, int) {
	pending := make([]syncpkg.WatchRoot, 0, len(roots))
	results := registrar.RegisterRoots(roots, recursiveWatchBudget)
	for i, root := range roots {
		if i >= len(results) ||
			(!results[i].MissingRootLifecycleOwned &&
				(!root.Exists || rawSyncRootUncovered(results[i]))) {
			pending = append(pending, root)
		}
	}
	return pending, len(pending)
}

func rawSyncRootUncovered(result syncpkg.RecursiveWatchResult) bool {
	return result.Err != nil || result.Unwatched != 0 ||
		result.BudgetExhausted || result.ResourceExhausted || result.Watched == 0
}

func refreshRawSyncRoots(
	registrar rawSyncRootRegistrar,
	pending []syncpkg.WatchRoot,
) ([]syncpkg.WatchRoot, error) {
	var ready []syncpkg.WatchRoot
	remaining := make([]syncpkg.WatchRoot, 0, len(pending))
	var errs []error
	for _, root := range pending {
		info, err := os.Stat(root.Path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			remaining = append(remaining, root)
		case err != nil:
			remaining = append(remaining, root)
			errs = append(errs, fmt.Errorf("inspect pending watch root: %w", err))
		case !info.IsDir():
			remaining = append(remaining, root)
		default:
			root.Exists = true
			ready = append(ready, root)
		}
	}
	failed, _ := registerRawSyncRoots(registrar, ready)
	remaining = append(remaining, failed...)
	return remaining, errors.Join(errs...)
}

func validateRawSyncWatchConfig(cfg rawSyncWatchConfig, credential string) error {
	if err := validateRawSyncConnection(
		cfg.Server, cfg.DeviceID, credential, cfg.AllowInsecureHTTP,
	); err != nil {
		return err
	}
	if cfg.Debounce <= 0 || cfg.Interval <= 0 || cfg.AuditLimit <= 0 {
		return errors.New("debounce, interval, and audit-limit must be positive")
	}
	return nil
}

func validateRawSyncConnection(
	server, deviceID, credential string,
	allowInsecureHTTP bool,
) error {
	if strings.TrimSpace(server) == "" {
		return errRawSyncServerRequired
	}
	parsed, err := url.Parse(server)
	if err != nil || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errRawSyncServerInvalid
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errRawSyncServerCredentials
	}
	if parsed.Scheme == "http" {
		if !allowInsecureHTTP {
			return errRawSyncServerHTTPS
		}
		if !rawSyncLoopbackHost(parsed.Hostname()) {
			return errRawSyncServerLoopback
		}
	}
	if strings.TrimSpace(deviceID) == "" {
		return errRawSyncDeviceIDRequired
	}
	if credential == "" {
		return errRawSyncCredentialRequired
	}
	return nil
}

func rawSyncLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type rawSyncWatchError struct {
	retry  syncpkg.WatchBatch
	reason string
}

func (e *rawSyncWatchError) Error() string {
	if e.reason != "" {
		return "raw-sync watcher work failed: " + e.reason
	}
	return "raw-sync watcher work failed"
}

func (e *rawSyncWatchError) WatchRetryBatch() syncpkg.WatchBatch {
	retry := e.retry
	retry.Paths = append([]string(nil), retry.Paths...)
	retry.ReconcileRoots = append([]string(nil), retry.ReconcileRoots...)
	return retry
}

func rawSyncWatchRetryBatch(batch syncpkg.WatchBatch) syncpkg.WatchBatch {
	if batch.FullSync || len(batch.Renames) != 0 {
		return syncpkg.WatchBatch{FullSync: true, LostEvents: batch.LostEvents}
	}
	return syncpkg.WatchBatch{
		Paths:          append([]string(nil), batch.Paths...),
		ReconcileRoots: append([]string(nil), batch.ReconcileRoots...),
		LostEvents:     batch.LostEvents,
	}
}

func rawSyncWatchCallback(
	handle func(context.Context, syncpkg.WatchBatch) error,
) func(context.Context, syncpkg.WatchBatch) error {
	return func(ctx context.Context, batch syncpkg.WatchBatch) error {
		if err := handle(ctx, batch); err != nil {
			return &rawSyncWatchError{
				retry:  rawSyncWatchRetryBatch(batch),
				reason: rawwatch.ClassifyError(err),
			}
		}
		return nil
	}
}

func rawSyncProvidersAndRoots(
	ctx context.Context,
	cfg config.Config,
) ([]parser.Provider, []syncpkg.WatchRoot, error) {
	var providers []parser.Provider
	rootIndex := make(map[string]int)
	var roots []syncpkg.WatchRoot
	for _, factory := range cfg.LocalProviderFactories() {
		if factory.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			continue
		}
		def := factory.Definition()
		providerConfig, err := rawSyncProviderConfig(cfg, def.Type)
		if err != nil {
			return nil, nil, err
		}
		configuredRoots := providerConfig.Roots
		if len(configuredRoots) == 0 {
			continue
		}
		provider := factory.NewProvider(providerConfig)
		watchRoots, err := parser.ResolveWatchRoots(ctx, provider)
		if err != nil {
			return nil, nil, fmt.Errorf("raw-sync watch roots for %s: %w", def.Type, err)
		}
		providers = append(providers, provider)
		for _, planned := range watchRoots {
			path := filepath.Clean(planned.Path)
			info, statErr := os.Stat(path)
			exists := statErr == nil && info != nil && info.IsDir()
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return nil, nil, fmt.Errorf("raw-sync inspect watch root: %w", statErr)
			}
			scope := syncpkg.WatchScope{
				Agent:   string(def.Type),
				SyncDir: rawSyncConfiguredRootForPath(configuredRoots, path),
			}
			if index, found := rootIndex[path]; found {
				if index < 0 || index >= len(roots) {
					return nil, nil, errors.New("raw-sync watch root index is invalid")
				}
				root := &roots[index]
				root.MaxDepth = syncpkg.MergeWatchDepth(
					root.Recursive, root.MaxDepth, planned.Recursive, planned.MaxDepth,
				)
				root.ExtraDirectories = syncpkg.MergeExtraDirectories(
					root.ExtraDirectories, planned.ExtraDirectories,
				)
				root.Recursive = root.Recursive || planned.Recursive
				root.Exists = root.Exists || exists
				if !slices.Contains(root.Scopes, scope) {
					root.Scopes = append(root.Scopes, scope)
				}
				continue
			}
			rootIndex[path] = len(roots)
			roots = append(roots, syncpkg.WatchRoot{
				Path: path, Recursive: planned.Recursive, Exists: exists,
				MaxDepth: syncpkg.MergeWatchDepth(
					planned.Recursive, planned.MaxDepth, false, 0,
				),
				ExtraDirectories: syncpkg.MergeExtraDirectories(nil, planned.ExtraDirectories),
				Scopes:           []syncpkg.WatchScope{scope},
			})
		}
	}
	return providers, roots, nil
}

// rawSyncProviderConfig builds the provider configuration raw sync captures
// with. Watch and backfill share it so both see roots in the same order, which
// decides the owning root of a file under overlapping roots.
func rawSyncProviderConfig(cfg config.Config, agent parser.AgentType) (parser.ProviderConfig, error) {
	roots := rawSyncFilesystemRoots(cfg.ResolveDirs(agent))
	for index, root := range roots {
		absoluteRoot, err := filepath.Abs(root)
		if err != nil {
			return parser.ProviderConfig{}, fmt.Errorf(
				"raw-sync resolve configured root for %s: %w", agent, err,
			)
		}
		roots[index] = absoluteRoot
	}
	if agent == parser.AgentHermes {
		roots = hermesRawSyncRoots(roots, cfg.ProviderMetadata[agent])
	}
	return parser.ProviderConfig{
		Roots: roots, Machine: cfg.LocalSessionMachine(),
		SourceMachines:            cfg.SourceMachines[agent],
		RawCaptureHermesSpellings: agent == parser.AgentHermes,
	}, nil
}

// hermesRawSyncRoots restores, per recorded spelling, the selector that
// configuration resolved away, so each role has its own string. A .../state.db
// stays that file under its resolved parent (an unresolvable parent keeps the
// spelling). A bare .../sessions linking outside its home selects the home's
// state.db; one inside stays <home>/sessions, link leaf kept. A container that
// collides with a real bare sessions root keeps its lexical selector. Any other
// spelling keeps the resolved root unless that string would read as another
// role, and then selects <root>/state.db. Local parsing keeps configured roots.
func hermesRawSyncRoots(roots []string, spellings map[string][]string) []string {
	out := make([]string, 0, len(roots))
	add := func(root string) {
		if !slices.Contains(out, root) {
			out = append(out, root)
		}
	}
	for _, root := range roots {
		names := spellings[root]
		if len(names) == 0 {
			add(root)
			continue
		}
		containerSpelled := slices.ContainsFunc(names, parser.IsHermesProfilesContainerPath)
		collides := parser.HermesRawContainerCollides(root, names)
		for _, spelling := range names {
			name := filepath.Base(spelling)
			home, err := pathutil.ResolveAbsolute(filepath.Dir(spelling))
			switch {
			case name == "state.db" && err != nil:
				add(spelling)
			case name == "state.db",
				name == "sessions" && err == nil && !parser.RawCapturePathWithin(home, root):
				// The selector keeps this directory as the home, named sessions or not.
				add(filepath.Join(home, "state.db"))
			case name == "sessions" && err == nil,
				collides && parser.IsHermesProfilesContainerPath(spelling):
				// Bare: the parent is the home. A colliding container keeps its
				// lexical selector, since a real bare sessions dir selects root.
				add(parser.HermesRawSelector(spelling))
			case name == "sessions" || parser.IsHermesProfilesContainerPath(spelling):
				add(root)
			case containerSpelled || parser.IsHermesProfilesContainerPath(root) ||
				filepath.Base(root) == "sessions" || filepath.Base(root) == "state.db":
				add(filepath.Join(root, "state.db"))
			default:
				add(root)
			}
		}
	}
	return out
}

func rawSyncFilesystemRoots(roots []string) []string {
	return slices.DeleteFunc(append([]string(nil), roots...), func(root string) bool {
		return root == "" || rawSyncS3Root(root)
	})
}

func rawSyncS3Root(root string) bool {
	return strings.HasPrefix(strings.ToLower(root), "s3://")
}

func rawSyncConfiguredRootForPath(configuredRoots []string, watchPath string) string {
	best := ""
	for _, candidate := range configuredRoots {
		candidate = filepath.Clean(candidate)
		relative, err := filepath.Rel(candidate, watchPath)
		if err != nil || relative == ".." || strings.HasPrefix(
			relative, ".."+string(filepath.Separator),
		) {
			continue
		}
		if len(candidate) > len(best) {
			best = candidate
		}
	}
	if best != "" {
		return best
	}
	return watchPath
}

func runRawSyncStatus(ctx context.Context, out io.Writer) error {
	cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if err != nil {
		return err
	}
	report := struct {
		rawcheckpoint.ClientStatus
		UnsupportedEnabledProviders []string `json:"unsupported_enabled_providers,omitempty"`
	}{UnsupportedEnabledProviders: unsupportedRawSyncProviders(cfg)}
	path := rawSyncCheckpointPath(cfg.DataDir)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return writeRawSyncStatus(out, report)
	} else if err != nil {
		return err
	}
	store, err := rawcheckpoint.OpenReadOnly(ctx, path)
	if err != nil {
		return err
	}
	defer store.Close()
	status, err := store.ClientStatus(ctx)
	if err != nil {
		return err
	}
	report.ClientStatus = status
	return writeRawSyncStatus(out, report)
}

func writeRawSyncStatus(out io.Writer, status any) error {
	payload, err := json.Marshal(status)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(payload))
	return err
}

func rawSyncCheckpointPath(dataDir string) string {
	return filepath.Join(dataDir, "raw-sync", "checkpoint.db")
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
