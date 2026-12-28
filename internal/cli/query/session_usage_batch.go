// ABOUTME: Batch session usage with one backend selection and ordered results.
package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
)

type sessionUsageBatchResult struct {
	RequestedID string              `json:"requested_id"`
	ExitCode    int                 `json:"exit_code"`
	Usage       *sessionUsageOutput `json:"usage,omitempty"`
	Error       string              `json:"error,omitempty"`
}

type SessionUsageBatchOutput struct {
	Results []sessionUsageBatchResult `json:"results"`
}

func newSessionUsageBatchCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "usage-batch <id>...",
		Short: "Show token usage and cost estimates for several sessions",
		Long: "Read usage for several IDs through one backend selection, preserving argument order and duplicates. " +
			"Each result carries its own exit_code: 0 for figures, 2 for missing, 3 for no figures, or 1 for a per-ID failure. " +
			"Per-ID failures are report data and do not make the overall command fail; backend setup or output failures do.",
		Example: "  agentsview session usage-batch <id> <other-id> --json\n" +
			"  agentsview session usage-batch <id> <other-id> --no-sync --own-only --json",
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := sessionUsageBatchDataForCommand(cmd, args)
			if err != nil {
				return err
			}
			return renderSessionUsageBatch(cmd.OutOrStdout(), out, cli.OutputFormat(cmd))
		},
	}
	cmd.Flags().Bool("no-sync", false,
		"Use archived usage without synchronizing source transcripts")
	cmd.Flags().Bool("own-only", false,
		"Report only each session's own usage, excluding subagents")
	return cmd
}

func sessionUsageBatchDataForCommand(cmd *cobra.Command, ids []string) (*SessionUsageBatchOutput, error) {
	read, cleanup, err := resolveSessionUsageReader(cmd)
	if err != nil {
		return nil, err
	}
	defer closeArchiveQueryBackend(cleanup)
	out := &SessionUsageBatchOutput{Results: make([]sessionUsageBatchResult, 0, len(ids))}
	for _, id := range ids {
		usage, code, err := read(id)
		result := sessionUsageBatchResult{RequestedID: id, ExitCode: code, Usage: usage}
		if err != nil {
			result.Error = err.Error()
		} else if code == cli.TokenUseExitNotFound {
			result.Error = "session not found: " + id
		}
		out.Results = append(out.Results, result)
	}
	return out, nil
}

func renderSessionUsageBatch(w io.Writer, out *SessionUsageBatchOutput, format string) error {
	if format == "json" {
		return json.MarshalEncode(jsontext.NewEncoder(w, jsontext.WithIndent("  ")), out)
	}
	var text strings.Builder
	for i, result := range out.Results {
		if i > 0 {
			fmt.Fprintln(&text)
		}
		fmt.Fprintf(&text, "%s (exit %d)\n", cli.SanitizeTerminal(result.RequestedID), result.ExitCode)
		if result.Error != "" {
			fmt.Fprintln(&text, cli.SanitizeTerminal(result.Error))
		} else if result.Usage != nil {
			_ = renderSessionUsageHuman(&text, result.Usage)
		}
	}
	_, err := io.WriteString(w, text.String())
	return err
}
