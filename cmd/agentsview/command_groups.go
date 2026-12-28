package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/rawsynccmd"
	"go.kenn.io/agentsview/internal/cli/vectors"
)

type commandMove struct {
	legacy    string
	canonical string
	new       func() *cobra.Command
	example   string
}

// Construct both trees independently: Cobra parsing state, flag values and
// handler closures must never be shared between the two spellings.
func commandMoves() []commandMove {
	return []commandMove{
		{"agents", "source list", newAgentsCommand, "agentsview source list codex --json"},
		{"sync", "source sync", newSyncCommand, "agentsview source sync --full"},
		{"import", "source import", newImportCommand, "agentsview source import --type chatgpt export.json\nagentsview source import --type claude-ai --sync"},
		{"chrome", "source chrome", newChromeCommand, "agentsview source chrome setup"},
		{"raw-sync", "source raw", rawsynccmd.NewRawSyncCommand, "agentsview source raw status"},
		{"projects", "project list", query.NewProjectsCommand, "agentsview project list --json"},
		{"health", "session health", query.NewSessionHealthCommand, "agentsview session health --limit 10 --json"},
		{"prune", "session prune", newPruneCommand, "agentsview session prune --project scratch --dry-run"},
		{"stats", "report stats", query.NewStatsCommand, "agentsview report stats --json"},
		{"activity", "report activity", query.NewActivityReportCommand, "agentsview report activity --preset week"},
		{"usage", "report usage", newReportUsageCommand, "agentsview report usage daily --no-sync"},
		{"pg", "replica pg", newPGCommand, "agentsview replica pg status"},
		{"clickhouse", "replica clickhouse", newClickHouseCommand, "agentsview replica clickhouse status"},
		{"embeddings", "index embeddings", vectors.NewEmbeddingsCommand, "agentsview index embeddings list"},
		{"classifier", "index classifier", newClassifierCommand, "agentsview index classifier rebuild"},
		{"parse-diff", "archive diff", newParseDiffCommand, "agentsview archive diff --agent claude --limit 10"},
	}
}

func newReportUsageCommand() *cobra.Command {
	cmd := cli.NewCommandDomain("usage", "Report token consumption and costs",
		"Read daily costs or a compact status line. To ingest Cursor admin usage,\n"+
			"use 'agentsview source cursor sync-usage'.", "", "")
	cmd.AddCommand(query.NewUsageDailyCommand(), query.NewUsageStatuslineCommand())
	return cmd
}

