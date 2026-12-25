package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/timeutil"
	"go.kenn.io/kit/cliflag"
	"golang.org/x/term"
)

const (
	groupCore  = "core"
	groupData  = "data"
	groupUsage = "usage"
	groupMeta  = "meta"
)

// projectBranchFilter returns the git_branch filter for --branch. A
// --project-key already selects one project, so the plain branch name narrows
// that project to the branch; otherwise --branch needs --project.
func projectBranchFilter(project, projectKey, branch string) (string, error) {
	// The service trims the key, so a blank key selects no project.
	if project == "" && strings.TrimSpace(projectKey) != "" {
		return branch, nil
	}
	return branchFilterToken(project, branch)
}

// rejectBlankFilters refuses a filter set to a blank value, such as one from an
// unset shell variable, which would otherwise widen the command.
func rejectBlankFilters(cmd *cobra.Command, names ...string) error {
	if err := cliflag.RejectBlank(cmd, names...); err != nil {
		return cliValidationError(err, commandHelpHint(cmd))
	}
	return nil
}

// rejectBlankLists is rejectBlankFilters for options the command splits on
// commas, where a value of only commas and whitespace names nothing either.
func rejectBlankLists(cmd *cobra.Command, names ...string) error {
	if err := rejectBlankFilters(cmd, names...); err != nil {
		return err
	}
	separator := func(r rune) bool { return r == ',' || unicode.IsSpace(r) }
	for _, name := range names {
		flag := cmd.Flags().Lookup(name)
		if flag.Changed && strings.TrimFunc(flag.Value.String(), separator) == "" {
			return cliValidationError(
				fmt.Errorf("invalid --%s: blank value", name), commandHelpHint(cmd),
			)
		}
	}
	return nil
}

func branchFilterToken(project, branch string) (string, error) {
	tok, err := db.BranchFilterToken(project, branch)
	if errors.Is(err, db.ErrBranchWithoutProject) {
		return "", errors.New("--branch requires --project")
	}
	return tok, err
}

type cliExitError struct {
	code   int
	err    error
	silent bool
}

func (e *cliExitError) Error() string {
	return e.err.Error()
}

func (e *cliExitError) Unwrap() error {
	return e.err
}

func withExitCode(err error, code int) error {
	if err == nil {
		return nil
	}
	return &cliExitError{code: code, err: err}
}

func withSilentExitCode(err error, code int) error {
	if err == nil {
		return nil
	}
	return &cliExitError{code: code, err: err, silent: true}
}

func exitCodeFromError(err error) int {
	if exitErr, ok := errors.AsType[*cliExitError](err); ok {
		return exitErr.code
	}
	if diagnostic, ok := errors.AsType[*cliDiagnosticError](err); ok && diagnostic.code != 0 {
		return diagnostic.code
	}
	return 1
}

func isSilentExitError(err error) bool {
	exitErr, hasExitErr := errors.AsType[*cliExitError](err)
	if !hasExitErr || exitErr == nil {
		return false
	}
	return exitErr.silent
}

func newRootCommand() *cobra.Command {
	var showVersion bool

	root := &cobra.Command{
		Use:           "agentsview",
		Short:         "Local web viewer for AI agent sessions",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			if showVersion {
				printVersion(cmd.OutOrStdout())
				return
			}
			_ = cmd.Help()
		},
	}
	root.AddGroup(
		&cobra.Group{ID: groupCore, Title: "Core Commands:"},
		&cobra.Group{ID: groupData, Title: "Data Commands:"},
		&cobra.Group{ID: groupUsage, Title: "Usage Commands:"},
		&cobra.Group{ID: groupMeta, Title: "Other Commands:"},
	)
	root.SetCompletionCommandGroupID(groupMeta)
	root.SetHelpCommandGroupID(groupMeta)

	root.Flags().BoolVarP(
		&showVersion,
		"version",
		"v",
		false,
		"Show version information",
	)

	root.AddCommand(newServeCommand())
	root.AddCommand(newDaemonCommand())
	root.AddCommand(newSyncCommand())
	root.AddCommand(newWhyCommand())
	root.AddCommand(newSyncWorkerCommand())
	root.AddCommand(newPruneCommand())
	root.AddCommand(newDBCommand())
	root.AddCommand(newUpdateCommand())
	root.AddCommand(newTokenUseCommand())
	root.AddCommand(newImportCommand())
	root.AddCommand(newChromeCommand())
	root.AddCommand(newChromeHostCommand())
	root.AddCommand(newExportCommand())
	root.AddCommand(newPushSessionCommand())
	root.AddCommand(newProjectsCommand())
	root.AddCommand(newHealthCommand())
	root.AddCommand(newUsageCommand())
	root.AddCommand(newActivityCommand())
	root.AddCommand(newPGCommand())
	root.AddCommand(newRawSyncCommand())
	root.AddCommand(newArchiveCommand())
	root.AddCommand(newClickHouseCommand())
	root.AddCommand(newEmbeddingsCommand())
	root.AddCommand(newSessionCommand())
	root.AddCommand(newCaptureCommand())
	root.AddCommand(newMCPCommand())
	root.AddCommand(newRecallCommand())
	root.AddCommand(newInsightCommand())
	root.AddCommand(newKataCommand())
	root.AddCommand(newFrictionCommand())
	root.AddCommand(newDiagnosticsCommand())
	root.AddCommand(newStatsCommand())
	root.AddCommand(newParseDiffCommand())
	root.AddCommand(newClassifierCommand())
	root.AddCommand(newSecretsCommand())
	root.AddCommand(newSkillsCommand())
	root.AddCommand(newAgentCommand())
	root.AddCommand(newMemoryCommand())
	root.AddCommand(newSigningCommand())
	root.AddCommand(newDoctorCommand())
	root.AddCommand(newVersionCommand())
	root.AddCommand(newAgentsCommand())
	root.AddCommand(newOpenAPICommand())
	root.AddCommand(newRemoteSyncCommand())
	root.AddCommand(newGitHookCommand())
	groupCommands(root)
	root.AddCommand(newCLISearchCommand(root))

	defaultHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd == root {
			writeRootHelp(cmd.OutOrStdout(), root)
			return
		}
		defaultHelp(cmd, args)
	})

	return root
}

