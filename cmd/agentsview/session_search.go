// ABOUTME: `session search` subcommand — substring/regex/fts content
// ABOUTME: search across messages and tool I/O with redacted snippets.
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/shellquote"
	"golang.org/x/term"
)

func newSessionSearchCommand() *cobra.Command {
	var (
		useRegex, useFTS, useSemantic, useHybrid, useLiteral bool
		in, scope                                            string
		excludeSystem, reveal, failed                        bool
		project, excludeProject, agent, tool                 string
		operation                                            string
		machine, branch                                      string
		date, dateFrom, dateTo                               string
		projectKey                                           string
		activeSince, since                                   string
		includeChildren, includeAutomated                    bool
		includeOneShot                                       bool
		excludeSession                                       []string
		limit, cursor, contextN                              int
	)
	cmd := &cobra.Command{
		Use:   "search <pattern>",
		Short: "Search message and tool content across sessions",
		Long: "Search archived message and tool content with redacted snippets. " +
			"The default is substring search across available sources. " +
			"On SQLite, PostgreSQL, and ClickHouse, a search of several words lists exact text first, then messages holding every word, then those holding more of the words; searches containing Chinese, Japanese, or Korean text require every word on SQLite and match exact text only on PostgreSQL and ClickHouse; " +
			"a fully quoted search matches its text only. " +
			"Choose at most one of --literal, --regex, --fts, --semantic, or --hybrid. " +
			"--literal matches exact, case-sensitive text, including text inside JSON tool inputs and results where quotes are escaped. " +
			"FTS and semantic/hybrid modes search messages only. " +
			"--semantic needs an embedding index; without one, --hybrid returns keyword matches with a note on stderr. " +
			"JSON returns a numeric next_cursor for further matches; repeat the query, search mode, backend, and filters when continuing.",
		Example: "  agentsview session search 'model_reasoning_effort = \"xhigh\"' --literal --in tool_input,tool_result\n" +
			"  agentsview session search 'connection reset' --since 14d --in messages,tool_result --json\n" +
			"  agentsview session search 'error TS2322' --failed --tool Bash --json\n" +
			"  agentsview session search '\"connection\" OR \"reset\"' --fts --json\n" +
			"  agentsview session search 'why the build failed' --hybrid --scope top --json",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectBlankLists(cmd,
				"project", "exclude-project", "machine", "agent", "in",
			); err != nil {
				return err
			}
			if err := rejectBlankFilters(cmd,
				"date", "date-from", "date-to", "active-since", "project-key",
				"branch", "since", "tool", "operation", "scope", "exclude-session",
			); err != nil {
				return err
			}
			var sources []string
			for s := range strings.SplitSeq(in, ",") {
				if s = strings.TrimSpace(s); s != "" {
					sources = append(sources, s)
				}
			}
			mode, err := resolveContentSearchMode(
				useRegex, useFTS, useSemantic, useHybrid, useLiteral, sources)
			if err != nil {
				return err
			}
			if err := validateScopeFlag(scope, useSemantic, useHybrid); err != nil {
				return err
			}
			activeSince, err = resolveSinceFlag(since, activeSince)
			if err != nil {
				return err
			}
			if err := validateSessionDates(date, dateFrom, dateTo, activeSince); err != nil {
				return err
			}
			gitBranch, err := projectBranchFilter(project, projectKey, branch)
			if err != nil {
				return err
			}
			svc, cleanup, err := resolveSavedReadService(cmd)
			if err != nil {
				return err
			}
			defer cleanup()

			req := service.ContentSearchRequest{
				Pattern:           args[0],
				Mode:              mode,
				KeywordFallback:   mode == "hybrid",
				Sources:           sources,
				ExcludeSystem:     excludeSystem,
				FailedOnly:        failed,
				Tool:              tool,
				Operation:         operation,
				Reveal:            reveal,
				Project:           project,
				ProjectKey:        projectKey,
				ExcludeProject:    excludeProject,
				Machine:           machine,
				GitBranch:         gitBranch,
				Agent:             agent,
				Date:              date,
				Timezone:          localTimezone(),
				DateFrom:          dateFrom,
				DateTo:            dateTo,
				ActiveSince:       activeSince,
				IncludeChildren:   includeChildren,
				IncludeAutomated:  includeAutomated,
				IncludeOneShot:    includeOneShot,
				ExcludeSessionIDs: excludeSession,
				Scope:             scope,
				Limit:             limit,
				Cursor:            cursor,
				Context:           contextN,
			}
			ctx, cancel := service.ContentSearchContext(cmd.Context(), svc, req)
			defer cancel()
			res, err := svc.SearchContent(ctx, req)
			if err != nil {
				return err
			}
			ctx, cancelFollowups := service.ContentSearchFollowupContext(ctx, svc, req)
			defer cancelFollowups()
			cliHints := contentSearchHints(ctx, cmd, svc, req, res)
			if res.Note != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), sanitizeTerminal(res.Note))
			}
			if reveal {
				fmt.Fprintln(cmd.ErrOrStderr(),
					"WARNING: --reveal prints full secret values; "+
						"this terminal/session may itself be recorded.")
			}
			if outputFormat(cmd) == "json" {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), struct {
					*service.ContentSearchResult
					Hints []contentSearchCLIHint `json:"hints,omitempty"`
				}{res, cliHints})
			}
			if err := printContentSearchResult(cmd.OutOrStdout(), res, contextN); err != nil {
				return err
			}
			for _, hint := range cliHints {
				fmt.Fprintf(cmd.ErrOrStderr(), "Hint: %s; run %s\n", hint.Message, hint.Next)
			}
			return nil
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&useLiteral, "literal", false, "Match exact, case-sensitive text, including inside JSON tool inputs and results where quotes are escaped")
	flags.BoolVar(&useRegex, "regex", false, "Treat pattern as an RE2 regex")
	flags.BoolVar(&useFTS, "fts", false, "Fast tokenized FTS over messages only")
	flags.BoolVar(&useSemantic, "semantic", false,
		"Semantic (vector) search over user/assistant messages")
	flags.BoolVar(&useHybrid, "hybrid", false,
		"Hybrid semantic + full-text search (reciprocal rank fusion)")
	flags.StringVar(&in, "in", "",
		"Comma-separated sources: messages,thinking,tool_input,tool_result (default all; thinking: SQLite, PostgreSQL, and ClickHouse substring/regex/literal only)")
	flags.BoolVar(&excludeSystem, "exclude-system", false,
		"Exclude system messages (included by default)")
	flags.BoolVar(&failed, "failed", false,
		"Search only tool results recorded as failed (substring, regex, or literal; implies --in tool_result)")
	flags.StringVar(&operation, "operation", "", "Search only calls that read or wrote files: read or write (searches tool input)")
	flags.StringVar(&tool, "tool", "",
		"Search only tool inputs and results of calls with this exact tool name (substring, regex, or literal)")
	flags.BoolVar(&reveal, "reveal", false, "Show full secret values (unredacted)")
	flags.StringVar(&project, "project", "", "Filter by project name")
	flags.StringVar(&projectKey, "project-key", "", "Filter by project key from 'agentsview project resolve' (cannot be combined with --project)")
	flags.StringVar(&excludeProject, "exclude-project", "", "Exclude project")
	flags.StringVar(&machine, "machine", "", machineFilterHelp)
	flags.StringVar(&branch, "branch", "", "Filter by git branch name (requires --project or --project-key)")
	flags.StringVar(&agent, "agent", "", "Filter by agent")
	flags.StringVar(&date, "date", "", "Sessions active on YYYY-MM-DD (local time)")
	flags.StringVar(&dateFrom, "date-from", "", "Sessions active on or after YYYY-MM-DD (local time)")
	flags.StringVar(&dateTo, "date-to", "", "Sessions active on or before YYYY-MM-DD (local time)")
	flags.StringVar(&activeSince, "active-since", "", "Active since RFC3339 timestamp")
	flags.StringVar(&since, "since", "",
		"Only sessions active since a relative duration (12h, 14d, 2w, 3m = 3 months, 1y) or YYYY-MM-DD (local time)")
	flags.StringVar(&scope, "scope", "",
		"Semantic/hybrid result scope: top, all, or subordinate (default all)")
	flags.BoolVar(&includeChildren, "include-children", false, "Include subagent sessions")
	flags.BoolVar(&includeAutomated, "include-automated", false, "Include automated sessions")
	flags.BoolVar(&includeOneShot, "include-one-shot", false, "Include one-shot sessions")
	flags.StringArrayVar(&excludeSession, "exclude-session", nil,
		"Session ID to exclude from results (repeatable)")
	flags.IntVar(&limit, "limit", 0, "Max results (default 50, max 500)")
	flags.IntVar(&cursor, "cursor", 0, "Pagination cursor from a previous response")
	flags.IntVar(&contextN, "context", 0,
		"Include N messages of context before and after each match (max 10)")
	return cmd
}

