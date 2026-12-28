// ABOUTME: `session label` and `session parent` subcommands — record
// ABOUTME: caller-supplied labels and launcher parent links on sessions.
package query

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func newSessionLabelCommand() *cobra.Command {
	var (
		remove   []string
		replace  bool
		clearAll bool
	)
	cmd := &cobra.Command{
		Use:   "label <session-id> [label...]",
		Short: "Add or remove session labels",
		Long: "Labels are free-form tags such as ticket=example or role=reviewer.\n" +
			"They may be recorded before the session has synced and appear once\n" +
			"it does. `session get` shows them; filter with `session list --label`.",
		Example: "  agentsview session label <id> ticket=example role=reviewer\n" +
			"  agentsview session label <id> --remove role=reviewer\n" +
			"  agentsview session label <id> --replace nightly\n" +
			"  agentsview session label <id> --clear",
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, labels := args[0], args[1:]
			switch {
			case clearAll && (replace || len(labels) > 0 || len(remove) > 0):
				return cli.UsageError(errors.New("--clear cannot be combined with labels, --replace, or --remove"), cli.HelpHint(cmd))
			case replace && len(remove) > 0:
				return cli.UsageError(errors.New("--replace cannot be combined with --remove"), cli.HelpHint(cmd))
			case !clearAll && !replace && len(labels) == 0 && len(remove) == 0:
				return cli.UsageError(errors.New("give labels to add, --remove, --replace, or --clear"), cli.HelpHint(cmd))
			}
			annotator, cleanup, err := resolveSessionAnnotator(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			result, err := annotator.UpdateSessionLabels(
				cmd.Context(), id, labels, remove, clearAll || replace,
			)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), result)
			}
			printSessionLabelsHuman(cmd.OutOrStdout(), result)
			return nil
		},
	}
	flags := cmd.Flags()
	flags.StringArrayVar(&remove, "remove", nil,
		"Remove this label (repeatable)")
	flags.BoolVar(&replace, "replace", false,
		"Replace every existing label with the given labels")
	flags.BoolVar(&clearAll, "clear", false,
		"Remove every label")
	return cmd
}

func newSessionParentCommand() *cobra.Command {
	var clearAll bool
	cmd := &cobra.Command{
		Use:   "parent <session-id> [parent-session-id]",
		Short: "Set or remove a launcher-supplied parent session",
		Long: "Records which session launched this one, for example an orchestrator\n" +
			"that starts worker sessions as separate processes. The link appears\n" +
			"in the session tree only while the transcript itself names no\n" +
			"parent: parser-derived subagent, fork, and continuation links win.\n" +
			"The link makes the session a subagent of its launcher. It may be\n" +
			"recorded before the session has synced. `session get` shows it.",
		Example: "  agentsview session parent <worker-id> <manager-id>\n" +
			"  agentsview session parent <worker-id> --clear",
		Args:         cobra.RangeArgs(1, 2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			parentID := ""
			if len(args) == 2 {
				parentID = strings.TrimSpace(args[1])
			}
			if clearAll == (parentID != "") {
				return cli.UsageError(errors.New("give either a parent session id or --clear"), cli.HelpHint(cmd))
			}
			annotator, cleanup, err := resolveSessionAnnotator(cmd)
			if err != nil {
				return err
			}
			defer cleanup()
			link, err := annotator.SetSessionParent(cmd.Context(), id, parentID)
			if err != nil {
				return err
			}
			if cli.OutputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), link)
			}
			printSessionParentHuman(cmd.OutOrStdout(), id, link, clearAll)
			return nil
		},
	}
	cmd.Flags().BoolVar(&clearAll, "clear", false,
		"Remove the launcher-supplied parent link")
	return cmd
}

func resolveSessionAnnotator(
	cmd *cobra.Command,
) (service.SessionAnnotator, func(), error) {
	return ResolveSessionAnnotatorContext(cmd.Context(), cmd, false)
}

func ResolveSessionAnnotatorContext(
	ctx context.Context, cmd *cobra.Command, fresh bool,
) (service.SessionAnnotator, func(), error) {
	svc, cleanup, err := resolveWritableServiceWithIntent(ctx, cmd, fresh)
	if err != nil {
		return nil, nil, err
	}
	annotator, ok := svc.(service.SessionAnnotator)
	if !ok {
		cleanup()
		return nil, nil, errors.New(
			"this session backend does not store labels or parent links")
	}
	return annotator, cleanup, nil
}

func printSessionLabelsHuman(w io.Writer, labels *db.SessionLabels) {
	if len(labels.Labels) == 0 {
		fmt.Fprintf(w, "%s: (no labels)\n", cli.SanitizeTerminal(labels.SessionID))
	} else {
		fmt.Fprintf(w, "%s: %s\n", cli.SanitizeTerminal(labels.SessionID),
			cli.SanitizeTerminal(strings.Join(labels.Labels, ", ")))
	}
	if !labels.SessionFound {
		fmt.Fprintln(w, "note: session not synced yet; labels apply once it is")
	}
}

func printSessionParentHuman(
	w io.Writer, id string, link *db.SessionExternalParent, cleared bool,
) {
	if cleared {
		if link.ParentSessionID == "" {
			fmt.Fprintf(w, "%s: no launcher parent to remove\n", cli.SanitizeTerminal(id))
			return
		}
		fmt.Fprintf(w, "%s: removed parent %s\n", cli.SanitizeTerminal(id),
			cli.SanitizeTerminal(link.ParentSessionID))
		return
	}
	fmt.Fprintf(w, "%s: parent %s (%s)\n", cli.SanitizeTerminal(id),
		cli.SanitizeTerminal(link.ParentSessionID),
		cli.SanitizeTerminal(link.RelationshipType))
	switch {
	case !link.SessionFound:
		fmt.Fprintln(w, "note: link stored; applies after both sessions sync")
	case !link.Applied:
		fmt.Fprintln(w, "note: link stored but not applied; the parent may not be synced yet, a transcript parent or spawning session outranks it, or it would form a loop")
	}
}
