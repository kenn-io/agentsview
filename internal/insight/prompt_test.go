package insight

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
)

func TestBuildPrompt(t *testing.T) {
	tests := []struct {
		name         string
		req          GenerateRequest
		seed         func(t *testing.T, d *archivedb.DB)
		wantContains []string
		wantNot      []string
		checkPrompt  func(t *testing.T, prompt string)
	}{
		{
			name: "with sessions",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
			},
			seed: func(t *testing.T, d *archivedb.DB) {
				t.Helper()

				dbtest.SeedSession(t, d, "s1", "my-app", func(s *db.Session) {
					s.MessageCount = 5
					s.StartedAt = new("2025-01-15T10:00:00Z")
					s.EndedAt = new("2025-01-15T11:00:00Z")
					s.FirstMessage = new("Fix the login bug")
				})
				dbtest.SeedSession(t, d, "s2", "other-app", func(s *db.Session) {
					s.MessageCount = 3
					s.StartedAt = new("2025-01-15T14:00:00Z")
					s.EndedAt = new("2025-01-15T15:00:00Z")
					s.FirstMessage = new("Add tests")
				})
			},
			wantContains: []string{
				"summarizing a day",
				"Date: 2025-01-15",
				"s1",
				"my-app",
				"Fix the login bug",
				"s2",
				"other-app",
				"Add tests",
			},
		},
		{
			name: "project filter",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
				Project:  "my-app",
			},
			seed: func(t *testing.T, d *archivedb.DB) {
				t.Helper()

				dbtest.SeedSession(t, d, "s1", "my-app", func(s *db.Session) {
					s.MessageCount = 5
					s.StartedAt = new("2025-01-15T10:00:00Z")
					s.EndedAt = new("2025-01-15T11:00:00Z")
				})
				dbtest.SeedSession(t, d, "s2", "other-app", func(s *db.Session) {
					s.MessageCount = 3
					s.StartedAt = new("2025-01-15T14:00:00Z")
					s.EndedAt = new("2025-01-15T15:00:00Z")
				})
			},
			wantContains: []string{"Project: my-app"},
			wantNot:      []string{"other-app"},
		},
		{
			name: "user prompt",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
				Prompt:   "Focus on security improvements",
			},
			wantContains: []string{
				"User Query",
				"Prioritize addressing",
				"Focus on security improvements",
			},
		},
		{
			name: "agent analysis",
			req: GenerateRequest{
				Type:     "agent_analysis",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
			},
			wantContains: []string{"analyzing AI agent"},
		},
		{
			name: "single session analysis",
			req: GenerateRequest{
				Type:      "agent_analysis",
				DateFrom:  "2025-01-15",
				DateTo:    "2025-01-15",
				SessionID: "s1",
			},
			seed: func(t *testing.T, d *archivedb.DB) {
				t.Helper()

				dbtest.SeedSession(t, d, "s1", "my-app", func(s *db.Session) {
					s.Agent = "claude"
					s.MessageCount = 2
					s.StartedAt = new("2025-01-15T10:00:00Z")
					s.EndedAt = new("2025-01-15T10:10:00Z")
				})
				dbtest.SeedMessages(t, d,
					db.Message{
						SessionID: "s1",
						Ordinal:   1,
						Role:      "user",
						Content:   "Review the flaky test setup",
						Timestamp: "2025-01-15T10:00:01Z",
					},
					db.Message{
						SessionID: "s1",
						Ordinal:   2,
						Role:      "assistant",
						Content:   "I found two retry loops in the test harness",
						Timestamp: "2025-01-15T10:00:10Z",
					},
				)
			},
			wantContains: []string{
				"## Session: s1",
				"Review the flaky test setup",
				"retry loops",
			},
			wantNot: []string{"## Sessions"},
		},
		{
			name: "truncation",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
			},
			seed: func(t *testing.T, d *archivedb.DB) {
				t.Helper()

				for i := range 55 {
					dbtest.SeedSession(
						t, d,
						fmt.Sprintf("s%d", i), "my-app",
						func(s *db.Session) {
							s.MessageCount = 1
							s.StartedAt = new("2025-01-15T10:00:00Z")
							s.EndedAt = new(fmt.Sprintf("2025-01-15T11:%02d:00Z", i))
						},
					)
				}
			},
			wantContains: []string{"omitted"},
			checkPrompt: func(t *testing.T, prompt string) {
				t.Helper()

				count := strings.Count(prompt, "### Session")
				assert.Equal(t, 50, count, "got %d sessions in prompt, want 50", count)
			},
		},
		{
			name: "date range",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-13",
				DateTo:   "2025-01-17",
				Timezone: "Asia/Tokyo",
			},
			seed: func(t *testing.T, d *archivedb.DB) {
				t.Helper()

				dbtest.SeedSession(t, d, "s1", "my-app", func(s *db.Session) {
					s.MessageCount = 3
					s.StartedAt = new("2025-01-13T10:00:00Z")
				})
				dbtest.SeedSession(t, d, "s2", "my-app", func(s *db.Session) {
					s.MessageCount = 2
					s.StartedAt = new("2025-01-17T14:00:00Z")
				})
			},
			wantContains: []string{"## Date Range: 2025-01-13 to 2025-01-17\n\nDates are in the Asia/Tokyo timezone. Session timestamps are in UTC.\n"},
			wantNot:      []string{"Date: 2025"},
		},
		{
			name: "multi-day summary before sessions",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-13",
				DateTo:   "2025-01-17",
				Summary: &RangeSummary{
					Sessions:    4,
					PeakAgents:  2,
					TopProjects: []KeyMinutes{{Key: "my-app", AgentMinutes: 90}},
				},
			},
			wantContains: []string{"## Range Summary", "Peak concurrency: 2"},
			checkPrompt: func(t *testing.T, prompt string) {
				t.Helper()

				header := strings.Index(prompt, "## Date Range")
				summary := strings.Index(prompt, "## Range Summary")
				sessions := strings.Index(prompt, "## Sessions")
				require.Positive(t, summary, "summary block present")
				assert.Less(t, header, summary, "summary after date-range header")
				assert.Less(t, summary, sessions, "summary before sessions block")
			},
		},
		{
			name: "single day omits summary block",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
			},
			wantNot: []string{"## Range Summary"},
		},
		{
			name: "date range no sessions",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-13",
				DateTo:   "2025-01-17",
			},
			wantContains: []string{"date range"},
		},
		{
			name: "no sessions",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
			},
			wantContains: []string{"No sessions found"},
		},
		{
			name: "excludes automated sessions",
			req: GenerateRequest{
				Type:     "daily_activity",
				DateFrom: "2025-01-15",
				DateTo:   "2025-01-15",
			},
			seed: func(t *testing.T, d *archivedb.DB) {
				t.Helper()

				// A normal user session.
				dbtest.SeedSession(t, d, "user-session", "my-app", func(s *db.Session) {
					s.MessageCount = 5
					s.UserMessageCount = 2
					s.StartedAt = new("2025-01-15T10:00:00Z")
					s.EndedAt = new("2025-01-15T11:00:00Z")
					s.FirstMessage = new("Fix the login bug")
				})
				// An automated session: roborev review, single-turn,
				// is_automated must be true.
				dbtest.SeedSession(t, d, "auto-session", "my-app", func(s *db.Session) {
					s.MessageCount = 2
					s.UserMessageCount = 1
					s.StartedAt = new("2025-01-15T12:00:00Z")
					s.EndedAt = new("2025-01-15T12:05:00Z")
					s.FirstMessage = new(
						"You are a code reviewer. Review the diff.",
					)
					s.IsAutomated = true
				})
			},
			wantContains: []string{"user-session", "Fix the login bug"},
			wantNot:      []string{"auto-session", "code reviewer"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			ctx := t.Context()

			if tt.seed != nil {
				tt.seed(t, d)
			}

			prompt, err := BuildPrompt(ctx, d, tt.req)
			require.NoError(t, err)

			for _, want := range tt.wantContains {
				assert.Contains(t, prompt, want)
			}
			for _, notWant := range tt.wantNot {
				assert.NotContains(t, prompt, notWant)
			}
			if tt.checkPrompt != nil {
				tt.checkPrompt(t, prompt)
			}
		})
	}
}