// validateScopeFlag gates --scope at the CLI boundary: it is only
// meaningful for --semantic/--hybrid and must name a known scope.
func validateScopeFlag(scope string, useSemantic, useHybrid bool) error {
	if scope == "" {
		return nil
	}
	if !useSemantic && !useHybrid {
		return cliUsageError(errors.New("--scope requires --semantic or --hybrid"), "choose one search mode and check --in / --scope with `agentsview session search --help`")
	}
	switch scope {
	case "top", "all", "subordinate":
		return nil
	}
	return cliValidationError(fmt.Errorf("--scope must be top, all, or subordinate (got %q)", scope), "use --scope top, all, or subordinate with --semantic or --hybrid")
}

// resolveContentSearchMode picks the search mode from the mutually exclusive
// --literal/--regex/--fts/--semantic/--hybrid flags and, for the modes that only search
// message content ("fts", "semantic", "hybrid"), rejects an explicit --in
// naming other sources.
func resolveContentSearchMode(
	useRegex, useFTS, useSemantic, useHybrid, useLiteral bool, sources []string,
) (string, error) {
	modes := 0
	for _, b := range []bool{useRegex, useFTS, useSemantic, useHybrid, useLiteral} {
		if b {
			modes++
		}
	}
	if modes > 1 {
		return "", cliUsageError(errors.New("--literal, --regex, --fts, --semantic and --hybrid are mutually exclusive"), "choose one search mode and check --in / --scope with `agentsview session search --help`")
	}
	mode := "substring"
	switch {
	case useLiteral:
		mode = "literal"
	case useRegex:
		mode = "regex"
	case useFTS:
		mode = "fts"
	case useSemantic:
		mode = "semantic"
	case useHybrid:
		mode = "hybrid"
	}
	if useFTS {
		for _, s := range sources {
			if s != "messages" {
				return "", cliUsageError(errors.New("--fts searches messages only; drop --in or --fts"), "choose one search mode and check --in / --scope with `agentsview session search --help`")
			}
		}
	}
	if useSemantic || useHybrid {
		for _, s := range sources {
			if s != "messages" {
				return "", cliUsageError(fmt.Errorf(
					"--%s searches messages only; drop --in", mode), "omit --in or use --in messages with --semantic / --hybrid")
			}
		}
	}
	return mode, nil
}

