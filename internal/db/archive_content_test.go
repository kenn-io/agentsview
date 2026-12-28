package db_test

import (
	"context"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/docbank/document/ocr"
)

func TestOpenUsageOnlyPreservesStoredAutomationClassification(t *testing.T) {
	for name, reopen := range map[string]func(context.Context, string, config.ArchiveContent) (*db.DB, error){
		"maintained": db.OpenWithArchiveContent,
		"isolated":   db.OpenIsolatedWithArchiveContent,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			database, err := db.OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
			require.NoError(t, err)

			prompt := "You are a code reviewer. Review the code changes shown below."
			startedAt := "2026-08-31T10:00:00Z"
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "automated", Project: "project", Agent: "claude", Machine: "local",
				FirstMessage: &prompt, StartedAt: &startedAt, UserMessageCount: 1,
			}))
			require.NoError(t, database.Close())

			reopened, err := reopen(t.Context(), path, config.ArchiveContentUsage)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			stored, err := reopened.GetSessionFull(t.Context(), "automated")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.True(t, stored.IsAutomated,
				"startup migrations cannot reclassify discarded transcript text")
			assert.Nil(t, stored.FirstMessage)
		})
	}
}

func TestUsageOnlyAuditPreservesLegacyHeadlessAutomation(t *testing.T) {
	for _, hash := range []string{"old-classifier", db.ClassifierHash()} {
		t.Run(hash, func(t *testing.T) {
			database := coretest.Open(t)
			database.SetArchiveContent(config.ArchiveContentUsage)
			_, err := database.Writer().Exec(t.Context(), `INSERT INTO sessions (id, machine, project, agent, session_kind, user_message_count, is_automated) VALUES
				('codex-headless', 'local', 'project', 'codex', 'headless', 2, 1),
				('codex-interactive', 'local', 'project', 'codex', '', 2, 0)`)
			require.NoError(t, err)
			_, err = database.Writer().Exec(t.Context(), `UPDATE stats SET value = ? WHERE key = ?`, hash, db.ClassifierHashKey)
			require.NoError(t, err)
			require.NoError(t, database.BackfillIsAutomatedLocked(t.Context(), database.Writer()))
			for id, want := range map[string]bool{"codex-headless": true, "codex-interactive": false} {
				stored, err := database.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, stored)
				assert.Equal(t, want, stored.IsAutomated, id)
			}
		})
	}
}

func TestUsageOnlyStoragePreservesContentFreeIncrementalSubagentEdge(
	t *testing.T,
) {
	database := coretest.Open(t)
	database.SetArchiveContent(config.ArchiveContentUsage)

	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "parent", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt,
	}))
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "child", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt,
	}))

	_, err := database.WriteSessionIncremental(t.Context(),
		"parent",
		[]db.Message{{
			SessionID: "parent", Ordinal: 0, Role: "assistant",
			Model: "model-a", Content: "private delegated work",
			HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-1",
				InputJSON: `{"prompt":"private subagent prompt"}`,
			}},
		}},
		db.IncrementalSessionUpdate{
			MsgCount: 1,
			SubagentLinks: []db.ToolCallSubagentLink{{
				ToolUseID: "tool-use-1", SubagentSessionID: "child",
				ResultContent: "private subagent result", ResultContentLen: 23,
				ResultEvents: []db.ToolResultEvent{{Content: "private subagent result", ContentLength: 23, Status: "errored"}},
				HasResult:    true,
			}},
		},
	)
	require.NoError(t, err)
	require.NoError(t, database.LinkSubagentSessions())

	child, err := database.GetSession(t.Context(), "child")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "parent", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)

	messages, err := database.GetAllMessages(t.Context(), "parent")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	call := messages[0].ToolCalls[0]
	assert.Equal(t, "tool-use-1", call.ToolUseID)
	assert.Equal(t, "child", call.SubagentSessionID)
	assert.Equal(t, "subagent", call.ToolName)
	assert.Equal(t, "Task", call.Category)
	assert.Empty(t, call.InputJSON)
	assert.Empty(t, call.SkillName)
	assert.Empty(t, call.ResultContent)
	assert.Zero(t, call.ResultContentLength)
	assert.Empty(t, call.ResultEvents)
}

