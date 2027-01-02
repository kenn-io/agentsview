// ABOUTME: `session tool-calls <id>` subcommand — flattens every
// ABOUTME: tool call in a session into a JSON list or tab-aligned
// ABOUTME: human table.
package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/kit/tui/termtext"
)

func newSessionToolCallsCommand() *cobra.Command {
	var reveal bool
	cmd := &cobra.Command{
		Use:   "tool-calls <id>",
		Short: "List tool calls made during a session",
		Long: "List the tool calls recorded in one session with their transcript ordinal, timestamp, tool name, and category. " +
			"Detected secrets in tool inputs are masked by default; pass --reveal to show full values. " +
			"Use messages at the corresponding ordinal to inspect the surrounding conversation.",
		Example:      "  agentsview session tool-calls <id> --json",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, cleanup, err := resolveSavedReadService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
			if err != nil {
				return err
			}
			list, err := svc.ToolCalls(cmd.Context(), id, service.ToolCallsFilter{Reveal: reveal})
			if err != nil {
				return err
			}
			if reveal {
				fmt.Fprintln(cmd.ErrOrStderr(),
					"WARNING: --reveal prints full secret values; "+
						"this terminal/session may itself be recorded.")
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), list)
			}
			return PrintToolCallsHuman(cmd.OutOrStdout(), list)
		},
	}
	cmd.Flags().BoolVar(&reveal, "reveal", false, "Show full secret values in tool inputs (unredacted)")
	return cmd
}

// PrintToolCallsHuman writes an aligned table. Timestamp
// is trimmed to 19 chars (YYYY-MM-DDTHH:MM:SS). Session-derived
// fields are sanitized for terminal safety.
func PrintToolCallsHuman(w io.Writer, list *service.ToolCallList) error {
	rows := [][]string{{"ORDINAL", "TIMESTAMP", "TOOL", "CATEGORY"}}
	for _, tc := range list.ToolCalls {
		ts := tc.Timestamp
		if len(ts) >= 19 {
			ts = ts[:19]
		}
		rows = append(rows, []string{
			strconv.Itoa(tc.Ordinal),
			ts,
			tc.ToolName,
			tc.Category,
		})
	}
	return termtext.WriteTable(w, rows)
}
