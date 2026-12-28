package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/tui/termtext"
)

func newDBAdoptMachineCommand() *cobra.Command {
	var list bool
	cmd := &cobra.Command{
		Use:          "adopt-machine [old-machine ...]",
		Short:        "Assign historical local machine keys to this installation",
		Long:         "Assign historical local machine keys to this installation. Select only keys whose sessions belong to this installation. Stop the daemon first. Sessions and worktree rules move together; old keys remain filter redirects.",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, machines []string) error {
			if list {
				if len(machines) != 0 {
					return errors.New("use --list alone to inspect machine keys")
				}
				cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
				if err != nil {
					return err
				}
				database, err := daemonctl.OpenReadOnlyDB(cmd.Context(), cfg)
				if err != nil {
					return err
				}
				defer database.Close()
				candidates, err := database.ListMachineIdentityCandidates(cmd.Context())
				if err != nil {
					return err
				}
				rows := [][]string{{"Machine key", "Sessions", "Worktree rules"}}
				for _, candidate := range candidates {
					rows = append(rows, []string{strconv.Quote(candidate.Machine), strconv.Itoa(candidate.Sessions), strconv.Itoa(candidate.WorktreeRules)})
				}
				return termtext.WriteTable(cmd.OutOrStdout(), rows)
			}
			if len(machines) == 0 {
				return errors.New("select one or more old machine keys")
			}
			cfg, err := config.LoadMinimalFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			database, lock, err := daemonctl.OpenWriteDBWith(cmd.Context(), cfg, func(ctx context.Context, cfg config.Config) (*archivedb.DB, error) {
				cli.ApplyClassifierConfig(cfg)
				return archivedb.Wrap(db.OpenWithProgress(ctx, cfg.DBPath, cfg.ArchiveContent, nil,
					db.WithConfiguredWorktreeMappings(cfg.WorktreeMappings),
					db.WithArchiveOwnership(func(ctx context.Context, database *db.DB) error {
						return database.AdoptMachineIdentity(ctx, cfg.InstallationID, machines)
					})))
			})
			if err != nil {
				return err
			}
			defer daemonctl.CloseWriteDB(database, lock)
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Archive ownership recorded for installation %s.\n", cfg.InstallationID)
			return err
		},
	}
	cmd.Flags().BoolVar(&list, "list", false, "List archived machine keys without starting a daemon or changing the archive")
	return cmd
}
