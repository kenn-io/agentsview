package artifactdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestTranscriptsArchiveContentKeepsTextAndDropsToolPayloads(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	database.SetArchiveContent(config.ArchiveContentTranscripts)

	title := "conversation title"
	prompt := "please run the build"
	startedAt := "2026-08-31T10:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "transcripts", Project: "project", Agent: "claude",
		Machine: "local", FirstMessage: &prompt, SessionName: &title,
		StartedAt: &startedAt, MessageCount: 2, UserMessageCount: 1,
	}))
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "transcripts", []db.Message{
		{SessionID: "transcripts", Ordinal: 0, Role: "user", Content: prompt},
		{
			SessionID: "transcripts", Ordinal: 1, Role: "assistant",
			Model: "model-a", HasToolUse: true,
			Content:      "running it now\n[Bash: build it]\n$ make build TOKEN=abc",
			ThinkingText: "the build script is make",
			ToolCalls: []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-1",
				InputJSON:           `{"command":"make build TOKEN=abc","description":"build it"}`,
				ResultContent:       "build output line",
				ResultContentLength: 17,
				ResultEvents: []db.ToolResultEvent{{
					Source: "tool_result", Status: "ok",
					Content: "build output line", ContentLength: 17,
				}},
			}},
		},
	}))

	stored, err := database.GetSessionFull(t.Context(), "transcripts")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.FirstMessage)
	assert.Equal(t, prompt, *stored.FirstMessage)
	require.NotNil(t, stored.SessionName)
	assert.Equal(t, title, *stored.SessionName)

	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "transcripts", Ordinal: 2, Role: "tool",
			Content: "standalone tool output", ContentLength: 22,
		},
		{
			SessionID: "transcripts", Ordinal: 3, Role: "user", IsSystem: true,
			SourceSubtype: parser.SourceSubtypeToolResult,
			Content:       "unpaired command output", ContentLength: 23,
		},
		{
			SessionID: "transcripts", Ordinal: 4, Role: "user", IsSystem: true,
			Content: "unmarked command output", ContentLength: 23,
			ToolResults: []db.ToolResult{{
				ContentRaw: "unmarked command output", ContentLength: 23,
			}},
		},
		{
			SessionID: "transcripts", Ordinal: 5, Role: "user",
			Content: "please also run lint", ContentLength: 20,
			ToolResults: []db.ToolResult{{
				ToolUseID: "tool-use-1", ContentRaw: "lint output",
				ContentLength: 11,
			}},
		},
		{
			SessionID: "transcripts", Ordinal: 6, Role: "assistant",
			Model: "model-a", HasToolUse: true,
			Content: "checking\n[Bash: list secrets]\n$ ls ~/.ssh",
			ToolCalls: []db.ToolCall{{
				ToolName: "shell", Category: "Bash", ToolUseID: "tool-use-3",
				InputJSON: `{"command":["ls","~/.ssh"]}`,
				Rendering: "[Bash: list secrets]\n$ ls ~/.ssh",
			}},
		},
	}))

	messages, err := database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	require.Len(t, messages, 7)
	assert.Equal(t, prompt, messages[0].Content)
	assert.Equal(t, "running it now\n[Bash]", messages[1].Content,
		"the inline tool summary keeps its label and loses the command")
	assert.Equal(t, len("running it now\n[Bash]"), messages[1].ContentLength)
	assert.Equal(t, "tool", messages[2].Role)
	assert.Empty(t, messages[2].Content,
		"standalone tool-role rows carry tool output")
	assert.Zero(t, messages[2].ContentLength)
	assert.Equal(t, "user", messages[3].Role)
	assert.Empty(t, messages[3].Content,
		"provider-marked fallback rows carry tool output")
	assert.Zero(t, messages[3].ContentLength)
	assert.Empty(t, messages[4].Content,
		"text identical to a carried tool result is tool output")
	assert.Zero(t, messages[4].ContentLength)
	assert.Equal(t, "please also run lint", messages[5].Content,
		"a user turn that also carries tool results keeps its own text")
	assert.Equal(t, "checking\n[Bash]", messages[6].Content,
		"a parser-provided rendering is replaced even when the input cannot rebuild it")

	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "transcripts", Ordinal: 8, Role: "assistant",
		Model: "model-a", HasToolUse: true,
		Content: "[Bash]\n$ cat ~/.aws/credentials\nagain\n[Bash]\n$ cat ~/.aws/credentials",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-4",
			InputJSON: `{"command":"cat ~/.aws/credentials"}`,
			Rendering: "[Bash]\n$ cat ~/.aws/credentials",
		}},
	}}))
	messages, err = database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	assert.Equal(t, "[Bash]\nagain\n[Bash]", messages[len(messages)-1].Content,
		"every occurrence of a repeated rendering is replaced")

	// Sanitization strips control bytes from content before storage; the
	// recorded rendering must still match afterwards.
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "transcripts", Ordinal: 9, Role: "assistant",
		Model: "model-a", HasToolUse: true,
		Content: "[Bash]\n$ cat \x00~/.netrc",
		ToolCalls: []db.ToolCall{{
			ToolName: "Bash", Category: "Bash", ToolUseID: "tool-use-5",
			InputJSON: "{\"command\":\"cat \x00~/.netrc\"}",
			Rendering: "[Bash]\n$ cat \x00~/.netrc",
		}},
	}}))
	messages, err = database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	assert.Equal(t, "[Bash]", messages[len(messages)-1].Content,
		"a rendering sanitized alongside its content is still replaced")
	assert.Equal(t, "the build script is make", messages[1].ThinkingText)
	require.Len(t, messages[1].ToolCalls, 1)
	call := messages[1].ToolCalls[0]
	assert.Equal(t, "Bash", call.ToolName)
	assert.Equal(t, "tool-use-1", call.ToolUseID)
	assert.Empty(t, call.InputJSON)
	assert.Empty(t, call.ResultContent)
	assert.Equal(t, 17, call.ResultContentLength)
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "ok", call.ResultEvents[0].Status)
	assert.Empty(t, call.ResultEvents[0].Content)
	assert.Equal(t, 17, call.ResultEvents[0].ContentLength)

	_, err = database.WriteSessionIncremental(t.Context(),
		"transcripts",
		[]db.Message{{
			SessionID: "transcripts", Ordinal: 7, Role: "assistant",
			Model: "model-a", Content: "delegating", HasToolUse: true,
			ToolCalls: []db.ToolCall{{
				ToolName: "Agent", Category: "Task", ToolUseID: "tool-use-2",
				InputJSON: `{"prompt":"private subagent prompt"}`,
			}},
		}},
		db.IncrementalSessionUpdate{
			MsgCount: 8,
			SubagentLinks: []db.ToolCallSubagentLink{{
				ToolUseID: "tool-use-2", SubagentSessionID: "child",
				ResultContent: "subagent result", ResultContentLen: 15,
				ResultEvents: []db.ToolResultEvent{{Content: "subagent result", ContentLength: 15, Status: "errored"}},
				HasResult:    true,
			}},
		},
	)
	require.NoError(t, err)
	messages, err = database.GetAllMessages(t.Context(), "transcripts")
	require.NoError(t, err)
	require.Len(t, messages, 10)
	assert.Equal(t, "delegating", messages[7].Content)
	require.Len(t, messages[7].ToolCalls, 1)
	link := messages[7].ToolCalls[0]
	assert.Equal(t, "child", link.SubagentSessionID)
	assert.Empty(t, link.InputJSON)
	assert.Empty(t, link.ResultContent)
	assert.Equal(t, 15, link.ResultContentLength)
	require.Len(t, link.ResultEvents, 1)
	assert.Empty(t, link.ResultEvents[0].Content)
	assert.Equal(t, 15, link.ResultEvents[0].ContentLength)
	assert.Equal(t, "errored", link.ResultEvents[0].Status)

	origin, id := "peer-example", "peer-example~imported"
	imported := ArtifactImportedSession{Origin: origin, GID: id, ImportedSessionID: id, ManifestHash: strings.Repeat("a", 64)}
	write := db.SessionBatchWrite{Session: db.Session{ID: id, Machine: origin, Agent: "claude"}, Messages: []db.Message{{SessionID: id, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: "error: failed"}}}}, Signals: db.SessionSignalUpdate{ToolFailureSignalCount: 1, ToolRetryCount: 1, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}, ReplaceMessages: true}
	result, err := database.ApplyArtifactImportedSession(t.Context(), imported, write)
	require.NoError(t, err)
	require.True(t, result.Written)
	importedSession, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, importedSession)
	assert.Zero(t, importedSession.ToolFailureSignalCount)
	assert.Zero(t, importedSession.ToolRetryCount)
	assert.Zero(t, importedSession.QualitySignalVersion)
}
