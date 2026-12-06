package ingest_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func openClawSQLiteCandidate(
	messages []db.Message,
	parsedMessages []parser.ParsedMessage,
	stripped []parser.OpenClawStrippedMessage,
) ingest.Candidate {
	return ingest.Candidate{
		Session: db.Session{
			ID:    "openclaw:main:s1",
			Agent: string(parser.AgentOpenClaw),
		},
		Messages: messages,
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:                       "openclaw:main:s1",
				Agent:                    parser.AgentOpenClaw,
				File:                     parser.FileInfo{Path: "/synthetic/main/agent/openclaw-agent.sqlite#main:s1"},
				OpenClawStrippedMessages: stripped,
			},
			Messages: parsedMessages,
		},
	}
}

func TestReconcileProviderHistoryOpenClawAmbiguousSameTimestampPreserves(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC)
	tsStr := timeutil.Format(ts)

	tests := []struct {
		name           string
		stored         []db.Message
		parsed         []db.Message
		stripped       []parser.OpenClawStrippedMessage
		wantAction     ingest.HistoryAction
		wantContents   []string
		wantFirstSaved string
	}{
		{
			name: "omitted earlier placeholder plus edited later reply preserves archive",
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "earlier archived reply", ContentLength: len("earlier archived reply")},
				{Ordinal: 1, Role: "assistant", Timestamp: tsStr, Content: "later original reply", ContentLength: len("later original reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "later edited reply", ContentLength: len("later edited reply")},
			},
			stripped: []parser.OpenClawStrippedMessage{
				{EmittedOrdinal: -1, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: ts},
			},
			wantAction:   ingest.HistoryPreserve,
			wantContents: []string{"earlier archived reply", "later original reply"},
		},
		{
			name: "usage-only earlier placeholder plus edited later reply preserves archive",
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "earlier archived reply", ContentLength: len("earlier archived reply")},
				{Ordinal: 1, Role: "assistant", Timestamp: tsStr, Content: "later original reply", ContentLength: len("later original reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "", IsSystem: true, OutputTokens: 10, HasOutputTokens: true},
				{Ordinal: 1, Role: "assistant", Timestamp: tsStr, Content: "later edited reply", ContentLength: len("later edited reply")},
			},
			stripped: []parser.OpenClawStrippedMessage{
				{EmittedOrdinal: 0, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: ts},
			},
			wantAction:   ingest.HistoryPreserve,
			wantContents: []string{"earlier archived reply", "later original reply"},
		},
		{
			name: "empty stored row plus content row at same timestamp with edited later preserves archive",
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "", IsSystem: true},
				{Ordinal: 1, Role: "assistant", Timestamp: tsStr, Content: "later original reply", ContentLength: len("later original reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "", IsSystem: true},
				{Ordinal: 1, Role: "assistant", Timestamp: tsStr, Content: "later edited reply", ContentLength: len("later edited reply")},
			},
			stripped: []parser.OpenClawStrippedMessage{
				{EmittedOrdinal: 0, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: ts},
			},
			wantAction:   ingest.HistoryPreserve,
			wantContents: []string{"", "later original reply"},
		},
		{
			name: "stable SourceUUID disambiguates same-timestamp edit and restores earlier row",
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, SourceUUID: "evt-1", Content: "earlier archived reply", ContentLength: len("earlier archived reply")},
				{Ordinal: 1, Role: "assistant", Timestamp: tsStr, SourceUUID: "evt-2", Content: "later original reply", ContentLength: len("later original reply")},
			},
			parsed: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, SourceUUID: "evt-2", Content: "later edited reply", ContentLength: len("later edited reply")},
			},
			stripped: []parser.OpenClawStrippedMessage{
				{EmittedOrdinal: -1, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: ts},
			},
			wantAction:   ingest.HistoryMerge,
			wantContents: []string{"earlier archived reply", "later edited reply"},
		},
		{
			name: "stable ToolUseID disambiguates same-timestamp edit and restores earlier row",
			stored: []db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tsStr, Content: "earlier archived reply", ContentLength: len("earlier archived reply")},
				{
					Ordinal: 1, Role: "assistant", Timestamp: tsStr,
					Content: "later original reply", ContentLength: len("later original reply"),
					ToolCalls: []db.ToolCall{{ToolUseID: "call_2", ToolName: "bash", Category: "Bash"}},
				},
			},
			parsed: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: tsStr,
					Content: "later edited reply", ContentLength: len("later edited reply"),
					ToolCalls: []db.ToolCall{{ToolUseID: "call_2", ToolName: "bash", Category: "Bash"}},
				},
			},
			stripped: []parser.OpenClawStrippedMessage{
				{EmittedOrdinal: -1, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: ts},
			},
			wantAction:   ingest.HistoryMerge,
			wantContents: []string{"earlier archived reply", "later edited reply"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prior := &ingest.PriorSession{
				Session:  db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
				Messages: tc.stored,
			}
			candidate := openClawSQLiteCandidate(tc.parsed, nil, tc.stripped)

			got, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, prior, ingest.ContentOptions{},
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, got.Action)
			assert.True(t, got.PriorContributed)
			require.Len(t, got.Candidate.Messages, len(tc.wantContents))
			for i, want := range tc.wantContents {
				assert.Equal(t, want, got.Candidate.Messages[i].Content)
			}
		})
	}
}

