package agenttools

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/mcpdiscovery"
)

func newMCPStatusCommand() *cobra.Command {
	command := &cobra.Command{
		Use:               "status",
		Short:             "List running HTTP MCP listeners",
		Args:              cobra.NoArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(command *cobra.Command, _ []string) error {
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			directory := filepath.Join(cfg.DataDir, "mcp")
			endpoints, err := mcpdiscovery.List(directory)
			if err != nil {
				return err
			}
			if cli.OutputFormat(command) == "json" {
				type listenerStatus struct {
					mcpdiscovery.Endpoint
					PIDUnchecked bool `json:"pid_unchecked,omitzero"`
				}
				rows := make([]listenerStatus, len(endpoints))
				for i, endpoint := range endpoints {
					rows[i] = listenerStatus{Endpoint: endpoint, PIDUnchecked: endpoint.PIDUnchecked}
				}
				return json.MarshalWrite(command.OutOrStdout(), rows)
			}
			if len(endpoints) == 0 {
				_, err := fmt.Fprintln(command.OutOrStdout(), "No HTTP MCP listeners are running.")
				return err
			}
			for _, endpoint := range endpoints {
				suffix := ""
				if endpoint.PIDUnchecked {
					suffix = ", unchecked"
				}
				if _, err := fmt.Fprintf(command.OutOrStdout(), "MCP %s (pid %d%s)\n", endpoint.URL, endpoint.PID, suffix); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cli.RegisterFormatFlags(command.Flags())
	return command
}
