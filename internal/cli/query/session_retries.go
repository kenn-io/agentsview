package query

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

func newSessionRetriesCommand() *cobra.Command {
	var since, until string
	var filter db.CodexRetryFilter
	var group bool
	cmd := &cobra.Command{
		Use:   "retries [<id>]",
		Short: "Inspect archived Codex retry reasons",
		Long:  "Read saved Codex retry events directly from the local SQLite archive. Pass a full session ID to scope to one thread, or omit it to search across threads.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("server") || cmd.Flags().Changed("server-token-file") || PgReadRequested(cmd) {
				return cli.UsageError(errors.New("session retries reads the local SQLite archive only"), "")
			}
			if filter.Limit < 1 || filter.Limit > db.MaxSessionLimit {
				return cli.UsageError(fmt.Errorf("--limit must be between 1 and %d", db.MaxSessionLimit), "")
			}
			query := filter
			if len(args) > 0 {
				query.SessionID = args[0]
			}
			now := time.Now()
			var err error
			if since != "" {
				query.Since, err = analyticsdb.ParseWindowPoint(since, now)
				if err != nil {
					return cli.UsageError(fmt.Errorf("--since: %w", err), "")
				}
			}
			if until != "" {
				query.Until, err = analyticsdb.ParseWindowPoint(until, now)
				if err != nil {
					return cli.UsageError(fmt.Errorf("--until: %w", err), "")
				}
			}
			for _, bound := range []time.Time{query.Since, query.Until} {
				if !bound.IsZero() && !time.Unix(0, bound.UnixNano()).Equal(bound) {
					return cli.UsageError(errors.New("retry window is outside the supported nanosecond timestamp range"), "")
				}
			}
			if !query.Since.IsZero() && !query.Until.IsZero() && !query.Since.Before(query.Until) {
				return cli.UsageError(errors.New("--since must be earlier than --until"), "")
			}
			return runSessionRetries(cmd, query, group)
		},
	}
	cmd.Flags().StringVar(&filter.TurnID, "turn", "", "Only events from this turn ID")
	cmd.Flags().StringVar(&filter.ErrorText, "error", "", "Literal substring of the error reason (ASCII case-insensitive)")
	cmd.Flags().StringVar(&since, "since", "", "Include events at or after this time (e.g. 1h or RFC3339)")
	cmd.Flags().StringVar(&until, "until", "", "Exclude events at or after this time (e.g. 1h or RFC3339)")
	cmd.Flags().IntVar(&filter.Limit, "limit", db.DefaultSessionLimit, "Maximum events or groups")
	cmd.Flags().BoolVar(&group, "group-by-error", false, "Group by exact error reason and report count and total wait")
	return cmd
}

func runSessionRetries(cmd *cobra.Command, filter db.CodexRetryFilter, group bool) error {
	ctx := cmd.Context()
	cfg, err := config.LoadMinimalFor(config.ScopeLocal)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	archive, err := daemonctl.OpenReadOnlyDBAllowScoped(ctx, cfg)
	if err != nil {
		return fmt.Errorf("opening local archive: %w", err)
	}
	defer archive.Close()
	out := cmd.OutOrStdout()
	if group {
		groups, err := archive.SummarizeCodexRetryEvents(ctx, filter)
		if err != nil {
			return err
		}
		if cli.OutputFormat(cmd) == "json" {
			return json.MarshalEncode(jsontext.NewEncoder(out), groups)
		}
		for _, item := range groups {
			if _, err := fmt.Fprintf(out, "%d\t%s\t%s\n", item.Count, time.Duration(item.TotalWaitNS), cli.SanitizeTerminal(item.Reason)); err != nil {
				return err
			}
		}
		return nil
	}
	events, err := archive.ListCodexRetryEvents(ctx, filter)
	if err != nil {
		return err
	}
	if cli.OutputFormat(cmd) == "json" {
		return json.MarshalEncode(jsontext.NewEncoder(out), events)
	}
	for _, event := range events {
		if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%d/%d\t%s\t%s\n", event.OccurredAt.Format(time.RFC3339Nano),
			cli.SanitizeTerminal(event.SessionID), cli.SanitizeTerminal(event.TurnID), event.Retries, event.MaxRetries,
			time.Duration(event.WaitNS), cli.SanitizeTerminal(event.Reason)); err != nil {
			return err
		}
	}
	return nil
}
