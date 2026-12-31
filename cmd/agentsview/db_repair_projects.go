package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

func newDBRepairProjectsCommand() *cobra.Command {
	var project string
	var apply bool
	cmd := &cobra.Command{
		Use: "repair-projects", Short: "Preview project corrections from recorded repositories",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cli.RejectBlankFilters(cmd, "project"); err != nil {
				return err
			}
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			var report db.RepositoryProjectRepair
			if apply {
				database, lock, err := daemonctl.OpenWriteDBWith(cmd.Context(), cfg, func(ctx context.Context, cfg config.Config) (*archivedb.DB, error) {
					cli.ApplyClassifierConfig(cfg)
					return archivedb.Wrap(db.OpenForRepositoryProjectRepair(ctx, cfg.DBPath, cfg.ArchiveContent,
						repairOpenOptions(cfg)...))
				})
				if err != nil {
					return err
				}
				defer daemonctl.CloseWriteDB(database, lock)
				if err := requireBoundWorktreeMappings(cfg, database.DB); err != nil {
					return err
				}
				report, err = database.RepairRepositoryProjects(cmd.Context(), project)
				if err != nil {
					return err
				}
			} else {
				database, err := daemonctl.OpenReadOnlyDB(cmd.Context(), cfg)
				if err != nil {
					return err
				}
				defer database.Close()
				if err := requireArchiveOwnedByThisInstallation(cmd.Context(), cfg, database.DB); err != nil {
					return err
				}
				if err := requireBoundWorktreeMappings(cfg, database.DB); err != nil {
					return err
				}
				report, err = database.PreviewRepositoryProjects(cmd.Context(), project)
				if err != nil {
					return err
				}
			}
			return writeRepositoryProjectRepair(cmd.OutOrStdout(), report, cli.OutputFormat(cmd) == "json", apply)
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Only this exact current project label")
	cmd.Flags().BoolVar(&apply, "apply", false, "Apply corrections (requires exclusive access to the archive)")
	cli.RegisterFormatFlags(cmd.Flags())
	return cmd
}

func writeRepositoryProjectRepair(w io.Writer, report db.RepositoryProjectRepair, jsonOutput, applied bool) error {
	if jsonOutput {
		if err := json.MarshalWrite(w, report, jsontext.WithIndent("  ")); err != nil {
			return err
		}
		_, err := fmt.Fprintln(w)
		return err
	}
	verb := "Proposed"
	if applied {
		verb = "Updated"
	}
	if _, err := fmt.Fprintf(w, "%s: %d sessions. Ambiguous: %d sessions.\n", verb, report.Sessions, report.AmbiguousSessions); err != nil {
		return err
	}
	for _, change := range report.Changes {
		if _, err := fmt.Fprintf(w, "%s -> %s: %d sessions (%s; %s)\n", change.From, change.To, change.Sessions, change.Repository, change.Reason); err != nil {
			return err
		}
	}
	if !applied {
		_, err := fmt.Fprintln(w, "Preview only. Use --apply to save these corrections.")
		return err
	}
	return nil
}

// requireBoundWorktreeMappings stops a repair that would ignore config.toml
// worktree rules. The rules apply to the machine key the archive records for
// its local installation; before AgentsView first adopts the archive there is
// none, and repair could rename the sessions those rules label.
func requireBoundWorktreeMappings(cfg config.Config, database *db.DB) error {
	if len(cfg.WorktreeMappings) == 0 || database.ConfiguredWorktreeMappingsBound() {
		return nil
	}
	return errors.New("config.toml declares worktree_mappings, but this archive has no local installation yet, " +
		"so repair cannot apply them; start AgentsView once, then rerun this command")
}

// repairOpenOptions are localArchiveOpenOptions with an ownership check that
// runs before adoption can change the archive's recorded owner.
func repairOpenOptions(cfg config.Config) []db.OpenOption {
	options := []db.OpenOption{db.WithConfiguredWorktreeMappings(cfg.WorktreeMappings)}
	if cfg.InstallationID == "" {
		return options
	}
	adopt := daemonctl.AdoptLocalInstallation(cfg)
	return append(options, db.WithArchiveOwnership(func(ctx context.Context, database *db.DB) error {
		if err := requireArchiveOwnedByThisInstallation(ctx, cfg, database); err != nil {
			return err
		}
		return adopt(ctx, database)
	}))
}

// requireArchiveOwnedByThisInstallation stops a repair after
// telemetry-install-id was replaced. The archive still records the old
// installation as the owner of its local sessions. Apply would record this
// installation instead without moving those sessions, so config rules would no
// longer cover them and repair could rename them, while preview would still
// apply the rules to them.
func requireArchiveOwnedByThisInstallation(ctx context.Context, cfg config.Config, database *db.DB) error {
	if len(cfg.WorktreeMappings) == 0 || cfg.InstallationID == "" {
		return nil
	}
	owner, err := database.GetSyncState(ctx, "artifact_local_installation_id")
	if err != nil {
		return err
	}
	if owner == "" || owner == cfg.InstallationID {
		return nil
	}
	return fmt.Errorf("config.toml declares worktree_mappings, but this archive's local sessions belong to installation %q, "+
		"not this installation %q; restore the original telemetry-install-id or run agentsview db adopt-machine %s, "+
		"then rerun this command", owner, cfg.InstallationID, owner)
}
