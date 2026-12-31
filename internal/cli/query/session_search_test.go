package query

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/kit/tui/termtext"
)

func TestSessionSearchFlagValidation(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{"needle", "--regex", "--fts"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

// TestSessionSearchSinceMutuallyExclusiveWithActiveSince verifies the error
// is returned before any service/DB access is attempted (no data dir is set
// up here), matching --regex/--fts's fail-fast validation style.
func TestSessionSearchSinceMutuallyExclusiveWithActiveSince(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{
		"needle", "--since", "14d", "--active-since", "2024-01-01T00:00:00Z",
	})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(),
		"--since and --active-since are mutually exclusive")
}

func TestSessionSearchSinceRejectsInvalidFormat(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{"needle", "--since", "3x"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --since")
}

// seedSearchMessage inserts a single message for sessionID carrying content,
// so `session search <pattern>` has something to match.
func seedSearchMessage(t *testing.T, dataDir, sessionID, content string) {
	t.Helper()
	d, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dataDir, "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{
		SessionID:     sessionID,
		Ordinal:       1,
		Role:          "user",
		Content:       content,
		ContentLength: len(content),
		Timestamp:     "2026-04-01T00:00:00Z",
	}}))
}

func TestHumanizeMatchAge(t *testing.T) {
	t.Parallel()
	rfc := func(d time.Duration) string {
		return clitest.RenderNow.Add(-d).Format(time.RFC3339)
	}
	tests := []struct {
		name string
		ts   string
		want string
	}{
		{"seconds", rfc(30 * time.Second), "30s"},
		{"minutes", rfc(5 * time.Minute), "5m"},
		{"hours", rfc(3 * time.Hour), "3h"},
		{"days", rfc(2 * 24 * time.Hour), "2d"},
		{"future skew reads as now", clitest.RenderNow.Add(5 * time.Second).Format(time.RFC3339), "now"},
		{"current-year absolute", "2026-01-02T08:00:00Z", "Jan 02"},
		{"prior-year absolute", "2025-01-02T08:00:00Z", "Jan 2025"},
		{"RFC3339Nano parses", clitest.RenderNow.Add(-time.Hour).Format(time.RFC3339Nano), "1h"},
		{"empty is em dash", "", emDash},
		{"unparseable is em dash", "not-a-time", emDash},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, humanizeMatchAge(tc.ts, clitest.RenderNow))
		})
	}
}

// TestSessionSearchSinceFiltersByActivity is the end-to-end regression test
// for the CRITICAL requirement that --since actually narrows results by
// resolving to the same active_since window --active-since already
// threads through to the search filter: a session active within the
// window survives, one outside it does not.
func TestSessionSearchSinceFiltersByActivity(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		activitySeed("fresh", 2*time.Hour),
		activitySeed("stale", 20*24*time.Hour),
	)
	seedSearchMessage(t, dataDir, "fresh", "needle in fresh session")
	seedSearchMessage(t, dataDir, "stale", "needle in stale session")

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "search", "needle", "--since", "7d", "--format", "json")
	require.NoError(t, err)

	got := clitest.DecodeCLIJSON[service.ContentSearchResult](t, out)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "fresh", got.Matches[0].SessionID)
}

func TestSessionSearchDocumentedIdentifierRecipeFindsToolInput(t *testing.T) {
	const identifier = "ResolveTrackerIssue1511"
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionWithOpts(t, dataDir, "tool-only", "p", nil)

	d, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
	require.NoError(t, err)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "tool-only", []db.Message{{
		SessionID: "tool-only",
		Ordinal:   1,
		Role:      "assistant",
		Content:   "running the requested tool",
		Timestamp: "2026-04-01T00:00:00Z",
		ToolCalls: []db.ToolCall{{
			ToolName:  "Bash",
			ToolUseID: "tool-use-1",
			InputJSON: `{"command":"ResolveTrackerIssue1511"}`,
		}},
	}}))
	require.NoError(t, d.Close())

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "search", identifier,
		"--in", "tool_input,tool_result", "--json", "--limit", "8")
	require.NoError(t, err)

	got := clitest.DecodeCLIJSON[service.ContentSearchResult](t, out)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "tool-only", got.Matches[0].SessionID)
	assert.Equal(t, "tool_input", got.Matches[0].Location)
	assert.Contains(t, got.Matches[0].Snippet, identifier)
}

func TestSessionSearchExcludeSessionDropsMatches(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "keep", Project: "p"},
		clitest.SessionSeed{ID: "drop", Project: "p"},
	)
	seedSearchMessage(t, dataDir, "keep", "needle in keep")
	seedSearchMessage(t, dataDir, "drop", "needle in drop")

	out, err := clitest.ExecuteCommand(newRootCommand(),
		"session", "search", "needle",
		"--exclude-session", "drop", "--format", "json")
	require.NoError(t, err)

	got := clitest.DecodeCLIJSON[service.ContentSearchResult](t, out)
	require.Len(t, got.Matches, 1)
	assert.Equal(t, "keep", got.Matches[0].SessionID)
}

