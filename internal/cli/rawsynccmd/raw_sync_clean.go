package rawsynccmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/postgres"
)

const RawSyncCleanUploadsCompletion = "Raw upload cleanup pass completed."

func newRawSyncCleanUploadsCommand() *cobra.Command {
	return &cobra.Command{
		Use:          "clean-uploads",
		Short:        "Run one bounded server upload cleanup pass",
		Long:         "Run one bounded server upload cleanup pass against the configured PostgreSQL target and AgentsView data directory.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := runRawSyncCleanUploads(cmd.Context()); err != nil {
				return fmt.Errorf("raw-sync clean-uploads: %w", err)
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), RawSyncCleanUploadsCompletion)
			return err
		},
	}
}

func runRawSyncCleanUploads(ctx context.Context) (err error) {
	appCfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	pgCfg, err := appCfg.ResolvePG()
	if err != nil {
		return fmt.Errorf("resolving PostgreSQL config: %w", err)
	}
	cli.ApplyClassifierConfig(appCfg)
	database, err := postgres.Open(ctx, pgCfg.URL, pgCfg.Schema, pgCfg.AllowInsecure)
	if err != nil {
		return fmt.Errorf("opening PostgreSQL: %w", err)
	}
	defer func() { err = errors.Join(err, database.Close()) }()
	err = postgres.CheckRawSyncWritePrivileges(
		ctx, database, pgCfg.Schema,
	)
	if err != nil {
		return fmt.Errorf("checking raw-sync schema: %w", err)
	}

	store, err := postgres.NewRawUploadStore(ctx, database, appCfg.DataDir)
	if err != nil {
		return fmt.Errorf("opening raw upload store: %w", err)
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return nil
}
