package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/termtext"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/vector"
)

// wideName takes twice as many terminal cells as it has characters.
const wideName = "日本語プロジェクト"

// assertColumnAligned checks that the value ending each row starts in the
// same terminal cell on every row.
func assertColumnAligned(t *testing.T, out string, lastValues ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, len(lastValues), out)
	var starts []int
	for i, line := range lines {
		at := strings.LastIndex(line, lastValues[i])
		require.GreaterOrEqual(t, at, 0, out)
		starts = append(starts, termtext.DisplayWidth(line[:at]))
	}
	for _, start := range starts {
		assert.Equal(t, starts[0], start, out)
	}
}

func TestProjectsTableAlignsWideNames(t *testing.T) {
	out := captureStdout(t, func() {
		writeProjects([]listingdb.ProjectInfo{
			{Name: wideName, SessionCount: 7},
			{Name: "plain", SessionCount: 8},
		}, false)
	})
	assertColumnAligned(t, out, "SESSIONS", "7", "8")
}

func TestCLITablesAlignWideNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		print func(w io.Writer)
		// skip counts the lines printed above the table.
		skip       int
		lastValues []string
	}{
		{
			name: "prune summary",
			print: func(w io.Writer) {
				writeSummary(w, []db.Session{{Project: wideName}, {Project: "plain"}, {Project: "plain"}}, nil)
			},
			skip:       3,
			lastValues: []string{"2", "1"},
		},
		{
			name: "secrets",
			print: func(w io.Writer) {
				require.NoError(t, printSecretFindingsHuman(w, &service.SecretFindingList{
					Findings: []annotationdb.SecretFindingRow{
						{SessionID: "s1", RuleName: "rule", RedactedMatch: "first", Project: "日本語"},
						{SessionID: "s2", RuleName: "rule", RedactedMatch: "second", Project: "plain"},
					},
				}))
			},
			lastValues: []string{"VALUE", "first", "second"},
		},
		{
			name: "session list",
			print: func(w io.Writer) {
				require.NoError(t, printSessionListHuman(w, &service.SessionList{
					Sessions: []db.Session{
						{ID: "s1", Project: wideName, Cwd: "/first"},
						{ID: "s2", Project: "plain", Cwd: "/second"},
					},
				}, renderNow, "/home/u"))
			},
			lastValues: []string{"CWD", "/first", "/second"},
		},
		{
			name: "tool calls",
			print: func(w io.Writer) {
				require.NoError(t, printToolCallsHuman(w, &service.ToolCallList{
					ToolCalls: []service.ToolCall{
						{ToolName: wideName, Category: "Other"},
						{ToolName: "Read", Category: "Read"},
					},
				}))
			},
			lastValues: []string{"CATEGORY", "Other", "Read"},
		},
		{
			name: "health list",
			print: func(w io.Writer) {
				printHealthList(w, []db.Session{{ID: "s1", Project: wideName}, {ID: "s2", Project: "plain"}})
			},
			lastValues: []string{"ID", "--", "s1", "s2"},
		},
		{
			name: "insight list",
			print: func(w io.Writer) {
				require.NoError(t, printInsightList(w, []annotationdb.Insight{
					{ID: 1, Project: new(wideName), CreatedAt: "first"},
					{ID: 2, Project: new("plain"), CreatedAt: "second"},
				}))
			},
			lastValues: []string{"CREATED", "first", "second"},
		},
		{
			name: "PostgreSQL vector generations",
			print: func(w io.Writer) {
				printPGVectorGenerations(w, []postgres.VectorGenerationRow{{Model: wideName}, {Model: "plain"}})
			},
			lastValues: []string{"CREATED", "0001", "0001"},
		},
		{
			name: "embedding generations",
			print: func(w io.Writer) {
				printGenerationsTable(w, []vector.GenerationInfo{
					{Model: wideName, Fingerprint: "first"},
					{Model: "plain", Fingerprint: "second"},
				})
			},
			lastValues: []string{"FINGERPRINT", "first", "second"},
		},
		{
			name: "activity by project",
			print: func(w io.Writer) {
				printKeyMinutes(w, "By project", []activity.KeyMinutes{
					{Key: wideName, AgentMinutes: 2},
					{Key: "plain", AgentMinutes: 1},
				})
			},
			skip:       1,
			lastValues: []string{"2.0 min", "1.0 min"},
		},
		{
			name: "activity by branch",
			print: func(w io.Writer) {
				printBranchKeyMinutes(w, "By branch", []activity.BranchKeyMinutes{
					{Project: wideName, Branch: "main", AgentMinutes: 2},
					{Project: "plain", Branch: "main", AgentMinutes: 1},
				})
			},
			skip:       1,
			lastValues: []string{"2.0 min", "1.0 min"},
		},
		{
			name: "activity sessions",
			print: func(w io.Writer) {
				printActivitySessions(w, []activity.SessionRow{{Title: wideName}, {Title: "plain"}})
			},
			skip:       1,
			lastValues: []string{"COST", "$0.00", "$0.00"},
		},
		{
			name: "parse diff changed",
			print: func(w io.Writer) {
				renderParseDiffChanged(w, []sync.SessionDiff{
					{Class: sync.DiffChanged, Agent: wideName, Fields: []sync.FieldDiff{{Field: "first"}}},
					{Class: sync.DiffChanged, Agent: "plain", Fields: []sync.FieldDiff{{Field: "second"}}},
				}, false)
			},
			skip:       1,
			lastValues: []string{"first", "second"},
		},
		{
			name: "parse diff field counts",
			print: func(w io.Writer) {
				renderParseDiffFieldCounts(w, map[string]int{wideName: 2, "plain": 1})
			},
			skip:       1,
			lastValues: []string{"2", "1"},
		},
		{
			name: "stats tool mix",
			print: func(w io.Writer) {
				printToolMix(w, &service.SessionStats{
					ToolMix: analyticsdb.StatsToolMix{ByCategory: map[string]int{wideName: 2, "plain": 1}, TotalCalls: 3},
				})
			},
			skip:       1,
			lastValues: []string{"2", "1"},
		},
		{
			name: "daily usage by model",
			print: func(w io.Writer) {
				require.NoError(t, printDailyTable(w, usagedb.DailyUsageResult{
					Daily: []usagedb.DailyUsageEntry{{
						Date: "2026-01-02",
						ModelBreakdowns: []usagedb.ModelBreakdown{
							{ModelName: wideName + wideName, Unpriced: true},
							{ModelName: "plain", Unpriced: true},
						},
					}},
				}, true))
			},
			skip:       3,
			lastValues: []string{"n/a", "n/a"},
		},
		{
			name: "friction patterns",
			print: func(w io.Writer) {
				require.NoError(t, printFrictionPatterns(w, &service.FrictionPatternPage{
					Patterns: []service.FrictionPatternView{
						{Title: "first", Issue: &service.FrictionIssueView{QualifiedID: wideName + "#1"}},
						{Title: "second"},
					},
				}))
			},
			lastValues: []string{"TITLE", "first", "second"},
		},
		{
			name: "friction findings",
			print: func(w io.Writer) {
				require.NoError(t, printFrictionFindings(w, &service.FrictionFindingPage{
					Findings: []service.FrictionFindingView{
						{SessionID: wideName, Title: "first"},
						{SessionID: "plain", Title: "second"},
					},
				}))
			},
			lastValues: []string{"TITLE", "first", "second"},
		},
		{
			name: "friction error groups",
			print: func(w io.Writer) {
				require.NoError(t, printFrictionGroups(w, []frictiondb.FrictionErrorGroup{
					{SessionID: wideName, Title: "first"},
					{SessionID: "plain", Title: "second"},
				}))
			},
			lastValues: []string{"ERROR", "first", "second"},
		},
		{
			name: "model mix",
			print: func(w io.Writer) {
				printModelMix(w, &service.SessionStats{
					ModelMix: analyticsdb.StatsModelMix{ByTokens: map[string]int64{wideName: 2, "plain": 1}},
				})
			},
			skip:       1,
			lastValues: []string{"2", "1"},
		},
		{
			name: "conversation counts",
			print: func(w io.Writer) {
				printCursorAttributionMetrics(w, &analyticsdb.CursorAttributionMetrics{
					ConversationCounts: []analyticsdb.CursorConversationCount{
						{Model: wideName, Mode: "agent", Count: 2},
						{Model: "plain", Mode: "agent", Count: 1},
					},
				})
			},
			skip:       8,
			lastValues: []string{"2", "1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			tc.print(&buf)
			lines := strings.Split(buf.String(), "\n")
			require.GreaterOrEqual(t, len(lines), tc.skip+len(tc.lastValues), buf.String())
			table := strings.Join(lines[tc.skip:tc.skip+len(tc.lastValues)], "\n")
			assertColumnAligned(t, table, tc.lastValues...)
		})
	}
}