func TestSessionSearchFTSWithToolSource(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{"needle", "--fts", "--in", "tool_result"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "messages only")
}

func TestResolveContentSearchModeMapping(t *testing.T) {
	tests := []struct {
		name                                                 string
		useRegex, useFTS, useSemantic, useHybrid, useLiteral bool
		wantMode                                             string
	}{
		{name: "default substring", wantMode: "substring"},
		{name: "regex", useRegex: true, wantMode: "regex"},
		{name: "literal", useLiteral: true, wantMode: "literal"},
		{name: "fts", useFTS: true, wantMode: "fts"},
		{name: "semantic", useSemantic: true, wantMode: "semantic"},
		{name: "hybrid", useHybrid: true, wantMode: "hybrid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mode, err := resolveContentSearchMode(
				tt.useRegex, tt.useFTS, tt.useSemantic, tt.useHybrid, tt.useLiteral, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.wantMode, mode)
		})
	}
}

func TestResolveContentSearchModeMutualExclusion(t *testing.T) {
	tests := []struct {
		name                                                 string
		useRegex, useFTS, useSemantic, useHybrid, useLiteral bool
	}{
		{name: "literal and regex", useLiteral: true, useRegex: true},
		{name: "regex and fts", useRegex: true, useFTS: true},
		{name: "semantic and hybrid", useSemantic: true, useHybrid: true},
		{name: "regex and semantic", useRegex: true, useSemantic: true},
		{name: "fts and hybrid", useFTS: true, useHybrid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := resolveContentSearchMode(
				tt.useRegex, tt.useFTS, tt.useSemantic, tt.useHybrid, tt.useLiteral, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "mutually exclusive")
		})
	}
}

func TestSessionSearchSemanticWithToolSource(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{"needle", "--semantic", "--in", "tool_input"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "messages only")
}

func TestSessionSearchHybridWithToolSource(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{"needle", "--hybrid", "--in", "tool_result"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "messages only")
}

// TestSessionSearchScopeRequiresSemanticOrHybrid verifies --scope fails
// fast (before any service/DB access) when set without --semantic/--hybrid.
func TestSessionSearchScopeRequiresSemanticOrHybrid(t *testing.T) {
	for _, args := range [][]string{
		{"needle", "--scope", "top"},
		{"needle", "--fts", "--scope", "all"},
		{"needle", "--regex", "--scope", "subordinate"},
	} {
		cmd := newSessionSearchCommand()
		cmd.SetArgs(args)
		err := cmd.Execute()
		require.Error(t, err, "args %v", args)
		assert.Contains(t, err.Error(), "--semantic or --hybrid", "args %v", args)
	}
}