func TestReconcileProviderHistoryOpenClawRestoredToolCallRepairsIntactResults(t *testing.T) {
	t.Parallel()
	tCall := time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC)
	tRes := time.Date(2026, 9, 22, 10, 0, 3, 0, time.UTC)
	tCallStr := timeutil.Format(tCall)
	tResStr := timeutil.Format(tRes)

	prior := &ingest.PriorSession{
		Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "assistant", Timestamp: tCallStr,
				HasToolUse: true,
				ToolCalls: []db.ToolCall{
					{
						ToolUseID: "call_updated", ToolName: "bash", Category: "Bash",
						ResultContent: "stale archived output", ResultContentLength: len("stale archived output"),
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "call_updated", Source: "tool_result",
							Content: "stale archived output", ContentLength: len("stale archived output"),
							Timestamp: tResStr,
						}},
					},
					{
						ToolUseID: "call_arrived", ToolName: "bash", Category: "Bash",
					},
					{
						ToolUseID: "call_stripped", ToolName: "bash", Category: "Bash",
						ResultContent: "kept archived output", ResultContentLength: len("kept archived output"),
					},
				},
			},
		},
	}

	// Parsed output: assistant call row became an omitted metadata-only placeholder;
	// call_updated and call_arrived have intact toolResult rows (dropped by PrepareCandidate);
	// call_stripped has a stripped navigation_json toolResult placeholder.
	parsedMessages := []parser.ParsedMessage{
		{
			Ordinal: 0, Role: parser.RoleUser, Timestamp: tRes,
			ToolResults: []parser.ParsedToolResult{{
				ToolUseID:     "call_updated",
				ContentLength: len("fresh updated output"),
				ContentRaw:    `[{"type":"text","text":"fresh updated output"}]`,
			}},
		},
		{
			Ordinal: 1, Role: parser.RoleUser, Timestamp: tRes,
			ToolResults: []parser.ParsedToolResult{{
				ToolUseID:     "call_arrived",
				ContentLength: len("newly arrived output"),
				ContentRaw:    `[{"type":"text","text":"newly arrived output"}]`,
			}},
		},
		{
			Ordinal: 2, Role: parser.RoleUser, Timestamp: tRes,
			ToolResults: []parser.ParsedToolResult{{
				ToolUseID:     "call_stripped",
				ContentLength: 0,
				ContentRaw:    `[]`,
			}},
		},
	}
	stripped := []parser.OpenClawStrippedMessage{
		{EmittedOrdinal: -1, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: tCall},
		{EmittedOrdinal: 2, BeforeOrdinal: 2, Role: parser.RoleUser, Timestamp: tRes, IsToolResult: true, ToolUseID: "call_stripped"},
	}
	candidate := openClawSQLiteCandidate(nil, parsedMessages, stripped)

	got, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, got.Action)
	require.Len(t, got.Candidate.Messages, 1)
	require.Len(t, got.Candidate.Messages[0].ToolCalls, 3)

	assert.Equal(t, "fresh updated output", got.Candidate.Messages[0].ToolCalls[0].ResultContent)
	assert.Equal(t, len("fresh updated output"), got.Candidate.Messages[0].ToolCalls[0].ResultContentLength)
	assert.Empty(t, got.Candidate.Messages[0].ToolCalls[0].ResultEvents, "stale archived result events must be cleared when intact result wins")

	assert.Equal(t, "newly arrived output", got.Candidate.Messages[0].ToolCalls[1].ResultContent)
	assert.Equal(t, len("newly arrived output"), got.Candidate.Messages[0].ToolCalls[1].ResultContentLength)

	assert.Equal(t, "kept archived output", got.Candidate.Messages[0].ToolCalls[2].ResultContent)
	assert.Equal(t, len("kept archived output"), got.Candidate.Messages[0].ToolCalls[2].ResultContentLength)
}

