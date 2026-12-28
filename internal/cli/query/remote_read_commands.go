package query

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/config"
)

// registerRemoteReadFlags gives cmd the remote-read flags on flags, which must
// belong to cmd: --server, --server-token-file, and --local (mutually exclusive
// with --server and with --pg when present on flags).
func registerRemoteReadFlags(cmd *cobra.Command, flags *pflag.FlagSet) {
	flags.String("server", "", "Remote daemon URL")
	flags.String("server-token-file", "", "File containing bearer token for explicit --server requests")
	AddLocalReadFlag(cmd, flags)
}

func NoticeLocalArchive(cmd *cobra.Command) {
	remote, err := config.LoadRemote()
	if err == nil && remote.URL != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "note: this command reads the local archive; the configured remote is not used")
	}
}
