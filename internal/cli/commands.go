package cli

import (
	"strings"

	"github.com/spf13/cobra"
)

// Command groups in the root help.
const (
	GroupCore  = "core"
	GroupData  = "data"
	GroupUsage = "usage"
	GroupMeta  = "meta"
)

// CommandPath returns the path of cmd without the name of root.
func CommandPath(root, cmd *cobra.Command) string {
	return strings.TrimPrefix(cmd.CommandPath(), root.CommandPath()+" ")
}

// LegacyCommandAnnotation marks the hidden old spelling of a moved command.
const LegacyCommandAnnotation = "agentsview.legacy-command"

// NewRootCommand returns the agentsview command without subcommands.
func NewRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "agentsview",
		Short:         "Local web viewer for AI agent sessions",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
	}
	root.AddGroup(
		&cobra.Group{ID: GroupCore, Title: "Core Commands:"},
		&cobra.Group{ID: GroupData, Title: "Data Commands:"},
		&cobra.Group{ID: GroupUsage, Title: "Usage Commands:"},
		&cobra.Group{ID: GroupMeta, Title: "Other Commands:"},
	)
	root.SetCompletionCommandGroupID(GroupMeta)
	root.SetHelpCommandGroupID(GroupMeta)
	return root
}

// NewCommandDomain returns a command that only groups others and prints its help.
func NewCommandDomain(name, short, long, group, example string) *cobra.Command {
	return &cobra.Command{
		Use: name, Short: short, Long: long, GroupID: group, Example: example,
		SilenceUsage: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
}

// DirectCommand returns the subcommand of parent with this name, or nil.
func DirectCommand(parent *cobra.Command, name string) *cobra.Command {
	for _, child := range parent.Commands() {
		if child.Name() == name {
			return child
		}
	}
	return nil
}

// AddCanonicalCommand adds cmd at path below root and names it after the last word
// of path. The parents must exist.
func AddCanonicalCommand(root *cobra.Command, path string, cmd *cobra.Command) {
	parts := strings.Fields(path)
	parent := root
	for _, name := range parts[:len(parts)-1] {
		parent = DirectCommand(parent, name)
		if parent == nil {
			panic("missing CLI domain for " + path)
		}
	}
	name := parts[len(parts)-1]
	if DirectCommand(parent, name) != nil {
		panic("duplicate CLI command: " + path)
	}
	_, synopsis, _ := strings.Cut(cmd.Use, " ")
	cmd.Use = name
	if synopsis != "" {
		cmd.Use += " " + synopsis
	}
	// GroupIDs refer to the immediate parent's groups, not root's groups.
	cmd.GroupID = ""
	parent.AddCommand(cmd)
}
