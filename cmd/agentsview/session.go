// ABOUTME: session command group root — programmatic CLI
// ABOUTME: surface for the SessionService interface.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/timeutil"
)

func newSessionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session",
		Short: "Programmatic access to session data",
		Long: "Find sessions, inspect transcripts and tool calls, search content, and read usage. " +
			"Start with list and copy a full opaque ID into later commands. " +
			"Local reads use the daemon except retries, which reads SQLite directly. --server and --pg are mutually exclusive. " +
			"--server-token-file or AGENTSVIEW_SERVER_TOKEN supplies remote authentication. " +
			"Most read commands offer human or JSON output; watch and export have dedicated stream formats.",
		Example: "  agentsview session list --since 7d --json\n" +
			"  agentsview session get <id> --json\n" +
			"  agentsview session list --server http://127.0.0.1:8080 --json",
		GroupID:      groupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	registerFormatFlags(cmd.PersistentFlags())
	cmd.PersistentFlags().Bool(
		"pg", false,
		"Read session data from configured PostgreSQL",
	)
	registerRemoteReadFlags(cmd, cmd.PersistentFlags())

	cmd.AddCommand(newSessionMaterializeCommand())
	cmd.AddCommand(newSessionGetCommand())
	cmd.AddCommand(newSessionUsageCommand())
	cmd.AddCommand(newSessionUsageBatchCommand())
	cmd.AddCommand(newSessionDiagnoseCommand())
	cmd.AddCommand(newSessionListCommand())
	cmd.AddCommand(newSessionMessagesCommand())
	cmd.AddCommand(newSessionCompactionsCommand())
	cmd.AddCommand(newSessionRetriesCommand())
	cmd.AddCommand(newSessionToolCallsCommand())
	cmd.AddCommand(newSessionCommitsCommand())
	cmd.AddCommand(newSessionExportCommand())
	cmd.AddCommand(newSessionSyncCommand())
	cmd.AddCommand(newSessionWatchCommand())
	cmd.AddCommand(newSessionSearchCommand())
	cmd.AddCommand(newSessionLabelCommand())
	cmd.AddCommand(newSessionParentCommand())
	return cmd
}

// resolveService constructs the SessionService matching the
// current transport: HTTP when a daemon is discoverable, direct
// SQLite otherwise. Callers MUST defer the returned cleanup.
func resolveService(
	cmd *cobra.Command,
) (service.SessionService, func(), error) {
	return resolveServiceWithPGCheck(cmd, nil)
}

// resolveServiceWithPGCheck lets a command reject an unsupported PG target before opening it.
func resolveServiceWithPGCheck(
	cmd *cobra.Command, checkPG func(config.PGConfig) error,
) (service.SessionService, func(), error) {
	remote, token, err := selectedServer(cmd)
	if err != nil {
		return nil, nil, err
	}
	if remote != "" {
		return servicehttp.NewHTTPBackend(remote, token, false, ""),
			func() {}, nil
	}
	scope := config.ScopeLocal
	for _, name := range []string{"semantic", "hybrid"} {
		if enabled, _ := cmd.Flags().GetBool(name); enabled {
			scope |= config.ScopeVector
		}
	}
	mode, _ := cmd.Flags().GetString("mode")
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == db.RecallQueryModeVector || mode == db.RecallQueryModeHybrid {
		scope |= config.ScopeVector
	}
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), scope)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"loading config: %w", err,
		)
	}
	pgCfg, usePG, err := resolvePGReadConfig(cmd, cfg)
	if err != nil {
		return nil, nil, err
	}
	if usePG {
		if checkPG != nil {
			if err := checkPG(pgCfg); err != nil {
				return nil, nil, err
			}
		}
		if scope&config.ScopeVector != 0 {
			if err := cfg.ApplyDeploymentEmbeddings(); err != nil {
				return nil, nil, fmt.Errorf("loading deployment embeddings: %w", err)
			}
		}
		return newPGReadService(cmd.Context(), cfg, pgCfg, false)
	}
	if cfg.HostedRawMode() {
		fmt.Fprintln(cmd.ErrOrStderr(), hostedLocalHistoryWarning)
	}
	tr, err := ensureTransportContext(cmd.Context(), &cfg, transportIntentRead, 0)
	if err != nil {
		return nil, nil, err
	}
	return newService(cmd.Context(), cfg, tr)
}

// resolveSinceFlag validates the --since/--active-since pair shared by
// `session list` and `session search`: setting both is an error, since they
// describe the same active-window filter two different ways. When --since is
// set, it resolves against the current time via timeutil.ParseSince and
// returns the RFC3339 string to use as ActiveSince; otherwise activeSince
// passes through unchanged.
func resolveSinceFlag(since, activeSince string) (string, error) {
	if since == "" {
		return activeSince, nil
	}
	if activeSince != "" {
		return "", cliUsageError(errors.New(
			"--since and --active-since are mutually exclusive"), "use --since for a relative duration/date, or --active-since for an RFC3339 timestamp")
	}
	t, err := timeutil.ParseSince(time.Now(), since)
	if err != nil {
		return "", cliValidationError(err, "use --since 12h, 14d, 2w, 3m (months), 1y, or YYYY-MM-DD")
	}
	return t.UTC().Format(time.RFC3339), nil
}

// resolveWritableService constructs a write-capable SessionService:
// HTTP when a writable daemon is reachable, otherwise a direct
// backend wired with a real sync.Engine. It refuses read-only daemons
// and unreachable writable daemons. Callers MUST defer the returned cleanup.
// Read-only commands should use resolveService instead.
func resolveWritableService(
	cmd *cobra.Command,
) (service.SessionService, func(), error) {
	return resolveWritableServiceWithIntent(cmd.Context(), cmd, false)
}

