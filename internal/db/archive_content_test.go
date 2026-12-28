package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/docbank/document/ocr"
)

func TestOpenUsageOnlyPreservesStoredAutomationClassification(t *testing.T) {
	for name, reopen := range map[string]func(context.Context, string, config.ArchiveContent) (*DB, error){
		"maintained": OpenWithArchiveContent,
		"isolated":   OpenIsolatedWithArchiveContent,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			database, err := OpenWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
			require.NoError(t, err)

			prompt := "You are a code reviewer. Review the code changes shown below."
			startedAt := "2026-08-31T10:00:00Z"
			require.NoError(t, database.UpsertSession(t.Context(), Session{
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
	for _, hash := range []string{"old-classifier", ClassifierHash()} {
		t.Run(hash, func(t *testing.T) {
			database := testDB(t)
			database.SetArchiveContent(config.ArchiveContentUsage)
			_, err := database.Writer().Exec(t.Context(), `INSERT INTO sessions (id, machine, project, agent, session_kind, user_message_count, is_automated) VALUES
				('codex-headless', 'local', 'project', 'codex', 'headless', 2, 1),
				('codex-interactive', 'local', 'project', 'codex', '', 2, 0)`)
			require.NoError(t, err)
			_, err = database.Writer().Exec(t.Context(), `UPDATE stats SET value = ? WHERE key = ?`, hash, ClassifierHashKey)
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

func TestUsageOnlyUpsertsPreserveAutomationWithoutPreview(t *testing.T) {
	for _, writeKind := range []string{"direct", "identity", "batch", "prepared"} {
		t.Run(writeKind, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				policy    config.ArchiveContent
				preview   *string
				userCount int
				want      bool
			}{
				{name: "missing-preview", policy: config.ArchiveContentUsage, userCount: 1, want: true},
				{name: "second-user-turn", policy: config.ArchiveContentUsage, userCount: 2},
				{name: "interactive-preview", policy: config.ArchiveContentUsage, preview: new("explain this function"), userCount: 1},
				{name: "full-policy", policy: config.ArchiveContentFull, userCount: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					database := testDB(t)
					database.SetArchiveContent(tc.policy)
					session := Session{
						ID: "automated", Project: "project", Agent: "claude", Machine: "local",
						FirstMessage: new("You are a code reviewer. Review the code changes shown below."), UserMessageCount: 1,
					}
					require.NoError(t, database.UpsertSession(t.Context(), session))
					stored, err := database.GetSessionFull(t.Context(), session.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					require.True(t, stored.IsAutomated)
					session.FirstMessage = tc.preview
					session.UserMessageCount = tc.userCount
					switch writeKind {
					case "direct":
						err = database.UpsertSession(t.Context(), session)
					case "identity":
						err = database.UpsertSessionWithProjectIdentity(t.Context(), session,
							export.ProjectIdentityObservation{SessionID: session.ID, Project: "project", Machine: "local"}, "project")
					case "batch":
						_, err = database.WriteSessionBatch([]SessionBatchWrite{{Session: session}})
					case "prepared":
						session, _ = ProjectSessionForStoragePolicy(session, nil, tc.policy)
						err = database.UpsertSession(t.Context(), session)
					}
					require.NoError(t, err)
					stored, err = database.GetSessionFull(t.Context(), session.ID)
					require.NoError(t, err)
					require.NotNil(t, stored)
					assert.Equal(t, tc.want, stored.IsAutomated)
				})
			}
		})
	}
}

func TestUsageOnlyStoragePreservesContentFreeIncrementalSubagentEdge(
	t *testing.T,
) {
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentUsage)

	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "parent", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt,
	}))
	require.NoError(t, database.UpsertSession(t.Context(), Session{
		ID: "child", Project: "project", Agent: "claude", Machine: "local",
		StartedAt: &startedAt,
	}))

	_, err := database.WriteSessionIncremental(t.Context(),
		"parent",
		[]Message{{
			SessionID: "parent", Ordinal: 0, Role: "assistant",
			Model: "model-a", Content: "private delegated work",
			HasToolUse: true,
			ToolCalls: []ToolCall{{
				ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-1",
				InputJSON: `{"prompt":"private subagent prompt"}`,
			}},
		}},
		IncrementalSessionUpdate{
			MsgCount: 1,
			SubagentLinks: []ToolCallSubagentLink{{
				ToolUseID: "tool-use-1", SubagentSessionID: "child",
				ResultContent: "private subagent result", ResultContentLen: 23,
				ResultEvents: []ToolResultEvent{{Content: "private subagent result", ContentLength: 23, Status: "errored"}},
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
	database := testDB(t)
	source := testDB(t)
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	database.SetArchiveContent(config.ArchiveContentTranscripts)
	require.NoError(t, database.SaveImageText(t.Context(), "hash", identity, "text", false))
	_, err = database.CopyImageTextFrom(t.Context(), source.Path())
	require.NoError(t, err)
	database.SetArchiveContent(config.ArchiveContentUsage)
	require.ErrorIs(t, database.SaveImageText(t.Context(), "hash", identity, "text", false), ErrArchiveContentExcluded)
	_, err = database.CopyImageTextFrom(t.Context(), source.Path())
	require.ErrorIs(t, err, ErrArchiveContentExcluded)
}

func TestArchiveProjectionOfLateToolResults(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			database := testDB(t)
			database.SetArchiveContent(policy)
			require.NoError(t, database.UpsertSession(t.Context(), Session{
				ID: "late-result", Project: "project", Agent: "codex", Machine: "local", MessageCount: 1,
			}))
			require.NoError(t, database.ReplaceSessionMessages(t.Context(), "late-result", []Message{{
				SessionID: "late-result", Ordinal: 0, Role: "assistant", Model: "model-a", HasToolUse: true,
				ToolCalls: []ToolCall{{ToolUseID: "call-1", ToolName: "Bash", Category: "Bash"}},
			}}))
			_, err := database.WriteSessionIncremental(t.Context(), "late-result", nil, IncrementalSessionUpdate{
				MsgCount: 1,
				ToolCallResultUpdates: []ToolCallResultUpdate{{
					ToolUseID: "call-1", Position: ToolCallPosition{MessageOrdinal: 0, CallIndex: 0},
					Events: []ToolResultEvent{{Content: "tool output", ContentLength: 11, Status: "ok"}},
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
			session := Session{ID: "s", Agent: tc.agent}
			messages := []Message{{SessionID: "s", Role: "user", Content: "private prompt"}}
			_, projected := ProjectSessionForStoragePolicy(session, messages, config.ArchiveContentUsage)
			require.Equal(t, tc.want, len(projected) > 0)
		})
	}
}

func TestCodexUsageProjectionRetainsClassification(t *testing.T) {
	for _, agent := range parser.CodexFormatAgents() {
		t.Run(string(agent), func(t *testing.T) {
			input := []Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Content: "prompt"},
				{SessionID: "s", Ordinal: 1, Role: "assistant", Model: "model-a", HasThinking: true, ThinkingText: "reasoning"},
				{SessionID: "s", Ordinal: 2, Role: "assistant", Model: "model-a", HasToolUse: true, Content: "tool call", ToolCalls: []ToolCall{{ToolName: "shell", ToolUseID: "call-1"}}},
				{SessionID: "s", Ordinal: 3, Role: "assistant", Model: "model-a", IsSystem: true, TokenUsage: []byte(`{"output_tokens":5}`)},
			}
			_, messages := ProjectSessionForStoragePolicy(Session{ID: "s", Agent: string(agent)}, input, config.ArchiveContentUsage)
			require.Len(t, messages, 4)
			if agent != parser.AgentCodex {
				assert.Equal(t, UsageReplyBoundarySource, messages[0].SourceType)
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
