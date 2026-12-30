package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync/parsediff"
	"go.kenn.io/agentsview/internal/vector"
)

func TestProjectsTableAlignsWideNames(t *testing.T) {
	out := clitest.CaptureStdout(t, func() {
		query.WriteProjects([]listingdb.ProjectInfo{
			{Name: clitest.WideName, SessionCount: 7},
			{Name: "plain", SessionCount: 8},
		}, false)
	})
	clitest.AssertColumnAligned(t, out, "SESSIONS", "7", "8")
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
				writeSummary(w, []db.Session{{Project: clitest.WideName}, {Project: "plain"}, {Project: "plain"}}, nil)
			},
			skip:       3,
			lastValues: []string{"2", "1"},
		},
		{
			name: "secrets",
			print: func(w io.Writer) {
				require.NoError(t, query.PrintSecretFindingsHuman(w, &service.SecretFindingList{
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
				require.NoError(t, query.PrintSessionListHuman(w, &service.SessionList{
					Sessions: []db.Session{
						{ID: "s1", Project: clitest.WideName, Cwd: "/first"},
						{ID: "s2", Project: "plain", Cwd: "/second"},
					},
				}, clitest.RenderNow, "/home/u"))
			},
			lastValues: []string{"CWD", "/first", "/second"},
		},
		{
			name: "tool calls",
			print: func(w io.Writer) {
				require.NoError(t, query.PrintToolCallsHuman(w, &service.ToolCallList{
					ToolCalls: []service.ToolCall{
						{ToolName: clitest.WideName, Category: "Other"},
						{ToolName: "Read", Category: "Read"},
					},
				}))
			},
			lastValues: []string{"CATEGORY", "Other", "Read"},
		},
		{
			name: "health list",
			print: func(w io.Writer) {
				query.PrintHealthList(w, []db.Session{{ID: "s1", Project: clitest.WideName}, {ID: "s2", Project: "plain"}})
			},
			lastValues: []string{"ID", "--", "s1", "s2"},
		},
		{
			name: "insight list",
			print: func(w io.Writer) {
				require.NoError(t, printInsightList(w, []annotationdb.Insight{
					{ID: 1, Project: new(clitest.WideName), CreatedAt: "first"},
					{ID: 2, Project: new("plain"), CreatedAt: "second"},
				}))
			},
			lastValues: []string{"CREATED", "first", "second"},
		},
		{
			name: "PostgreSQL vector generations",
			print: func(w io.Writer) {
				printPGVectorGenerations(w, []postgres.VectorGenerationRow{{Model: clitest.WideName}, {Model: "plain"}})
			},
			lastValues: []string{"CREATED", "0001", "0001"},
		},
		{
			name: "embedding generations",
			print: func(w io.Writer) {
				vectors.PrintGenerationsTable(w, []vector.GenerationInfo{
					{Model: clitest.WideName, Fingerprint: "first"},
					{Model: "plain", Fingerprint: "second"},
				})
			},
			lastValues: []string{"FINGERPRINT", "first", "second"},
		},
		{
			name: "activity by project",
			print: func(w io.Writer) {
				query.PrintKeyMinutes(w, "By project", []activity.KeyMinutes{
					{Key: clitest.WideName, AgentMinutes: 2},
					{Key: "plain", AgentMinutes: 1},
				})
			},
			skip:       1,
			lastValues: []string{"2.0 min", "1.0 min"},
		},
		{
			name: "activity by branch",
			print: func(w io.Writer) {
				query.PrintBranchKeyMinutes(w, "By branch", []activity.BranchKeyMinutes{
					{Project: clitest.WideName, Branch: "main", AgentMinutes: 2},
					{Project: "plain", Branch: "main", AgentMinutes: 1},
				})
			},
			skip:       1,
			lastValues: []string{"2.0 min", "1.0 min"},
		},
		{
			name: "activity sessions",
			print: func(w io.Writer) {
				query.PrintActivitySessions(w, []activity.SessionRow{{Title: clitest.WideName}, {Title: "plain"}})
			},
			skip:       1,
			lastValues: []string{"COST", "$0.00", "$0.00"},
		},
		{
			name: "parse diff changed",
			print: func(w io.Writer) {
				renderParseDiffChanged(w, []parsediff.SessionDiff{
					{Class: parsediff.DiffChanged, Agent: clitest.WideName, Fields: []parsediff.FieldDiff{{Field: "first"}}},
					{Class: parsediff.DiffChanged, Agent: "plain", Fields: []parsediff.FieldDiff{{Field: "second"}}},
				}, false)
			},
			skip:       1,
			lastValues: []string{"first", "second"},
		},
		{
			name: "parse diff field counts",
			print: func(w io.Writer) {
				renderParseDiffFieldCounts(w, map[string]int{clitest.WideName: 2, "plain": 1})
			},
			skip:       1,
			lastValues: []string{"2", "1"},
		},
		{
			name: "stats tool mix",
			print: func(w io.Writer) {
				query.PrintToolMix(w, &service.SessionStats{
					ToolMix: analyticsdb.StatsToolMix{ByCategory: map[string]int{clitest.WideName: 2, "plain": 1}, TotalCalls: 3},
				})
			},
			skip:       1,
			lastValues: []string{"2", "1"},
		},
		{
			name: "daily usage by model",
			print: func(w io.Writer) {
				require.NoError(t, query.PrintDailyTable(w, usagedb.DailyUsageResult{
					Daily: []usagedb.DailyUsageEntry{{
						Date: "2026-01-02",
						ModelBreakdowns: []usagedb.ModelBreakdown{
							{ModelName: clitest.WideName + clitest.WideName, Unpriced: true},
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
						{Title: "first", Issue: &service.FrictionIssueView{QualifiedID: clitest.WideName + "#1"}},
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
						{SessionID: clitest.WideName, Title: "first"},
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
					{SessionID: clitest.WideName, Title: "first"},
					{SessionID: "plain", Title: "second"},
				}))
			},
			lastValues: []string{"ERROR", "first", "second"},
		},
		{
			name: "model mix",
			print: func(w io.Writer) {
				query.PrintModelMix(w, &service.SessionStats{
					ModelMix: analyticsdb.StatsModelMix{ByTokens: map[string]int64{clitest.WideName: 2, "plain": 1}},
				})
			},
			skip:       1,
			lastValues: []string{"2", "1"},
		},
		{
			name: "conversation counts",
			print: func(w io.Writer) {
				query.PrintCursorAttributionMetrics(w, &analyticsdb.CursorAttributionMetrics{
					ConversationCounts: []analyticsdb.CursorConversationCount{
						{Model: clitest.WideName, Mode: "agent", Count: 2},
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
			clitest.AssertColumnAligned(t, table, tc.lastValues...)
		})
	}
}
