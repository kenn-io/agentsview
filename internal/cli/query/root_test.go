package query

import (
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
)

// newRootCommand returns the commands of this package below the root command.
func newRootCommand() *cobra.Command {
	return clitest.NewRootCommand(map[string]*cobra.Command{
		"session health":           NewSessionHealthCommand(),
		"project list":             NewProjectsCommand(),
		"project resolve":          NewProjectResolveCommand(),
		"report activity":          NewActivityReportCommand(),
		"report stats":             NewStatsCommand(),
		"report usage daily":       NewUsageDailyCommand(),
		"report usage statusline":  NewUsageStatuslineCommand(),
		"source cursor sync-usage": NewUsageCursorCommand(),
	},
		NewActivityCommand(), NewHealthCommand(), NewProjectsCommand(), NewPushSessionCommand(),
		NewSecretsCommand(), NewSessionCommand(), NewStatsCommand(), NewTokenUseCommand(),
		NewUsageCommand(), NewWhyCommand(),
	)
}

func executeCLIWithLegacyFlagCompat(args []string, stdout, stderr io.Writer) error {
	return cli.Execute(newRootCommand(), args, stdout, stderr)
}
