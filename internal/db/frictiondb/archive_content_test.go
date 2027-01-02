package frictiondb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/parser"
)

// TestCopyOrphanedDataProjectsArchiveContent covers the resync copy path,
// which reads a full archive with ATTACH and therefore bypasses the
// write-time projection.
func TestCopyOrphanedDataProjectsArchiveContent(t *testing.T) {
	prompt := "please inspect the repository"
	startedAt := "2026-08-31T10:00:00Z"
	seedSource := func(t *testing.T, sourcePath string) {
		t.Helper()

		source := coretest.OpenUnmanaged(t, sourcePath, "source")
		require.NoError(t, source.UpsertSession(t.Context(), db.Session{
			ID: "archived", Project: "project", Agent: "claude",
			Machine: "local", FirstMessage: &prompt, StartedAt: &startedAt,
			MessageCount: 3, UserMessageCount: 1,
		}))
		require.NoError(t, source.InsertMessages(t.Context(), []db.Message{
			{SessionID: "archived", Ordinal: 0, Role: "user", Content: prompt},
			{
				SessionID: "archived", Ordinal: 1, Role: "assistant",
				Model: "model-a", HasToolUse: true,
				Content:    "listing files\n[Bash]\n$ ls /private",
				TokenUsage: []byte(`{"input_tokens":10,"output_tokens":2}`),
				ToolCalls: []db.ToolCall{{
					ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
					InputJSON: `{"command":"ls /private"}`, ResultContent: "README.md",
					ResultContentLength: 9, RepositoryTouches: coretest.TestTouch("app"),
					ResultEvents: []db.ToolResultEvent{{
						Source: "tool_result", Status: "ok",
						Content: "README.md", ContentLength: 9,
					}},
				}},
			},
			{
				SessionID: "archived", Ordinal: 2, Role: "assistant",
				Model: "model-a", Content: "delegating", HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-2",
					InputJSON:         `{"prompt":"private delegated prompt"}`,
					SubagentSessionID: "child",
				}},
			},
			{
				SessionID: "archived", Ordinal: 3, Role: "tool",
				Content: "standalone tool output", ContentLength: 22,
			},
			{
				SessionID: "archived", Ordinal: 4, Role: "system", IsSystem: true,
				SourceSubtype: parser.SourceSubtypeToolResult,
				Content:       "unpaired MCP response", ContentLength: 21,
			},
		}))
		require.NoError(t, source.UpdateSessionSignals(t.Context(), "archived", db.SessionSignalUpdate{
			ToolFailureSignalCount: 2,
			QualitySignals:         db.QualitySignals{Version: db.CurrentQualitySignalVersion},
		}))
		// Sessions parsed before the tool-output marker existed keep the
		// row shapes their parsers used for tool output. data_version stays
		// 0 for these direct upserts, which is below the marker version.
		for _, legacy := range []struct {
			id, agent string
			messages  []db.Message
		}{
			{id: "legacy-roo", agent: "roocode", messages: []db.Message{
				{Ordinal: 0, Role: "user", Content: "roo prompt"},
				{Ordinal: 1, Role: "user", IsSystem: true, Content: "roo command output"},
			}},
			{id: "legacy-gptme", agent: "gptme", messages: []db.Message{
				{Ordinal: 0, Role: "assistant", Model: "model-a", Content: "gptme reply"},
				{Ordinal: 1, Role: "assistant", Content: "gptme tool output"},
			}},
			{id: "legacy-openhands", agent: "openhands", messages: []db.Message{
				{Ordinal: 0, Role: "user", Content: "openhands prompt"},
				{Ordinal: 1, Role: "assistant", Content: "openhands reply"},
			}},
			{id: "legacy-aider", agent: "aider", messages: []db.Message{
				{Ordinal: 0, Role: "user", Content: "aider prompt"},
				{Ordinal: 1, Role: "assistant", Content: "aider reply or tool block"},
			}},
			{id: "marked-roo", agent: "roocode", messages: []db.Message{
				{Ordinal: 0, Role: "system", IsSystem: true, Content: "roo notice"},
			}},
		} {
			require.NoError(t, source.UpsertSession(t.Context(), db.Session{
				ID: legacy.id, Project: "project", Agent: legacy.agent,
				Machine: "local", StartedAt: &startedAt,
				MessageCount: len(legacy.messages),
			}))
			for i := range legacy.messages {
				legacy.messages[i].SessionID = legacy.id
			}
			require.NoError(t, source.InsertMessages(t.Context(), legacy.messages))
		}
		_, err := source.Writer().Exec(t.Context(),
			"UPDATE sessions SET data_version = ? WHERE id = 'marked-roo'",
			db.ToolOutputMarkerDataVersion,
		)
		require.NoError(t, err)
		require.NoError(t, annotationdb.New(source).ReplaceSessionSecretFindings(t.Context(),
			"archived",
			[]db.SecretFinding{{SessionID: "archived", RuleName: "aws-access-key"}},
			1, "rules-v1",
		))
		frictionRows := coretest.FrictionFixture("archived")
		require.NoError(t, coretest.ReplaceSessionFriction(t.Context(), source, "archived",
			frictionRows, friction.RulesVersion,
			db.FrictionHash(frictionRows, friction.RulesVersion)))
		archivedRows, err := source.GetAllMessages(t.Context(), "archived")
		require.NoError(t, err)
		pinNote := "quoted the secret here"
		_, err = annotationdb.New(source).PinMessage(t.Context(), "archived", archivedRows[1].ID, &pinNote)
		require.NoError(t, err)
		require.NoError(t, source.Close())
	}

	t.Run("transcripts", func(t *testing.T) {
		dir := t.TempDir()
		sourcePath := filepath.Join(dir, "source.db")
		seedSource(t, sourcePath)
		destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dest.db"), "dest"))
		t.Cleanup(func() { require.NoError(t, destination.Close()) })
		destination.SetArchiveContent(config.ArchiveContentTranscripts)

		copied, err := rebuilddb.New(destination.DB).CopyOrphanedDataFrom(t.Context(), sourcePath)
		require.NoError(t, err)
		require.Equal(t, 6, copied)

		stored, err := destination.GetSessionFull(t.Context(), "archived")
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.NotNil(t, stored.FirstMessage)
		assert.Equal(t, prompt, *stored.FirstMessage)
		// Signals and findings from the source were computed over payloads
		// this archive does not keep, so the copy clears them and leaves the
		// startup backfill to recompute from the projected rows.
		assert.Zero(t, stored.ToolFailureSignalCount)
		assert.Zero(t, stored.SecretLeakCount)
		assert.Empty(t, stored.SecretsRulesVersion)
		assert.Zero(t, stored.QualitySignalVersion)
		findings, err := annotationdb.New(destination.DB).SessionSecretFindings(
			t.Context(), "archived",
		)
		require.NoError(t, err)
		assert.Empty(t, findings)
		frictionRows, err := destination.SessionFrictionFindings(t.Context(), "archived")
		require.NoError(t, err)
		assert.Empty(t, frictionRows, "findings from dropped tool payloads are cleared")
		assert.Empty(t, stored.FrictionRulesVersion,
			"the projected transcript must be recomputed")

		messages, err := destination.GetAllMessages(t.Context(), "archived")
		require.NoError(t, err)
		require.Len(t, messages, 5)
		assert.Equal(t, prompt, messages[0].Content)
		assert.Equal(t, "listing files\n[Bash]", messages[1].Content,
			"copied inline tool summaries lose their arguments too")
		assert.Equal(t, "tool", messages[3].Role)
		assert.Empty(t, messages[3].Content)
		assert.Zero(t, messages[3].ContentLength)
		assert.Equal(t, "system", messages[4].Role)
		assert.Empty(t, messages[4].Content)
		assert.Zero(t, messages[4].ContentLength)
		require.Len(t, messages[1].ToolCalls, 1)
		call := messages[1].ToolCalls[0]
		assert.Equal(t, "Bash", call.ToolName)
		assert.Empty(t, call.InputJSON)
		assert.Empty(t, call.ResultContent)
		assert.Equal(t, 9, call.ResultContentLength)
		require.Len(t, call.ResultEvents, 1)
		assert.Empty(t, call.ResultEvents[0].Content)
		assert.Equal(t, "ok", call.ResultEvents[0].Status)
		require.Len(t, messages[2].ToolCalls, 1)
		assert.Equal(t, "child", messages[2].ToolCalls[0].SubagentSessionID)
		assert.Empty(t, messages[2].ToolCalls[0].InputJSON)
		assert.Equal(t, map[int]string{1: "app"}, coretest.SavedTouchLabels(t, destination.DB, "archived"),
			"repository evidence stays bound after the copy clears tool input")

		contentsOf := func(id string) []string {
			rows, err := destination.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			contents := make([]string, len(rows))
			for i, row := range rows {
				contents[i] = row.Content
			}
			return contents
		}
		assert.Equal(t, []string{"roo prompt", ""}, contentsOf("legacy-roo"),
			"an unmarked RooCode system-flagged row is tool output")
		assert.Equal(t, []string{"gptme reply", ""}, contentsOf("legacy-gptme"),
			"an unmarked gptme assistant row without a model is tool output")
		assert.Equal(t, []string{"", "openhands reply"}, contentsOf("legacy-openhands"),
			"unmarked OpenHands user rows cannot be told from observations")
		assert.Equal(t, []string{"aider prompt", ""}, contentsOf("legacy-aider"),
			"unmarked Aider assistant rows cannot be told from tool blocks")
		assert.Equal(t, []string{"roo notice"}, contentsOf("marked-roo"),
			"sessions parsed with the marker keep their unmarked notices")
	})

	t.Run("usage", func(t *testing.T) {
		dir := t.TempDir()
		sourcePath := filepath.Join(dir, "source.db")
		seedSource(t, sourcePath)
		destination := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "dest.db"), "dest"))
		t.Cleanup(func() { require.NoError(t, destination.Close()) })
		destination.SetArchiveContent(config.ArchiveContentUsage)

		copied, err := rebuilddb.New(destination.DB).CopyOrphanedDataFrom(t.Context(), sourcePath)
		require.NoError(t, err)
		require.Equal(t, 6, copied)

		stored, err := destination.GetSessionFull(t.Context(), "archived")
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Nil(t, stored.FirstMessage)
		assert.Zero(t, stored.SecretLeakCount)
		assert.Empty(t, stored.SecretsRulesVersion)
		assert.Equal(t, db.CurrentQualitySignalVersion, stored.QualitySignalVersion)
		findings, err := annotationdb.New(destination.DB).SessionSecretFindings(
			t.Context(), "archived",
		)
		require.NoError(t, err)
		assert.Empty(t, findings)
		frictionRows, err := destination.SessionFrictionFindings(t.Context(), "archived")
		require.NoError(t, err)
		assert.Empty(t, frictionRows)
		assert.Zero(t, stored.FrictionCount)
		assert.Equal(t, friction.RulesVersion, stored.FrictionRulesVersion)
		assert.Equal(t, db.FrictionHash(nil, friction.RulesVersion), stored.FrictionHash)

		messages, err := destination.GetAllMessages(t.Context(), "archived")
		require.NoError(t, err)
		require.Len(t, messages, 3)
		assert.Equal(t, []int{0, 1, 2}, []int{messages[0].Ordinal, messages[1].Ordinal, messages[2].Ordinal})
		for _, message := range messages {
			assert.Empty(t, message.Content)
		}
		pins, err := annotationdb.New(destination.DB).ListPinnedMessages(t.Context(), "archived", "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Nil(t, pins[0].Note, "copied pins lose their notes on a usage archive")
		assert.JSONEq(t, `{"input_tokens":10,"output_tokens":2}`,
			string(messages[1].TokenUsage))
		assert.True(t, messages[1].HasToolUse)
		require.Len(t, messages[1].ToolCalls, 1)
		assert.Equal(t, map[int]string{1: "app"}, coretest.SavedTouchLabels(t, destination.DB, "archived"))
		usageCopy := testDB(t)
		usageCopy.SetArchiveContent(config.ArchiveContentUsage)
		_, err = rebuilddb.New(usageCopy.DB).CopyOrphanedDataFrom(t.Context(), destination.Path())
		require.NoError(t, err)
		assert.Equal(t, map[int]string{1: "app"}, coretest.SavedTouchLabels(t, usageCopy.DB, "archived"))
		assert.NotEqual(t, "tool-use-1", messages[1].ToolCalls[0].ToolUseID)
		assert.Empty(t, messages[1].ToolCalls[0].InputJSON)
		assert.Empty(t, messages[1].ToolCalls[0].FilePath)
		assert.True(t, messages[2].HasToolUse)
		require.Len(t, messages[2].ToolCalls, 1)
		call := messages[2].ToolCalls[0]
		assert.Equal(t, "subagent", call.ToolName)
		assert.Equal(t, "Task", call.Category)
		assert.Equal(t, "tool-use-2", call.ToolUseID)
		assert.Equal(t, "child", call.SubagentSessionID)
		assert.Empty(t, call.InputJSON)
		assert.Empty(t, call.ResultEvents)
	})
}
