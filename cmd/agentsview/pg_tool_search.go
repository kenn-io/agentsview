package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/postgres"
)

func newPGToolSearchIndexCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "index-tool-search [target]",
		Short:        "Build PostgreSQL tool-search indexes",
		SilenceUsage: true,
		Args:         cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadMinimalFor(config.ScopePG)
			if err != nil {
				return err
			}
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			pg, err := cfg.ResolvePGTarget(target)
			if err != nil {
				return err
			}
			cli.ApplyClassifierConfig(cfg)
			database, err := postgres.Open(cmd.Context(), pg.URL, pg.Schema, pg.AllowInsecure)
			if err != nil {
				return errors.New("opening PostgreSQL connection failed")
			}
			defer database.Close()
			if err := postgres.BuildToolSearchIndexes(cmd.Context(), database, pg.Schema, pg.RawTenant == ""); err != nil {
				return fmt.Errorf("building tool-search indexes: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Tool-search indexes ready.")
			return nil
		},
	}
}
