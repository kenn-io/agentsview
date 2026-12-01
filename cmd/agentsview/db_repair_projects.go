package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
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
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			// Config rules bind to this installation's machine key. Without
			// that key, repair would ignore the rules and could rename the
			// sessions they label.
			if len(cfg.WorktreeMappings) > 0 && cfg.InstallationID == "" {
				return missingWorktreeIdentityError(cmd.Context(), cfg)
			}
			var report db.RepositoryProjectRepair
			if apply {
				database, lock, err := openWriteDBWith(cmd.Context(), cfg, func(ctx context.Context, cfg config.Config) (*db.DB, error) {
					applyClassifierConfig(cfg)
					return db.OpenForRepositoryProjectRepair(ctx, cfg.DBPath, cfg.ArchiveContent,
						localArchiveOpenOptions(cfg)...)
				})
				if err != nil {
					return err
				}
				defer closeWriteDB(database, lock)
				report, err = database.RepairRepositoryProjects(cmd.Context(), project)
				if err != nil {
					return err
				}
			} else {
				database, err := openReadOnlyDB(cmd.Context(), cfg)
				if err != nil {
					return err
				}
				defer database.Close()
				if err := requireClaimedArchiveForPreview(cmd.Context(), cfg, database); err != nil {
					return err
				}
				report, err = database.PreviewRepositoryProjects(cmd.Context(), project)
				if err != nil {
					return err
				}
			}
			return writeRepositoryProjectRepair(cmd.OutOrStdout(), report, outputFormat(cmd) == "json", apply)
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Only this exact current project label")
	cmd.Flags().BoolVar(&apply, "apply", false, "Apply corrections (requires exclusive access to the archive)")
	registerFormatFlags(cmd.Flags())
	return cmd
}

func missingWorktreeIdentityError(ctx context.Context, cfg config.Config) error {
	const missing = "config.toml declares worktree_mappings, but this data directory has no telemetry-install-id"
	const initialize = missing + "; start AgentsView once to initialize it, then rerun this command"
	const unreadable = missing + "; restore the original telemetry-install-id file or explicitly adopt the historical machine " +
		"with agentsview db adopt-machine before rerunning this command; could not read the archive identity: %w"

	if _, err := os.Stat(cfg.DBPath); errors.Is(err, os.ErrNotExist) {
		return errors.New(initialize)
	} else if err != nil {
		return fmt.Errorf(unreadable, err)
	}
	applyClassifierConfig(cfg)
	database, err := db.OpenReadOnly(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf(unreadable, err)
	}
	defer database.Close()
	installed, err := database.GetSyncState(ctx, "artifact_local_installation_id")
	if err != nil {
		return fmt.Errorf(unreadable, err)
	}
	if installed == "" {
		return errors.New(initialize)
	}
	return fmt.Errorf(missing+"; the archive is already initialized under installation %q; "+
		"restore the original telemetry-install-id file or run agentsview db adopt-machine %s before rerunning this command",
		installed, installed)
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

// requireClaimedArchiveForPreview stops a preview that would disagree with
// apply. Apply first adopts the archive's local sessions under this
// installation's machine key, where config rules apply. A read-only preview
// cannot adopt them, so before the first adoption it would propose renames
// that apply then skips.
func requireClaimedArchiveForPreview(ctx context.Context, cfg config.Config, database *db.DB) error {
	if len(cfg.WorktreeMappings) == 0 {
		return nil
	}
	installed, err := database.GetSyncState(ctx, "artifact_local_installation_id")
	if err != nil {
		return err
	}
	if installed == "" {
		return errors.New("this archive has not been adopted by this installation yet, so the preview " +
			"cannot apply config.toml worktree_mappings; start AgentsView once, then preview again")
	}
	return nil
}