func TestCannedInsightValidation(t *testing.T) {
	payload := CannedAggregatePayload{
		Kind:     CannedPromptMaturityReview,
		DateFrom: "2025-01-15",
		DateTo:   "2025-01-15",
		EvidenceRefs: []CannedEvidenceRef{
			{ID: "signals:score_distribution", Description: "scores"},
		},
	}
	valid := `{
		"schema_version":"llm_insight.v1",
		"kind":"prompt_maturity_review",
		"summary":"Tighten prompt starts.",
		"confidence":"medium",
		"recommendations":[{
			"title":"Add acceptance criteria",
			"rationale":"The score distribution supports reviewing prompt starts.",
			"actions":["Add a done definition"],
			"evidence_refs":["signals:score_distribution"],
			"impact":"medium",
			"effort":"low"
		}],
		"risks":[],
		"evidence_refs":["signals:score_distribution"]
	}`

	env, err := ParseCannedEnvelope(valid)
	if err != nil {
		require.NoError(t, err, "ParseCannedEnvelope")
	}
	if err := ValidateCannedEnvelope(env, payload); err != nil {
		require.NoError(t, err, "ValidateCannedEnvelope")
	}

	bad := strings.Replace(
		valid,
		`"signals:score_distribution"`,
		`"signals:not_real"`,
		1,
	)
	env, err = ParseCannedEnvelope(bad)
	if err != nil {
		require.NoError(t, err, "Parse bad envelope")
	}
	if err := ValidateCannedEnvelope(env, payload); err == nil {
		require.Fail(t, "expected validation error for unknown evidence ref")
	}
}

