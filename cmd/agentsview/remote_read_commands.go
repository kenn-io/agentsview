package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
)

// registerRemoteReadFlags gives a report command the session reads' explicit
// target flags and the shared --local override, which cobra refuses with
// --server or --pg before the command runs.
func registerRemoteReadFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.String("server", "", "Remote daemon URL")
	flags.String("server-token-file", "", "File containing bearer token for explicit --server requests")
	flags.Bool("pg", false, "Read from configured PostgreSQL")
	addLocalReadFlag(cmd, flags)
}

func noticeLocalArchive(cmd *cobra.Command) {
	remote, err := config.LoadRemote()
	if err == nil && remote.URL != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "note: this command reads the local archive; the configured remote is not used")
	}
}

// errServerWithPG is the session reads' refusal of two explicit targets.
func errServerWithPG() error {
	return cliUsageError(errors.New("--server and --pg are mutually exclusive"),
		"choose --server URL for a daemon, or --pg for a read-only PostgreSQL mirror")
}