// TestSessionSearchScopeRejectsInvalidValue verifies the value gate fires
// at the CLI boundary rather than deep in the store.
func TestSessionSearchScopeRejectsInvalidValue(t *testing.T) {
	cmd := newSessionSearchCommand()
	cmd.SetArgs([]string{"needle", "--semantic", "--scope", "bogus"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "top, all, or subordinate")
}

func TestValidateScopeFlag(t *testing.T) {
	tests := []struct {
		name                   string
		scope                  string
		useSemantic, useHybrid bool
		wantErr                string
	}{
		{name: "empty scope always valid"},
		{name: "top with semantic", scope: "top", useSemantic: true},
		{name: "all with hybrid", scope: "all", useHybrid: true},
		{name: "subordinate with semantic", scope: "subordinate", useSemantic: true},
		{
			name: "scope without mode flag", scope: "top",
			wantErr: "--semantic or --hybrid",
		},
		{
			name: "invalid value", scope: "bogus", useSemantic: true,
			wantErr: "top, all, or subordinate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateScopeFlag(tt.scope, tt.useSemantic, tt.useHybrid)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestPrintContentMatchesHumanShowsScoreForScoredMatches(t *testing.T) {
	t.Parallel()
	score := 0.834
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "sess1",
				Project:   "proj",
				Location:  "message",
				Ordinal:   3,
				Snippet:   "hello world",
				Score:     &score,
			},
			{
				SessionID: "sess2",
				Project:   "proj",
				Location:  "message",
				Ordinal:   1,
				Snippet:   "no score here",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesHuman(&buf, res, clitest.RenderNow))
	out := buf.String()
	assert.Contains(t, out, "score=0.83")
	lines := bytes.Split(buf.Bytes(), []byte("\n"))
	require.NotEmpty(t, lines)
	assert.NotContains(t, string(lines[2]), "score=",
		"unscored match should not print a score")
}

func TestPrintContentMatchesHumanShowsContext(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "sess1", Project: "proj", Location: "message",
				Ordinal: 5, Snippet: "the match line",
				ContextBefore: []db.Message{
					{Role: "user", Content: "earlier question"},
				},
				ContextAfter: []db.Message{
					{Role: "assistant", Content: "later reply"},
				},
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesHuman(&buf, res, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 4)
	assert.Equal(t, "  user: earlier question", lines[0])
	assert.Contains(t, lines[1], "sess1")
	assert.Contains(t, lines[2], "the match line")
	assert.Equal(t, "  assistant: later reply", lines[3])
}

func TestPrintContentMatchesHumanTruncatesContextLine(t *testing.T) {
	t.Parallel()
	longContent := strings.Repeat("a", 250)
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "sess1", Ordinal: 1, Snippet: "match",
				ContextBefore: []db.Message{{Role: "user", Content: longContent}},
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesHuman(&buf, res, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.NotEmpty(t, lines)
	require.True(t, strings.HasPrefix(lines[0], "  user: "))
	body := strings.TrimPrefix(lines[0], "  user: ")
	assert.LessOrEqual(t, len([]rune(body)), 201)
	assert.True(t, strings.HasSuffix(body, "…"))
}

// TestPrintContentMatchesHumanRendersUnitRangeAndSubMarker pins the human
// rendering for run-grouped semantic/hybrid hits: a multi-message unit
// renders "#<start>-<end> @<anchor>", a subordinate hit gains a "sub"
// marker, and a single-ordinal hit keeps today's plain "#<ordinal>" form.
func TestPrintContentMatchesHumanRendersUnitRangeAndSubMarker(t *testing.T) {
	t.Parallel()
	score := 0.91
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "sess1", Project: "proj", Location: "message",
				Ordinal: 19, OrdinalRange: [2]int{12, 40},
				Subordinate: true, Score: &score, Snippet: "ranged hit",
			},
			{
				SessionID: "sess2", Project: "proj", Location: "message",
				Ordinal: 5, OrdinalRange: [2]int{5, 5},
				Snippet: "single-message unit",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesHuman(&buf, res, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 4)

	assert.Contains(t, lines[0], "#12-40 @19", "range with anchor marker")
	assert.Contains(t, lines[0], " sub", "subordinate marker")
	assert.Contains(t, lines[0], "score=0.91")

	assert.Contains(t, lines[2], "#5", "single-ordinal hit keeps the plain form")
	assert.NotContains(t, lines[2], "@", "no anchor marker for single-ordinal hits")
	assert.NotContains(t, lines[2], " sub", "no subordinate marker for top-level hits")
}

// TestPrintContentMatchesTableBasic pins the flat (no --context) human
// rendering: a header row, one aligned row per match, the full session ID,
// the fused location:tool column, and an untruncated snippet when no
// terminal width is known (termWidth 0 — pipes, files, tests).
func TestPrintContentMatchesTableBasic(t *testing.T) {
	t.Parallel()
	longSnippet := strings.Repeat("s", 300)
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "fc9367d6-38f7-4d18-863d-118dec238bd0",
				Project:   "yas", Location: "tool_result", ToolName: "Bash",
				Ordinal: 12, Snippet: longSnippet,
			},
			{
				SessionID: "sess2", Project: "proj2", Location: "message",
				Ordinal: 3, Snippet: "line one\nline two",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 3)

	header, row1, row2 := lines[0], lines[1], lines[2]
	for _, col := range []string{"ID", "MATCH", "AGE", "PROJECT", "LOCATION", "SNIPPET"} {
		assert.Contains(t, header, col)
	}
	assert.NotContains(t, header, "SCORE",
		"SCORE column omitted when no match is scored")
	assert.Greater(t, strings.Index(header, "AGE"), strings.Index(header, "MATCH"),
		"AGE comes after MATCH in the unscored table")
	assert.Less(t, strings.Index(header, "AGE"), strings.Index(header, "PROJECT"),
		"AGE comes before PROJECT in the unscored table")

	assert.Contains(t, row1, "fc9367d6-38f7-4d18-863d-118dec238bd0")
	assert.Contains(t, row1, "#12")
	assert.Contains(t, row1, "tool_result:Bash")
	assert.Contains(t, row1, longSnippet, "snippet untruncated at width 0")
	assert.Contains(t, row2, "line one line two",
		"newlines collapsed to keep one row per match")

	// Columns align: each header label starts at the same rune offset as
	// the corresponding cell in every row.
	idIdx := strings.Index(header, "ID")
	matchIdx := strings.Index(header, "MATCH")
	assert.Equal(t, idIdx, strings.Index(row1, "fc9367d6"))
	assert.Equal(t, matchIdx, strings.Index(row1, "#12"))
	assert.Equal(t, matchIdx, strings.Index(row2, "#3"))
}

// TestPrintContentMatchesTableScoreColumn pins the conditional SCORE
// column: present when any match carries a score, with an em dash for
// unscored rows.
func TestPrintContentMatchesTableScoreColumn(t *testing.T) {
	t.Parallel()
	score := 0.834
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 3, Snippet: "hit", Score: &score,
			},
			{
				SessionID: "s2", Project: "p", Location: "message",
				Ordinal: 1, Snippet: "hit",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 3)
	assert.Contains(t, lines[0], "SCORE")
	assert.Contains(t, lines[1], "0.83")
	assert.Contains(t, lines[2], emDash, "unscored row shows an em dash")
}

// TestPrintContentMatchesTableRangeAndSub pins the MATCH column for
// run-grouped hits: "#<start>-<end> @<anchor>" plus a "sub" marker for
// subordinate units.
func TestPrintContentMatchesTableRangeAndSub(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 19, OrdinalRange: [2]int{12, 40},
				Subordinate: true, Snippet: "ranged",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	assert.Contains(t, buf.String(), "#12-40 @19 sub")
}

// TestPrintContentMatchesTableSnippetFillsWidth pins TTY behavior: the
// snippet expands to the remaining terminal width and is ellipsized there,
// so no row exceeds the terminal width.
func TestPrintContentMatchesTableSnippetFillsWidth(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 1, Snippet: strings.Repeat("x", 500),
			},
		},
	}
	const width = 100
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, width, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	row := lines[1]
	assert.LessOrEqual(t, len([]rune(row)), width)
	assert.True(t, strings.HasSuffix(row, "…"), "truncated snippet gains an ellipsis")
}