func TestArchiveContentImageText(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	source := coretest.Open(t)
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	database.SetArchiveContent(config.ArchiveContentTranscripts)
	require.NoError(t, database.SaveImageText(t.Context(), "hash", identity, "text", false))
	_, err = database.CopyImageTextFrom(t.Context(), source.Path())
	require.NoError(t, err)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.ErrorIs(t, database.SaveImageText(t.Context(), "hash", identity, "text", false), db.ErrArchiveContentExcluded)
	_, err = database.CopyImageTextFrom(t.Context(), source.Path())
	require.ErrorIs(t, err, db.ErrArchiveContentExcluded)
}

func TestArchiveProjectionOfLateToolResults(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			database := coretest.Open(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "late-result", Project: "project", Agent: "codex", Machine: "local", MessageCount: 1,
			}))
			require.NoError(t, database.ReplaceSessionMessages(t.Context(), "late-result", []db.Message{{
				SessionID: "late-result", Ordinal: 0, Role: "assistant", Model: "model-a", HasToolUse: true,
				ToolCalls: []db.ToolCall{{ToolUseID: "call-1", ToolName: "Bash", Category: "Bash"}},
			}}))
			_, err := database.WriteSessionIncremental(t.Context(), "late-result", nil, db.IncrementalSessionUpdate{
				MsgCount: 1,
				ToolCallResultUpdates: []db.ToolCallResultUpdate{{
					ToolUseID: "call-1", Position: db.ToolCallPosition{MessageOrdinal: 0, CallIndex: 0},
					Events: []db.ToolResultEvent{{Content: "tool output", ContentLength: 11, Status: "ok"}},
				}},
			})
			require.NoError(t, err)
			msgs, err := database.GetAllMessages(t.Context(), "late-result")
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			if policy.UsageOnly() {
				assert.Empty(t, msgs[0].ToolCalls)
				return
			}
			require.Len(t, msgs[0].ToolCalls, 1)
			call := msgs[0].ToolCalls[0]
			require.Len(t, call.ResultEvents, 1)
			assert.Equal(t, "ok", call.ResultEvents[0].Status)
			assert.Equal(t, 11, call.ResultEvents[0].ContentLength)
			if policy.OmitsToolContent() {
				assert.Empty(t, call.ResultContent)
				assert.Empty(t, call.ResultEvents[0].Content)
			} else {
				assert.Equal(t, "tool output", call.ResultContent)
				assert.Equal(t, "tool output", call.ResultEvents[0].Content)
			}
		})
	}
}

func TestUsageOnlyReplyBoundariesOnlySupportedAgents(t *testing.T) {
	for _, tc := range []struct {
		agent string
		want  bool
	}{{"claude", true}, {"codex", true}, {"gemini", false}} {
		t.Run(tc.agent, func(t *testing.T) {
			session := db.Session{ID: "s", Agent: tc.agent}
			messages := []db.Message{{SessionID: "s", Role: "user", Content: "private prompt"}}
			_, projected := db.ProjectSessionForStoragePolicy(session, messages, config.ArchiveContentUsage)
			require.Equal(t, tc.want, len(projected) > 0)
		})
	}
}

func TestCodexUsageProjectionRetainsClassification(t *testing.T) {
	for _, agent := range parser.CodexFormatAgents() {
		t.Run(string(agent), func(t *testing.T) {
			input := []db.Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Content: "prompt"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Model: "model-a", HasThinking: true, ThinkingText: "reasoning"},
				{SessionID: "s", Ordinal: 2, Role: "assistant", Model: "model-a", HasToolUse: true, Content: "tool call", ToolCalls: []db.ToolCall{{ToolName: "shell", ToolUseID: "call-1"}}},
				{SessionID: "s", Ordinal: 3, Role: "assistant", Model: "model-a", IsSystem: true, TokenUsage: []byte(`{"output_tokens":5}`)},
			}
			_, messages := db.ProjectSessionForStoragePolicy(db.Session{ID: "s", Agent: string(agent)}, input, config.ArchiveContentUsage)
			require.Len(t, messages, 4)
			if agent != parser.AgentCodex {
				assert.Equal(t, db.UsageReplyBoundarySource, messages[0].SourceType)
			}
			assert.True(t, messages[1].HasThinking)
			assert.True(t, messages[2].HasToolUse)
			assert.True(t, messages[3].IsSystem)
			for _, msg := range messages {
				assert.Empty(t, msg.Content)
				assert.Empty(t, msg.ThinkingText)
			}
		})
	}
}