func newServeCommand() *cobra.Command {
	return newServeCommandWithDaemonDeps(defaultDaemonCommandDeps())
}

func newServeCommandWithDaemonDeps(deps daemonCommandDeps) *cobra.Command {
	var background bool
	var checkDataVersion bool
	var replace bool
	var basePath string
	var pprofEnabled bool
	var skipInitialSync bool
	var restartPort int
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the web UI and sync server",
		Long: "Start the web UI, API, and session sync in one server process.\n\n" +
			"Runs in the foreground unless --background is set. `agentsview daemon\n" +
			"start` starts this same server in the background using saved configuration.\n" +
			"Foreground serve replaces a same-version temporary background server.\n" +
			"If a compatible server from `daemon start` or another\n" +
			"foreground serve is running, serve reports its URL and exits with\n" +
			"status 1 so a service manager retries; --background exits with status 0.\n" +
			"Stopping the server also stops its background sync and file watchers.",
		Example: "  agentsview serve --no-browser\n" +
			"  agentsview serve --background",
		GroupID:      groupCore,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if checkDataVersion {
				cfg, err := config.LoadReadOnly()
				if err != nil {
					return err
				}
				return runServeDataVersionCheck(cmd.Context(), cfg)
			}
			if background {
				// Acquire the launch lock before loading config; config
				// loading writes config.toml and must be single-writer
				// across concurrent launches.
				runServeBackgroundCommand(
					cmd, serveReplacementOptions{Replace: replace},
				)
				return nil
			}
			return runServeLoop(cmd.Context(), mustLoadConfig(cmd), serveOptions{
				ReplaceDaemon:   replace,
				SkipInitialSync: skipInitialSync,
				BasePath:        basePath,
				Pprof:           pprofEnabled,
				RestartArgs:     serveRestartArgs(cmd.Flags()),
				ReloadConfig: func() (config.Config, error) {
					return config.LoadPFlags(cmd.Flags())
				},
			}, restartPort, runServe)
		},
	}
	cmd.Flags().BoolVar(
		&background,
		"background",
		false,
		"Start server in the background and return to the shell",
	)
	cmd.Flags().BoolVar(
		&replace,
		"replace",
		false,
		"Replace a running local daemon before starting",
	)
	cmd.Flags().StringVar(
		&basePath,
		"base-path",
		"",
		"URL prefix for reverse-proxy subpath (e.g. /agentsview)",
	)
	cmd.Flags().BoolVar(
		&checkDataVersion,
		"check-data-version",
		false,
		"Check whether the configured database is compatible with this binary",
	)
	_ = cmd.Flags().MarkHidden("check-data-version")
	cmd.Flags().BoolVar(
		&skipInitialSync,
		"skip-initial-sync",
		false,
		"Start serving before the initial sync",
	)
	_ = cmd.Flags().MarkHidden("skip-initial-sync")
	addPprofFlag(cmd, &pprofEnabled)
	cmd.Flags().IntVar(
		&restartPort,
		"restart-port",
		0,
		"Reuse a previous daemon port while retaining automatic fallback",
	)
	_ = cmd.Flags().MarkHidden("restart-port")
	config.RegisterServePFlags(cmd.Flags())
	cmd.AddCommand(newServeStatusCommand())
	cmd.AddCommand(newServeStopCommand())
	cmd.AddCommand(newServeRestartCommand(deps))
	return cmd
}

func serveRestartArgs(flags *pflag.FlagSet) []string {
	var args []string
	flags.Visit(func(flag *pflag.Flag) {
		switch flag.Name {
		case "background", "replace", "check-data-version", "port", "restart-port":
			return
		}
		args = append(args, "--"+flag.Name+"="+flag.Value.String())
	})
	return args
}

func serveReplacementArgs(args []string, current config.Config) []string {
	return slices.DeleteFunc(slices.Clone(args), func(arg string) bool {
		return current.AuthSettingsSaved && strings.HasPrefix(arg, "--require-auth=")
	})
}

// loadServeReplacement resolves the flags and configuration that a restarting
// server hands to its replacement.
func loadServeReplacement(args []string, current config.Config) (*pflag.FlagSet, config.Config, error) {
	flags := newServeCommand().Flags()
	if err := flags.Parse(args); err != nil {
		return nil, config.Config{}, fmt.Errorf("parsing replacement flags: %w", err)
	}
	replacement, err := config.LoadSettingsRestartConfig(current, flags)
	if err != nil {
		return nil, config.Config{}, fmt.Errorf("loading replacement config: %w", err)
	}
	return flags, replacement, nil
}

func applyServeRestartPort(cfg config.Config, port int) (config.Config, int) {
	requestedPort := cfg.Port
	if port > 0 {
		cfg.Port = port
		cfg.PortExplicit = false
	}
	return cfg, requestedPort
}

