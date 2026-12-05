package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/postgres"
)

func newPGRawRolloutCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "raw-rollout",
		Short: "Inspect or shadow hosted rollout scopes",
		Long:  "Inspect or record rollout scopes. Shadow hides retained history from public reads; clearing a device or provider scope removes only that override, and broader hiding rules remain effective until the final applicable tenant rule is cleared.",
	}
	for _, action := range []string{"list", "shadow", "clear"} {
		var device, provider string
		cmd := &cobra.Command{Use: action + " [target]", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadMinimalFor(config.ScopePG)
			if err != nil {
				return err
			}
			applyClassifierConfig(cfg)
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			pg, err := cfg.ResolvePGTarget(target)
			if err != nil {
				return err
			}
			if pg.RawTenant == "" {
				return errors.New("raw-rollout requires raw_tenant in the selected owner target")
			}
			database, err := postgres.Open(cmd.Context(), pg.URL, pg.Schema, pg.AllowInsecure)
			if err != nil {
				return errors.New("opening hosted owner connection failed")
			}
			defer database.Close()
			if action != "list" {
				if err := postgres.ChangeRawRollout(cmd.Context(), database, pg.Schema, pg.RawTenant, device, provider, action); err != nil {
					return err
				}
			}
			scopes, err := postgres.ListRawRollout(cmd.Context(), database, pg.Schema, pg.RawTenant, device, provider)
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "NOTE: shadow policy hides retained history from public reads; clearing a device or provider scope removes only that override. Broader hiding rules remain effective; clearing the final applicable tenant rule restores visibility. Activation and legacy replacement remain pending.")
			fmt.Fprintln(cmd.OutOrStdout(), "DEVICE\tPROVIDER\tSTATE\tRECORDED_SERVED\tRECORDED_SHADOW\tSUPERSEDED\tPARITY")
			for _, scope := range scopes {
				parity := string(scope.Parity)
				if parity == "" {
					parity = "null"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%q\t%q\t%s\t%d\t%d\t%d\t%s\n", scope.DeviceID, scope.Provider, scope.State, scope.Served, scope.Shadow, scope.Superseded, parity)
			}
			return nil
		}}
		cmd.Flags().StringVar(&device, "device", "", "Select a device (empty means all)")
		cmd.Flags().StringVar(&provider, "provider", "", "Select a provider (empty means all)")
		root.AddCommand(cmd)
	}
	return root
}
