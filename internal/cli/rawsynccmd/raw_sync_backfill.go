package rawsynccmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/crush"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/rawcapture"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawclient"
	"go.kenn.io/agentsview/internal/rawupload"
	"go.kenn.io/agentsview/internal/rawwatch"
)

const defaultRawSyncBackfillBatch = 128

type RawSyncBackfillConfig struct {
	Server            string
	DeviceID          string
	AllowInsecureHTTP bool
	RunID             string
	Providers         []string
	BatchSize         int
	Format            string
}

type rawSyncBackfillProvider struct {
	Provider parser.Provider
	// ConfigEntries are the configured paths; ConfiguredRoots are the
	// provider's normalized capture roots resolved from them.
	ConfigEntries   []string
	ConfiguredRoots []string
	factory         parser.ProviderFactory
	config          parser.ProviderConfig
}

func newRawSyncBackfillCommand() *cobra.Command {
	cfg := RawSyncBackfillConfig{BatchSize: defaultRawSyncBackfillBatch, Format: "human"}
	cmd := &cobra.Command{
		Use:   "backfill",
		Short: "Upload a finite snapshot of configured raw session sources",
		Long: "Upload a finite snapshot of configured raw session sources.\n\n" +
			"The device credential is read from AGENTSVIEW_RAW_SYNC_CREDENTIAL or " +
			"[raw_sync] credential_file; it cannot be passed as an argument.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg.Format = cli.OutputFormat(cmd)
			appCfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if errors.Is(err, config.ErrRawSyncHostedEnv) || errors.Is(err, config.ErrRawSyncConfig) {
				return fmt.Errorf("raw-sync backfill: %w", err)
			}
			if err != nil {
				return errors.New("raw-sync backfill: configuration could not be loaded")
			}
			conn, err := resolveRawSyncConnection(
				appCfg, cfg.Server, cfg.DeviceID, cfg.AllowInsecureHTTP,
			)
			if err != nil {
				return fmt.Errorf("raw-sync backfill: %w", err)
			}
			cfg.Server = conn.Server
			cfg.DeviceID = conn.DeviceID
			cfg.AllowInsecureHTTP = conn.AllowInsecureHTTP
			normalized, err := normalizeRawSyncBackfillConfig(cfg, conn.Credential)
			if err != nil {
				return fmt.Errorf("raw-sync backfill: %w", err)
			}
			ctx, stop := signal.NotifyContext(
				cmd.Context(), os.Interrupt, syscall.SIGTERM,
			)
			defer stop()
			return runRawSyncBackfillWithConfig(
				ctx, cmd.OutOrStdout(), appCfg, normalized, conn.Credential,
			)
		},
	}
	cmd.Flags().StringVar(&cfg.Server, "server", "", "Raw-sync server URL (or AGENTSVIEW_RAW_SYNC_URL)")
	cmd.Flags().StringVar(&cfg.DeviceID, "device-id", "", "Provisioned device ID (or AGENTSVIEW_RAW_SYNC_DEVICE_ID)")
	cmd.Flags().BoolVar(&cfg.AllowInsecureHTTP, "allow-insecure-http", false, "Allow HTTP only for a loopback raw-sync server")
	cmd.Flags().StringVar(&cfg.RunID, "run-id", "", "Stable migration run ID")
	cmd.Flags().StringArrayVar(&cfg.Providers, "provider", nil, "Configured provider to backfill (repeatable)")
	cmd.Flags().IntVar(&cfg.BatchSize, "batch-size", defaultRawSyncBackfillBatch, "Maximum source and upload work per batch (1-512)")
	cli.RegisterFormatFlags(cmd.Flags())
	return cmd
}

