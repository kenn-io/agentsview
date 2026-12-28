package rawsynccmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli/clitest"
)

// newRootCommand returns the commands of this package below the root command.
func newRootCommand() *cobra.Command {
	return clitest.NewRootCommand(map[string]*cobra.Command{"source raw": NewRawSyncCommand()}, NewRawSyncCommand())
}