// TestPrintContentMatchesTableLocationCap pins the LOCATION cap: on a
// TTY a huge tool name cannot starve the snippet column, while non-TTY
// output (termWidth 0) keeps the full value, matching the untruncated
// snippet policy for pipes.
func TestPrintContentMatchesTableLocationCap(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "tool_result",
				ToolName: strings.Repeat("t", 200), Ordinal: 1, Snippet: "hit",
			},
		},
	}
	loc := "tool_result:" + strings.Repeat("t", 200)

	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 200, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.NotContains(t, lines[1], loc, "location is capped on a TTY")
	assert.Contains(t, lines[1], "…")
	assert.Contains(t, lines[1], "hit", "snippet survives a huge tool name")

	buf.Reset()
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	lines = strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[1], loc, "piped output keeps the full location")
}

// TestPrintContentMatchesTableEmptyAndCursor pins the unchanged empty
// message and pagination footer around the table.
func TestPrintContentMatchesTableEmptyAndCursor(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(
		&buf, &service.ContentSearchResult{}, 0, clitest.RenderNow))
	assert.Equal(t, "(no matches)\n", buf.String())

	buf.Reset()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 1, Snippet: "hit",
			},
		},
		NextCursor: 7,
	}
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	assert.Contains(t, buf.String(), "More results: --cursor 7")
}

// TestContentSnippetBudget pins the snippet width computation: 0 means
// unknown terminal (untruncated), otherwise the remaining width after the
// fixed columns with a readability floor on narrow terminals.
func TestContentSnippetBudget(t *testing.T) {
	tests := []struct {
		name        string
		termWidth   int
		otherWidths []int
		want        int
	}{
		{"unknown terminal", 0, []int{10, 5}, 0},
		{"wide terminal", 200, []int{36, 5, 4, 10}, 200 - (36 + 2) - (5 + 2) - (4 + 2) - (10 + 2)},
		{"narrow terminal floors", 60, []int{36, 5, 4, 10}, contentSnippetMinWidth},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, contentSnippetBudget(tt.termWidth, tt.otherWidths))
		})
	}
}

// TestPrintContentSearchResultPicksRenderer pins the dispatch: --context
// requests keep the record-style output (context lines cannot live in
// table rows), while flat results render as a table.
func TestPrintContentSearchResultPicksRenderer(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 5, Snippet: "the match",
				ContextBefore: []db.Message{{Role: "user", Content: "before"}},
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentSearchResult(&buf, res, 1))
	assert.Contains(t, buf.String(), "  user: before",
		"context mode keeps record-style output")
	assert.NotContains(t, buf.String(), "SNIPPET")

	buf.Reset()
	require.NoError(t, printContentSearchResult(&buf, res, 0))
	assert.Contains(t, buf.String(), "SNIPPET", "flat mode renders the table")
}

