package query

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/cli"
)

func NewTokenUseCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "token-use <session-id>",
		Short:        "Show token usage for a session (JSON)",
		GroupID:      cli.GroupData,
		SilenceUsage: true,
		Args:         cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			NoticeLocalArchive(cmd)
			return runTokenUse(cmd, args)
		},
	}
}

func NewProjectsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "projects",
		Short: "List projects with session counts",
		Long: "List archived projects and their session counts. " +
			"Use a returned project name with session list --project or analytics filters to narrow later queries.",
		GroupID:      cli.GroupCore,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			projects, err := readProjects(cmd)
			if err != nil {
				return fmt.Errorf("listing projects: %w", err)
			}
			WriteProjects(projects, cli.OutputFormat(cmd) == "json")
			return nil
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
	registerRemoteReadFlags(cmd, cmd.Flags())
	return cmd
}

func NewHealthCommand() *cobra.Command {
	return newHealthCommandWithFlags(true)
}

func NewSessionHealthCommand() *cobra.Command {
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
		GroupID:      cli.GroupCore,
		SilenceUsage: true,
		Args:         cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.JSON = cli.OutputFormat(cmd) == "json"
			return runHealth(cmd, args, cfg)
		},
	}
	cmd.Flags().IntVar(&cfg.Limit, "limit",
		defaultHealthLimit,
		"Number of sessions to list (max 500)")
	if includeSharedFlags {
		cli.RegisterFormatFlags(cmd.Flags())
		registerRemoteReadFlags(cmd, cmd.Flags())
	}
	return cmd
}

func NewUsageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "usage",
		Short:        "Token cost tracking and reporting",
		GroupID:      cli.GroupUsage,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(NewUsageDailyCommand())
	cmd.AddCommand(NewUsageStatuslineCommand())
	cmd.AddCommand(NewUsageCursorCommand())
	cmd.AddCommand(newUsageGrokCommand())
	return cmd
}

func NewUsageDailyCommand() *cobra.Command {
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
			cfg.JSON = cli.OutputFormat(cmd) == "json"
			cfg.OutputWriter = cmd.OutOrStdout()
			cfg.ErrorWriter = cmd.ErrOrStderr()
			cfg.cmd = cmd
			return runUsageDaily(cmd.Context(), cfg)
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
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

func NewUsageStatuslineCommand() *cobra.Command {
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
			cfg.JSON = cli.OutputFormat(cmd) == "json"
			cfg.OutputWriter = cmd.OutOrStdout()
			cfg.ErrorWriter = cmd.ErrOrStderr()
			return RunUsageStatusline(cmd.Context(), cfg)
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
	cmd.Flags().StringVar(&cfg.Agent, "agent", "", "Filter by agent name")
	cmd.Flags().BoolVar(&cfg.Offline, "offline", false, "Use fallback pricing only")
	cmd.Flags().BoolVar(&cfg.NoSync, "no-sync", false, "Skip on-demand sync before querying")
	return cmd
}

func NewActivityCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "activity",
		Short:        "Activity and concurrency reporting",
		GroupID:      cli.GroupUsage,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(NewActivityReportCommand())
	return cmd
}

func NewActivityReportCommand() *cobra.Command {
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
			cfg.JSON = cli.OutputFormat(cmd) == "json"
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
	cmd.Flags().StringVar(&cfg.Machine, "machine", "", MachineFilterHelp)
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
	cli.RegisterFormatFlags(cmd.Flags())
	cmd.Flags().BoolVar(&cfg.NoSync, "no-sync", false, "Skip on-demand sync before querying (ignored for remote reads)")
	cmd.Flags().BoolVar(&cfg.Offline, "offline", false, "Read the local archive with fallback pricing; bypasses a saved remote, not --server")
	return cmd
}
