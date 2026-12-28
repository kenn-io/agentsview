// ABOUTME: session command group root — programmatic CLI
// ABOUTME: surface for the SessionService interface.
package query

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/recalldb"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/timeutil"
)

func NewSessionCommand() *cobra.Command {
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
		GroupID:      cli.GroupData,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cli.RegisterFormatFlags(cmd.PersistentFlags())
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

// ResolveService constructs the SessionService matching the
// current transport: HTTP when a daemon is discoverable, direct
// SQLite otherwise. Callers MUST defer the returned cleanup.
func ResolveService(
	cmd *cobra.Command,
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
	if mode == recalldb.RecallQueryModeVector || mode == recalldb.RecallQueryModeHybrid {
		scope |= config.ScopeVector
	}
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), scope)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"loading config: %w", err,
		)
	}
	pgCfg, usePG, err := ResolvePGReadConfig(cmd, cfg)
	if err != nil {
		return nil, nil, err
	}
	if usePG {
		if scope&config.ScopeVector != 0 {
			if err := cfg.ApplyDeploymentEmbeddings(); err != nil {
				return nil, nil, fmt.Errorf("loading deployment embeddings: %w", err)
			}
		}
		return NewPGReadService(cmd.Context(), cfg, pgCfg, false)
	}
	if cfg.HostedRawMode() {
		fmt.Fprintln(cmd.ErrOrStderr(), daemonctl.HostedLocalHistoryWarning)
	}
	tr, err := daemonctl.EnsureTransport(cmd.Context(), &cfg, daemonctl.IntentRead, 0)
	if err != nil {
		return nil, nil, err
	}
	return NewService(cmd.Context(), cfg, tr)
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
		return "", cli.UsageError(errors.New(
			"--since and --active-since are mutually exclusive"), "use --since for a relative duration/date, or --active-since for an RFC3339 timestamp")
	}
	t, err := timeutil.ParseSince(time.Now(), since)
	if err != nil {
		return "", cli.ValidationError(err, "use --since 12h, 14d, 2w, 3m (months), 1y, or YYYY-MM-DD")
	}
	return t.UTC().Format(time.RFC3339), nil
}

// ResolveWritableService constructs a write-capable SessionService:
// HTTP when a writable daemon is reachable, otherwise a direct
// backend wired with a real sync.Engine. It refuses read-only daemons
// and unreachable writable daemons. Callers MUST defer the returned cleanup.
// Read-only commands should use ResolveService instead.
func ResolveWritableService(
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
	if PgReadRequested(cmd) {
		return nil, nil, cli.UsageError(errors.New(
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
	var tr daemonctl.Transport
	if fresh {
		tr, err = daemonctl.EnsureTransport(ctx, &cfg, daemonctl.IntentArchiveWrite, 0)
	} else {
		tr, err = daemonctl.DetectClientTransport(ctx, &cfg, 0)
	}
	if err != nil {
		return nil, nil, err
	}
	if tr.Mode == daemonctl.TransportHTTP && tr.ReadOnly {
		return nil, nil, fmt.Errorf(
			"daemon at %s is read-only; cannot write: stop the "+
				"read-only serve process and use the local DB, "+
				"or start a local daemon",
			tr.URL,
		)
	}
	if tr.Mode == daemonctl.TransportDirect && tr.DirectReadOnly {
		reason := tr.DirectReason
		if reason == "" {
			reason = "local daemon owns the SQLite archive but is not responding"
		}
		return nil, nil, errors.New(
			reason + "; refusing to write directly. Retry once the daemon " +
				"is reachable and compatible, or stop it to write locally",
		)
	}
	return SyncService(ctx, cfg, tr)
}

func ResolvePGReadConfig(
	cmd *cobra.Command, cfg config.Config,
) (config.PGConfig, bool, error) {
	if !PgReadRequested(cmd) {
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
	if pgCfg.RawTenant != "" && cli.CommandPath(cmd.Root(), cmd) == "friction groups" {
		return config.PGConfig{}, false, errors.New("friction groups does not support hosted PostgreSQL tenants")
	}
	return pgCfg, true, nil
}

func PgReadRequested(cmd *cobra.Command) bool {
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
	if PgReadRequested(cmd) {
		return "", "", cli.UsageError(errors.New("--server and --pg are mutually exclusive"),
			"choose --server URL for a daemon, or --pg for a read-only PostgreSQL mirror")
	}
	token, err := ExplicitServerToken(cmd)
	if err != nil {
		return "", "", err
	}
	return server, token, nil
}

func ExplicitServerToken(cmd *cobra.Command) (string, error) {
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