// printContentSearchResult renders a content search result for humans.
// Flat results (no --context) render as an aligned table sized to the
// terminal; --context requests keep the record-style output because
// per-match context lines cannot live inside table rows. The clock is
// captured once here and threaded into the row loop so tests can inject a
// fixed time.
func printContentSearchResult(
	w io.Writer, res *service.ContentSearchResult, contextN int,
) error {
	now := time.Now()
	if contextN > 0 {
		return printContentMatchesHuman(w, res, now)
	}
	return printContentMatchesTable(w, res, contentTerminalWidth(w), now)
}

// humanizeMatchAge renders a content match's timestamp for the search AGE
// column. It parses the RFC3339/RFC3339Nano string via parseSessionTime
// (returning emDash when empty or unparseable), uses the shared relative
// buckets under a week, and beyond a week formats an absolute date that
// disambiguates the year: "Jan 02" when the timestamp falls in now's year,
// "Jan 2006" (e.g. "Jan 2025") for prior years. Search spans the whole
// multi-year archive, so the year matters here even though session list omits
// it.
func humanizeMatchAge(ts string, now time.Time) string {
	t, ok := parseSessionTime(ts)
	if !ok {
		return emDash
	}
	if rel, ok := humanizeAgeRelative(t, now); ok {
		return rel
	}
	if t.Year() == now.Year() {
		return t.Format("Jan 02")
	}
	return t.Format("Jan 2006")
}