func TestBuildCannedPromptIncludesBoundaries(t *testing.T) {
	payload := CannedAggregatePayload{
		Kind:     CannedToolReliabilityReview,
		DateFrom: "2025-01-15",
		DateTo:   "2025-01-16",
		Focus:    "Emphasize repeated shell failures.",
		EvidenceRefs: []CannedEvidenceRef{
			{ID: "signals:tool_health", Description: "tool health"},
		},
	}
	hash, err := CannedAggregateHash(payload)
	if err != nil {
		require.NoError(t, err, "CannedAggregateHash")
	}
	prompt, err := BuildCannedPrompt(payload, hash)
	if err != nil {
		require.NoError(t, err, "BuildCannedPrompt")
	}
	for _, want := range []string{
		"Output JSON only",
		"Do not recalculate, override",
		"tool_reliability_review",
		"User focus",
		"Emphasize repeated shell failures.",
		"Copy evidence_ref IDs exactly",
		"- signals:tool_health",
		hash,
		"Aggregate payload JSON",
	} {
		if !strings.Contains(prompt, want) {
			require.Failf(t, "prompt missing", "%q: %s", want, prompt)
		}
	}
}

func TestBuildCannedPromptContextSetupPressureUnavailable(t *testing.T) {
	payload := CannedAggregatePayload{
		Kind:     CannedContextSetupReview,
		DateFrom: "2025-01-15",
		DateTo:   "2025-01-16",
		Signals: analyticsdb.SignalsAnalyticsResponse{
			ContextHealth: analyticsdb.SignalsContextHealth{
				SessionsWithContextData:   0,
				AvgContextPressure:        nil,
				SessionsWithCompaction:    5,
				MidTaskCompactionCount:    2,
				SessionsWithMidTaskCompac: 2,
			},
			QualityHealth: analyticsdb.SignalsQualityHealth{
				ComputedSessions: 10,
				Totals: analyticsdb.QualitySignalTotals{
					NoCodeContextCount: 3,
				},
				SessionsWithSignal: analyticsdb.QualitySignalTotals{
					NoCodeContextCount: 3,
				},
			},
		},
		EvidenceRefs: []CannedEvidenceRef{
			{ID: "signals:context_health", Description: "context health"},
			{ID: "signals:quality_health", Description: "quality health"},
		},
	}
	hash, err := CannedAggregateHash(payload)
	if err != nil {
		require.NoError(t, err, "CannedAggregateHash")
	}
	prompt, err := BuildCannedPrompt(payload, hash)
	if err != nil {
		require.NoError(t, err, "BuildCannedPrompt")
	}
	for _, want := range []string{
		"Context setup template rules",
		"Context pressure coverage is zero or unavailable",
		"do not make pressure-related recommendations or risks",
		"Do not use missing context pressure telemetry as the main recommendation",
		"Prefer compactions, mid-task compactions, missing code context",
	} {
		if !strings.Contains(prompt, want) {
			require.Failf(t, "prompt missing", "%q: %s", want, prompt)
		}
	}
}

