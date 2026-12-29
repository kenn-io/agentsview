package frictiondb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestGetFrictionMessagesBoundsCompleteHistory(t *testing.T) {
	for _, field := range []string{"content", "thinking", "input", "result", "event", "rows"} {
		t.Run(field, func(t *testing.T) {
			d := testDB(t)
			require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "bounded", Agent: "codex", Project: "test", Machine: "local"}))
			msgs := []db.Message{{SessionID: "bounded", Role: "assistant", Content: "response", ToolCalls: []db.ToolCall{{ToolName: "Bash", ToolUseID: "call", InputJSON: "{}", ResultContent: "failed", ResultEvents: []db.ToolResultEvent{{Source: "tool", Status: "errored", Content: "failed"}}}}}}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "bounded", msgs))
			want, err := d.GetAllMessages(t.Context(), "bounded")
			require.NoError(t, err)
			got, ok, err := d.GetFrictionMessages(t.Context(), "bounded")
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, want, got, "within budget, all evidence is preserved")
			assert.True(t, FrictionInputFits(want), "loaded rows pass the same budget")
			large := strings.Repeat("x", FrictionMaxBytes+1)
			switch field {
			case "content":
				msgs[0].Content = large
			case "thinking":
				msgs[0].ThinkingText = large
			case "input":
				msgs[0].ToolCalls[0].InputJSON = `{"command":"` + large + `"}`
			case "result":
				msgs[0].ToolCalls[0].ResultContent = large
			case "event":
				msgs[0].ToolCalls[0].ResultEvents[0].Content = large
			case "rows":
				msgs = make([]db.Message, frictionMaxRows+1)
				for i := range msgs {
					msgs[i] = db.Message{SessionID: "bounded", Ordinal: i, Role: "user", Content: "hello"}
				}
			}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "bounded", msgs))
			loads := d.MessagesLoads.Load()
			got, ok, err = d.GetFrictionMessages(t.Context(), "bounded")
			require.NoError(t, err)
			assert.False(t, ok, "reject oversized input before hydrating it")
			assert.Nil(t, got, "never return partial evidence")
			assert.Equal(t, loads, d.MessagesLoads.Load(), "the transcript was loaded")
			assert.False(t, FrictionInputFits(msgs), "in-memory rows fail the same budget")
		})
	}
}

func TestFrictionBudgetCountsDeduplicatedResultOnce(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "dedup", Agent: "codex", Project: "test", Machine: "local"}))
	output := strings.Repeat("x", FrictionMaxBytes*3/4)
	msgs := []db.Message{{SessionID: "dedup", Role: "assistant", Content: "running", ToolCalls: []db.ToolCall{{ToolName: "Bash", ToolUseID: "call", InputJSON: "{}", ResultContent: output, ResultEvents: []db.ToolResultEvent{{Source: "tool", Status: "errored", Content: output}}}}}}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "dedup", msgs))
	got, ok, err := d.GetFrictionMessages(t.Context(), "dedup")
	require.NoError(t, err)
	require.True(t, ok, "storage keeps one copy of a sole result, which fits")
	require.Equal(t, output, got[0].ToolCalls[0].ResultContent, "loading restores the summary")
	assert.True(t, FrictionInputFits(got), "the restored summary must not be counted twice")
}

func TestGetFrictionMessagesOmitsDialogueProjection(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "bounded", "test")
	dialogue := strings.Repeat("x", FrictionMaxBytes*3/4)
	content := dialogue + " [Thinking] ponder"
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "bounded", []db.Message{{
		SessionID: "bounded", Role: "assistant", Content: content, DialogueText: new(dialogue),
	}}))
	got, ok, err := d.GetFrictionMessages(t.Context(), "bounded")
	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, got, 1)
	loadedBytes := len(got[0].Content) + len(got[0].ThinkingText)
	if got[0].DialogueText != nil {
		loadedBytes += len(*got[0].DialogueText)
	}
	assert.LessOrEqual(t, loadedBytes, FrictionMaxBytes)
	assert.Equal(t, content, got[0].Content)
	assert.Nil(t, got[0].DialogueText)
}