// contentTerminalWidth reports the terminal width of w, or 0 when w is not
// an interactive terminal (pipes, files, tests). Follows the flagHelpWidth
// pattern: 0 tells the table renderer to print snippets untruncated.
func contentTerminalWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok {
		return 0
	}
	fd := int(f.Fd())
	if !term.IsTerminal(fd) {
		return 0
	}
	width, _, err := term.GetSize(fd)
	if err != nil || width <= 0 {
		return 0
	}
	return width
}

// contentLocationMaxWidth caps the LOCATION column so a huge tool name
// cannot starve the snippet column.
const contentLocationMaxWidth = 48

// contentProjectMaxWidth caps the PROJECT column so an oversized project
// name cannot starve the snippet column.
const contentProjectMaxWidth = 32

// truncCell collapses whitespace and truncates s to at most max terminal
// display cells, ellipsizing when it cut anything. A max of 0 disables
// truncation (non-TTY output keeps full values). The display-cell
// counterpart of truncName for the search table, where full-width runes
// must not break column alignment.
func truncCell(s string, maximum int) string {
	s = collapseWhitespace(s)
	if maximum <= 0 || runewidth.StringWidth(s) <= maximum {
		return s
	}
	return runewidth.Truncate(s, maximum, "…")
}

// contentSnippetMinWidth keeps the snippet readable on narrow terminals;
// below this the row is allowed to wrap instead of the snippet vanishing.
const contentSnippetMinWidth = 40

// contentColumnGap is the number of spaces between table columns.
const contentColumnGap = 2

// contentSnippetBudget returns the rune budget for the trailing SNIPPET
// column: the terminal width minus the earlier columns and their gaps,
// floored at contentSnippetMinWidth. A termWidth of 0 (unknown terminal)
// returns 0, meaning untruncated.
func contentSnippetBudget(termWidth int, otherWidths []int) int {
	if termWidth <= 0 {
		return 0
	}
	remaining := termWidth
	for _, w := range otherWidths {
		remaining -= w + contentColumnGap
	}
	if remaining < contentSnippetMinWidth {
		return contentSnippetMinWidth
	}
	return remaining
}

// printContentMatchesTable writes one aligned row per match under a header
// line: ID, MATCH (ordinal/range plus "sub" marker), AGE (relative bucket or
// absolute date, em dash when unknown), SCORE (only when any
// match is scored), PROJECT (capped), LOCATION (capped), and SNIPPET. The snippet
// expands to fill the remaining terminal width when termWidth is known and
// prints untruncated when it is 0. Every cell is terminal-sanitized.
func printContentMatchesTable(
	w io.Writer, res *service.ContentSearchResult, termWidth int, now time.Time,
) error {
	if len(res.Matches) == 0 {
		fmt.Fprintln(w, "(no matches)")
		return nil
	}
	hasScore := false
	for _, m := range res.Matches {
		if m.Score != nil {
			hasScore = true
			break
		}
	}
	headers := []string{"ID", "MATCH", "AGE"}
	if hasScore {
		headers = append(headers, "SCORE")
	}
	headers = append(headers, "PROJECT", "LOCATION", "SNIPPET")

	// Column caps only apply when a real terminal width constrains the
	// row; piped output keeps full values, like the untruncated snippet.
	projectCap, locationCap := 0, 0
	if termWidth > 0 {
		projectCap = contentProjectMaxWidth
		locationCap = contentLocationMaxWidth
	}

	rows := make([][]string, 0, len(res.Matches))
	for _, m := range res.Matches {
		loc := m.Location
		if m.ToolName != "" {
			loc += ":" + m.ToolName
		}
		match := formatMatchOrdinal(m)
		if m.Subordinate {
			match += " sub"
		}
		cells := []string{
			sanitizeTerminal(m.SessionID), match, humanizeMatchAge(m.Timestamp, now),
		}
		if hasScore {
			score := emDash
			if m.Score != nil {
				score = fmt.Sprintf("%.2f", *m.Score)
			}
			cells = append(cells, score)
		}
		cells = append(cells,
			truncCell(sanitizeTerminal(orEmDash(m.Project)), projectCap),
			truncCell(sanitizeTerminal(loc), locationCap),
			sanitizeTerminal(collapseWhitespace(m.Snippet)),
		)
		rows = append(rows, cells)
	}

	// Size every column but the trailing snippet from the data, then give
	// the snippet whatever terminal width remains. All sizing, padding,
	// and truncation use terminal display cells (runewidth), not rune
	// counts, so full-width CJK runes and emoji stay aligned.
	widths := make([]int, len(headers)-1)
	for i := range widths {
		widths[i] = runewidth.StringWidth(headers[i])
		for _, cells := range rows {
			if n := runewidth.StringWidth(cells[i]); n > widths[i] {
				widths[i] = n
			}
		}
	}
	budget := contentSnippetBudget(termWidth, widths)
	gap := strings.Repeat(" ", contentColumnGap)

	printRow := func(cells []string) {
		var b strings.Builder
		for i, w := range widths {
			b.WriteString(cells[i])
			b.WriteString(strings.Repeat(" ",
				w-runewidth.StringWidth(cells[i])))
			b.WriteString(gap)
		}
		snippet := cells[len(cells)-1]
		// Truncate only when the snippet actually overflows the budget;
		// an exact fit prints unmodified.
		if budget > 0 && runewidth.StringWidth(snippet) > budget {
			snippet = runewidth.Truncate(snippet, budget, "…")
		}
		b.WriteString(snippet)
		fmt.Fprintln(w, b.String())
	}
	printRow(headers)
	for _, cells := range rows {
		printRow(cells)
	}
	if res.NextCursor != 0 {
		fmt.Fprintf(w, "\nMore results: --cursor %d\n", res.NextCursor)
	}
	return nil
}