func TestBuildCannedCoachSummaryUsesCoachInsightFamilies(t *testing.T) {
	releasePrompt := "Generate release notes for the current build and verify changelog links"
	sessions := []db.Session{
		{
			ID:               "s1",
			Project:          "app",
			FirstMessage:     &releasePrompt,
			UserMessageCount: 3,
			HasToolCalls:     true,
		},
		{
			ID:               "s2",
			Project:          "app",
			FirstMessage:     &releasePrompt,
			UserMessageCount: 3,
			HasToolCalls:     true,
		},
		{
			ID:               "s3",
			Project:          "app",
			FirstMessage:     &releasePrompt,
			UserMessageCount: 3,
			HasToolCalls:     true,
		},
		{
			ID:               "s4",
			Project:          "api",
			FirstMessage:     new("Plan the auth migration with acceptance criteria and tests"),
			UserMessageCount: 4,
			HasContextData:   true,
		},
	}

	summary := BuildCannedCoachSummary(sessions)

	if summary.Source == "" || summary.SessionCount != len(sessions) {
		require.Failf(t, "unexpected summary header", "%+v", summary)
	}
	if summary.IntentDistribution["Planning"] == 0 ||
		summary.IntentDistribution["Implementation"] == 0 {
		require.Failf(t, "missing Coach intent buckets", "%+v", summary.IntentDistribution)
	}
	if summary.SpecDriven.Count == 0 || summary.SpecDriven.Rate <= 0 {
		require.Failf(t, "missing spec-driven summary", "%+v", summary.SpecDriven)
	}
	if summary.PromptMaturity.Score == 0 ||
		summary.PromptMaturity.Dimensions["verification_steps"] == 0 {
		require.Failf(t, "missing prompt maturity summary", "%+v", summary.PromptMaturity)
	}
	if len(summary.WorkflowClusters) != 1 {
		require.Failf(t, "WorkflowClusters length mismatch", "got %d, want 1: %+v",
			len(summary.WorkflowClusters), summary.WorkflowClusters)
	}
	cluster := summary.WorkflowClusters[0]
	if cluster.Occurrences != 3 || cluster.Sessions != 3 ||
		!strings.Contains(cluster.Label, "Generate release notes") {
		require.Failf(t, "unexpected workflow cluster", "%+v", cluster)
	}
}

func TestBuildCannedCoachSummaryStableWorkflowClusterIDs(t *testing.T) {
	alpha := "Generate release notes for the current build and verify changelog links"
	beta := "Review migration plan against acceptance criteria and verify rollback"
	sessions := []db.Session{
		{ID: "a1", Project: "app", FirstMessage: &alpha, UserMessageCount: 3},
		{ID: "b1", Project: "api", FirstMessage: &beta, UserMessageCount: 3},
		{ID: "a2", Project: "app", FirstMessage: &alpha, UserMessageCount: 3},
		{ID: "b2", Project: "api", FirstMessage: &beta, UserMessageCount: 3},
		{ID: "a3", Project: "app", FirstMessage: &alpha, UserMessageCount: 3},
		{ID: "b3", Project: "api", FirstMessage: &beta, UserMessageCount: 3},
	}
	reversed := append([]db.Session(nil), sessions...)
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}

	first := BuildCannedCoachSummary(sessions).WorkflowClusters
	second := BuildCannedCoachSummary(reversed).WorkflowClusters

	if len(first) != len(second) || len(first) != 2 {
		require.Failf(t, "cluster counts differ", "first=%+v second=%+v", first, second)
	}
	for i := range first {
		if first[i].ID == "" || first[i].ID != second[i].ID ||
			first[i].Label != second[i].Label {
			require.Failf(t, "cluster not stable", "%d: first=%+v second=%+v",
				i, first[i], second[i])
		}
	}
}

func TestCannedEvidenceRefsIncludesCoachSummary(t *testing.T) {
	coach := &CannedCoachSummary{
		SessionCount: 3,
		WorkflowClusters: []CannedCoachWorkflowCluster{
			{ID: "coach-workflow-0", Label: "Generate release notes"},
		},
	}

	refs := CannedEvidenceRefs(analyticsdb.SignalsAnalyticsResponse{}, nil, coach)
	var ids []string
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	joined := strings.Join(ids, ",")
	for _, want := range []string{
		"coach:intent_distribution",
		"coach:prompt_maturity",
		"coach:spec_driven",
		"coach:workflow_clusters",
	} {
		if !strings.Contains(joined, want) {
			require.Failf(t, "refs missing", "%s: %v", want, ids)
		}
	}
}