// TestPrintContentMatchesTableSnippetExactFit pins the truncation boundary:
// a snippet that exactly fits the remaining width prints unmodified, with
// no rune dropped and no ellipsis.
func TestPrintContentMatchesTableSnippetExactFit(t *testing.T) {
	t.Parallel()
	const width = 100
	// Fixed columns for this row: ID "s1" (header "ID" wins, 2) + MATCH
	// "#1"/"MATCH" (5) + AGE "—"/"AGE" (3) + PROJECT "p"/"PROJECT" (7) +
	// LOCATION "message"/"LOCATION" (8), each followed by a 2-space gap =
	// 35 used, leaving a 65-rune snippet budget.
	snippet := strings.Repeat("x", 65)
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 1, Snippet: snippet,
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, width, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.True(t, strings.HasSuffix(lines[1], snippet),
		"exact-fit snippet prints unmodified")
	assert.Len(t, []rune(lines[1]), width)
}

// TestPrintContentMatchesTableProjectCap pins the PROJECT cap: on a TTY
// an oversized or multi-line project name is collapsed and truncated so
// it cannot starve the snippet column, while non-TTY output keeps the
// full (whitespace-collapsed) value.
func TestPrintContentMatchesTableProjectCap(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: strings.Repeat("p", 200) + "\nq",
				Location: "message", Ordinal: 1, Snippet: "hit",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 200, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.NotContains(t, lines[1], strings.Repeat("p", 200), "project is capped")
	assert.NotContains(t, lines[1], "\nq", "project whitespace collapsed")
	assert.Contains(t, lines[1], "…")
	assert.Contains(t, lines[1], "hit", "snippet survives a huge project name")
	assert.LessOrEqual(t, strings.Index(lines[1], "hit"), 100,
		"fixed columns stay bounded ahead of the snippet")

	buf.Reset()
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	lines = strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[1], strings.Repeat("p", 200)+" q",
		"piped output keeps the full collapsed project")
}

// TestPrintContentMatchesTableWideRunesAlign pins display-width alignment:
// a project of full-width CJK runes occupies more terminal cells than its
// rune count, and the following column must still start at the same
// display column in every row.
func TestPrintContentMatchesTableWideRunesAlign(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "日本語", Location: "message",
				Ordinal: 1, Snippet: "hit",
			},
			{
				SessionID: "s2", Project: "ascii", Location: "message",
				Ordinal: 2, Snippet: "hit",
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 3)
	col := func(line string) int {
		i := strings.Index(line, "message")
		require.GreaterOrEqual(t, i, 0)
		return termtext.DisplayWidth(line[:i])
	}
	assert.Equal(t, col(lines[1]), col(lines[2]),
		"LOCATION starts at the same display column despite wide runes")
}

// TestPrintContentMatchesTableWideSnippetBudget pins display-width
// truncation: a snippet of full-width runes must be cut so the whole row
// fits the terminal in display cells, not rune count.
func TestPrintContentMatchesTableWideSnippetBudget(t *testing.T) {
	t.Parallel()
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 1, Snippet: strings.Repeat("界", 200),
			},
		},
	}
	const width = 100
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, width, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.LessOrEqual(t, termtext.DisplayWidth(lines[1]), width,
		"row fits the terminal in display cells")
	assert.True(t, strings.HasSuffix(lines[1], "…"))
}

// TestPrintContentMatchesTableAgeColumn pins the AGE column: present in the
// header immediately after MATCH and before the optional SCORE column, with a
// relative bucket for recent matches and a year-disambiguated absolute date
// for older ones. Matches with no timestamp render an em dash.
func TestPrintContentMatchesTableAgeColumn(t *testing.T) {
	t.Parallel()
	score := 0.83
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "p", Location: "message",
				Ordinal: 1, Snippet: "recent hit", Score: &score,
				Timestamp: clitest.RenderNow.Add(-3 * time.Hour).Format(time.RFC3339),
			},
			{
				SessionID: "s2", Project: "p", Location: "message",
				Ordinal: 2, Snippet: "old hit", Score: &score,
				Timestamp: "2025-01-02T08:00:00Z",
			},
			{
				SessionID: "s3", Project: "p", Location: "message",
				Ordinal: 3, Snippet: "no timestamp", Score: &score,
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesTable(&buf, res, 0, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 4)

	header := lines[0]
	assert.Contains(t, header, "AGE")
	matchIdx := strings.Index(header, "MATCH")
	ageIdx := strings.Index(header, "AGE")
	scoreIdx := strings.Index(header, "SCORE")
	require.GreaterOrEqual(t, matchIdx, 0)
	require.GreaterOrEqual(t, ageIdx, 0)
	require.GreaterOrEqual(t, scoreIdx, 0)
	assert.Greater(t, ageIdx, matchIdx, "AGE comes after MATCH")
	assert.Less(t, ageIdx, scoreIdx, "AGE comes before SCORE")

	assert.Contains(t, lines[1], "3h")
	assert.Contains(t, lines[2], "Jan 2025")
	assert.Contains(t, lines[3], emDash, "missing timestamp renders an em dash")
}