func TestReconcileProviderHistoryOpenClawAppliesBlockedCategoriesAfterRestore(t *testing.T) {
	t.Parallel()
	tCall := time.Date(2026, 9, 22, 10, 0, 2, 0, time.UTC)
	tRes := time.Date(2026, 9, 22, 10, 0, 3, 0, time.UTC)
	tCallStr := timeutil.Format(tCall)
	tResStr := timeutil.Format(tRes)

	const secretOut = "secret bash output"
	const keptOut = "allowed read output"
	const imgOut = `[{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}]`

	t.Run("stripped toolResult clears blocked output while preserving length", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCallStr,
				ToolCalls: []db.ToolCall{
					{
						ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
						ResultContent: secretOut, ResultContentLength: len(secretOut),
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "call_bash", Source: "tool_result",
							Content: secretOut, ContentLength: len(secretOut), Timestamp: tResStr,
						}},
					},
					{
						ToolUseID: "call_read", ToolName: "read", Category: "Read",
						ResultContent: keptOut, ResultContentLength: len(keptOut),
					},
				},
			}},
		}
		candidate := openClawSQLiteCandidate(
			[]db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCallStr,
				ToolCalls: []db.ToolCall{
					{ToolUseID: "call_bash", ToolName: "bash", Category: "Bash"},
					{ToolUseID: "call_read", ToolName: "read", Category: "Read"},
				},
			}},
			nil,
			[]parser.OpenClawStrippedMessage{
				{EmittedOrdinal: 1, BeforeOrdinal: 1, Role: parser.RoleUser, Timestamp: tRes, IsToolResult: true, ToolUseID: "call_bash"},
				{EmittedOrdinal: 2, BeforeOrdinal: 2, Role: parser.RoleUser, Timestamp: tRes, IsToolResult: true, ToolUseID: "call_read"},
			},
		)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Bash": true},
				ToolResultImages:        config.ToolResultImagesDrop,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, got.Action)
		require.Len(t, got.Candidate.Messages, 1)
		require.Len(t, got.Candidate.Messages[0].ToolCalls, 2)

		bashCall := got.Candidate.Messages[0].ToolCalls[0]
		assert.Empty(t, bashCall.ResultContent)
		assert.Equal(t, len(secretOut), bashCall.ResultContentLength)
		require.Len(t, bashCall.ResultEvents, 1)
		assert.Empty(t, bashCall.ResultEvents[0].Content)
		assert.Equal(t, len(secretOut), bashCall.ResultEvents[0].ContentLength)

		readCall := got.Candidate.Messages[0].ToolCalls[1]
		assert.Equal(t, keptOut, readCall.ResultContent)
		assert.Equal(t, len(keptOut), readCall.ResultContentLength)

		// Must not mutate prior.Messages in place.
		assert.Equal(t, secretOut, prior.Messages[0].ToolCalls[0].ResultContent)
	})

	t.Run("restored whole message clears blocked image output without altering accounting length", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{{
				Ordinal: 0, Role: "assistant", Timestamp: tCallStr,
				HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
					ResultContent: imgOut, ResultContentLength: len(imgOut),
				}},
			}},
		}
		candidate := openClawSQLiteCandidate(
			nil,
			nil,
			[]parser.OpenClawStrippedMessage{
				{EmittedOrdinal: -1, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: tCall},
			},
		)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Bash": true},
				ToolResultImages:        config.ToolResultImagesDrop,
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, got.Action)
		require.Len(t, got.Candidate.Messages, 1)
		require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
		assert.Empty(t, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
		assert.Equal(t, len(imgOut), got.Candidate.Messages[0].ToolCalls[0].ResultContentLength)
	})

	t.Run("ambiguous preserve still redacts blocked tool output", func(t *testing.T) {
		t.Parallel()
		prior := &ingest.PriorSession{
			Session: db.Session{ID: "openclaw:main:s1", Agent: string(parser.AgentOpenClaw)},
			Messages: []db.Message{
				{
					Ordinal: 0, Role: "assistant", Timestamp: tCallStr, Content: "first", ContentLength: len("first"),
					ToolCalls: []db.ToolCall{{
						ToolUseID: "call_bash", ToolName: "bash", Category: "Bash",
						ResultContent: secretOut, ResultContentLength: len(secretOut),
					}},
				},
				{Ordinal: 1, Role: "assistant", Timestamp: tCallStr, Content: "second", ContentLength: len("second")},
			},
		}
		candidate := openClawSQLiteCandidate(
			[]db.Message{
				{Ordinal: 0, Role: "assistant", Timestamp: tCallStr, Content: "second edited", ContentLength: len("second edited")},
			},
			nil,
			[]parser.OpenClawStrippedMessage{
				{EmittedOrdinal: -1, BeforeOrdinal: 0, Role: parser.RoleAssistant, Timestamp: tCall},
			},
		)

		got, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Bash": true},
			},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, got.Action)
		require.Len(t, got.Candidate.Messages, 2)
		assert.Equal(t, "first", got.Candidate.Messages[0].Content)
		assert.Equal(t, "second", got.Candidate.Messages[1].Content)
		require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
		assert.Empty(t, got.Candidate.Messages[0].ToolCalls[0].ResultContent)
		assert.Equal(t, len(secretOut), got.Candidate.Messages[0].ToolCalls[0].ResultContentLength)
	})
}
