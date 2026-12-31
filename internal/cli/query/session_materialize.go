package query

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/sessionmaterialize"
)

func newSessionMaterializeCommand() *cobra.Command {
	var cwd string
	cmd := &cobra.Command{
		Use:   "materialize <id>",
		Short: "Install original session files for native resume",
		Long: "Install a Claude or Pi session and its companions, or a Codex thread and its history, from configured local, mirror, or S3 sources for a local checkout, then print a resume command. " +
			"Requires a local archive with conversation content; the original files must total at most 512 MiB. " +
			"End the running session and wait for any S3 uploader to finish before materializing. " +
			"Claude and Codex also support retained archives, configured snapshots, and configured directory attachments. " +
			"Before directory recovery, attach the archive directory or run its AgentsView instance once.",
		Example: "  agentsview session materialize <id> --cwd <path>",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("server") || cmd.Flags().Changed("server-token-file") || cmd.Flags().Changed("pg") {
				return errors.New("session materialize requires the local archive; --server, --server-token-file and --pg are unsupported")
			}
			if cwd == "" {
				return errors.New("--cwd is required")
			}
			cfg, err := config.LoadReadOnlyFor(config.ScopeLocal)
			if err != nil {
				return err
			}
			if cfg.ArchiveContent.UsageOnly() {
				return errors.New("session materialize is unavailable with archive_content=usage")
			}
			database, err := daemonctl.OpenReadOnlyDB(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer database.Close()
			id, err := resolveSessionID(cmd.Context(), database, args[0])
			if err != nil {
				return err
			}
			if id == "" {
				return fmt.Errorf("session not in local archive: %s", args[0])
			}
			session, err := loadMaterializeSession(cmd.Context(), database, id, args[0])
			if err != nil {
				return err
			}
			result, err := sessionmaterialize.MaterializeWithDB(cmd.Context(), cfg, database, session, cwd)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return cli.WriteJSONLine(cmd.OutOrStdout(), result)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), result.Command)
			return err
		},
	}
	cmd.Flags().StringVar(&cwd, "cwd", "", "Existing local checkout for the resumed session")
	return cmd
}

func loadMaterializeSession(ctx context.Context, database *archivedb.DB, id, requested string) (*db.Session, error) {
	session, err := database.GetSessionFull(ctx, id)
	if err == nil && session == nil {
		return nil, fmt.Errorf("session not in local archive: %s", requested)
	}
	return session, err
}
