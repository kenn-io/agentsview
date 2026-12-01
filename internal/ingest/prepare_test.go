package ingest_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
)

func TestPrepareCandidatePairsToolResultsAndFiltersCarrier(t *testing.T) {
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentClaude,
		},
		Messages: []parser.ParsedMessage{
			{
				Ordinal: 2, Role: parser.RoleAssistant, Content: "checking",
				ToolCalls: []parser.ParsedToolCall{{
					ToolUseID: "call-1", ToolName: "Bash", Category: "Bash",
				}},
			},
			{
				Ordinal: 3, Role: parser.RoleUser,
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID: "call-1", ContentLength: 99,
					ContentRaw: `"command output"`,
				}},
			},
		},
	}

	candidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	require.Len(t, candidate.Messages, 1)
	require.Len(t, candidate.Messages[0].ToolCalls, 1)
	assert.Equal(t, 2, candidate.Messages[0].Ordinal,
		"filtering a result carrier must preserve parsed ordinals")
	assert.Equal(t, "command output",
		candidate.Messages[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len("command output"),
		candidate.Messages[0].ToolCalls[0].ResultContentLength)
	assert.Equal(t, 1, candidate.Session.MessageCount)
}

func TestToolSequencePairedImageResults(t *testing.T) {
	for _, tt := range []struct {
		raw    string
		ending signals.ToolSequenceEnding
	}{
		{`[{"type":"text","text":"[image]"},{"type":"text","text":"[image]"}]`, signals.ToolSequenceEndingUnknown},
		{`[{"type":"text","text":"[image]"},{"type":"text","text":"file contents"}]`, signals.ToolSequenceEndingRecovered},
	} {
		messages := []db.Message{
			{Ordinal: 1, ToolCalls: []db.ToolCall{{ToolUseID: "empty", ToolName: "Grep", Category: "Grep", ResultContent: "No matches found"}}},
			{Ordinal: 2, ToolCalls: []db.ToolCall{{ToolUseID: "images", ToolName: "Read", Category: "Read"}}},
			{ToolResults: []db.ToolResult{{ToolUseID: "images", ContentRaw: tt.raw}}},
		}
		require.NoError(t, ingest.PairToolResultsContext(t.Context(), messages, nil))
		got := signals.ExtractToolSequences(ingest.ExtractToolCallRows(messages), true)
		require.Len(t, got.Sequences, 1)
		assert.Equal(t, tt.ending, got.Sequences[0].Ending, tt.raw)
	}
}

func TestFinalizeClampsRowDerivedTokens(t *testing.T) {
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentVSCodeCopilot,
			TotalOutputTokens:    999_999_999,
			HasTotalOutputTokens: true,
		},
		UsageEvents: []parser.ParsedUsageEvent{{
			Source: "turn", Model: "model-1",
			InputTokens: -7, OutputTokens: 999_999_999,
		}},
	}
	candidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)

	prepared, err := ingest.Finalize(
		t.Context(), candidate, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	require.Len(t, prepared.UsageEvents, 1)
	assert.Zero(t, prepared.UsageEvents[0].InputTokens)
	assert.Equal(t, db.MaxPlausibleTokens,
		prepared.UsageEvents[0].OutputTokens)
	assert.Equal(t, db.MaxPlausibleTokens,
		prepared.Session.TotalOutputTokens,
		"row-derived total must follow the clamped row")
	assert.Equal(t, 2, prepared.Validation.TokensClamped)
}

func TestFinalizePreservesAuthoritativeSummaryTotals(t *testing.T) {
	const summaryTotal = 4_242_424
	const summaryPeak = 3_333_333
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentHermes,
			TotalOutputTokens:    summaryTotal,
			HasTotalOutputTokens: true,
			PeakContextTokens:    summaryPeak,
			HasPeakContextTokens: true,
		},
		UsageEvents: []parser.ParsedUsageEvent{{
			Source: "session", Model: "model-1",
			InputTokens: -11, OutputTokens: 17,
		}},
	}
	candidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)

	prepared, err := ingest.Finalize(
		t.Context(), candidate, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	require.Len(t, prepared.UsageEvents, 1)
	assert.Zero(t, prepared.UsageEvents[0].InputTokens)
	assert.Equal(t, 17, prepared.UsageEvents[0].OutputTokens)
	assert.Equal(t, summaryTotal, prepared.Session.TotalOutputTokens)
	assert.Equal(t, summaryPeak, prepared.Session.PeakContextTokens)
}

func TestRefreshFrictionUsesPreparedToolResults(t *testing.T) {
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{ID: "session-1", Agent: parser.AgentCodex},
		Messages: []parser.ParsedMessage{
			{
				Ordinal: 0, Role: parser.RoleAssistant,
				ToolCalls: []parser.ParsedToolCall{{
					ToolUseID: "call-1", ToolName: "exec_command", Category: "Bash",
				}},
			},
			{
				Ordinal: 1, Role: parser.RoleUser,
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID:  "call-1",
					ContentRaw: `"bash: python3: command not found"`,
				}},
			},
		},
	}
	candidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)

	prepared, err := ingest.Finalize(
		t.Context(), candidate, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	require.NoError(t, ingest.RefreshFriction(&prepared, ingest.ContentOptions{}))
	assert.Equal(t, 1, prepared.Session.FrictionCount)
	assert.Equal(t, friction.RulesVersion, prepared.Session.FrictionRulesVersion)
	assert.NotEmpty(t, prepared.Session.FrictionHash)
}

