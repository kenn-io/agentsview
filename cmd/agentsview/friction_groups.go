package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
)

func newFrictionGroupsCommand() *cobra.Command {
	var sessionID, format string
	var limit int
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "groups",
		Short:        "Group stored tool failures by their error text",
		Long:         "Rank stable error groups from the local SQLite archive or a PostgreSQL replica. This command does not run a review or change the archive.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "table" && format != "json" {
				return errors.New("--format must be table or json")
			}
			if limit < 1 || limit > db.MaxFrictionListLimit {
				return fmt.Errorf("--limit must be between 1 and %d", db.MaxFrictionListLimit)
			}
			reader, cleanup, err := openFrictionGroupReader(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			report, err := reader.FrictionErrorGroups(cmd.Context(), sessionID, limit)
			if err != nil {
				return err
			}
			if asJSON || format == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), report)
			}
			return printFrictionGroups(cmd.OutOrStdout(), report)
		},
	}
	cmd.Flags().StringVar(&sessionID, "session", "", "Only calls in this session ID")
	cmd.Flags().IntVar(&limit, "limit", db.DefaultFrictionListLimit, "Maximum groups to display (1–1000)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table or json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON (alias for --format json)")
	return cmd
}

func openFrictionGroupReader(cmd *cobra.Command) (db.FrictionErrorGroupReader, func(), error) {
	if cmd.Flags().Changed("server") || cmd.Flags().Changed("server-token-file") {
		return nil, nil, errors.New("friction groups reads local SQLite or --pg directly; --server is not supported")
	}
	ctx := cmd.Context()
	cfg, err := config.LoadPFlagsFor(cmd.Flags(), config.ScopeLocal)
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	pgCfg, usePG, err := resolvePGReadConfig(cmd, cfg)
	if err != nil {
		return nil, nil, err
	}
	if usePG {
		if pgCfg.RawTenant != "" {
			return nil, nil, errors.New("friction groups does not support hosted PostgreSQL tenants")
		}
		store, cleanup, err := openPGReadStore(ctx, cfg, pgCfg)
		if err != nil {
			if cleanup != nil {
				cleanup()
			}
			return nil, nil, fmt.Errorf("opening pg store: %w", err)
		}
		reader, ok := store.(db.FrictionErrorGroupReader)
		if !ok {
			if cleanup != nil {
				cleanup()
			}
			return nil, nil, errors.New("this backend does not serve friction error groups")
		}
		return reader, cleanup, nil
	}
	archive, err := openReadOnlyDB(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return archive, func() { _ = archive.Close() }, nil
}

func printFrictionGroups(out io.Writer, report db.FrictionErrorGroupReport) error {
	if report.PendingSessions != 0 || report.SkippedSessions != 0 {
		if _, err := fmt.Fprintf(out, "Coverage: %d pending, %d skipped session(s).\n", report.PendingSessions, report.SkippedSessions); err != nil {
			return err
		}
	}
	if len(report.Groups) == 0 {
		_, err := fmt.Fprintln(out, "(no current friction error groups)")
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "CALLS\tSESSIONS\tLATEST CALL (SESSION / MESSAGE / CALL)\tERROR")
	for _, group := range report.Groups {
		ref := group.References[0]
		_, _ = fmt.Fprintf(w, "%d\t%d\t%s / %d / %d\t%s\n", group.OccurrenceCount, group.SessionCount,
			friction.SanitizeDisplay(ref.SessionID), ref.MessageOrdinal, ref.CallIndex, friction.SanitizeDisplay(group.Title))
	}
	return w.Flush()
}
