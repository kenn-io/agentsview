package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestIncrementalResultSanitizationRespectsCategory(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		blocked, link bool
		want          string
		wantLength    int
	}{
		{name: "result_link", link: true, want: "xyz", wantLength: 3},
		{name: "blocked_late_event", blocked: true, want: "", wantLength: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			database := dbtest.OpenTestDB(t)
			cfg := &Writer{DisableSignalRecompute: true}
			if tt.blocked {
				cfg.BlockedResultCategories = ingest.BlockedCategorySet([]string{"Bash"})
			}
			writer := newTestWriter(t, database, cfg)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "s1", Project: "project-a", Agent: "codex", MessageCount: 1}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID: "s1", Ordinal: 0, Role: "assistant", HasToolUse: true,
				ToolCalls: []db.ToolCall{{SessionID: "s1", ToolUseID: "call", ToolName: "exec_command", Category: "Bash"}},
			}}))
			inc := &IncrementalUpdate{SessionID: "s1", Agent: parser.AgentCodex, MsgCount: 1, NextOrdinal: 1}
			if tt.link {
				inc.Links = []parser.ClaudeSubagentLink{{ToolUseID: "call", HasResult: true, ResultContentRaw: `"x\u0000y\u0001z"`, ResultContentLen: 5}}
			} else {
				inc.ToolCallUpdates = []parser.ParsedToolCallUpdate{{
					ToolUseID: "call", TargetKnown: true,
					ResultEvents: []parser.ParsedToolResultEvent{{ToolUseID: "call", Source: "function_call_output", Content: "x\x00y\x01z"}},
				}}
			}
			require.NoError(t, writer.WriteIncremental(t.Context(), inc))
			messages, err := database.GetAllMessages(t.Context(), "s1")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 1)
			assert.Equal(t, tt.want, messages[0].ToolCalls[0].ResultContent)
			assert.Equal(t, tt.wantLength, messages[0].ToolCalls[0].ResultContentLength)
		})
	}
}

func TestCodexAppendedResultRetainsRawIdentity(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{DisableSignalRecompute: true})
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "s1", Project: "project-a", Agent: "codex"}))
	require.NoError(t, writer.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "s1", Agent: parser.AgentCodex, MsgCount: 1, NextOrdinal: 1,
		Msgs: []parser.ParsedMessage{{
			Ordinal: 0, Role: parser.RoleAssistant, HasToolUse: true,
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "call", ToolName: "exec_command", Category: "Bash",
				ResultEvents: []parser.ParsedToolResultEvent{{ToolUseID: "call", Source: "function_call_output", Content: "x\x01"}},
			}},
		}},
	}))
	missing, err := database.HasMissingToolResultMetadata(t.Context(), "s1", []db.ToolCallPosition{{}})
	require.NoError(t, err)
	assert.False(t, missing, "newly appended Codex events must remain eligible for incremental updates")
	require.NoError(t, writer.WriteIncremental(t.Context(), &IncrementalUpdate{
		SessionID: "s1", Agent: parser.AgentCodex, MsgCount: 1, NextOrdinal: 1,
		ToolCallUpdates: []parser.ParsedToolCallUpdate{{
			ToolUseID: "call", TargetKnown: true,
			ResultEvents: []parser.ParsedToolResultEvent{{ToolUseID: "call", Source: "function_call_output", Content: "x\x02"}},
		}},
	}))
	messages, err := database.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Len(t, messages[0].ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "x", messages[0].ToolCalls[0].ResultContent)
}

// A late result the parser read as text is stored as that text and still
// counts as result content for the secret scan.
func TestIncrementalResultLinkReadAsText(t *testing.T) {
	t.Parallel()
	const output = `["saved","output"]`
	database := dbtest.OpenTestDB(t)
	writer := newTestWriter(t, database, &Writer{DisableSignalRecompute: true})
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "s1", Project: "project-a", Agent: "claude", MessageCount: 1}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{{SessionID: "s1", ToolUseID: "call", ToolName: "Bash", Category: "Bash"}},
	}}))
	inc := &IncrementalUpdate{
		SessionID: "s1", Agent: parser.AgentClaude, MsgCount: 1, NextOrdinal: 1,
		Links: []parser.ClaudeSubagentLink{{
			ToolUseID: "call", HasResult: true, ResultContentText: output, ResultContentLen: len(output),
		}},
	}
	require.NoError(t, writer.WriteIncremental(t.Context(), inc))
	messages, err := database.GetAllMessages(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Equal(t, output, messages[0].ToolCalls[0].ResultContent)
	require.Len(t, messages[0].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, output, messages[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, len(output), messages[0].ToolCalls[0].ResultContentLength)
}