// TestPrintContentMatchesHumanAgeToken pins the --context record format: the
// age token sits on the match line between the ordinal/score markers and the
// project, e.g. "s1  #14 score=0.83  3h  proj  message".
func TestPrintContentMatchesHumanAgeToken(t *testing.T) {
	t.Parallel()
	score := 0.83
	res := &service.ContentSearchResult{
		Matches: []db.ContentMatch{
			{
				SessionID: "s1", Project: "proj", Location: "message",
				Ordinal: 14, Snippet: "hit", Score: &score,
				Timestamp: clitest.RenderNow.Add(-3 * time.Hour).Format(time.RFC3339),
			},
			{
				SessionID: "s2", Project: "proj", Location: "message",
				Ordinal: 2, Snippet: "no timestamp", Score: &score,
			},
		},
	}
	var buf bytes.Buffer
	require.NoError(t, printContentMatchesHuman(&buf, res, clitest.RenderNow))
	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 4)
	assert.Contains(t, lines[2], emDash,
		"missing timestamp renders an em dash on the match line")
	line := lines[0]
	scoreIdx := strings.Index(line, "score=0.83")
	ageIdx := strings.Index(line, "3h")
	projIdx := strings.Index(line, "proj")
	require.GreaterOrEqual(t, scoreIdx, 0)
	require.GreaterOrEqual(t, ageIdx, 0)
	require.GreaterOrEqual(t, projIdx, 0)
	assert.Greater(t, ageIdx, scoreIdx, "age token comes after the score marker")
	assert.Less(t, ageIdx, projIdx, "age token comes before the project")
}

func TestSessionSearchHiddenHints(t *testing.T) {
	for _, class := range []string{"one-shot", "child"} {
		t.Run(class, func(t *testing.T) {
			dataDir := clitest.NewAgentDataDir(t)
			daemontest.SeedSessionsWithOpts(t, dataDir, clitest.SessionSeed{ID: "parent", Project: "p"}, clitest.SessionSeed{ID: "hidden", Project: "p", Mut: func(s *db.Session) {
				if class == "child" {
					s.ParentSessionID = new("parent")
					s.RelationshipType = "subagent"
				}
				s.UserMessageCount = 1
			}})
			seedSearchMessage(t, dataDir, "hidden", "needle with 'quotes' and $symbols")
			root := newRootCommand()
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs([]string{"session", "search", "needle with 'quotes'", "--project", "p"})
			_, err := root.ExecuteC()
			require.NoError(t, err)
			assert.Equal(t, "(no matches)\n", stdout.String())
			assert.Contains(t, stderr.String(), "Hint: 1 match is")

			out, err := clitest.ExecuteCommand(newRootCommand(), "session", "search", "needle with 'quotes'", "--project", "p", "--json", "--exclude-session", "missing-a", "--exclude-session", "missing-b")
			require.NoError(t, err)
			got := clitest.DecodeCLIJSON[struct {
				Hints []contentSearchCLIHint `json:"hints"`
			}](t, out)
			require.Len(t, got.Hints, 1)
			assert.Contains(t, got.Hints[0].Next, "--exclude-session=missing-a")
			assert.Contains(t, got.Hints[0].Next, "--exclude-session=missing-b")
			if runtime.GOOS == "windows" {
				return
			}
			// Let the shell decode the emitted command; printf never runs the binary.
			shell, err := exec.LookPath("sh")
			if err != nil {
				t.Skip("retry execution requires a POSIX shell")
			}
			decode := exec.CommandContext(t.Context(), shell, "-c", "set -- "+got.Hints[0].Next+"; printf '%s\\000' \"$@\"")
			words, err := decode.Output()
			require.NoError(t, err)
			args := strings.Split(strings.TrimSuffix(string(words), "\x00"), "\x00")
			out, err = clitest.ExecuteCommand(newRootCommand(), args[1:]...)
			require.NoError(t, err)
			matches := clitest.DecodeCLIJSON[service.ContentSearchResult](t, out)
			require.Len(t, matches.Matches, 1)
			assert.Equal(t, "hidden", matches.Matches[0].SessionID)
		})
	}
}

func TestSessionSearchSQLiteQuotedPatternOmitsFTSHint(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionWithOpts(t, dataDir, "visible", "p", nil)
	seedSearchMessage(t, dataDir, "visible", "decode failure error notes")
	out, err := clitest.ExecuteCommand(newRootCommand(), "session", "search", `"decoding failure"`, "--in", "messages", "--json")
	require.NoError(t, err)
	got := clitest.DecodeCLIJSON[struct {
		Matches []db.ContentMatch      `json:"matches"`
		Hints   []contentSearchCLIHint `json:"hints"`
	}](t, out)
	assert.Empty(t, got.Matches)
	assert.Empty(t, got.Hints)
	fts, err := clitest.ExecuteCommand(newRootCommand(), "session", "search", `"decoding failure"`, "--fts", "--json")
	require.NoError(t, err)
	require.Len(t, clitest.DecodeCLIJSON[service.ContentSearchResult](t, fts).Matches, 1)
}

