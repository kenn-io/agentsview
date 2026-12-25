// ABOUTME: `session messages <id>` subcommand — prints a window of
// ABOUTME: messages in JSON or human format.
package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
)

func newSessionMessagesCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "messages <id>",
		Short: "Show a window of messages from a session",
		Long: "Read a bounded transcript page by zero-based message ordinal. " +
			"--before/--after require --around; an around window cannot also use --from or an explicit --direction.",
		Example: "  agentsview session messages <id> --from 0 --limit 20 --json\n" +
			"  agentsview session messages <id> --around 40 --before 5 --after 5 --json\n" +
			"  agentsview session messages <id> --direction desc --limit 20 --json",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankFilters(cmd, "role"); err != nil {
				return err
			}
			filter, err := messagesFilterFromFlags(cmd)
			if err != nil {
				return err
			}

			svc, cleanup, err := resolveSavedReadService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			id, err := resolveServiceSessionID(cmd.Context(), svc, args[0])
			if err != nil {
				return err
			}
			list, err := svc.Messages(cmd.Context(), id, filter)
			if err != nil {
				return err
			}
			if outputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), list)
			}
			return printMessagesHuman(cmd.OutOrStdout(), list)
		},
	}
	flags := cmd.Flags()
	flags.Int("from", 0,
		"Starting ordinal (inclusive). Omit for the newest page in "+
			"--direction desc; explicit 0 starts at ordinal 0.")
	flags.Int("limit", 0,
		"Maximum messages to return (0 = server default)")
	flags.String("direction", "asc",
		"Sort direction: asc or desc")
	flags.Int("around", 0,
		"Center a window on this ordinal (use with --before/--after)")
	flags.Int("before", 5, "Messages before --around (default 5)")
	flags.Int("after", 5, "Messages after --around (default 5)")
	flags.String("role", "",
		"Comma-separated roles to include, e.g. user,assistant")
	return cmd
}

// messagesFilterFromFlags builds a service.MessageFilter from the `session
// messages` command's flags. It enforces the CLI-level check that
// --before/--after require --around, and handles the critical
// around-vs-direction/from gotcha: --direction defaults to "asc" and --from
// defaults to 0, so both flags always carry a non-empty value even when the
// user never passed them. Forwarding those defaults on the around path
// would trip the service's around-vs-direction/from mutual-exclusion check
// on every plain `--around N` call, so Direction/From are only forwarded
// when the user actually set the flag; an explicit --from/--direction
// alongside --around still reaches the service, whose error surfaces
// unchanged.
func messagesFilterFromFlags(cmd *cobra.Command) (service.MessageFilter, error) {
	flags := cmd.Flags()

	direction, err := flags.GetString("direction")
	if err != nil {
		return service.MessageFilter{}, err
	}
	if direction != "asc" && direction != "desc" {
		return service.MessageFilter{}, cliValidationError(fmt.Errorf(
			"invalid --direction %q: must be asc or desc", direction,
		), "use --direction asc or --direction desc")
	}
	aroundSet := flags.Changed("around")
	if !aroundSet && (flags.Changed("before") || flags.Changed("after")) {
		return service.MessageFilter{}, cliUsageError(errors.New("--before/--after require --around"), "add --around N to center the window, for example --around 40 --before 5 --after 5")
	}

	limit, err := flags.GetInt("limit")
	if err != nil {
		return service.MessageFilter{}, err
	}
	filter := service.MessageFilter{Limit: limit}

	if aroundSet {
		around, err := flags.GetInt("around")
		if err != nil {
			return service.MessageFilter{}, err
		}
		filter.Around = &around
		if flags.Changed("before") {
			before, err := flags.GetInt("before")
			if err != nil {
				return service.MessageFilter{}, err
			}
			filter.Before = &before
		}
		if flags.Changed("after") {
			after, err := flags.GetInt("after")
			if err != nil {
				return service.MessageFilter{}, err
			}
			filter.After = &after
		}
		if flags.Changed("direction") {
			filter.Direction = direction
		}
		if flags.Changed("from") {
			from, err := flags.GetInt("from")
			if err != nil {
				return service.MessageFilter{}, err
			}
			filter.From = &from
		}
	} else {
		filter.Direction = direction
		// Preserve presence: an explicit --from 0 means "start at
		// ordinal 0", not "use the default tail/head".
		if flags.Changed("from") {
			from, err := flags.GetInt("from")
			if err != nil {
				return service.MessageFilter{}, err
			}
			filter.From = &from
		}
	}

	if role, err := flags.GetString("role"); err != nil {
		return service.MessageFilter{}, err
	} else if role != "" {
		filter.Roles = splitTrimmedNonEmpty(role)
	}

	return filter, nil
}

// splitTrimmedNonEmpty splits s on commas, trims surrounding whitespace from
// each part, and drops empty parts. This matches `session search --in`'s
// convention (see resolveContentSearchMode's caller in session_search.go) so
// a trailing or doubled comma (e.g. "user,") narrows the filter by one
// intended value instead of silently adding a spurious "" role that matches
// nothing.
func splitTrimmedNonEmpty(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// printMessagesHuman prints each message as a header block followed
// by its content. Timestamp is trimmed to YYYY-MM-DDTHH:MM:SS.
// Session-derived fields are sanitized so escape sequences embedded
// in agent output can't spoof the terminal.
func printMessagesHuman(w io.Writer, list *service.MessageList) error {
	for _, m := range list.Messages {
		if m.SourceSubtype == parser.SourceSubtypeWithdrawn {
			fmt.Fprintf(w, "--- #%d  [withdrawn] ---\n\n", m.Ordinal)
			continue
		}
		ts := m.Timestamp[:min(len(m.Timestamp), 19)]
		fmt.Fprintf(w, "--- #%d  %s  %s ---\n",
			m.Ordinal, sanitizeTerminal(m.Role), sanitizeTerminal(ts))
		fmt.Fprintln(w, sanitizeTerminal(m.Content))
		fmt.Fprintln(w)
	}
	return nil
}
