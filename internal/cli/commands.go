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