func normalizeRawSyncBackfillConfig(
	cfg RawSyncBackfillConfig,
	credential string,
) (RawSyncBackfillConfig, error) {
	connection := rawSyncWatchConfig{
		Server: cfg.Server, DeviceID: cfg.DeviceID,
		AllowInsecureHTTP: cfg.AllowInsecureHTTP,
		Debounce:          time.Second, Interval: time.Second, AuditLimit: 1,
	}
	if err := validateRawSyncWatchConfig(connection, credential); err != nil {
		return cfg, err
	}
	cfg.Server = strings.TrimRight(strings.TrimSpace(cfg.Server), "/")
	if !validRawSyncBackfillRunID(cfg.RunID) {
		return cfg, errors.New("--run-id must be 1-128 letters, digits, '_' or '-'")
	}
	if cfg.BatchSize < 1 || cfg.BatchSize > 512 {
		return cfg, errors.New("--batch-size must be between 1 and 512")
	}
	cfg.Format = strings.ToLower(strings.TrimSpace(cfg.Format))
	if cfg.Format != "human" && cfg.Format != "json" {
		return cfg, errors.New("--format must be human or json")
	}
	providers := make([]string, 0, len(cfg.Providers))
	for _, value := range cfg.Providers {
		name := strings.ToLower(strings.TrimSpace(value))
		if name == "" || !validRawSyncProviderName(name) {
			return cfg, errors.New("--provider requires a configured provider name")
		}
		providers = append(providers, name)
	}
	if len(providers) == 0 {
		return cfg, errors.New("at least one --provider is required")
	}
	slices.Sort(providers)
	cfg.Providers = slices.Compact(providers)
	return cfg, nil
}