// printContentMatchesHuman writes one line per match, terminal-sanitized.
// Scored matches (semantic/hybrid modes) show "score=0.83" after the
// ordinal; unscored matches (substring/regex/fts) omit it. A match spanning
// a multi-message unit renders "#<start>-<end> @<anchor>" instead of the
// plain "#<ordinal>", and a subordinate unit gains a "sub" marker. When
// --context requested inline context, ContextBefore/ContextAfter print as
// indented "role: content" lines around the match line.
func printContentMatchesHuman(w io.Writer, res *service.ContentSearchResult, now time.Time) error {
	if len(res.Matches) == 0 {
		fmt.Fprintln(w, "(no matches)")
		return nil
	}
	for _, m := range res.Matches {
		loc := m.Location
		if m.ToolName != "" {
			loc = m.Location + ":" + m.ToolName
		}
		for _, cm := range m.ContextBefore {
			printContentContextLine(w, cm)
		}
		fmt.Fprintf(w, "%s  %s", sanitizeTerminal(m.SessionID), formatMatchOrdinal(m))
		if m.Subordinate {
			fmt.Fprint(w, " sub")
		}
		if m.Score != nil {
			fmt.Fprintf(w, " score=%.2f", *m.Score)
		}
		fmt.Fprintf(w, "  %s  %s  %s\n",
			humanizeMatchAge(m.Timestamp, now),
			sanitizeTerminal(m.Project), sanitizeTerminal(loc))
		fmt.Fprintf(w, "    %s\n",
			sanitizeTerminal(strings.ReplaceAll(m.Snippet, "\n", " ")))
		for _, cm := range m.ContextAfter {
			printContentContextLine(w, cm)
		}
	}
	if res.NextCursor != 0 {
		fmt.Fprintf(w, "\nMore results: --cursor %d\n", res.NextCursor)
	}
	return nil
}

// formatMatchOrdinal renders a match's position. A match whose unit is a
// single message keeps the plain "#<ordinal>" form; a match whose
// conversation unit spans multiple messages — possible in every mode now
// that lexical rows carry derived unit ranges — renders the range with the
// anchor marked, e.g. "#12-40 @19".
func formatMatchOrdinal(m db.ContentMatch) string {
	if m.OrdinalRange[1] > m.OrdinalRange[0] {
		return fmt.Sprintf("#%d-%d @%d", m.OrdinalRange[0], m.OrdinalRange[1], m.Ordinal)
	}
	return fmt.Sprintf("#%d", m.Ordinal)
}

// contentContextLineMaxChars caps a printed context line's length so a long
// stored message cannot blow out the human-format search output.
const contentContextLineMaxChars = 200