func TestSessionSearchRebuilding(t *testing.T) {
	clitest.NewAgentDataDir(t)
	const rebuilding = "AgentsView is rebuilding its search index, which can take several minutes"
	const embeddingsHint = "check the embeddings server, or use --fts for keyword search (without --scope)"
	refused := db.ErrSemanticTransient.Error() + ": dial tcp: connection refused"
	starting := db.ErrSemanticTransient.Error() + ": search by meaning is still starting; try again in a few seconds"
	for _, tc := range []struct{ mode, message, display, hint string }{
		{"--fts", rebuilding + ". Try again when it finishes", rebuilding, "try again when it finishes"},
		{"--semantic", refused, refused, embeddingsHint},
		{"--hybrid", starting, starting, embeddingsHint},
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"` + tc.message + `"}`))
		}))
		t.Cleanup(ts.Close)
		var stdout, stderr bytes.Buffer
		err := cli.Execute(newRootCommand(), []string{"session", "search", "deploy", tc.mode, "--server", ts.URL}, &stdout, &stderr)
		require.Error(t, err)
		assert.Equal(t, cli.UnavailableExitCode, cli.ReportError(err, &stderr))
		assert.Contains(t, stderr.String(), tc.display+"\n")
		assert.Contains(t, stderr.String(), "hint: "+tc.hint+"\n")
	}
}

func TestSessionSearchRemoteFTSHints(t *testing.T) {
	clitest.NewAgentDataDir(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("search-token"), 0o600))
	ftsCalls, backend := 0, ""
	ftsHasMatches := true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer search-token", r.Header.Get("Authorization"))
		if r.URL.Path == "/api/v1/memory/status" {
			if backend == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ready","observed_at":"2026-01-01T00:00:00Z","archive":{"backend":"` + backend + `","read_only":true},"lexical":{"status":"ready"},"semantic":{"status":"ready"},"sources":{"status":"ready"}}`))
			return
		}
		if r.URL.Query().Get("mode") == "fts" {
			ftsCalls++
			w.Header().Set("Content-Type", "application/json")
			if ftsHasMatches {
				_, _ = w.Write([]byte(`{"matches":[{"session_id":"visible"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"matches":[]}`))
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("include_one_shot") == "true" {
			_, _ = w.Write([]byte(`{"matches":[{"session_id":"hidden"}]}`))
		} else {
			_, _ = w.Write([]byte(`{"matches":[]}`))
		}
	}))
	defer ts.Close()
	for _, tc := range []struct {
		backend, pattern, source string
		regex, hint              bool
	}{
		{"cockroach", "decode error notes", "", false, true},
		{"cockroach", "decode error notes", "messages", false, true},
		{"cockroach", "decode error notes", "tool_result", false, false},
		{"cockroach", "decoding", "messages", false, false},
		{"cockroach", "decode error notes", "messages", true, false},
		{"", "decode error notes", "messages", false, true},
		{"sqlite", "decode error notes", "messages", false, false},
	} {
		name := tc.backend
		if name == "" {
			name = "status endpoint missing"
		}
		t.Run(name, func(t *testing.T) {
			before := ftsCalls
			backend = tc.backend
			out, err := clitest.ExecuteCommand(newRootCommand(), "session", "--server", ts.URL, "--server-token-file", tokenFile, "search", tc.pattern, "--in", tc.source, "--json", "--regex="+strconv.FormatBool(tc.regex))
			require.NoError(t, err)
			got := clitest.DecodeCLIJSON[struct {
				Hints []contentSearchCLIHint `json:"hints"`
			}](t, out)
			var ftsHints []contentSearchCLIHint
			for _, hint := range got.Hints {
				if hint.Code == "try_fts" {
					ftsHints = append(ftsHints, hint)
				}
			}
			if tc.hint {
				require.Len(t, ftsHints, 1)
				assert.Equal(t, before+1, ftsCalls)
				assert.Contains(t, ftsHints[0].Next, "--server="+ts.URL)
				assert.Contains(t, ftsHints[0].Next, "--server-token-file="+tokenFile)
			} else {
				assert.Empty(t, ftsHints)
				assert.Equal(t, before, ftsCalls)
			}
		})
	}
	ftsHasMatches = false
	backend = "cockroach"
	before := ftsCalls
	out, err := clitest.ExecuteCommand(newRootCommand(), "session", "--server", ts.URL, "--server-token-file", tokenFile, "search", "missing words", "--in", "messages", "--json")
	require.NoError(t, err)
	got := clitest.DecodeCLIJSON[struct {
		Hints []contentSearchCLIHint `json:"hints"`
	}](t, out)
	for _, hint := range got.Hints {
		assert.NotEqual(t, "try_fts", hint.Code)
	}
	assert.Equal(t, before+1, ftsCalls)
}

