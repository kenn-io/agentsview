package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/service"
)

func newSessionCompactionsCommand() *cobra.Command {
	var includeAutomated, includeOneShot, includeChildren, latestOnly bool
	var excludeLabels []string
	var maxBytes int
	cmd := &cobra.Command{
		Use: "compactions [<id>]", Short: "Show compaction summaries", Args: cobra.MaximumNArgs(1), SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankFilters(cmd, "active-since"); err != nil {
				return err
			}
			since, _ := cmd.Flags().GetString("active-since")
			if (len(args) == 0) == (since == "") {
				return cliUsageError(errors.New("provide exactly one session ID or --active-since"), "")
			}
			if err := validateSessionDates("", "", "", since); err != nil {
				return err
			}
			limit, _ := cmd.Flags().GetInt("limit")
			if limit < 0 {
				return cliUsageError(errors.New("--limit must be 0 or more"), "")
			}
			cursor, _ := cmd.Flags().GetString("cursor")
			if len(args) == 1 {
				if cursor != "" {
					return cliUsageError(errors.New("--cursor requires --active-since"), "")
				}
				for _, name := range []string{"include-automated", "include-one-shot", "include-children", "exclude-label", "latest-only", "max-bytes"} {
					if cmd.Flags().Changed(name) {
						return cliUsageError(fmt.Errorf("--%s requires --active-since", name), "")
					}
				}
			}
			if err := rejectBlankFilters(cmd, "exclude-label"); err != nil {
				return err
			}
			if maxBytes < 0 {
				return cliUsageError(errors.New("--max-bytes must be 0 or more"), "")
			}
			svc, cleanup, err := resolveSavedReadService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			req := service.CompactionSummariesRequest{
				ActiveSince: since, Limit: limit, Cursor: cursor,
				ExcludeLabels: excludeLabels, LatestOnly: latestOnly, MaxBytes: maxBytes,
			}
			if cmd.Flags().Changed("include-automated") {
				req.IncludeAutomated = &includeAutomated
			}
			if cmd.Flags().Changed("include-one-shot") {
				req.IncludeOneShot = &includeOneShot
			}
			if cmd.Flags().Changed("include-children") {
				req.IncludeChildren = &includeChildren
			}
			if len(args) == 1 {
				req.SessionID, err = resolveServiceSessionID(cmd.Context(), svc, args[0])
				if err != nil {
					return err
				}
			}
			result, err := service.CompactionSummaries(cmd.Context(), svc, req)
			if err != nil {
				return err
			}
			if outputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), result)
			}
			for _, summary := range result.Summaries {
				fmt.Fprintf(cmd.OutOrStdout(), "--- %s  #%d  %s ---\n%s\n\n", sanitizeTerminal(summary.SessionID), summary.Ordinal, sanitizeTerminal(summary.Timestamp), sanitizeTerminal(summary.Content))
			}
			for _, item := range result.Ambiguous {
				fmt.Fprintf(cmd.OutOrStdout(), "Ambiguous compaction label: %s #%d\n", sanitizeTerminal(item.SessionID), item.Ordinal)
			}
			if result.Truncated {
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Truncated: compaction summaries exceeded --max-bytes."); err != nil {
					return err
				}
			}
			for _, id := range result.OmittedSessions {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Omitted session: %s\n", sanitizeTerminal(id)); err != nil {
					return err
				}
			}
			if result.NextCursor != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "More results: --cursor %s\n", sanitizeTerminal(result.NextCursor))
			}
			return nil
		},
	}
	cmd.Flags().String("active-since", "", "Sessions active since this RFC3339 timestamp")
	cmd.Flags().Int("limit", service.DefaultCompactionSessionLimit, fmt.Sprintf("Sessions per page (0: default, max %d)", service.MaxCompactionSessionLimit))
	cmd.Flags().String("cursor", "", "Resume value; use the same --active-since")
	cmd.Flags().BoolVar(&includeAutomated, "include-automated", true, "Include automated runs with --active-since")
	cmd.Flags().BoolVar(&includeOneShot, "include-one-shot", true, "Include single-prompt sessions with --active-since")
	cmd.Flags().BoolVar(&includeChildren, "include-children", true, "Include child sessions with --active-since")
	cmd.Flags().StringArrayVar(&excludeLabels, "exclude-label", nil, "Skip sessions with this exact label (repeatable, with --active-since)")
	cmd.Flags().BoolVar(&latestOnly, "latest-only", false, "Show only the newest summary per session with --active-since")
	cmd.Flags().IntVar(&maxBytes, "max-bytes", 0, "JSON byte budget with --active-since; keep the first session with summaries (0: unlimited)")
	return cmd
}