func runServeDataVersionCheck(ctx context.Context, cfg config.Config) error {
	err := db.CheckDataVersion(ctx, cfg.DBPath)
	if db.IsDataVersionTooNew(err) {
		return withExitCode(err, dataVersionTooNewExitCode)
	}
	return err
}

func newServeStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether a server is running and where to reach it",
		Long: "Show whether a server for this data directory is running and print its URL. " +
			"The result is human text, including when no server is running; there is no JSON status flag.",
		Example:      "  agentsview serve status",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			runServeStatus(cmd.Context(), mustLoadConfig(cmd))
		},
	}
}

func newServeStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the server, including sync and file watchers",
		Long: "Stop the server and its background work, including a server started\n" +
			"by `agentsview daemon start` or automatically by a CLI command.\n\n" +
			"This also stops read-only PostgreSQL and ClickHouse servers for the data\n" +
			"directory.\n" +
			"Use `agentsview daemon stop` to stop only the writable server.",
		Example:      "  agentsview serve stop",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			runServeStop(cmd.Context(), mustLoadConfig(cmd))
		},
	}
}

func newServeRestartCommand(deps daemonCommandDeps) *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Restart the writable SQLite background daemon",
		Long: "Restart only the writable SQLite background daemon using settings " +
			"from config.toml.\n\n" +
			"Unlike `agentsview serve stop`, this command intentionally leaves " +
			"read-only PostgreSQL and ClickHouse servers running.",
		Example:      "  agentsview serve restart",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDaemonRestart(cmd.Context(), cmd.OutOrStdout(), deps)
		},
	}
}

func newOpenAPICommand() *cobra.Command {
	var yamlOutput bool
	cmd := &cobra.Command{
		Use:   "openapi",
		Short: "Print OpenAPI 3.1 schema",
		Long: "Print the HTTP API's OpenAPI 3.1 schema from this binary without contacting a running server. " +
			"JSON is the default.",
		Example: "  agentsview openapi > openapi.json\n" +
			"  agentsview openapi --yaml > openapi.yaml",
		GroupID:      groupMeta,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			spec := server.OpenAPISpec(server.VersionInfo{
				Version:   version,
				Commit:    commit,
				BuildDate: buildDate,
			}, pushBackendOptions()...)
			var data []byte
			var err error
			if yamlOutput {
				data, err = spec.YAML()
			} else {
				data, err = spec.MarshalJSON()
			}
			if err != nil {
				return err
			}
			if !yamlOutput {
				data = append(data, '\n')
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	cmd.Flags().BoolVar(&yamlOutput, "yaml", false, "Print the schema as YAML")
	return cmd
}

func newSyncCommand() *cobra.Command {
	return newSyncCommandWithRunner(runSync)
}

func newSyncCommandWithRunner(run func(context.Context, SyncConfig)) *cobra.Command {
	var cfg SyncConfig
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Refresh session data and exit",
		Long: "Sync session data through the shared server, starting it in the\n" +
			"background if needed. The server includes the web UI and continues\n" +
			"running after this command exits. Stop it with `agentsview daemon stop`.\n\n" +
			"A daemon that is already running applies only the changes its file\n" +
			"watchers collected, without rescanning every session source. Pass\n" +
			"--rescan to rescan them all.\n\n" +
			"Incremental local-only sync waits if the default daemon is busy, with\n" +
			"status and Ctrl+C cancellation. For a one-shot offline run,\n" +
			"stop the daemon first, then use `AGENTSVIEW_NO_DAEMON=1 agentsview source sync`.\n\n" +
			"With no --host, sync runs the local sync and then fans out to\n" +
			"every host listed in the [[remote_hosts]] array in config.toml,\n" +
			"syncing each over its transport, HTTP or SSH. A failure on one\n" +
			"configured host is logged and the run continues; the command\n" +
			"exits non-zero if any configured host failed.\n\n" +
			"With --host, syncs only the matching configured remote_hosts entry.\n" +
			"An HTTP entry (the default) requires a url and its daemon's auth token.\n" +
			"An entry with transport = \"ssh\" runs over your ssh client and needs\n" +
			"no daemon on the remote; its optional destination defaults to host.",
		GroupID:      groupCore,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := rejectBlankFilters(cmd, "host", "target"); err != nil {
				return err
			}
			if err := validateArtifactSyncConfig(cfg); err != nil {
				return err
			}
			return nil
		},
		Run: func(cmd *cobra.Command, args []string) {
			run(cmd.Context(), cfg)
		},
	}
	cmd.Flags().BoolVar(
		&cfg.Full, "full", false,
		"Force a full resync regardless of data version",
	)
	cmd.Flags().BoolVar(
		&cfg.Rescan, "rescan", false,
		"Rescan every session source instead of syncing only the changes "+
			"a running daemon's file watchers collected",
	)
	cmd.Flags().StringVar(
		&cfg.Host, "host", "",
		"Configured remote host name",
	)
	cmd.Flags().StringVar(
		&cfg.Target,
		"target",
		"",
		"Exchange normalized session artifacts with a trusted folder",
	)
	cmd.Flags().StringVar(
		&cfg.CPUProfile, "cpuprofile", "",
		"Write CPU profile to file (developer use)",
	)
	cmd.Flags().StringVar(
		&cfg.MemProfile, "memprofile", "",
		"Write memory profile to file (developer use)",
	)
	cmd.Flags().StringVar(
		&cfg.Trace, "trace", "",
		"Write runtime trace to file (developer use)",
	)
	for _, name := range []string{"cpuprofile", "memprofile", "trace"} {
		if err := cmd.Flags().MarkHidden(name); err != nil {
			panic(err)
		}
	}
	return cmd
}