func groupCommands(root *cobra.Command) {
	root.AddCommand(
		cli.NewCommandDomain("source", "Discover and ingest session sources",
			"List supported agents, sync their sessions, import conversations, or upload\n"+
				"raw sources. These actions may read source files and write the archive.", cli.GroupCore,
			"agentsview source list --json\nagentsview source sync\nagentsview source import --type chatgpt export.json"),
		cli.NewCommandDomain("project", "Browse projects in the archive",
			"List projects and their recorded session counts, or resolve a directory\n"+
				"to the project key that session filters accept.", cli.GroupCore,
			"agentsview project list --json\nagentsview project resolve --json"),
		cli.NewCommandDomain("report", "Report activity, usage, and workspace statistics",
			"Read activity, costs, and statistics from recorded sessions. Use each\n"+
				"action's --help for its time window, filters, and output formats.", cli.GroupUsage,
			"agentsview report stats --json\nagentsview report activity --preset week\nagentsview report usage daily --no-sync"),
		cli.NewCommandDomain("replica", "Sync and serve database replicas",
			"Choose pg or clickhouse, then an action such as push, status, or serve.\n"+
				"Configure a backend before pushing or serving its replica.", cli.GroupData,
			"agentsview replica pg --help\nagentsview replica clickhouse status"),
		cli.NewCommandDomain("index", "Build and manage derived search indexes",
			"Manage semantic embedding generations. Indexes are derived from the\n"+
				"archive; building or activating one may update local derived data.", cli.GroupData,
			"agentsview index embeddings list\nagentsview index embeddings build --help"),
	)
	root.AddCommand(newFileCommand())
	source := cli.DirectCommand(root, "source")
	cursor := cli.NewCommandDomain("cursor", "Ingest Cursor admin usage",
		"Import usage events from the configured Cursor admin API.", "",
		"agentsview source cursor sync-usage --since 2026-01-01")
	source.AddCommand(cursor)
	cli.AddCanonicalCommand(root, "source cursor sync-usage", query.NewUsageCursorCommand())
	cli.DirectCommand(root, "project").AddCommand(newProjectIdentitiesCommand(), query.NewProjectResolveCommand())

	for _, move := range commandMoves() {
		legacy := cli.DirectCommand(root, move.legacy)
		if legacy == nil {
			panic("missing legacy CLI command: " + move.legacy)
		}
		canonical := move.new()
		canonical.Example = move.example
		cli.AddCanonicalCommand(root, move.canonical, canonical)
		if move.canonical == "source import" {
			canonical.Use = "import [path]"
		}
		if move.canonical == "session prune" {
			guardLocalPruneFlags(canonical)
		}
		// sync is the most-typed command, so it stays a supported, visible
		// shortcut instead of a deprecated spelling.
		if move.legacy == "sync" {
			legacy.Short += " (shortcut for 'source sync')"
			continue
		}
		markLegacyCommand(legacy, move.legacy, move.canonical)
		legacy.Hidden = true
	}
	// This command already has its own JSON-only handler and deprecation notice.
	// Keep it executable, but direct new clients to session usage --json.
	tokenUse := cli.DirectCommand(root, "token-use")
	if tokenUse == nil {
		panic("missing legacy CLI command: token-use")
	}
	tokenUse.Hidden = true
	tokenUse.Annotations = map[string]string{cli.LegacyCommandAnnotation: "session usage"}
	tokenUse.Long = "Deprecated: use 'agentsview session usage ID --json'.\n" +
		"This spelling retains its JSON-only output and existing exit codes."
}

func markLegacyCommand(cmd *cobra.Command, legacy, replacement string) {
	if !cmd.Hidden {
		if cmd.Annotations == nil {
			cmd.Annotations = make(map[string]string)
		}
		cmd.Annotations[cli.LegacyCommandAnnotation] = replacement
	}
	// These old subtrees change shape in the canonical grammar.
	switch legacy {
	case "activity report":
		replacement = "report activity"
	case "usage cursor":
		replacement = "source cursor sync-usage"
	}
	notice := fmt.Sprintf("warning: '%s' is deprecated; use 'agentsview %s' instead\n", legacy, replacement)
	long := cmd.Long
	if long == "" {
		long = cmd.Short
	}
	cmd.Long = long + "\n\nDeprecated: use 'agentsview " + replacement + "'."
	// Cobra's Deprecated field prints through OutOrStderr, which inherits this
	// CLI's stdout writer. Wrap handlers instead so JSON stdout stays intact.
	// Warn after success so a failure's JSON diagnostic stays parseable on stderr.
	if run := cmd.Run; run != nil {
		cmd.Run = func(cmd *cobra.Command, args []string) {
			run(cmd, args)
			fmt.Fprint(cmd.ErrOrStderr(), notice)
		}
	}
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			err := run(cmd, args)
			if err == nil {
				fmt.Fprint(cmd.ErrOrStderr(), notice)
			}
			return err
		}
	}
	for _, child := range cmd.Commands() {
		if !child.Hidden {
			markLegacyCommand(child, legacy+" "+child.Name(), replacement+" "+child.Name())
		}
	}
}

func guardLocalPruneFlags(cmd *cobra.Command) {
	cmd.Long += "\n" +
		"Remote and output-format flags inherited from session are not supported\n" +
		"by this local maintenance action."
	previous := cmd.PreRunE
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		for _, name := range []string{"server", "server-token-file", "pg", "json", "format"} {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("session prune only supports the local archive; --%s is not supported", name)
			}
		}
		if previous != nil {
			return previous(cmd, args)
		}
		return nil
	}
}