func TestCannedEvidenceRefsIncludesUsageModelBreakdown(t *testing.T) {
	usage := &CannedUsageSummary{
		InputTokens:  150,
		OutputTokens: 30,
		TotalCost:    money.MustParseDollars("0.04"),
		ModelBreakdowns: []CannedModelBreakdown{{
			ModelName:   "claude-opus-4-7",
			InputTokens: 100,
			Cost:        money.MustParseDollars("0.03"),
		}},
	}

	refs := CannedEvidenceRefs(
		analyticsdb.SignalsAnalyticsResponse{}, usage, nil,
	)
	var ids []string
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	joined := strings.Join(ids, ",")
	for _, want := range []string{
		"usage:totals",
		"usage:model_breakdown",
	} {
		if !strings.Contains(joined, want) {
			require.Failf(t, "refs missing", "%s: %v", want, ids)
		}
	}
}

func seedSessionAnalysisGoldenSession(t *testing.T, d *archivedb.DB) {
	t.Helper()
	dbtest.SeedSession(t, d, "golden", "golden-app", func(s *db.Session) {
		s.Agent = "claude"
		s.MessageCount = 4
		s.StartedAt = new("2025-01-15T10:00:00Z")
		s.EndedAt = new("2025-01-15T10:10:00Z")
	})
	result := strings.Repeat("line of build output\n", 2000)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "golden", []db.Message{
		{SessionID: "golden", Ordinal: 0, Role: "user", Content: "system reminder", IsSystem: true},
		{SessionID: "golden", Ordinal: 1, Role: "user", Content: strings.Repeat("测试", 450), Timestamp: "2025-01-15T10:00:01Z"},
		{
			SessionID: "golden", Ordinal: 2, Role: "assistant", Content: "Running the build",
			Timestamp: "2025-01-15T10:00:02Z", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "bash-1",
				InputJSON: `{"command":"make build"}`, ResultContent: result,
				ResultContentLength: len(result),
			}},
		},
		{SessionID: "golden", Ordinal: 3, Role: "assistant", Content: "Build finished", Timestamp: "2025-01-15T10:00:03Z"},
	}))
}

func TestBuildPrompt_SessionAnalysisUnchanged(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedSessionAnalysisGoldenSession(t, d)
	prompt, err := BuildPrompt(t.Context(), d, GenerateRequest{
		Type: "agent_analysis", SessionID: "golden", Prompt: "Focus on build time",
	})
	require.NoError(t, err)
	golden := "testdata/session_analysis_prompt.golden"
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(golden, []byte(prompt), 0o644))
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err)
	assert.Equal(t, strings.ReplaceAll(string(want), "\r\n", "\n"), prompt)
}

func TestBuildPrompt_OpenSessionOmitsDuration(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "duration", "my-app", func(s *db.Session) {
		s.StartedAt = new("2026-04-26T10:00:00Z")
		s.EndedAt = nil
		s.MessageCount = 1
	})
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "duration", []db.Message{
		{
			SessionID: "duration", Ordinal: 0, Role: "assistant", Content: "Reading the file",
			Timestamp: "2026-04-26T10:00:01Z", HasToolUse: true,
			ToolCalls: []db.ToolCall{{ToolName: "Read", Category: "Read", ToolUseID: "r1", InputJSON: `{}`, ResultContent: "content", ResultContentLength: 7}},
		},
	}))
	prompt, err := BuildPrompt(t.Context(), d, GenerateRequest{Type: "agent_analysis", SessionID: "duration"})
	require.NoError(t, err)
	assert.Contains(t, prompt, "- Tool calls: 1\n")
	assert.NotContains(t, prompt, "- Duration:")
}

func TestBuildPrompt_RefusesPromptOverAgentLimit(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedSessionAnalysisGoldenSession(t, d)
	req := GenerateRequest{Type: "agent_analysis", SessionID: "golden"}
	prompt, err := BuildPrompt(t.Context(), d, req)
	require.NoError(t, err)

	req.MaxPromptBytes = promptArgSize(prompt)
	_, err = BuildPrompt(t.Context(), d, req)
	require.NoError(t, err)

	req.MaxPromptBytes--
	_, err = BuildPrompt(t.Context(), d, req)
	require.ErrorIs(t, err, ErrPromptTooLarge)
}
