package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/server"
)

type fileHistoryOutputCall struct {
	db.FileHistoryCall
	Timestamp string `json:"timestamp"`
	WebURL    string `json:"web_url,omitempty"`
	Diff      string `json:"diff,omitempty"`
}
type fileHistoryOutput struct {
	Path      string                  `json:"path"`
	Total     int                     `json:"total"`
	EditCount int                     `json:"edit_count"`
	HasMore   bool                    `json:"has_more"`
	Calls     []fileHistoryOutputCall `json:"calls"`
}

func newFileCommand() *cobra.Command {
	root := newCommandDomain("file", "Inspect recorded file activity", "Read file activity from the local archive.", groupData, "agentsview file history config.toml --writes-only --since 7d --json")
	registerFormatFlags(root.PersistentFlags())
	registerRemoteReadFlags(root, root.PersistentFlags())
	root.PersistentFlags().Bool("pg", false, "Read from PostgreSQL")
	var p db.FileHistoryParams
	var since string
	var diff bool
	cmd := &cobra.Command{Use: "history <path>", Short: "List recorded calls on one file", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("server") || cmd.Flags().Changed("server-token-file") || pgReadRequested(cmd) {
			return cliUsageError(errors.New("file history reads the local SQLite archive only"), "")
		}
		if p.Limit < 1 || p.Limit > 200 || p.Offset < 0 {
			return cliUsageError(errors.New("--limit must be between 1 and 200 and --offset must be nonnegative"), "")
		}
		raw := args[0]
		if raw == "" {
			return cliUsageError(errors.New("path must not be empty"), "")
		}
		if strings.HasPrefix(raw, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			raw = filepath.Join(home, raw[2:])
		}
		win := len(raw) >= 3 && ((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) && raw[1] == ':' && (raw[2] == '/' || raw[2] == '\\') || strings.HasPrefix(raw, `\\`)
		var err error
		if !win {
			raw, err = filepath.Abs(raw)
			if err != nil {
				return err
			}
		}
		p.Path = raw
		resolvedPath := db.ResolveRecordedPath(raw, "")
		if resolvedPath == "." || resolvedPath == "/" || strings.HasSuffix(resolvedPath, ":/") {
			return cliUsageError(errors.New("path must name a file"), "")
		}
		if since != "" {
			p.Since, err = db.ParseWindowPoint(since, time.Now())
			if err != nil {
				return cliUsageError(fmt.Errorf("--since: %w", err), "")
			}
		}
		cfg, err := config.LoadMinimalFor(config.ScopeLocal)
		if err != nil {
			return fmt.Errorf("loading config: %w", err)
		}
		base, err := cfg.ResolvedPublicURL()
		if err != nil {
			return err
		}
		archive, err := openReadOnlyDBAllowScoped(cmd.Context(), cfg)
		if err != nil {
			return fmt.Errorf("opening local archive: %w", err)
		}
		defer archive.Close()
		result, err := archive.FileHistory(cmd.Context(), p)
		if err != nil {
			return err
		}
		out := fileHistoryOutput{Path: resolvedPath, Total: result.Total, EditCount: result.EditCount, HasMore: result.HasMore, Calls: []fileHistoryOutputCall{}}
		for _, c := range result.Calls {
			item := fileHistoryOutputCall{FileHistoryCall: c, Timestamp: c.Timestamp, WebURL: friction.SessionURL(base, c.SessionID, &c.Ordinal)}
			if diff {
				item.Diff = server.EditDiff(c.ToolName, c.InputJSON, c.FilePath, secrets.Redact)
			}
			out.Calls = append(out.Calls, item)
		}
		w := cmd.OutOrStdout()
		if outputFormat(cmd) == "json" {
			return json.MarshalEncode(jsontext.NewEncoder(w), out)
		}
		if len(out.Calls) > 0 {
			fmt.Fprint(w, "TIME\tMACHINE\tSESSION\tORDINAL\tTOOL\tCATEGORY")
			if base != "" {
				fmt.Fprint(w, "\tURL")
			}
			fmt.Fprintln(w)
		}
		for _, c := range out.Calls {
			fmt.Fprintf(w, "%s\t%s\t%s\t#%d\t%s\t%s", sanitizeTerminal(c.Timestamp), sanitizeTerminal(c.Machine), sanitizeTerminal(c.SessionID), c.Ordinal, sanitizeTerminal(c.ToolName), sanitizeTerminal(c.Category))
			if base != "" {
				fmt.Fprintf(w, "\t%s", sanitizeTerminal(c.WebURL))
			}
			if c.FilePath != resolvedPath {
				fmt.Fprintf(w, "\t%s", sanitizeTerminal(c.FilePath))
			}
			fmt.Fprintln(w)
			if diff {
				text := c.Diff
				if text == "" {
					text = "(no diff archived)"
				}
				for _, line := range strings.Split(text, "\n") {
					fmt.Fprintf(w, "  %s\n", sanitizeTerminal(line))
				}
			}
		}
		if result.EditCount == 0 {
			suffix := ""
			if since != "" {
				suffix = " since " + sanitizeTerminal(since)
			}
			if result.Total == 0 {
				fmt.Fprintf(w, "No recorded edit for %s%s. The archive has no calls on it.\n", sanitizeTerminal(resolvedPath), suffix)
			} else {
				fmt.Fprintf(w, "No recorded edit for %s%s. The archive has %d other calls on it.\n", sanitizeTerminal(resolvedPath), suffix, result.Total)
			}
		}
		total := result.Total
		if p.WritesOnly {
			total = result.EditCount
		}
		fmt.Fprintf(w, "showing %d of %d", len(out.Calls), total)
		if result.HasMore {
			fmt.Fprintf(w, "; --offset %d for more", p.Offset+len(out.Calls))
		}
		fmt.Fprintln(w)
		return nil
	}}
	cmd.Flags().BoolVar(&p.WritesOnly, "writes-only", false, "Show edit and write calls only")
	cmd.Flags().StringVar(&since, "since", "", "Include calls at or after this time")
	cmd.Flags().IntVar(&p.Limit, "limit", 20, "Maximum calls (1 to 200)")
	cmd.Flags().IntVar(&p.Offset, "offset", 0, "Calls to skip")
	cmd.Flags().BoolVar(&diff, "diff", false, "Show redacted archived diffs")
	root.AddCommand(cmd)
	return root
}