func TestFinalizeKeepsUsageWithoutMessagesAndStampsFinalID(t *testing.T) {
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{
			ID: "native-id", Agent: parser.AgentHermes,
			CountsAuthoritative: true,
		},
		UsageEvents: []parser.ParsedUsageEvent{{
			SessionID: "native-id", Source: "session", Model: "model-1",
			OutputTokens: 23,
		}},
	}
	candidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	candidate.Session.ID = "tenant~native-id"

	prepared, err := ingest.Finalize(
		t.Context(), candidate, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Empty(t, prepared.Messages)
	require.Len(t, prepared.UsageEvents, 1)
	assert.Equal(t, "tenant~native-id", prepared.UsageEvents[0].SessionID)
	assert.Equal(t, 23, prepared.UsageEvents[0].OutputTokens)
}

func TestFinalizeProjectsStoredContentBeforeSecretFindings(t *testing.T) {
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentClaude,
		},
		Messages: []parser.ParsedMessage{{
			Ordinal: 0, Role: parser.RoleAssistant, Content: "checking",
			Timestamp: time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC),
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "call-1", ToolName: "Bash", Category: "Bash",
				InputJSON: `{"token":"AKIA7QHWN2DKR4FYPLJM"}`,
			}},
		}},
	}

	fullCandidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	full, err := ingest.Finalize(
		t.Context(), fullCandidate, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	require.NotEmpty(t, full.Findings,
		"the full-content control must prove the fixture is detectable")

	projectedCandidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	projected, err := ingest.Finalize(
		t.Context(), projectedCandidate, ingest.ContentOptions{
			ArchiveContent: config.ArchiveContentTranscripts,
		})
	require.NoError(t, err)
	require.Len(t, projected.Messages, 1)
	require.Len(t, projected.Messages[0].ToolCalls, 1)
	assert.Empty(t, projected.Messages[0].ToolCalls[0].InputJSON)
	assert.Empty(t, projected.Findings,
		"findings must describe only content retained by storage policy")
}

func TestFinalizeTranscriptsDoesNotCountDistinctCallsAsRetries(t *testing.T) {
	commands := []string{"ls -la", "cat README.md", "go test ./..."}
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{ID: "session-1", Agent: parser.AgentClaude},
	}
	for i, command := range commands {
		parsed.Messages = append(parsed.Messages, parser.ParsedMessage{
			Ordinal: i, Role: parser.RoleAssistant,
			Timestamp: time.Date(2026, 11, 5, 10, 0, i, 0, time.UTC),
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: fmt.Sprintf("call-%d", i),
				ToolName:  "Bash", Category: "Bash",
				InputJSON: fmt.Sprintf(`{"command":%q}`, command),
			}},
		})
	}

	finalize := func(policy config.ArchiveContent) db.SessionSignalUpdate {
		t.Helper()
		candidate, err := ingest.PrepareCandidate(
			t.Context(), parsed, ingest.ContentOptions{},
		)
		require.NoError(t, err)
		prepared, err := ingest.Finalize(t.Context(), candidate,
			ingest.ContentOptions{ArchiveContent: policy})
		require.NoError(t, err)
		return prepared.Signals
	}
	full := finalize(config.ArchiveContentFull)
	transcripts := finalize(config.ArchiveContentTranscripts)

	assert.Zero(t, full.ToolRetryCount)
	assert.Zero(t, transcripts.ToolRetryCount,
		"calls sharing only a tool name are not retries")
	require.NotNil(t, full.HealthScore)
	require.NotNil(t, transcripts.HealthScore)
	assert.Equal(t, *full.HealthScore, *transcripts.HealthScore)
}

// A result the parser read as text is stored as that text. Decoding it as
// JSON would turn this output into "savedoutput".
func TestPrepareCandidateStoresToolResultReadAsText(t *testing.T) {
	const output = `[{"type":"text","text":"saved"},{"type":"text","text":"output"}]`
	parsed := parser.ParseResult{
		Session: parser.ParsedSession{ID: "session-1", Agent: parser.AgentClaude},
		Messages: []parser.ParsedMessage{
			{
				Ordinal: 2, Role: parser.RoleAssistant, Content: "checking",
				ToolCalls: []parser.ParsedToolCall{{
					ToolUseID: "call-1", ToolName: "Bash", Category: "Bash",
				}},
			},
			{
				Ordinal: 3, Role: parser.RoleUser,
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID: "call-1", Source: "tool_result",
					ContentLength: len(output), ContentText: output,
				}},
			},
		},
	}

	candidate, err := ingest.PrepareCandidate(
		t.Context(), parsed, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	require.Len(t, candidate.Messages, 1)
	require.Len(t, candidate.Messages[0].ToolCalls, 1)
	call := candidate.Messages[0].ToolCalls[0]
	assert.Equal(t, output, call.ResultContent)
	assert.Equal(t, len(output), call.ResultContentLength)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, output, call.ResultEvents[0].Content)
}

func TestConvertSessionStartCwdAgents(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
		want  string
	}{
		{parser.AgentClaude, "/first"},
		{parser.AgentCodex, "/first"},
		{parser.AgentCowork, ""},
		{parser.AgentQoder, ""},
		{parser.AgentIcodemate, ""},
		{parser.AgentTraeX, ""},
		{parser.AgentAugureCode, ""},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			session, err := ingest.ConvertSessionContext(t.Context(), parser.ParsedSession{Agent: tc.agent, StartCwd: "/first", StartCwdSeen: true}, nil)
			require.NoError(t, err)
			if tc.want == "" {
				assert.Nil(t, session.StartCwd)
			} else {
				require.NotNil(t, session.StartCwd)
				assert.Equal(t, tc.want, *session.StartCwd)
			}
		})
	}
}
