package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/pathutil"
	"go.kenn.io/agentsview/internal/publish"
	"go.kenn.io/agentsview/internal/secrets"
)

type fileHistoryOutputCall struct {
	db.FileHistoryCall
	WebURL string `json:"web_url,omitempty"`
	Diff   string `json:"diff,omitempty"`
}
type fileHistoryOutput struct {
	Path      string                  `json:"path"`
	Total     int                     `json:"total"`
	EditCount int                     `json:"edit_count"`
	HasMore   bool                    `json:"has_more"`
	Calls     []fileHistoryOutputCall `json:"calls"`
}

func newFileCommand() *cobra.Command {
	root := cli.NewCommandDomain("file", "Inspect recorded file activity", "Read file activity from the local archive.", cli.GroupData, "agentsview file history config.toml --writes-only --since 7d --json")
	cli.RegisterFormatFlags(root.PersistentFlags())
	var p db.FileHistoryParams
	var since string
	cmd := &cobra.Command{Use: "history <path>", Short: "List recorded calls on one file", Long: "List recorded calls on one file. Relative paths are resolved against the current working directory; recorded paths are resolved against their session working directory.", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if p.Limit < 1 || p.Offset < 0 {
			return cli.UsageError(errors.New("--limit must be positive and --offset must be nonnegative"), "")
		}
		raw, err := pathutil.ExpandHome(args[0])
		if err != nil {
			return err
		}
		if !db.IsWindowsAbsolutePath(raw) && !strings.HasPrefix(raw, "/") {
			raw, err = filepath.Abs(raw)
			if err != nil {
				return err
			}
		}
		p.Path = raw
		resolvedPath := db.ResolveRecordedPath(raw, "")
		if since != "" {
			p.Since, err = analyticsdb.ParseWindowPoint(since, time.Now())
			if err != nil {
				return cli.UsageError(fmt.Errorf("--since: %w", err), "")
			}
		}
		cfg, err := config.LoadMinimalFor(config.ScopeLocal)
		if err != nil {
			return fmt.Errorf("loading config: %w", err)
		}
		cfg.PublicURL, err = cfg.ResolvedPublicURL()
		if err != nil {
			return err
		}
		base := managedcaddy.BrowserURL(cfg)
		rt := runtimestate.FindWritableDaemonRuntime(cmd.Context(), cfg.DataDir, cfg.AuthToken)
		if rt == nil {
			rt, _ = runtimestate.FindIncompatibleWritableDaemonRuntime(cmd.Context(), cfg.DataDir, cfg.AuthToken)
		}
		if rt != nil {
			base = rt.BrowserURL
			if base == "" {
				base = daemonctl.URLFromDaemonRuntime(rt)
			}
		}
		archive, err := daemonctl.OpenReadOnlyDBAllowScoped(cmd.Context(), cfg)
		if err != nil {
			return fmt.Errorf("opening local archive: %w", err)
		}
		defer archive.Close()
		result, err := archive.FileHistory(cmd.Context(), p)
		if err != nil {
			return err
		}
		total := result.Total
		if p.WritesOnly {
			total = result.EditCount
		}
		out := fileHistoryOutput{Path: resolvedPath, Total: total, EditCount: result.EditCount, HasMore: result.HasMore, Calls: []fileHistoryOutputCall{}}
		for _, c := range result.Calls {
			item := fileHistoryOutputCall{FileHistoryCall: c, WebURL: friction.SessionURL(base, c.SessionID, &c.Ordinal)}
			item.Diff = publish.EditDiff(c.Category, c.InputJSON, c.FilePath, secrets.Redact, 200)
			out.Calls = append(out.Calls, item)
		}
		w := cmd.OutOrStdout()
		if cli.OutputFormat(cmd) == "json" {
			return json.MarshalEncode(jsontext.NewEncoder(w), out)
		}
		if len(out.Calls) > 0 {
			fmt.Fprint(w, "TIME\tMACHINE\tSESSION\tORDINAL\tTOOL\tCATEGORY\tOUTCOME")
			if base != "" {
				fmt.Fprint(w, "\tURL")
			}
			fmt.Fprintln(w)
		}
		for _, c := range out.Calls {
			fmt.Fprintf(w, "%s\t%s\t%s\t#%d\t%s\t%s\t%s", cli.SanitizeTerminal(c.Timestamp), cli.SanitizeTerminal(c.Machine), cli.SanitizeTerminal(c.SessionID), c.Ordinal, cli.SanitizeTerminal(c.ToolName), cli.SanitizeTerminal(c.Category), cli.SanitizeTerminal(c.Outcome))
			if base != "" {
				fmt.Fprintf(w, "\t%s", cli.SanitizeTerminal(c.WebURL))
			}
			fmt.Fprintln(w)
			text := c.Diff
			if text == "" {
				text = "(no diff archived)"
			}
			for line := range strings.SplitSeq(text, "\n") {
				fmt.Fprintf(w, "  %s\n", cli.SanitizeTerminal(line))
			}
		}
		if result.EditCount == 0 {
			suffix := ""
			if since != "" {
				suffix = " since " + cli.SanitizeTerminal(since)
			}
			fmt.Fprintf(w, "No successful edit or write call for %s%s. The archive has %d other calls (reads or failed edits).\n", cli.SanitizeTerminal(resolvedPath), suffix, result.Total)
		}
		fmt.Fprintf(w, "Showing %d of %d", len(out.Calls), total)
		if result.HasMore {
			fmt.Fprintf(w, "; use --offset %d for more", p.Offset+len(out.Calls))
		}
		fmt.Fprintln(w)
		return nil
	}}
	cmd.Flags().BoolVar(&p.WritesOnly, "writes-only", false, "Show only edit and write calls that did not fail")
	cmd.Flags().StringVar(&since, "since", "", "Include calls at or after this time")
	cmd.Flags().IntVar(&p.Limit, "limit", 20, "Maximum calls")
	cmd.Flags().IntVar(&p.Offset, "offset", 0, "Calls to skip")
	root.AddCommand(cmd)
	return root
}
