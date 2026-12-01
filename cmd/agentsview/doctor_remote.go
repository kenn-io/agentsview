package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func newDoctorRemoteCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "remote", Short: "Inspect the selected remote read target", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := applySavedRemote(cmd); err != nil {
				return err
			}
			remote, _ := cmd.Flags().GetString("server")
			if strings.TrimSpace(remote) != "" && pgReadRequested(cmd) {
				return cliUsageError(fmt.Errorf("--server and --pg are mutually exclusive"), "choose one read target")
			}
			origin, credential := "local default", "none"
			target := "local"
			if pgReadRequested(cmd) {
				target, origin = "PostgreSQL", "--pg"
			}
			if strings.TrimSpace(remote) != "" {
				target, origin = "HTTP", "--server"
				if saved, ok := savedRemote(cmd); ok {
					origin = saved.URLOrigin
					if saved.TokenOrigin != "" {
						credential = saved.TokenOrigin
					}
				} else if cmd.Flags().Changed("server-token-file") {
					credential = "--server-token-file"
				}
				if credential == "none" && strings.TrimSpace(os.Getenv("AGENTSVIEW_SERVER_TOKEN")) != "" {
					credential = "AGENTSVIEW_SERVER_TOKEN"
				}
			}
			if local, _ := cmd.Flags().GetBool("local"); local {
				origin = "--local"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Target: %s\nOrigin: %s\n", target, origin)
			if target != "HTTP" {
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "URL: %s\nCredential: %s\n", config.RedactedEndpoint(remote), credential)
			token, err := explicitServerToken(cmd)
			if err != nil {
				return err
			}
			_, err = servicehttp.ProbeHTTPServerCapabilities(cmd.Context(), remote, token, savedRemoteOptions(cmd)...)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Probe: available")
			return nil
		},
	}
	cmd.Flags().String("server", "", "Remote daemon URL")
	cmd.Flags().String("server-token-file", "", "Bearer token file")
	cmd.Flags().Bool("pg", false, "Use configured PostgreSQL")
	cmd.Flags().Bool("local", false, "Use the local archive")
	return cmd
}
