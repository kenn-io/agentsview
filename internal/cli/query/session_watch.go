// ABOUTME: `session watch <id>` subcommand — streams NDJSON events
// ABOUTME: describing session updates until the context is cancelled.
package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
)

// SessionWatchStarted observes successful subscription before consuming events.
var SessionWatchStarted func()

func newSessionWatchCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "watch <id>",
		Short: "Stream NDJSON events as the session updates",
		Long: "Subscribe to one session and emit newline-delimited JSON events as it changes, until interrupted or the subscription ends. " +
			"--json and --format are rejected. " +
			"The session must already resolve before the subscription starts.",
		Example:      "  agentsview session watch <id>",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cli.RejectFormatFlags(
				cmd, "session watch", "NDJSON",
			); err != nil {
				return err
			}
			svc, cleanup, err := ResolveService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
			if err != nil {
				return err
			}
			ch, err := svc.Watch(cmd.Context(), id)
			if err != nil {
				return err
			}
			if SessionWatchStarted != nil {
				SessionWatchStarted()
			}
			enc := jsontext.NewEncoder(cmd.OutOrStdout())
			for ev := range ch {
				if err := json.MarshalEncode(enc, ev); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
