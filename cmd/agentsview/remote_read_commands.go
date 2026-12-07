package main

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/config"
)

// registerRemoteReadFlags gives cmd the read-target flags on flags, which
// must belong to cmd: --server, --server-token-file, --pg, and the shared
// --local override, which cobra refuses with --server or --pg before the
// command runs.
func registerRemoteReadFlags(cmd *cobra.Command, flags *pflag.FlagSet) {
	flags.String("server", "", "Remote daemon URL")
	flags.String("server-token-file", "", "File containing bearer token for explicit --server requests")
	flags.Bool("pg", false, "Read session data from configured PostgreSQL")
	addLocalReadFlag(cmd, flags)
}

func noticeLocalArchive(cmd *cobra.Command) {
	remote, err := config.LoadRemote()
	if err == nil && remote.URL != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "note: this command reads the local archive; the configured remote is not used")
	}
}
