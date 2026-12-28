package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/tui/termtext"

	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/service"
)

func NewProjectResolveCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resolve [path]",
		Short: "Show the project a directory's sessions are recorded under",
		Long: "Resolve a directory, the current one by default, to the project AgentsView\n" +
			"records for sessions started there, and print its project key. Pass the key\n" +
			"to session list or session search with --project-key. Resolution follows\n" +
			"linked Git worktrees to their repository and applies this machine's project\n" +
			"mapping rules. The path is read on the machine that owns the archive, so a\n" +
			"--server on another machine refuses the request.",
		Example: "agentsview project resolve\n" +
			"agentsview project resolve ~/src/example --json",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "."
			if len(args) == 1 {
				path = args[0]
			}
			abs, err := filepath.Abs(path)
			if err != nil {
				return fmt.Errorf("resolving %s: %w", path, err)
			}
			svc, cleanup, err := resolveSavedReadService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			resolution, err := service.ResolveProject(cmd.Context(), svc, abs)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(
					jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  ")),
					resolution,
				)
			}
			return printProjectResolution(cmd.OutOrStdout(), resolution)
		},
	}
	cli.RegisterFormatFlags(cmd.Flags())
	registerRemoteReadFlags(cmd, cmd.Flags())
	return cmd
}

func printProjectResolution(w io.Writer, resolution service.ProjectResolution) error {
	sessions := "none yet"
	if resolution.HasSessions {
		sessions = "recorded"
	}
	return termtext.WriteTable(w, [][]string{
		{"Project:", resolution.Project},
		{"Project key:", resolution.ProjectKey},
		{"Source:", resolution.Source},
		{"Sessions:", sessions},
		{"Directory:", resolution.Cwd},
	})
}