func newPruneCommand() *cobra.Command {
	return newPruneCommandWithRunner(runPrune)
}

func newPruneCommandWithRunner(run func(context.Context, PruneConfig)) *cobra.Command {
	var agent, project, before, firstMessage string
	var ids []string
	var maxMessages int
	var dryRun, yes bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Delete sessions matching filters",
		Long: "Prune sessions from the local archive using the selected filters.\n" +
			"Unless you name sessions with --id, prune keeps starred sessions, sessions with\n" +
			"pinned messages, and the parent sessions and subagents of any session it keeps.\n" +
			"Pruning also deletes the agents' original transcript files from disk. It keeps\n" +
			"files still used by sessions you aren't pruning, and databases where an app\n" +
			"stores many sessions. Use --dry-run to see how many files it would delete.",
		GroupID:      groupCore,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankFilters(cmd, "agent", "project", "first-message", "id"); err != nil {
				return err
			}
			if cmd.Flags().Changed("before") && !timeutil.IsValidDate(before) {
				return cliValidationError(
					fmt.Errorf("invalid --before %q", before),
					"use a valid calendar date as YYYY-MM-DD",
				)
			}
			var mm *int
			if maxMessages != -1 {
				mm = &maxMessages
			}
			run(cmd.Context(), PruneConfig{
				Filter: db.PruneFilter{
					IDs:          ids,
					Agent:        agent,
					Project:      project,
					MaxMessages:  mm,
					Before:       before,
					FirstMessage: firstMessage,
				},
				DryRun: dryRun,
				Yes:    yes,
			})
			return nil
		},
	}
	cmd.Flags().StringVar(&agent, "agent", "", "Exact agent name; includes matching trash")
	cmd.Flags().StringArrayVar(&ids, "id", nil, "Exact session ID, including trash (repeatable)")
	cmd.Flags().StringVar(&project, "project", "", "Sessions whose project contains this substring")
	cmd.Flags().IntVar(&maxMessages, "max-messages", -1, "Sessions with at most N user messages")
	cmd.Flags().StringVar(&before, "before", "", "Sessions that ended before this date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&firstMessage, "first-message", "", "Sessions whose first message starts with this text")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be pruned without deleting")
	cmd.Flags().BoolVar(&yes, "yes", false, "Skip confirmation prompt")
	return cmd
}

func newUpdateCommand() *cobra.Command {
	var cfg UpdateConfig
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Check for and install updates",
		Long: "Check for a newer release and, for supported direct installations, install it after confirmation. " +
			"Package-managed installations must be upgraded through their package manager.",
		Example: "  agentsview update --check\n" +
			"  agentsview update",
		GroupID:      groupMeta,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if packageManaged(distribution) && !cfg.Check {
				return managedUpdateError(distribution)
			}
			runUpdate(cmd.Context(), cfg, cmd.OutOrStdout())
			return nil
		},
	}
	cmd.Flags().BoolVar(&cfg.Check, "check", false, "Check for updates without installing")
	cmd.Flags().BoolVar(&cfg.Yes, "yes", false, "Install without confirmation prompt")
	cmd.Flags().BoolVar(&cfg.Force, "force", false, "Force check (ignore cache)")
	return cmd
}

func newTokenUseCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "token-use <session-id>",
		Short:        "Show token usage for a session (JSON)",
		GroupID:      groupData,
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			noticeLocalArchive(cmd)
			return runTokenUse(cmd, args)
		},
	}
}

func newImportCommand() *cobra.Command {
	var importType string
	var replace []string
	var syncBrowser bool
	cmd := &cobra.Command{
		Use:   "import --type <type> <path> | import --type <platform> --sync",
		Short: "Import conversations",
		Long: "Import an exported conversation file into the local archive using an explicit --type. " +
			"Supported platforms (" + browserSyncNames() + ") can instead use --type <platform> --sync with the configured Chrome integration.",
		GroupID:      groupData,
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if syncBrowser {
				if _, ok := importer.LookupBrowserPlatform(importType); !ok || len(replace) > 0 {
					return fmt.Errorf("--sync requires --type %s and cannot use --replace", browserSyncNames())
				}
				return cobra.NoArgs(cmd, args)
			}
			// Grok web chats have no file importer, so name the one way in
			// instead of reporting an unknown type.
			if importType == "grok-web" {
				return errors.New("grok-web imports only through Chrome: use --type grok-web --sync")
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if syncBrowser {
				platform, _ := importer.LookupBrowserPlatform(importType)
				return syncChrome(cmd.Context(), platform)
			}
			return importSessions(cmd.Context(), ImportConfig{Type: importType, Path: args[0], Replace: replace})
		},
	}
	cmd.Flags().BoolVar(&syncBrowser, "sync", false, "Sync conversations through Chrome ("+browserSyncNames()+")")
	cmd.Flags().StringVar(&importType, "type", "", "Import type: claude-ai, chatgpt, gemini-apps; with --sync, also grok-web")
	cmd.Flags().StringArrayVar(&replace, "replace", nil, "Session ID whose archived messages this import may replace when the default import refuses them; repeatable (claude-ai, chatgpt)")
	_ = cmd.MarkFlagRequired("type")
	return cmd
}

func newProjectsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "projects",
		Short: "List projects with session counts",
		Long: "List archived projects and their session counts. " +
			"Use a returned project name with session list --project or analytics filters to narrow later queries.",
		GroupID:      groupCore,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			projects, err := readProjects(cmd)
			if err != nil {
				return fmt.Errorf("listing projects: %w", err)
			}
			writeProjects(projects, outputFormat(cmd) == "json")
			return nil
		},
	}
	registerFormatFlags(cmd.Flags())
	registerRemoteReadFlags(cmd, cmd.Flags())
	return cmd
}

func newHealthCommand() *cobra.Command {
	return newHealthCommandWithFlags(true)
}

func newSessionHealthCommand() *cobra.Command {
	return newHealthCommandWithFlags(false)
}

func newHealthCommandWithFlags(includeSharedFlags bool) *cobra.Command {
	var cfg HealthConfig
	cmd := &cobra.Command{
		Use:   "health [session-id]",
		Short: "Show session health and signals",
		Long: "Without arguments, lists the most recent " +
			"sessions with grade and outcome columns. " +
			"With a session ID, prints detailed signal " +
			"counts for that session.\n\n" +
			"The list includes one-shot and automated sessions. " +
			"Use a full ID from the list when a shortened ID is ambiguous.",
		GroupID:      groupCore,
		SilenceUsage: true,
		Args:         cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.JSON = outputFormat(cmd) == "json"
			return runHealth(cmd, args, cfg)
		},
	}
	cmd.Flags().IntVar(&cfg.Limit, "limit",
		defaultHealthLimit,
		"Number of sessions to list (max 500)")
	if includeSharedFlags {
		registerFormatFlags(cmd.Flags())
		registerRemoteReadFlags(cmd, cmd.Flags())
	}
	return cmd
}

func newUsageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "usage",
		Short:        "Token cost tracking and reporting",
		GroupID:      groupUsage,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newUsageDailyCommand())
	cmd.AddCommand(newUsageStatuslineCommand())
	cmd.AddCommand(newUsageCursorCommand())
	cmd.AddCommand(newUsageGrokCommand())
	return cmd
}

func newUsageDailyCommand() *cobra.Command {
	var cfg UsageDailyConfig
	cmd := &cobra.Command{
		Use:   "daily",
		Short: "Daily cost summary",
		Long: "Summarize daily token usage and cost, optionally broken down by model. " +
			"--since and --until accept Nd, Nh, YYYY-MM-DD, or RFC3339; a relative --since is measured back from --until when supplied. " +
			"--offline reads the local archive with fallback pricing. " +
			"Plan-only sessions and partly captured sessions may be reported separately from priced token totals.",
		Example: "  agentsview report usage daily --since 28d --breakdown --json\n" +
			"  agentsview report usage daily --since 2026-10-01 --until 2026-10-07 --timezone UTC --offline --json",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankLists(cmd, "agent"); err != nil {
				return err
			}
			if err := rejectBlankFilters(cmd, "since", "until"); err != nil {
				return err
			}
			cfg.JSON = outputFormat(cmd) == "json"
			cfg.OutputWriter = cmd.OutOrStdout()
			cfg.ErrorWriter = cmd.ErrOrStderr()
			cfg.cmd = cmd
			return runUsageDaily(cmd.Context(), cfg)
		},
	}
	registerFormatFlags(cmd.Flags())
	cmd.Flags().StringVar(&cfg.Since, "since", "", "Start of window (duration like 28d, or YYYY-MM-DD)")
	cmd.Flags().StringVar(&cfg.Until, "until", "", "End of window (duration like 28d, or YYYY-MM-DD)")
	cmd.Flags().BoolVar(&cfg.All, "all", false, "Include all history (overrides default 30-day window)")
	cmd.Flags().StringVar(&cfg.Agent, "agent", "", "Filter by agent name")
	cmd.Flags().BoolVar(&cfg.Breakdown, "breakdown", false, "Show per-model breakdown rows")
	cmd.Flags().BoolVar(&cfg.Offline, "offline", false, "Read the local archive with fallback pricing; bypasses a saved remote, not --server")
	cmd.Flags().BoolVar(&cfg.NoSync, "no-sync", false, "Skip on-demand sync before querying (ignored for remote reads)")
	cmd.Flags().StringVar(&cfg.Timezone, "timezone", "", "IANA timezone for date bucketing")
	registerRemoteReadFlags(cmd, cmd.Flags())
	return cmd
}

func newUsageStatuslineCommand() *cobra.Command {
	var cfg UsageStatuslineConfig
	cmd := &cobra.Command{
		Use:   "statusline",
		Short: "One-line cost summary for today",
		Long: "Print today's cost in one short line, or a JSON document with the date and exact microdollar amount. " +
			"Today follows the local system timezone. " +
			"--offline reads the local archive with fallback pricing.",
		Example: "  agentsview report usage statusline\n" +
			"  agentsview report usage statusline --agent codex --json",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankLists(cmd, "agent"); err != nil {
				return err
			}
			cfg.JSON = outputFormat(cmd) == "json"
			cfg.OutputWriter = cmd.OutOrStdout()
			cfg.ErrorWriter = cmd.ErrOrStderr()
			return runUsageStatusline(cmd.Context(), cfg)
		},
	}
	registerFormatFlags(cmd.Flags())
	cmd.Flags().StringVar(&cfg.Agent, "agent", "", "Filter by agent name")
	cmd.Flags().BoolVar(&cfg.Offline, "offline", false, "Use fallback pricing only")
	cmd.Flags().BoolVar(&cfg.NoSync, "no-sync", false, "Skip on-demand sync before querying")
	return cmd
}

func newActivityCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "activity",
		Short:        "Activity and concurrency reporting",
		GroupID:      groupUsage,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newActivityReportCommand())
	return cmd
}

func newActivityReportCommand() *cobra.Command {
	var cfg ActivityReportConfig
	cmd := &cobra.Command{
		Use:   "report",
		Short: "Activity report over a date range",
		Long: "Report activity totals, peak concurrency, breakdowns, and a page of sessions. " +
			"Use --preset day, week, or month with an optional --date YYYY-MM-DD; custom ranges require --preset custom and RFC3339 --from/--to bounds. " +
			"JSON includes the detailed bucket timeline and session continuation values. " +
			"For daemon paging, keep the returned report ID and cursor together so subsequent pages use the same report generation. " +
			"--offline reads local archived data with fallback pricing.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankLists(cmd, "project", "agent", "machine"); err != nil {
				return err
			}
			if err := rejectBlankFilters(cmd,
				"branch", "sessions-bucket-start", "sessions-bucket-end",
				"date", "from", "to", "preset",
			); err != nil {
				return err
			}
			cfg.JSON = outputFormat(cmd) == "json"
			cfg.OutputWriter = cmd.OutOrStdout()
			cfg.ErrorWriter = cmd.ErrOrStderr()
			cfg.cmd = cmd
			return runActivityReport(cmd.Context(), cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.Preset, "preset", "", "Range preset: day, week, month, custom")
	cmd.Flags().StringVar(&cfg.Date, "date", "", "Anchor date for presets (YYYY-MM-DD)")
	cmd.Flags().StringVar(&cfg.From, "from", "", "Start instant for custom range (RFC3339)")
	cmd.Flags().StringVar(&cfg.To, "to", "", "End instant for custom range (RFC3339)")
	cmd.Flags().StringVar(&cfg.Timezone, "timezone", "", "IANA timezone for range bucketing")
	cmd.Flags().StringVar(&cfg.Bucket, "bucket", "", "Bucket size: 5m, 15m, 1h, 1d, 1w")
	cmd.Flags().StringVar(&cfg.Project, "project", "", "Filter by project")
	cmd.Flags().StringVar(&cfg.Branch, "branch", "", "Filter by git branch name (requires --project)")
	cmd.Flags().StringVar(&cfg.Agent, "agent", "", "Filter by agent name")
	cmd.Flags().StringVar(&cfg.Machine, "machine", "", machineFilterHelp)
	registerRemoteReadFlags(cmd, cmd.Flags())
	cmd.Flags().IntVar(&cfg.SessionsLimit, "sessions-limit", activity.DefaultSessionPageLimit,
		"Session rows per page (maximum 500)")
	cmd.Flags().StringVar(&cfg.SessionsReportID, "sessions-report-id", "",
		"Report ID paired with --sessions-cursor in daemon mode")
	cmd.Flags().StringVar(&cfg.SessionsCursor, "sessions-cursor", "",
		"Continue from an Activity session page cursor")
	cmd.Flags().StringVar(&cfg.SessionsSort, "sessions-sort", "",
		"Session sort (default agent_minutes): "+
			"agent_minutes, cost, first_active, project, agent, session, model")
	cmd.Flags().StringVar(&cfg.SessionsDirection, "sessions-direction", "",
		"Session sort direction (default desc): asc or desc")
	cmd.Flags().StringVar(&cfg.SessionsBucketStart, "sessions-bucket-start", "",
		"First zero-based bucket in the half-open session range")
	cmd.Flags().StringVar(&cfg.SessionsBucketEnd, "sessions-bucket-end", "",
		"Exclusive end of the zero-based session bucket range")
	registerFormatFlags(cmd.Flags())
	cmd.Flags().BoolVar(&cfg.NoSync, "no-sync", false, "Skip on-demand sync before querying (ignored for remote reads)")
	cmd.Flags().BoolVar(&cfg.Offline, "offline", false, "Read the local archive with fallback pricing; bypasses a saved remote, not --server")
	return cmd
}

func newPGCommand() *cobra.Command {
	cmd := newReplicaCommand(
		pgReplica{}, newPGVectorsCommand(), newPGServiceCommand(),
		newPGHostedProvisionCommand(), newPGRawReparseCommand(), newPGRawParityCommand(), newPGToolSearchIndexCommand(),
	)
	cmd.Long = "Mirror archived SQLite data to PostgreSQL and serve the mirror through a read-only API. " +
		"Configure a PostgreSQL target before pushing or inspecting status. " +
		"Mirror reads do not ingest local provider sources."
	return cmd
}

func newClickHouseCommand() *cobra.Command {
	cmd := newReplicaCommand(clickhouse.Backend{}, newClickHouseServiceCommand())
	cmd.Long = "Mirror local archived data to ClickHouse and serve read-only queries against that mirror. " +
		"Configure a ClickHouse target before push, status, or serving."
	return cmd
}

// addPprofFlag registers the hidden --pprof flag shared by every command
// that serves the web UI and API.
func addPprofFlag(cmd *cobra.Command, enabled *bool) {
	cmd.Flags().BoolVar(
		enabled,
		"pprof",
		false,
		"Serve net/http/pprof under /debug/pprof (developer use)",
	)
	_ = cmd.Flags().MarkHidden("pprof")
}

func newVersionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "version",
		Short:        "Show version information",
		GroupID:      groupMeta,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if outputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), versionJSON{
					SchemaVersion: 1,
					Name:          "agentsview",
					Version:       version,
					Commit:        commit,
					BuildDate:     buildDate,
				})
			}
			printVersion(cmd.OutOrStdout())
			return nil
		},
	}
	registerFormatFlags(cmd.Flags())
	return cmd
}

type versionJSON struct {
	SchemaVersion int    `json:"schema_version"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	BuildDate     string `json:"build_date"`
}

func printVersion(w io.Writer) {
	fmt.Fprintf(
		w,
		"agentsview %s (commit %s, built %s)\n",
		version,
		commit,
		buildDate,
	)
}

func writeRootHelp(w io.Writer, root *cobra.Command) {
	fmt.Fprintln(w, `Agents: find the right command with: agentsview cli search "<what you want to do>"`)
	fmt.Fprintf(w, "agentsview %s - local web viewer for AI agent sessions\n\n", version)
	fmt.Fprintln(w, "Syncs session data from supported AI coding agents into SQLite,")
	fmt.Fprintln(w, "serves analytics, and exposes a session browser via local web UI.")
	fmt.Fprintln(w)
	renderRootUsage(w, root)
	fmt.Fprintln(w)
	fmt.Fprintln(w, rootAgentGuide)
	renderRootCommands(w, root)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags:")
	fmt.Fprint(w, root.Flags().FlagUsagesWrapped(flagHelpWidth(w)))
	fmt.Fprintln(w, "Environment variables:")
	fmt.Fprintln(w, "  CLAUDE_PROJECTS_DIR     Claude Code projects directory")
	fmt.Fprintln(w, "  CODEX_SESSIONS_DIR      Codex sessions directory")
	fmt.Fprintln(w, "  COPILOT_DIR             Copilot sessions or exported JetBrains Copilot directory")
	fmt.Fprintln(w, "  GEMINI_DIR              Gemini CLI directory")
	fmt.Fprintln(w, "  OPENCODE_DIR            OpenCode data directory")
	fmt.Fprintln(w, "  CLINE_DIR               Cline sessions directory")
	fmt.Fprintln(w, "  CURSOR_PROJECTS_DIR     Cursor projects directory")
	fmt.Fprintln(w, "  IFLOW_DIR               iFlow projects directory")
	fmt.Fprintln(w, "  FX_SESSIONS_DIR         fx sessions directory")
	fmt.Fprintln(w, "  FACTORY_DIR             Factory Droid sessions directory")
	fmt.Fprintln(w, "  JUNIE_DIR               Junie sessions directory")
	fmt.Fprintln(w, "  JUNIE_HOME              Junie home (re-roots sessions directory)")
	fmt.Fprintln(w, "  AMP_DIR                 Amp threads directory")
	fmt.Fprintln(w, "  ZED_DIR                 Zed data directory")
	fmt.Fprintln(w, "  QWEN_PROJECTS_DIR       Qwen Code projects directory")
	fmt.Fprintln(w, "  QWENPAW_DIR             QwenPaw workspaces directory")
	fmt.Fprintln(w, "  OMO_DIR                 OMO sessions directory")
	fmt.Fprintln(w, "  STEPCODE_DIR            StepCode sessions directory")
	fmt.Fprintln(w, "  DIRECT_API_DIR          Direct API sessions directory")
	fmt.Fprintln(w, "  OMP_DIR                 OhMyPi sessions directory")
	fmt.Fprintln(w, "  MUSE_SESSIONS_DIR       Muse Code sessions directory")
	fmt.Fprintln(w, "  MUSE_PERSONAL_AGENTS_DIR")
	fmt.Fprintln(w, "                          Muse Personal agents directory")
	fmt.Fprintln(w, "  DEEPSEEK_TUI_SESSIONS_DIR")
	fmt.Fprintln(w, "                          DeepSeek TUI sessions directory")
	fmt.Fprintln(w, "  DEEPSEEK_HARNESS_SESSIONS_DIR")
	fmt.Fprintln(w, "                          DeepSeek Harness sessions directory")
	fmt.Fprintln(w, "  DSH_HOME                DeepSeek Harness home directory")
	fmt.Fprintln(w, "  QCLAW_DIR               QClaw agents directory")
	fmt.Fprintln(w, "  WORKBUDDY_PROJECTS_DIR  WorkBuddy projects directory")
	fmt.Fprintln(w, "  CODEBUDDY_DIR           CodeBuddy data directories")
	fmt.Fprintln(w, "  CODEBUDDY_CONFIG_DIR    CodeBuddy CLI and IDE 5.x home")
	fmt.Fprintln(w, "  PIEBALD_DIR             Piebald data directory")
	fmt.Fprintln(w, "  AGENTSVIEW_DATA_DIR     Data directory (database, config)")
	fmt.Fprintln(w, "  AGENTSVIEW_AUTH_TOKEN   Bearer token for the local daemon and its clients")
	fmt.Fprintln(w, "  AGENTSVIEW_MODE         Deployment default: serve or pg-serve")
	fmt.Fprintln(w, "  AGENTSVIEW_AUTH_TOKEN_FILE")
	fmt.Fprintln(w, "                          Daemon token file in deployment mode")
	fmt.Fprintln(w, "  AGENTSVIEW_HOST, AGENTSVIEW_REQUIRE_AUTH, AGENTSVIEW_NO_BROWSER")
	fmt.Fprintln(w, "                          Listener defaults when AGENTSVIEW_MODE is set")
	fmt.Fprintln(w, "  AGENTSVIEW_PG_URL       PostgreSQL connection URL for sync")
	fmt.Fprintln(w, "  AGENTSVIEW_PG_MACHINE   Machine name for PG sync")
	fmt.Fprintln(w, "  AGENTSVIEW_PG_SCHEMA    PG schema name (default \"agentsview\")")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Watcher excludes:")
	fmt.Fprintln(w, "  Add \"watch_exclude_patterns\" to ~/.agentsview/config.toml")
	fmt.Fprintln(w, "  to skip directory names/patterns while recursively watching roots.")
	fmt.Fprintln(w, "  Example:")
	fmt.Fprintln(w, "  watch_exclude_patterns = [\".git\", \"node_modules\", \".next\", \"dist\"]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Session cwd filter:")
	fmt.Fprintln(w, "  Add \"sync_include_cwd_prefixes\" to ~/.agentsview/config.toml to")
	fmt.Fprintln(w, "  ingest only sessions whose working directory is under one of the")
	fmt.Fprintln(w, "  listed paths. Sessions without a recorded cwd are skipped while")
	fmt.Fprintln(w, "  the filter is set. Applies to local sync only. Example:")
	fmt.Fprintln(w, "  sync_include_cwd_prefixes = [\"/home/me/work\"]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Multiple directories:")
	fmt.Fprintln(w, "  Add arrays to ~/.agentsview/config.toml to scan multiple locations:")
	fmt.Fprintln(w, "  [agents.claude]")
	fmt.Fprintln(w, "  dirs = [\"/path/one\", \"/path/two\"]")
	fmt.Fprintln(w, "  [agents.codex]")
	fmt.Fprintln(w, "  dirs = [\"/codex/a\", \"/codex/b\"]")
	fmt.Fprintln(w, "  When set, these override default directories. Environment variables")
	fmt.Fprintln(w, "  override config file arrays.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Remote hosts:")
	fmt.Fprintln(w, "  Add a [[remote_hosts]] array to ~/.agentsview/config.toml so that")
	fmt.Fprintln(w, "  \"agentsview source sync\" (no --host) also syncs each configured host:")
	fmt.Fprintln(w, "  For daemon-backed HTTP sync over a private network such as Tailscale:")
	fmt.Fprintln(w, "  [[remote_hosts]]")
	fmt.Fprintln(w, "  host = \"devbox1\"")
	fmt.Fprintln(w, "  transport = \"http\"")
	fmt.Fprintln(w, "  url = \"http://devbox1.tailnet.ts.net:8080\"")
	fmt.Fprintln(w, "  token = \"remote-token\" # required; remote daemon auth_token")
	fmt.Fprintln(w, "  For a host you reach with ssh, with no agentsview running there:")
	fmt.Fprintln(w, "  [[remote_hosts]]")
	fmt.Fprintln(w, "  host = \"devbox2\"")
	fmt.Fprintln(w, "  transport = \"ssh\"")
	fmt.Fprintln(w, "  destination = \"user@devbox.example.com\" # optional; defaults to host")
	fmt.Fprintln(w, "  Each host must be unique.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Top-level daemon_idle_timeout applies to automatically started and serve --background daemons;")
	fmt.Fprintln(w, "  \"0s\" keeps them alive. daemon start and daemon restart stay running until stopped.")
	fmt.Fprintln(w, "  Top-level sync_idle_after = \"10m\" pauses local collection while idle; \"0\" disables the pause.")
	fmt.Fprintln(w, "  Top-level background_sync_interval = \"10m\" spaces out syncs while nobody is watching the archive;")
	fmt.Fprintln(w, "  \"0s\" syncs at sync_interval all the time.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Data stored in ~/.agentsview/ by default.")
}

func normalizeFlagHelpWidth(width int) int {
	if width <= 0 {
		return 80
	}
	if width > 160 {
		return 160
	}
	return width
}

func flagHelpWidth(w io.Writer) int {
	file, ok := w.(*os.File)
	if !ok {
		return 80
	}
	width, _, err := term.GetSize(int(file.Fd()))
	if err != nil {
		return 80
	}
	return normalizeFlagHelpWidth(width)
}

func renderRootUsage(w io.Writer, root *cobra.Command) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintf(w, "  %s [flags]\n", root.CommandPath())
	fmt.Fprintf(w, "  %s <command> [flags]\n", root.CommandPath())
}

func renderRootCommands(w io.Writer, root *cobra.Command) {
	for _, group := range root.Groups() {
		cmds := groupedRootCommands(root, group.ID)
		if len(cmds) == 0 {
			continue
		}
		fmt.Fprintf(w, "%s\n", group.Title)
		for _, cmd := range cmds {
			fmt.Fprintf(w, "  %-22s %s\n", commandPath(root, cmd), cmd.Short)
		}
		fmt.Fprintln(w)
	}
}

func groupedRootCommands(root *cobra.Command, groupID string) []*cobra.Command {
	var grouped []*cobra.Command
	for _, cmd := range root.Commands() {
		if !cmd.IsAvailableCommand() || cmd.Hidden || cmd.GroupID != groupID {
			continue
		}
		grouped = append(grouped, cmd)
	}
	slices.SortStableFunc(grouped, func(a, b *cobra.Command) int {
		return strings.Compare(commandPath(root, a), commandPath(root, b))
	})
	return grouped
}

func commandPath(root, cmd *cobra.Command) string {
	return strings.TrimPrefix(cmd.CommandPath(), root.CommandPath()+" ")
}
