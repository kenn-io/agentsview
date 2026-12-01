package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.kenn.io/agentsview/internal/db"
)

func newFrictionLookupCommand() *cobra.Command {
	var query db.FrictionLookupQuery
	var asJSON bool
	var format string
	cmd := &cobra.Command{
		Use:          "lookup [error-text]",
		Short:        "Find matching historical tool errors",
		Long:         "Find archived tool errors by a literal text substring. With no argument, read the text from stdin.",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "table" && format != "json" {
				return errors.New("--format must be table or json")
			}
			q := query
			if len(args) == 1 {
				q.Text = args[0]
			} else {
				text, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), db.MaxFrictionLookupText+1))
				if err != nil {
					return fmt.Errorf("reading error text: %w", err)
				}
				q.Text = string(text)
			}
			if err := q.Validate(); err != nil {
				return err
			}
			fs, cleanup, err := resolveFrictionService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			out, err := fs.LookupFrictionErrors(cmd.Context(), q)
			if err != nil {
				return err
			}
			if asJSON || format == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), out)
			}
			return printFrictionLookup(cmd.OutOrStdout(), out)
		},
	}
	cmd.Flags().StringVar(&query.Tool, "tool", "", "Exact tool name")
	cmd.Flags().IntVar(&query.Limit, "limit", 0, "Maximum matching failures (default 20, max 100)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON (alias for --format json)")
	return cmd
}

func printFrictionLookup(w io.Writer, out *db.FrictionLookupResult) error {
	if len(out.Occurrences) == 0 {
		_, err := fmt.Fprintln(w, "(no matching friction errors)")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SESSION\tFAILING MSG\tCALL\tTOOL\tERROR")
	for _, o := range out.Occurrences {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%q\n", sanitizeTerminal(o.SessionID), o.FailingOrdinal,
			o.CallIndex, sanitizeTerminal(o.ToolName), sanitizeTerminal(o.Text))
	}
	return tw.Flush()
}