// printContentContextLine writes one --context line: two-space indent,
// "role: " prefix, terminal-sanitized and truncated to
// contentContextLineMaxChars runes (with an ellipsis marker when cut).
func printContentContextLine(w io.Writer, m db.Message) {
	content := strings.ReplaceAll(m.Content, "\n", " ")
	if truncated, cut := truncateRunes(content, contentContextLineMaxChars); cut {
		content = truncated + "…"
	} else {
		content = truncated
	}
	fmt.Fprintf(w, "  %s: %s\n",
		sanitizeTerminal(m.Role), sanitizeTerminal(content))
}

type contentSearchCLIHint struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next"`
}

func contentSearchRetry(cmd *cobra.Command, pattern string, changes map[string]any, platform string) string {
	parts := strings.Fields(cmd.CommandPath())
	remaining := make(map[string]any, len(changes))
	for name, value := range changes {
		remaining[strings.ReplaceAll(name, "_", "-")] = value
	}
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		value, replaced := remaining[flag.Name]
		if replaced {
			parts = append(parts, "--"+flag.Name+"="+fmt.Sprint(value))
			delete(remaining, flag.Name)
			return
		}
		if values, ok := flag.Value.(pflag.SliceValue); ok {
			for _, item := range values.GetSlice() {
				parts = append(parts, "--"+flag.Name+"="+item)
			}
		} else {
			parts = append(parts, "--"+flag.Name+"="+flag.Value.String())
		}
	})
	for _, name := range []string{"include-one-shot", "include-automated", "include-children", "fts"} {
		if value, ok := remaining[name]; ok {
			parts = append(parts, "--"+name+"="+fmt.Sprint(value))
		}
	}
	parts = append(parts, "--", pattern)
	for i, part := range parts {
		if platform == "windows" {
			parts[i] = shellquote.PowerShell(part)
		} else if i == len(parts)-1 && (strings.HasPrefix(part, "~") || strings.HasPrefix(part, "=")) {
			// A leading ~ expands to a home path, and zsh expands a leading = to a command path.
			parts[i] = shellquote.POSIXLiteral(part)
		} else {
			parts[i] = shellquote.POSIX(part)
		}
	}
	if platform == "windows" {
		return "& " + strings.Join(parts, " ")
	}
	return strings.Join(parts, " ")
}

// wordArchive reports whether svc searches an archive whose default
// search already matches query words anywhere in a message.
func wordArchive(ctx context.Context, svc service.SessionService, remote bool) bool {
	status, err := service.GetMemoryStatus(ctx, svc)
	if err != nil || status.Lexical.Reason == "unsupported" {
		return false
	}
	if remote {
		return status.Archive.Backend == "sqlite" && status.Lexical.Status == service.MemoryReady
	}
	return status.Archive.Backend != "cockroach"
}

func contentSearchHints(ctx context.Context, cmd *cobra.Command, svc service.SessionService, req service.ContentSearchRequest, res *service.ContentSearchResult) []contentSearchCLIHint {
	hints := service.SearchContentHints(ctx, svc, req, res, true, nil)
	remote, _ := cmd.Flags().GetString("server")
	messagesOnly := len(req.Sources) == 0 || len(req.Sources) == 1 && req.Sources[0] == "messages"
	if len(res.Matches) == 0 && req.Cursor == 0 && res.NextCursor == 0 && !res.CandidateTruncated && req.Mode == "substring" && len(strings.Fields(req.Pattern)) > 1 && messagesOnly && !wordArchive(ctx, svc, strings.TrimSpace(remote) != "") {
		retry := req
		retry.Mode = "fts"
		if page, err := svc.SearchContent(ctx, retry); err == nil && len(page.Matches) > 0 {
			hints = append(hints, service.ContentSearchHint{Code: "try_fts", Message: fmt.Sprintf("substring search looks for the exact text %q; --fts matches the words anywhere in a message", req.Pattern), RetryWith: map[string]any{"fts": true}})
		}
	}
	cliHints := make([]contentSearchCLIHint, 0, len(hints))
	for _, hint := range hints {
		cliHints = append(cliHints, contentSearchCLIHint{Code: hint.Code, Message: hint.Message, Next: contentSearchRetry(cmd, req.Pattern, hint.RetryWith, runtime.GOOS)})
	}
	return cliHints
}