func resolveFreshWritableService(
	cmd *cobra.Command,
) (service.SessionService, func(), error) {
	return resolveWritableServiceWithIntent(cmd.Context(), cmd, true)
}

func resolveWritableServiceWithIntent(
	ctx context.Context, cmd *cobra.Command, fresh bool,
) (service.SessionService, func(), error) {
	remote, token, err := selectedServer(cmd)
	if err != nil {
		return nil, nil, err
	}
	if remote != "" {
		return servicehttp.NewHTTPBackend(remote, token, false, ""),
			func() {}, nil
	}
	if pgReadRequested(cmd) {
		return nil, nil, cliUsageError(errors.New(
			"--pg is read-only and cannot be used with write commands",
		), "omit --pg for a local write, or use --server URL for a writable daemon")
	}
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	if cfg.HostedRawMode() {
		return nil, nil, config.ErrHostedRawMode
	}
	var tr transport
	if fresh {
		tr, err = ensureTransportContext(ctx, &cfg, transportIntentArchiveWrite, 0)
	} else {
		tr, err = detectClientTransportContext(ctx, &cfg, 0)
	}
	if err != nil {
		return nil, nil, err
	}
	if tr.Mode == transportHTTP && tr.ReadOnly {
		return nil, nil, fmt.Errorf(
			"daemon at %s is read-only; cannot write: stop the "+
				"read-only serve process and use the local DB, "+
				"or start a local daemon",
			tr.URL,
		)
	}
	if tr.Mode == transportDirect && tr.DirectReadOnly {
		reason := tr.DirectReason
		if reason == "" {
			reason = "local daemon owns the SQLite archive but is not responding"
		}
		return nil, nil, errors.New(
			reason + "; refusing to write directly. Retry once the daemon " +
				"is reachable and compatible, or stop it to write locally",
		)
	}
	return syncService(ctx, cfg, tr)
}

func resolvePGReadConfig(
	cmd *cobra.Command, cfg config.Config,
) (config.PGConfig, bool, error) {
	if !pgReadRequested(cmd) {
		return config.PGConfig{}, false, nil
	}
	pgCfg, err := cfg.ResolvePG()
	if err != nil {
		return config.PGConfig{}, false,
			fmt.Errorf("resolving pg config: %w", err)
	}
	if pgCfg.URL == "" {
		return config.PGConfig{}, false, errors.New(
			"pg url not configured; set AGENTSVIEW_PG_URL, use a legacy [pg].url, or configure default_pg with named [pg.NAME] targets",
		)
	}
	return pgCfg, true, nil
}

func pgReadRequested(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	v, err := cmd.Flags().GetBool("pg")
	return err == nil && v
}

// selectedServer returns the --server target, explicit or filled from the saved
// remote, with its token. It refuses --server with --pg before reading any
// credential. An empty server means no HTTP target was selected.
func selectedServer(cmd *cobra.Command) (string, string, error) {
	server, _ := cmd.Flags().GetString("server")
	if server == "" {
		return "", "", nil
	}
	if pgReadRequested(cmd) {
		return "", "", cliUsageError(errors.New("--server and --pg are mutually exclusive"),
			"choose --server URL for a daemon, or --pg for a read-only PostgreSQL mirror")
	}
	token, err := explicitServerToken(cmd)
	if err != nil {
		return "", "", err
	}
	return server, token, nil
}

func explicitServerToken(cmd *cobra.Command) (string, error) {
	if cmd == nil {
		return "", nil
	}
	if remote, ok := savedRemote(cmd); ok {
		return remote.ReadToken()
	}
	path, err := cmd.Flags().GetString("server-token-file")
	if err == nil && strings.TrimSpace(path) != "" {
		path, err = pathutil.ExpandHome(path)
		if err != nil {
			return "", fmt.Errorf("expanding --server-token-file: %w", err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("reading --server-token-file: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(os.Getenv("AGENTSVIEW_SERVER_TOKEN")), nil
}

// formatFlag restricts --format to "human" or "json", so a typo fails at
// parse time rather than silently degrading to human output. Type returns
// the allowed values, which --help renders as `--format human|json`.
type formatFlag string

func (f *formatFlag) String() string { return string(*f) }

func (f *formatFlag) Set(v string) error {
	switch v {
	case "human", "json":
		*f = formatFlag(v)
		return nil
	default:
		return errors.New("must be human or json")
	}
}

func (*formatFlag) Type() string { return "human|json" }

// registerFormatFlags installs the --format/--json pair shared by every
// machine-readable command. Read the result with outputFormat.
func registerFormatFlags(flags *pflag.FlagSet) {
	f := formatFlag("human")
	flags.Var(&f, "format", "Output format: human or json")
	flags.Bool("json", false, "Emit JSON output (alias for --format json)")
}

// rejectFormatFlags errors when --format or --json was set on a command
// that streams a fixed format: such commands inherit the pair from the
// session group but cannot honor it.
func rejectFormatFlags(cmd *cobra.Command, cmdName, streams string) error {
	if cmd.Flags().Changed("format") || cmd.Flags().Changed("json") {
		return cliUsageError(fmt.Errorf(
			"%s: streams %s; --format/--json not supported",
			cmdName, streams,
		), "omit --format and --json; this command already writes its documented stream format")
	}
	return nil
}

// outputFormat resolves the output format to "human" or "json". The
// --json alias wins when set; otherwise the --format value, default
// "human".
func outputFormat(cmd *cobra.Command) string {
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return "json"
	}
	if f := cmd.Flag("format"); f != nil {
		return f.Value.String()
	}
	return "human"
}