type unavailableStatusSearch struct{ service.SessionService }

func (unavailableStatusSearch) MemoryStatus(context.Context) (service.MemoryStatus, error) {
	return service.MemoryStatus{}, errors.New("status unavailable")
}

func (unavailableStatusSearch) SearchContent(_ context.Context, req service.ContentSearchRequest) (*service.ContentSearchResult, error) {
	if req.Mode == "fts" {
		return &service.ContentSearchResult{Matches: []db.ContentMatch{{SessionID: "visible"}}}, nil
	}
	return &service.ContentSearchResult{}, nil
}

func TestSessionSearchUnavailableStatusKeepsFTSHint(t *testing.T) {
	t.Parallel()
	cmd := newSessionSearchCommand()
	req := service.ContentSearchRequest{Pattern: "missing words", Mode: "substring", IncludeOneShot: true, IncludeAutomated: true, IncludeChildren: true}
	hints := contentSearchHints(t.Context(), cmd, unavailableStatusSearch{}, req, &service.ContentSearchResult{})
	require.Len(t, hints, 1)
	assert.Equal(t, "try_fts", hints[0].Code)
}

func TestSessionSearchRetryQuotesForPlatform(t *testing.T) {
	root := newRootCommand()
	cmd, _, err := root.Find([]string{"session", "search"})
	require.NoError(t, err)
	// zsh -f skips startup files, which can disable the default EQUALS option.
	for _, tc := range []struct {
		shell   string
		flags   string
		pattern string
	}{
		{"sh", "-c", "~/needle"},
		{"zsh", "-fc", "~/needle"},
		{"zsh", "-fc", "=="},
	} {
		t.Run(tc.shell+" "+tc.pattern, func(t *testing.T) {
			shell, err := exec.LookPath(tc.shell)
			if err != nil {
				t.Skipf("%s not installed", tc.shell)
			}
			retry := contentSearchRetry(cmd, tc.pattern, map[string]any{"include_one_shot": true}, "linux")
			output, err := exec.CommandContext(t.Context(), shell, tc.flags, "set -- "+retry+`; for arg do :; done; printf '%s' "$arg"`).CombinedOutput()
			require.NoError(t, err, string(output))
			assert.Equal(t, tc.pattern, string(output))
		})
	}
	windowsRetry := contentSearchRetry(cmd, "can't decode", map[string]any{"include_one_shot": true}, "windows")
	assert.Equal(t, "& 'agentsview' 'session' 'search' '--include-one-shot=true' '--' 'can''t decode'", windowsRetry)
	if powershell, err := exec.LookPath("pwsh"); err == nil {
		output, err := exec.CommandContext(t.Context(), powershell, "-NoProfile", "-NonInteractive", "-Command", "function agentsview { $args[-1] }; "+windowsRetry).CombinedOutput()
		require.NoError(t, err, string(output))
		assert.Equal(t, "can't decode", strings.TrimSpace(string(output)))
	}
}

func TestSessionSearchRequireBothNeedsHybrid(t *testing.T) {
	clitest.NewAgentDataDir(t)
	for _, flag := range []string{"", "--semantic", "--regex", "--fts", "--literal"} {
		cmd := newRootCommand()
		args := []string{"session", "search", "needle", "--require-both"}
		if flag != "" {
			args = append(args, flag)
		}
		cmd.SetArgs(args)
		require.ErrorContains(t, cmd.Execute(), "--require-both requires --hybrid", flag)
	}
}

func TestSessionSearchHybridKeywordFallback(t *testing.T) {
	for _, tc := range []struct {
		name, mode, note string
		requireBoth      bool
	}{
		{name: "default", mode: "hybrid_keyword", note: "Search by meaning is unavailable: not set up. Returned hybrid keyword matches only."},
		{name: "require both", requireBoth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.NewAgentDataDir(t)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.requireBoth {
					assert.False(t, r.URL.Query().Has("allow_keyword_fallback"))
				} else {
					assert.Equal(t, "true", r.URL.Query().Get("allow_keyword_fallback"))
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(service.ContentSearchResult{EffectiveMode: tc.mode, Note: tc.note})
			}))
			defer ts.Close()
			cmd := newRootCommand()
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			args := []string{"session", "--server", ts.URL, "search", "UnicodeDecodeError", "--hybrid", "--json"}
			if tc.requireBoth {
				args = append(args, "--require-both")
			}
			cmd.SetArgs(args)
			require.NoError(t, cmd.Execute())
			got := clitest.DecodeCLIJSON[service.ContentSearchResult](t, stdout.String())
			assert.Equal(t, tc.mode, got.EffectiveMode)
			assert.Equal(t, tc.note, got.Note)
			assert.Equal(t, tc.note, strings.TrimSpace(stderr.String()))
		})
	}
}
