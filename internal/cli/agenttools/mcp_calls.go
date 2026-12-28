package agenttools

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/config"
	mcpserver "go.kenn.io/agentsview/internal/mcp"
)

func newMCPCallsCommand() *cobra.Command {
	var since, until string
	cmd := &cobra.Command{
		Use: "calls", Short: "Summarize recorded MCP calls", Args: cobra.NoArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			from, to, err := query.ResolveUsageWindow(since, until, time.Now(), time.UTC)
			if err != nil {
				return err
			}
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			rows, err := mcpserver.SummarizeCalls(filepath.Join(cfg.DataDir, "mcp", "calls"), from, to)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalWrite(cmd.OutOrStdout(), rows)
			}
			if len(rows) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No MCP calls recorded in this range.")
				return err
			}
			for i, row := range rows {
				if i > 0 {
					if _, err := fmt.Fprintln(cmd.OutOrStdout()); err != nil {
						return err
					}
				}
				empty := "-"
				if row.EmptyPercent != nil {
					empty = fmt.Sprintf("%.1f%%", *row.EmptyPercent)
				}
				var rejected []string
				for _, item := range row.Rejected {
					rejected = append(rejected, fmt.Sprintf("%s (%d)", item.Name, item.Count))
				}
				if len(rejected) == 0 {
					rejected = []string{"-"}
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %d calls\n    errors: %.1f%%, truncated: %.1f%%, empty: %s\n    rejected: %s\n    median: %d bytes, %d ms\n", row.Tool, row.Calls, row.ErrorPercent, row.TruncatedPercent, empty, strings.Join(rejected, ", "), row.MedianBytes, row.MedianMs); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "30d", "Start date or duration (UTC)")
	cmd.Flags().StringVar(&until, "until", "", "End date or duration (UTC)")
	cli.RegisterFormatFlags(cmd.Flags())
	return cmd
}
