package clitest

import (
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
)

// NewRootCommand returns an agentsview command that holds only the commands
// under test. Commands in canonical go to the path that is their key, such as
// "report stats", and their parents are created.
func NewRootCommand(canonical map[string]*cobra.Command, commands ...*cobra.Command) *cobra.Command {
	root := cli.NewRootCommand()
	root.AddCommand(commands...)
	for path, cmd := range canonical {
		parent, names := root, strings.Fields(path)
		for _, name := range names[:len(names)-1] {
			next := cli.DirectCommand(parent, name)
			if next == nil {
				next = cli.NewCommandDomain(name, "", "", "", "")
				parent.AddCommand(next)
			}
			parent = next
		}
		cli.AddCanonicalCommand(root, path, cmd)
	}
	return root
}
