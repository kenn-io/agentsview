package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/kit/tui/termtext"
)

func newSessionCommitsCommand() *cobra.Command {
	return &cobra.Command{
		Use: "commits <id>", Short: "List commits made during a session", Args: cobra.ExactArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, cleanup, err := resolveSavedReadService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			list, err := svc.SessionCommits(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			// Retained links also resolve an exact ID after its session is deleted.
			if len(list.Commits) == 0 {
				id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
				if err != nil {
					return err
				}
				list, err = svc.SessionCommits(cmd.Context(), id)
				if err != nil {
					return err
				}
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), list)
			}
			rows := [][]string{{"SESSION", "ORDINAL", "TIME", "SOURCE", "SHA", "BRANCH", "SUBJECT", "USER TURN"}}
			for _, l := range list.Commits {
				source := l.Source
				if source == "trailer" {
					source = "commit message"
				}
				subject := l.Subject
				if l.Missing {
					subject += " (missing)"
				}
				turn := ""
				if l.Turn != nil {
					turn = fmt.Sprintf("%d: %s", l.Turn.Ordinal, truncCell(cli.SanitizeTerminal(l.Turn.Text), 100))
					if l.Turn.Heuristic {
						turn += " (estimated)"
					}
				}
				rows = append(rows, []string{l.SessionID, strconv.Itoa(l.MessageOrdinal), l.CommittedAt, source, l.SHA, l.Branch, subject, turn})
			}
			return termtext.WriteTable(cmd.OutOrStdout(), rows)
		},
	}
}
