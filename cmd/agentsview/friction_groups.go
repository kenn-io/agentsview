package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/kit/tui/termtext"
)

func newFrictionGroupsCommand() *cobra.Command {
	var sessionID, format string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "groups",
		Short:        "Group stored tool failures by their error text",
		Long:         "Rank stable error groups from the local SQLite archive, an ordinary PostgreSQL replica, or an AgentsView server. This command does not run a review or change the archive.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return cli.ValidationError(errors.New("--format must be table or json"), "")
			}
			if limit < 1 || limit > frictiondb.MaxFrictionListLimit {
				return cli.ValidationError(fmt.Errorf("--limit must be between 1 and %d", frictiondb.MaxFrictionListLimit), "")
			}
			fs, cleanup, err := resolveFrictionService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			groups, err := fs.FrictionErrorGroups(cmd.Context(), sessionID, limit)
			if err != nil {
				return err
			}
			if asJSON || format == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), groups)
			}
			return printFrictionGroups(cmd.OutOrStdout(), groups)
		},
	}
	cmd.Flags().StringVar(&sessionID, "session", "", "Only calls in this session ID")
	cmd.Flags().IntVar(&limit, "limit", frictiondb.DefaultFrictionListLimit, "Maximum groups to display (1–1000)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON (alias for --format json)")
	return cmd
}

func printFrictionGroups(out io.Writer, groups []frictiondb.FrictionErrorGroup) error {
	if len(groups) == 0 {
		_, err := fmt.Fprintln(out, "(no current friction error groups)")
		return err
	}
	rows := [][]string{{"CALLS", "SESSIONS", "LATEST CALL (SESSION / MESSAGE / CALL)", "ERROR"}}
	for _, g := range groups {
		rows = append(rows, []string{
			strconv.Itoa(g.OccurrenceCount), strconv.Itoa(g.SessionCount),
			fmt.Sprintf("%s / %d / %d", friction.SanitizeDisplay(g.SessionID), g.MessageOrdinal, g.CallIndex),
			friction.SanitizeDisplay(g.Title),
		})
	}
	return termtext.WriteTable(out, rows)
}