func validRawSyncBackfillRunID(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, c := range value {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
			(c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func validRawSyncProviderName(value string) bool {
	for _, c := range value {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return value != ""
}

func selectRawSyncBackfillProviders(
	cfg config.Config,
	names []string,
) ([]rawSyncBackfillProvider, error) {
	names = append([]string(nil), names...)
	for index := range names {
		names[index] = strings.ToLower(strings.TrimSpace(names[index]))
	}
	slices.Sort(names)
	names = slices.Compact(names)
	factories := make(map[parser.AgentType]parser.ProviderFactory)
	for _, factory := range providers.Local(cfg.ProviderMetadata, cfg.AgentDisabled) {
		factories[factory.Definition().Type] = factory
	}
	selected := make([]rawSyncBackfillProvider, 0, len(names))
	for _, name := range names {
		typ := parser.AgentType(name)
		factory, ok := factories[typ]
		if !ok {
			return nil, errors.New("selected provider is not configured")
		}
		if factory.Capabilities().RawCapture.Support != parser.CapabilitySupported {
			return nil, errors.New("selected provider does not support raw capture")
		}
		providerConfig, err := rawSyncProviderConfig(cfg, typ)
		if err != nil {
			return nil, errors.New("could not resolve a selected provider root")
		}
		entries := slices.Clone(providerConfig.Roots)
		provider := factory.NewProvider(providerConfig)
		// Bind the provider's normalized roots, such as a Goose home resolved
		// to its sessions directory, so capture plans fall inside the selection.
		roots := entries
		if normalized, ok := provider.(interface{ ConfiguredRoots() []string }); ok {
			roots = rawSyncFilesystemRoots(normalized.ConfiguredRoots())
		}
		if roots, err = uniqueRawSyncBackfillRoots(roots); err != nil {
			return nil, err
		}
		if len(roots) == 0 {
			return nil, errors.New("selected provider has no configured filesystem roots")
		}
		selected = append(selected, rawSyncBackfillProvider{
			Provider: provider, ConfigEntries: entries, ConfiguredRoots: roots,
			factory: factory, config: providerConfig,
		})
	}
	return selected, nil
}

// uniqueRawSyncBackfillRoots keeps the provider's root order, which decides
// the owning root of a file under overlapping roots.
func uniqueRawSyncBackfillRoots(roots []string) ([]string, error) {
	unique := make([]string, 0, len(roots))
	for _, root := range roots {
		absolute, err := filepath.Abs(root)
		if err != nil {
			return nil, errors.New("could not resolve a selected provider root")
		}
		absolute = filepath.Clean(absolute)
		if !slices.Contains(unique, absolute) {
			unique = append(unique, absolute)
		}
	}
	return unique, nil
}

func RunRawSyncBackfill(
	ctx context.Context,
	out io.Writer,
	cfg RawSyncBackfillConfig,
	credential string,
) error {
	appCfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
	if errors.Is(err, config.ErrRawSyncHostedEnv) || errors.Is(err, config.ErrRawSyncConfig) {
		return fmt.Errorf("raw-sync backfill: %w", err)
	}
	if err != nil {
		return errors.New("raw-sync backfill: configuration could not be loaded")
	}
	return runRawSyncBackfillWithConfig(ctx, out, appCfg, cfg, credential)
}

func runRawSyncBackfillWithConfig(
	ctx context.Context,
	out io.Writer,
	appCfg config.Config,
	cfg RawSyncBackfillConfig,
	credential string,
) error {
	archiveOnly, err := daemonctl.ArchiveModeAfterRecovery(ctx, appCfg)
	if err != nil {
		return err
	}
	if archiveOnly {
		return db.ErrArchiveOnly
	}
	selected, err := selectRawSyncBackfillProviders(appCfg, cfg.Providers)
	if err != nil {
		return fmt.Errorf("raw-sync backfill: %w", err)
	}
	store, err := rawcheckpoint.Open(ctx, RawSyncCheckpointPath(appCfg.DataDir))
	if err != nil {
		if errors.Is(err, rawcheckpoint.ErrStoreLocked) {
			return fmt.Errorf("raw-sync backfill: %w", rawSyncStoreLockedError())
		}
		return errors.New("raw-sync backfill: checkpoint could not be opened")
	}
	defer store.Close()
	if err := store.EnsureDevice(ctx, cfg.DeviceID); err != nil {
		return errors.New("raw-sync backfill: device does not match the checkpoint")
	}
	spec, err := rawSyncBackfillSpec(ctx, store, cfg, selected)
	// Rerunning cannot start a run while a root is unavailable, so this exits
	// with an ordinary error instead of the retryable incomplete code.
	if errors.Is(err, rawcheckpoint.ErrConfiguredRootUnavailable) {
		return fmt.Errorf("raw-sync backfill: %w", err)
	}
	if err != nil {
		return rawSyncBackfillResultError(err, false)
	}
	client, err := rawclient.NewClient(rawclient.Config{
		BaseURL: cfg.Server, DeviceID: cfg.DeviceID, Credential: credential,
	})
	if err != nil {
		return errors.New("raw-sync backfill: transport configuration is invalid")
	}
	providers := make([]parser.Provider, 0, len(selected))
	for _, item := range selected {
		providers = append(providers, item.Provider)
	}
	return runRawSyncBackfillAttempt(
		ctx, out, cfg, store, spec, providers, client,
	)
}

func runRawSyncBackfillAttempt(
	ctx context.Context,
	out io.Writer,
	cfg RawSyncBackfillConfig,
	store *rawcheckpoint.Store,
	spec rawcheckpoint.BackfillRunSpec,
	providers []parser.Provider,
	transport rawupload.Transport,
) error {
	progress, runErr := rawwatch.RunBackfill(
		ctx, store, rawcapture.New(store), rawupload.New(store, transport, cfg.DeviceID),
		rawwatch.BackfillOptions{Spec: spec, Providers: providers, BatchSize: cfg.BatchSize},
	)
	progress, runErr = recoverRawSyncBackfillProgress(ctx, store, spec, progress, runErr)
	emitted := progress.RunID != ""
	if emitted {
		if err := writeRawSyncBackfillProgress(out, cfg.Format, progress); err != nil {
			return errors.New("raw-sync backfill: output could not be written")
		}
	}
	if runErr != nil || !progress.Complete {
		return rawSyncBackfillResultError(runErr, emitted)
	}
	return nil
}

func rawSyncBackfillSpec(
	ctx context.Context,
	store *rawcheckpoint.Store,
	cfg RawSyncBackfillConfig,
	selected []rawSyncBackfillProvider,
) (rawcheckpoint.BackfillRunSpec, error) {
	spec := rawcheckpoint.BackfillRunSpec{
		RunID: cfg.RunID, DeviceID: cfg.DeviceID, Destination: cfg.Server,
	}
	for _, item := range selected {
		typ := item.Provider.Definition().Type
		spec.Providers = append(spec.Providers, typ)
		for _, entry := range item.ConfigEntries {
			spec.Entries = append(spec.Entries, rawcheckpoint.BackfillEntry{
				Provider: typ, Path: entry, Target: hermesEntryTarget(item.Provider, entry),
			})
		}
	}
	// An existing run selects its saved roots; BeginBackfill rejects it if the
	// config entries changed.
	if _, err := store.BackfillProgress(ctx, cfg.RunID); err == nil {
		for index := range selected {
			roots, err := resumeRawSyncBackfillProvider(ctx, store, cfg.RunID, &selected[index])
			if err != nil {
				return rawcheckpoint.BackfillRunSpec{}, err
			}
			spec.Roots = append(spec.Roots, roots...)
		}
		return spec, nil
	}
	for index := range selected {
		item := &selected[index]
		typ := item.Provider.Definition().Type
		var roots []rawcheckpoint.BackfillRoot
		for _, path := range item.ConfiguredRoots {
			projectPath, err := crush.RawCaptureProjectPath(item.Provider, path)
			if err != nil {
				return rawcheckpoint.BackfillRunSpec{}, fmt.Errorf(
					"a configured %s project registry could not be read or decoded; repair projects.json and retry: %w",
					typ, rawcheckpoint.ErrConfiguredRootUnavailable,
				)
			}
			root, err := store.ResolveConfiguredRoot(ctx, typ, path)
			if errors.Is(err, rawcheckpoint.ErrConfiguredRootUnavailable) {
				return rawcheckpoint.BackfillRunSpec{}, fmt.Errorf(
					"a configured %s root is unavailable; mount it or remove it "+
						"from the configuration: %w", typ, err,
				)
			}
			if err != nil {
				return rawcheckpoint.BackfillRunSpec{}, rawcheckpoint.ErrBackfillIncomplete
			}
			roots = append(roots, rawcheckpoint.BackfillRoot{
				ConfiguredRoot: root, ProjectPath: projectPath,
				HermesProfilesContainer: hermesProfilesContainerRoot(item.Provider, path),
			})
		}
		spec.Roots = append(spec.Roots, bindRawSyncBackfillProviderRoots(item, roots)...)
	}
	return spec, nil
}

// hermesProfilesContainerRoot asks the provider, which knows the root's
// configured spelling, whether a Hermes root is a profiles container.
func hermesProfilesContainerRoot(provider parser.Provider, root string) bool {
	container, ok := provider.(interface{ IsHermesProfilesContainerRoot(string) bool })
	return ok && container.IsHermesProfilesContainerRoot(root)
}

// resumeRawSyncBackfillProvider uses the saved roots and project metadata even
// when a registry or symlink has changed since the run started.
func resumeRawSyncBackfillProvider(
	ctx context.Context,
	store *rawcheckpoint.Store,
	runID string,
	item *rawSyncBackfillProvider,
) ([]rawcheckpoint.BackfillSelection, error) {
	providerType := item.Provider.Definition().Type
	stored, err := store.BackfillRoots(ctx, runID, providerType)
	if err != nil {
		return nil, rawcheckpoint.ErrBackfillConflict
	}
	if providerType == parser.AgentHermes {
		// A different spelling can change a directory's role while resolving
		// to the same saved path. Explicit-only selectors never fan out,
		// including when an older run saved a true container flag.
		selectedDirs := hermesPlainEntryDirs(item.ConfigEntries)
		for _, root := range stored {
			if selectedDirs[filepath.Clean(root.LocalPath)] &&
				root.HermesProfilesContainer != hermesProfilesContainerRoot(item.Provider, root.LocalPath) {
				return nil, rawcheckpoint.ErrBackfillConflict
			}
		}
	}
	return bindRawSyncBackfillProviderRoots(item, stored), nil
}

// bindRawSyncBackfillProviderRoots rebuilds the provider from the selected
// roots. A Hermes provider keeps each configured selector verbatim, since a
// selector's string carries its role; the selection pins each plain or bare
// selector to its directory, so an unchanged selection cannot move to another
// selected root. Selectors of one physical root share its saved root, and a
// container selector keeps the root's container flag.
func bindRawSyncBackfillProviderRoots(item *rawSyncBackfillProvider, roots []rawcheckpoint.BackfillRoot) []rawcheckpoint.BackfillSelection {
	selection := make([]rawcheckpoint.BackfillSelection, 0, len(roots))
	providerConfig := item.config.Clone()
	providerConfig.RawCaptureProjectDirs = make(map[string]string)
	providerConfig.RawCaptureHermesProfilesContainerRoots = make(map[string]bool)
	index := make(map[string]int, len(roots))
	localRoots := make([]string, 0, len(roots))
	for _, root := range roots {
		if _, seen := index[root.ID]; !seen {
			index[root.ID] = len(selection)
			selection = append(selection, rawcheckpoint.BackfillSelection{
				Provider: root.Provider, ConfiguredRootID: root.ID, ProjectPath: root.ProjectPath,
			})
			localRoots = append(localRoots, root.LocalPath)
		}
		if root.HermesProfilesContainer {
			selection[index[root.ID]].HermesProfilesContainer = true
			providerConfig.RawCaptureHermesProfilesContainerRoots[root.LocalPath] = true
		}
		if root.ProjectPath != "" {
			providerConfig.RawCaptureProjectDirs[root.LocalPath] = root.ProjectPath
		}
	}
	providerConfig.Roots = slices.Clone(localRoots)
	if item.Provider.Definition().Type == parser.AgentHermes {
		providerConfig.Roots = hermesBoundEntries(item.ConfigEntries, localRoots)
	}
	if item.factory != nil {
		item.Provider = item.factory.NewProvider(providerConfig)
		item.ConfiguredRoots = localRoots
	}
	return selection
}

// hermesBoundEntries keeps the configured selectors whose directory is a
// selected root. A saved root no selector names, such as one whose link was
// retargeted since the run began, stays selected as itself, so the provider
// never reaches the new target; the changed entries refuse the run.
func hermesBoundEntries(entries, roots []string) []string {
	saved := make(map[string]bool, len(roots))
	for _, root := range roots {
		saved[filepath.Clean(root)] = true
	}
	claimed := make(map[string]bool, len(roots))
	bound := make([]string, 0, len(entries))
	for _, entry := range entries {
		if dir := hermesEntryDir(entry); saved[dir] {
			claimed[dir] = true
			bound = append(bound, entry)
		}
	}
	for _, root := range roots {
		if !claimed[filepath.Clean(root)] {
			bound = append(bound, root)
		}
	}
	return bound
}

// hermesEntryDir is the physical directory a Hermes entry selects: the parent
// of a .../state.db, otherwise the entry itself, with links resolved.
func hermesEntryDir(entry string) string {
	dir := entry
	if filepath.Base(entry) == "state.db" {
		dir = filepath.Dir(entry)
	}
	if canonical, err := filepath.EvalSymlinks(dir); err == nil {
		dir = canonical
	}
	return filepath.Clean(dir)
}

// hermesPlainEntryDirs lists the directories selected by entries other than an
// explicit .../state.db. Saved roots hold only the directory, and the run's
// config entries, which resume must match, keep each spelling.
func hermesPlainEntryDirs(entries []string) map[string]bool {
	dirs := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if filepath.Base(entry) != "state.db" {
			dirs[hermesEntryDir(entry)] = true
		}
	}
	return dirs
}

// hermesEntryTarget pins a Hermes entry that selects a plain or bare home to
// the directory it resolves to. The entry string alone cannot say which of
// several roles a saved value held, or where a link led. An explicit
// .../state.db and a profiles container already spelled as its canonical
// directory stay unpinned: their entry and saved flag already prove their role,
// so runs saved before the pin resume only for them, and every other earlier
// Hermes selection needs a new run ID. A container selected by a link is pinned
// like any other link.
func hermesEntryTarget(provider parser.Provider, entry string) string {
	if provider.Definition().Type != parser.AgentHermes ||
		filepath.Base(entry) == "state.db" {
		return ""
	}
	dir := hermesEntryDir(entry)
	if hermesProfilesContainerSelector(provider, entry) && dir == filepath.Clean(entry) {
		return ""
	}
	return dir
}

// hermesProfilesContainerSelector asks the provider whether this one selector,
// not another selector of the same directory, is a profiles container.
func hermesProfilesContainerSelector(provider parser.Provider, selector string) bool {
	container, ok := provider.(interface{ IsHermesProfilesContainerSelector(string) bool })
	return ok && container.IsHermesProfilesContainerSelector(selector)
}

func recoverRawSyncBackfillProgress(
	ctx context.Context,
	store *rawcheckpoint.Store,
	spec rawcheckpoint.BackfillRunSpec,
	progress rawcheckpoint.BackfillProgress,
	runErr error,
) (rawcheckpoint.BackfillProgress, error) {
	if progress.RunID != "" || ctx.Err() == nil {
		return progress, runErr
	}
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := store.BeginBackfill(recovery, spec)
	if err != nil {
		return progress, err
	}
	if err := store.RecordBackfillFailure(recovery, spec.RunID, "cancelled"); err != nil {
		return progress, rawcheckpoint.ErrBackfillIncomplete
	}
	current, err := store.BackfillProgress(recovery, spec.RunID)
	if err != nil {
		return progress, rawcheckpoint.ErrBackfillIncomplete
	}
	return current, rawcheckpoint.ErrBackfillIncomplete
}

func writeRawSyncBackfillProgress(
	out io.Writer,
	format string,
	progress rawcheckpoint.BackfillProgress,
) error {
	if format == "json" {
		payload, err := json.Marshal(progress)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(payload))
		return err
	}
	state := "incomplete"
	if progress.Complete {
		state = "complete"
	}
	_, err := fmt.Fprintf(
		out, "Backfill %s %s: %d captured, %d acknowledged, %d pending.\n",
		progress.RunID, state, progress.Captured, progress.Acknowledged, progress.Pending,
	)
	if err != nil {
		return err
	}
	switch {
	case progress.Failures["rejected"] > 0:
		_, err = fmt.Fprintln(out, "The server rejected a capture; fix the source and start a new run ID.")
	case progress.Failures["capture_lost"] > 0:
		_, err = fmt.Fprintln(out, "A capture was lost before upload; start a new run ID.")
	}
	return err
}

func rawSyncBackfillResultError(cause error, emitted bool) error {
	if cause == nil {
		cause = rawcheckpoint.ErrBackfillIncomplete
	}
	if errors.Is(cause, rawcheckpoint.ErrDestinationMismatch) || errors.Is(cause, rawcheckpoint.ErrDestinationUnknown) {
		return cause
	}
	if errors.Is(cause, rawcheckpoint.ErrBackfillConflict) ||
		errors.Is(cause, rawcheckpoint.ErrDeviceMismatch) ||
		errors.Is(cause, rawcheckpoint.ErrDeviceNotConfigured) {
		return errors.New("raw-sync backfill selection conflicts with durable state")
	}
	err := errors.New("raw-sync backfill incomplete")
	if emitted {
		return cli.WithSilentExitCode(err, cli.RawSyncBackfillExitCode)
	}
	return cli.WithExitCode(err, cli.RawSyncBackfillExitCode)
}
