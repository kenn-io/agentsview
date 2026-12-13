package parser

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parsertest/grokfixture"
)

func TestGrokAgentHostParseUsageOnlySession(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000001"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")

	writeGrokFixtureFile(t, metaPath, `{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000001",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764594000000,
		"title": "Example Grok 2.x session",
		"isArchived": false,
		"workspacePaths": ["/workspace/example-app"]
	}`)
	writeGrokFixtureFile(t, filepath.Join(sessionDir, "usage.json"), `{
		"sessionId": "00000000-0000-4000-8000-000000000001",
		"updatedAt": "2026-12-01T13:00:00.000Z",
		"session": {
			"inputTokens": 2500,
			"outputTokens": 70,
			"cachedReadTokens": 1500,
			"cacheCreationTokens": 200,
			"reasoningTokens": 15,
			"totalTokens": 2570,
			"modelCalls": 6,
			"turnCount": 4,
			"primaryModelId": "grok-example"
		},
		"turns": [
			{
				"turnNumber": 1,
				"endedAt": "2026-12-01T12:10:00.000Z",
				"turnId": "t1",
				"modelUsage": {
					"grok-example": {
						"inputTokens": 1000,
						"outputTokens": 20,
						"cachedReadTokens": 800,
						"cacheCreationTokens": 0,
						"reasoningTokens": 6,
						"costUsdTicks": 500000000
					}
				}
			},
			{
				"turnNumber": 2,
				"endedAt": "2026-12-01T12:20:00.000Z",
				"turnId": "t-empty",
				"modelUsage": {}
			},
			{
				"turnNumber": 3,
				"endedAt": "2026-12-01T12:50:00.000Z",
				"turnId": "t2",
				"modelUsage": {
					"grok-example": {
						"inputTokens": 500,
						"outputTokens": 10,
						"cachedReadTokens": 400,
						"cacheCreationTokens": 0,
						"reasoningTokens": 4
					},
					"claude-example": {
						"inputTokens": 1000,
						"outputTokens": 40,
						"cachedReadTokens": 300,
						"cacheCreationTokens": 200,
						"reasoningTokens": 5
					}
				}
			},
			{
				"turnNumber": 4,
				"endedAt": "2026-12-01T12:55:00.000Z",
				"turnId": "usage:sub-1",
				"modelUsage": {
					"grok-example": {
						"inputTokens": 250,
						"outputTokens": 12,
						"cachedReadTokens": 100,
						"cacheCreationTokens": 0,
						"reasoningTokens": 3
					}
				}
			}
		]
	}`)

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)

	sess := result.Session
	assert.Equal(t, "grok:"+sessionID, sess.ID)
	assert.Equal(t, AgentGrok, sess.Agent)
	assert.Equal(t, sessionID, sess.SourceSessionID)
	assert.Equal(t, "example_app", sess.Project)
	assert.Equal(t, "/workspace/example-app", sess.Cwd)
	assert.Equal(t, "Example Grok 2.x session", sess.SessionName)
	assert.Equal(t, "Example Grok 2.x session", sess.FirstMessage)
	assert.Equal(t, TranscriptFidelitySummary, sess.TranscriptFidelity)
	assert.Equal(t, "grok-agent-host-summary-v1", sess.SourceVersion)
	assert.Equal(t, time.UnixMilli(1764590400000).UTC(), sess.StartedAt)
	assert.Equal(t, time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC), sess.EndedAt)
	assert.Equal(t, 4, sess.UserMessageCount)
	assert.Equal(t, 8, sess.MessageCount)
	assert.True(t, sess.CountsAuthoritative)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 82, sess.TotalOutputTokens)
	assert.False(t, result.replacesStored)

	require.Len(t, result.UsageEvents, 4)

	assert.Equal(t, ParsedUsageEvent{
		SessionID:                "grok:" + sessionID,
		Source:                   "session",
		Model:                    "grok-example",
		InputTokens:              200,
		OutputTokens:             20,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     800,
		ReasoningTokens:          6,
		Cost:                     &money.Money{Microdollars: 50_000},
		OccurredAt:               "2026-12-01T12:10:00Z",
		DedupKey:                 "session:grok:" + sessionID + ":turn-1:grok-example",
	}, result.UsageEvents[0])

	// Turn 3 (sorted alphabetically by model): claude-example subtracts both cache read and cache creation.
	assert.Equal(t, ParsedUsageEvent{
		SessionID:                "grok:" + sessionID,
		Source:                   "session",
		Model:                    "claude-example",
		InputTokens:              500,
		OutputTokens:             40,
		CacheCreationInputTokens: 200,
		CacheReadInputTokens:     300,
		ReasoningTokens:          5,
		OccurredAt:               "2026-12-01T12:50:00Z",
		DedupKey:                 "session:grok:" + sessionID + ":turn-3:claude-example",
	}, result.UsageEvents[1])

	assert.Equal(t, ParsedUsageEvent{
		SessionID:                "grok:" + sessionID,
		Source:                   "session",
		Model:                    "grok-example",
		InputTokens:              100,
		OutputTokens:             10,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     400,
		ReasoningTokens:          4,
		OccurredAt:               "2026-12-01T12:50:00Z",
		DedupKey:                 "session:grok:" + sessionID + ":turn-3:grok-example",
	}, result.UsageEvents[2])

	assert.Equal(t, ParsedUsageEvent{
		SessionID:                "grok:" + sessionID,
		Source:                   "session",
		Model:                    "grok-example",
		InputTokens:              150,
		OutputTokens:             12,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     100,
		ReasoningTokens:          3,
		OccurredAt:               "2026-12-01T12:55:00Z",
		DedupKey:                 "session:grok:" + sessionID + ":turn-4:grok-example",
	}, result.UsageEvents[3])
}

func TestGrokAgentHostParseSQLiteTranscript(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000010"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")

	store := grokfixture.Open(t, sqlitePath, false)

	promptTime := time.Date(2026, 12, 1, 12, 0, 10, 0, time.UTC).UnixMilli()
	readStart := time.Date(2026, 12, 1, 12, 0, 12, 0, time.UTC).UnixMilli()
	readDone := time.Date(2026, 12, 1, 12, 0, 14, 0, time.UTC).UnixMilli()
	thoughtTime := time.Date(2026, 12, 1, 12, 0, 20, 0, time.UTC).UnixMilli()
	cmdStart := time.Date(2026, 12, 1, 12, 0, 21, 0, time.UTC).UnixMilli()
	cmdDone := time.Date(2026, 12, 1, 12, 0, 25, 0, time.UTC).UnixMilli()
	finalTextTime := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC).UnixMilli()

	// Message blobs (AI-SDK JSON). Injected context without <user_query> is skipped.
	sysBlob := store.PutJSON(map[string]any{
		"role": "system", "content": "You are a coding assistant.",
	})
	contextBlob := store.PutJSON(map[string]any{
		"role": "user", "content": "<user_info>OS: linux\nWorkspace: /workspace/demo</user_info>",
	})
	userBlob := store.PutJSON(map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "<user_info>branch: main</user_info>"},
			map[string]any{"type": "text", "text": "<timestamp>2026-12-01T12:00:00Z</timestamp>\n<user_query>Inspect parser.go and run tests</user_query>"},
		},
		"providerOptions": map[string]any{"cursor": map[string]any{"requestId": "req-1"}},
	})
	assistantCallBlob := store.PutJSON(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "reasoning", "text": "Checking parser.go first."},
			map[string]any{"type": "text", "text": "I will read parser.go now."},
			map[string]any{"type": "tool-call", "toolCallId": "call-read-1", "toolName": "read_file", "args": map[string]any{"target_file": "parser.go"}},
			map[string]any{"type": "tool-call", "toolCallId": "call-spawn-1", "toolName": "spawn_subagent", "args": map[string]any{"prompt": "audit"}},
		},
		"providerOptions": map[string]any{"cursor": map[string]any{"modelName": "grok-4.7-build"}},
	})
	toolResultBlob := store.PutJSON(map[string]any{
		"role": "tool",
		"content": []any{
			map[string]any{"type": "tool-result", "toolCallId": "call-read-1", "toolName": "read_file", "result": "package parser"},
			map[string]any{"type": "tool-result", "toolCallId": "call-spawn-1", "toolName": "spawn_subagent", "result": map[string]any{"subagent_id": "00000000-0000-4000-8000-000000000099"}},
		},
	})
	assistantErrCallBlob := store.PutJSON(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "reasoning", "text": ""},
			map[string]any{"type": "tool-call", "toolCallId": "call-cmd-1", "toolName": "run_terminal_command", "args": map[string]any{"command": "go test ./..."}},
		},
	})
	toolErrResultBlob := store.PutJSON(map[string]any{
		"role": "tool",
		"content": []any{
			map[string]any{"type": "tool-result", "toolCallId": "call-cmd-1", "toolName": "run_terminal_command", "result": "exit status 1"},
		},
		"providerOptions": map[string]any{
			"cursor": map[string]any{
				"highLevelToolCallResult": map[string]any{
					"outputDigest": map[string]any{"failure": map[string]any{"exitCode": 1}},
				},
			},
		},
	})
	finalAssistantBlob := store.PutJSON(map[string]any{
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "All issues fixed."}},
	})

	turnBlob := store.PutTurn("req-1", "Inspect parser.go and run tests", promptTime, [][32]byte{
		store.PutToolStep("call-read-1", readStart, readDone),
		store.PutThoughtStep("Run tests to verify the fix.", thoughtTime),
		store.PutToolStep("call-cmd-1", cmdStart, cmdDone),
		store.PutAssistantStep("All issues fixed.", finalTextTime),
	})
	store.WriteRoot(
		[][32]byte{
			sysBlob, contextBlob, userBlob,
			assistantCallBlob, toolResultBlob,
			assistantErrCallBlob, toolErrResultBlob,
			finalAssistantBlob,
		},
		[][32]byte{turnBlob},
		"grok-4.7-turn-default",
		promptTime,
	)

	writeGrokFixtureFile(t, metaPath, fmt.Sprintf(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000010",
		"origin": "host-native",
		"createdAtMs": %d,
		"updatedAtMs": %d,
		"title": "Inspect parser.go",
		"isArchived": false,
		"workspacePaths": ["/workspace/sqlite-project"]
	}`, promptTime, finalTextTime))

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)

	sess := result.Session
	assert.Equal(t, "grok:"+sessionID, sess.ID)
	assert.Equal(t, "sqlite_project", sess.Project)
	assert.Equal(t, "/workspace/sqlite-project", sess.Cwd)
	assert.Equal(t, "Inspect parser.go", sess.SessionName)
	assert.Equal(t, "Inspect parser.go and run tests", sess.FirstMessage)
	assert.Equal(t, TranscriptFidelityFull, sess.TranscriptFidelity)
	assert.Equal(t, "grok-agent-host-v1", sess.SourceVersion)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, 7, sess.MessageCount)
	assert.True(t, result.replacesStored)
	assert.Equal(t, time.UnixMilli(promptTime).UTC(), sess.StartedAt)
	assert.Equal(t, time.UnixMilli(finalTextTime).UTC(), sess.EndedAt)

	require.Len(t, result.Messages, 7)

	// 0: User prompt extracted from <user_query>; injected context skipped.
	assert.Equal(t, RoleUser, result.Messages[0].Role)
	assert.Equal(t, "Inspect parser.go and run tests", result.Messages[0].Content)
	assert.Equal(t, time.UnixMilli(promptTime).UTC(), result.Messages[0].Timestamp)

	// 1: Assistant message with inline reasoning, explicit model, read_file + spawn_subagent calls.
	m1 := result.Messages[1]
	assert.Equal(t, RoleAssistant, m1.Role)
	assert.Equal(t, "grok-4.7-build", m1.Model)
	assert.Equal(t, "Checking parser.go first.", m1.ThinkingText)
	require.NotNil(t, m1.DialogueText)
	assert.Equal(t, "I will read parser.go now.", *m1.DialogueText)
	require.Len(t, m1.ToolCalls, 2)
	assert.Equal(t, "call-read-1", m1.ToolCalls[0].ToolUseID)
	assert.Equal(t, "Read", m1.ToolCalls[0].Category)
	require.Len(t, m1.ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "started", m1.ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, "completed", m1.ToolCalls[0].ResultEvents[1].Status)
	assert.Equal(t, "package parser", m1.ToolCalls[0].ResultEvents[1].Content)
	assert.Equal(t, time.UnixMilli(readDone).UTC(), m1.ToolCalls[0].ResultEvents[1].Timestamp)
	assert.Equal(t, "grok:00000000-0000-4000-8000-000000000099", m1.ToolCalls[1].SubagentSessionID)
	require.Len(t, m1.ToolCalls[1].ResultEvents, 1)
	assert.JSONEq(t, `{"subagent_id":"00000000-0000-4000-8000-000000000099"}`, m1.ToolCalls[1].ResultEvents[0].Content)

	// 2 & 3: Tool result carrier rows.
	require.Len(t, result.Messages[2].ToolResults, 1)
	assert.Equal(t, "package parser", result.Messages[2].ToolResults[0].DecodedContent())
	require.Len(t, result.Messages[3].ToolResults, 1)
	assert.JSONEq(t, `{"subagent_id":"00000000-0000-4000-8000-000000000099"}`, result.Messages[3].ToolResults[0].DecodedContent())

	// 4: Assistant message whose thinking came from turn step protobuf + fallback turnModel.
	m4 := result.Messages[4]
	assert.Equal(t, RoleAssistant, m4.Role)
	assert.Equal(t, "grok-4.7-turn-default", m4.Model)
	assert.Equal(t, "Run tests to verify the fix.", m4.ThinkingText)
	require.Len(t, m4.ToolCalls, 1)
	require.Len(t, m4.ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "errored", m4.ToolCalls[0].ResultEvents[1].Status)

	// 5: Errored tool result carrier row.
	require.Len(t, result.Messages[5].ToolResults, 1)
	assert.Equal(t, "call-cmd-1", result.Messages[5].ToolResults[0].ToolUseID)

	// 6: Final assistant message timed by STEP_ASSISTANT.
	assert.Equal(t, RoleAssistant, result.Messages[6].Role)
	assert.Equal(t, "All issues fixed.", result.Messages[6].Content)
	assert.Equal(t, time.UnixMilli(finalTextTime).UTC(), result.Messages[6].Timestamp)
}

func TestGrokAgentHostParseSQLiteCompaction(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000013"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")

	store := grokfixture.Open(t, sqlitePath, false)
	t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC).UnixMilli()

	// Realistic compaction shape: earlier prompt retained before boundary,
	// compaction summary replaces prior replies/tool calls, replayed prompt
	// blob after the boundary is consumed once, while distinct post-compaction
	// turns with identical text (different requestId / blob ID) are preserved.
	sysBlob := store.PutJSON(map[string]any{"role": "system", "content": "System instructions."})
	earlyPrompt := store.PutJSON(map[string]any{
		"role":            "user",
		"content":         "<user_query>Continue</user_query>",
		"providerOptions": map[string]any{"cursor": map[string]any{"requestId": "req-1"}},
	})
	summaryBlob := store.PutJSON(map[string]any{
		"role": "user", "content": "[Previous conversation summary]: Investigated parser layout.",
	})
	newPrompt1 := store.PutJSON(map[string]any{
		"role":            "user",
		"content":         "<user_query>Continue</user_query>",
		"providerOptions": map[string]any{"cursor": map[string]any{"requestId": "req-2"}},
	})
	newReply1 := store.PutJSON(map[string]any{
		"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Running tests now."}},
	})
	newPrompt2 := store.PutJSON(map[string]any{
		"role":            "user",
		"content":         "<user_query>Continue</user_query>",
		"providerOptions": map[string]any{"cursor": map[string]any{"requestId": "req-3"}},
	})
	newReply2 := store.PutJSON(map[string]any{
		"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Tests finished."}},
	})

	store.WriteRoot(
		[][32]byte{
			sysBlob, earlyPrompt, summaryBlob, earlyPrompt,
			newPrompt1, newReply1, newPrompt2, newReply2,
		},
		nil, "grok-4.7-build", t0,
	)
	writeGrokFixtureFile(t, metaPath, fmt.Sprintf(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000013",
		"origin": "cli",
		"createdAtMs": %d,
		"updatedAtMs": %d,
		"title": "Compacted Grok 2.x",
		"workspacePaths": ["/workspace/compact-app"]
	}`, t0, t0+100_000))

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)
	assert.False(t, result.replacesStored, "compacted root must not overwrite archived pre-compaction turns")
	assert.Equal(t, 3, result.Session.UserMessageCount)
	require.Len(t, result.Messages, 6)
	assert.Equal(t, "Continue", result.Messages[0].Content)
	assert.True(t, result.Messages[1].IsCompactBoundary)
	assert.True(t, result.Messages[1].IsSystem)
	assert.Contains(t, result.Messages[1].Content, "Investigated parser layout.")
	assert.Equal(t, "Continue", result.Messages[2].Content)
	assert.Equal(t, "Running tests now.", result.Messages[3].Content)
	assert.Equal(t, "Continue", result.Messages[4].Content)
	assert.Equal(t, "Tests finished.", result.Messages[5].Content)
}

func TestGrokAgentHostParseSQLiteRepeatedReplies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000012"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")

	store := grokfixture.Open(t, sqlitePath, false)

	promptTime := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC).UnixMilli()
	firstThoughtTime := time.Date(2026, 12, 1, 13, 0, 5, 0, time.UTC).UnixMilli()
	firstReplyTime := time.Date(2026, 12, 1, 13, 0, 6, 0, time.UTC).UnixMilli()
	toolStartTime := time.Date(2026, 12, 1, 13, 0, 10, 0, time.UTC).UnixMilli()
	toolDoneTime := time.Date(2026, 12, 1, 13, 0, 12, 0, time.UTC).UnixMilli()
	secondThoughtTime := time.Date(2026, 12, 1, 13, 0, 20, 0, time.UTC).UnixMilli()
	secondReplyTime := time.Date(2026, 12, 1, 13, 0, 22, 0, time.UTC).UnixMilli()
	thirdReplyTime := time.Date(2026, 12, 1, 13, 0, 30, 0, time.UTC).UnixMilli()

	userBlob := store.PutJSON(map[string]any{
		"role":            "user",
		"content":         "<user_query>Run two checks</user_query>",
		"providerOptions": map[string]any{"cursor": map[string]any{"requestId": "req-repeat"}},
	})
	replyBlob := store.PutJSON(map[string]any{
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "Checking status."}},
	})
	toolCallBlob := store.PutJSON(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{"type": "tool-call", "toolCallId": "call-check-1", "toolName": "run_command", "args": map[string]any{"command": "echo ok"}},
		},
	})
	toolResultBlob := store.PutJSON(map[string]any{
		"role": "tool",
		"content": []any{
			map[string]any{"type": "tool-result", "toolCallId": "call-check-1", "toolName": "run_command", "result": "ok"},
		},
	})
	plainReplyBlob := store.PutJSON(map[string]any{
		"role": "assistant", "content": "Checking status.",
	})

	turnBlob := store.PutTurn("req-repeat", "Run two checks", promptTime, [][32]byte{
		store.PutThoughtStep("Initial reasoning before tool call.", firstThoughtTime),
		store.PutAssistantStep("Checking status.", firstReplyTime),
		store.PutToolStep("call-check-1", toolStartTime, toolDoneTime),
		store.PutThoughtStep("Follow-up reasoning after tool call.", secondThoughtTime),
		store.PutAssistantStep("Checking status.", secondReplyTime),
		store.PutAssistantStep("Checking status.", thirdReplyTime),
	})
	store.WriteRoot(
		[][32]byte{userBlob, replyBlob, toolCallBlob, toolResultBlob, replyBlob, plainReplyBlob},
		[][32]byte{turnBlob},
		"", promptTime,
	)
	writeGrokFixtureFile(t, metaPath, fmt.Sprintf(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000012",
		"origin": "cli",
		"createdAtMs": %d,
		"updatedAtMs": %d,
		"title": "Repeated replies",
		"workspacePaths": ["/workspace/repeat-app"]
	}`, promptTime, thirdReplyTime))

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)
	require.Len(t, result.Messages, 6)

	assert.Equal(t, "Initial reasoning before tool call.", result.Messages[1].ThinkingText)
	assert.Equal(t, time.UnixMilli(firstThoughtTime).UTC(), result.Messages[1].Timestamp)

	assert.Equal(t, "Follow-up reasoning after tool call.", result.Messages[4].ThinkingText)
	assert.Equal(t, time.UnixMilli(secondThoughtTime).UTC(), result.Messages[4].Timestamp)

	assert.Empty(t, result.Messages[5].ThinkingText)
	assert.Equal(t, time.UnixMilli(thirdReplyTime).UTC(), result.Messages[5].Timestamp)
}

func TestGrokAgentHostEmptyAndCorruptRoot(t *testing.T) {
	t.Parallel()

	t.Run("empty root falls back to summary", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionID := "00000000-0000-4000-8000-000000000011"
		sessionDir := filepath.Join(root, sessionID)
		metaPath := filepath.Join(sessionDir, "meta.json")

		store := grokfixture.Open(t, filepath.Join(sessionDir, "session.sqlite"), false)
		store.PutItem("sessionManifest", map[string]any{
			"latestRootBlobIdHex": grokAgentHostEmptyBlobHex,
			"createdAtMs":         1764590400000,
			"origin":              "cli",
		})
		writeGrokFixtureFile(t, metaPath, `{
			"schemaVersion": 1,
			"sessionId": "00000000-0000-4000-8000-000000000011",
			"createdAtMs": 1764590400000,
			"updatedAtMs": 1764590500000,
			"title": "Empty root with usage",
			"workspacePaths": ["/workspace/empty-root"]
		}`)
		writeGrokFixtureFile(t, filepath.Join(sessionDir, "usage.json"), `{
			"sessionId": "00000000-0000-4000-8000-000000000011",
			"turns": [{
				"turnNumber": 1,
				"endedAt": "2026-12-01T12:01:00Z",
				"modelUsage": {"grok-example": {"inputTokens": 400, "outputTokens": 25}}
			}]
		}`)

		result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
		require.NoError(t, err)
		assert.Equal(t, TranscriptFidelitySummary, result.Session.TranscriptFidelity)
		assert.Equal(t, "grok-agent-host-summary-v1", result.Session.SourceVersion)
		require.Len(t, result.UsageEvents, 1)
		assert.Equal(t, 400, result.UsageEvents[0].InputTokens)
		assert.Equal(t, 25, result.UsageEvents[0].OutputTokens)
	})

	t.Run("undecodable root blob returns error", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionID := "00000000-0000-4000-8000-000000000014"
		sessionDir := filepath.Join(root, sessionID)
		metaPath := filepath.Join(sessionDir, "meta.json")

		store := grokfixture.Open(t, filepath.Join(sessionDir, "session.sqlite"), false)
		// Truncated varint/length-delimited wire bytes fail agProtoParse.
		badRoot := store.PutBlob([]byte{0x0a, 0xff, 0xff})
		store.PutItem("sessionManifest", map[string]any{
			"latestRootBlobIdHex": hex.EncodeToString(badRoot[:]),
		})
		writeGrokFixtureFile(t, metaPath, `{
			"schemaVersion": 1,
			"createdAtMs": 1764590400000,
			"updatedAtMs": 1764590500000,
			"title": "Corrupt root",
			"workspacePaths": ["/workspace/corrupt"]
		}`)

		_, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode root blob")
	})
}

func TestGrokAgentHostDiscoveryAndPrecedence(t *testing.T) {
	t.Parallel()

	legacyRoot := t.TempDir()
	agentHostRoot := t.TempDir()

	sharedID := "00000000-0000-4000-8000-000000000101"
	legacyOnlyID := "00000000-0000-4000-8000-000000000102"
	unifiedOnlyID := "00000000-0000-4000-8000-000000000103"

	// Legacy 1.x root also contains Grok 2.x prompt_history.jsonl, which must be ignored.
	writeGrokFixtureFile(t, filepath.Join(legacyRoot, "%2Fworkspace%2Fapp", "prompt_history.jsonl"), `{"prompt":"hello"}`+"\n")
	legacyShared := grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", sharedID)
	legacyOnly := grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", legacyOnlyID)
	writeGrokFixtureFile(t, legacyShared, `{"summary":"Legacy copy"}`)
	writeGrokFixtureFile(t, legacyOnly, `{"summary":"Legacy only"}`)

	sharedMeta := filepath.Join(agentHostRoot, sharedID, "meta.json")
	unifiedMeta := filepath.Join(agentHostRoot, unifiedOnlyID, "meta.json")
	writeGrokFixtureFile(t, sharedMeta, `{"schemaVersion":1,"title":"Unified copy","workspacePaths":["/workspace/app"]}`)
	writeGrokFixtureFile(t, unifiedMeta, `{"schemaVersion":1,"title":"Unified only","workspacePaths":["/workspace/app"]}`)

	for _, roots := range [][]string{
		{legacyRoot, agentHostRoot},
		{agentHostRoot, legacyRoot},
	} {
		provider, ok := NewProvider(AgentGrok, ProviderConfig{Roots: roots})
		require.True(t, ok)

		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		paths := make([]string, len(sources))
		for i, s := range sources {
			paths[i] = filepath.Clean(s.DisplayPath)
		}
		assert.ElementsMatch(t, []string{
			filepath.Clean(sharedMeta),
			filepath.Clean(unifiedMeta),
			filepath.Clean(legacyOnly),
		}, paths)

		// FindSource by rawID prefers 2.x for sharedID.
		found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sharedID})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, filepath.Clean(sharedMeta), filepath.Clean(found.DisplayPath))

		// FindSource by shadowed legacy StoredFilePath upgrades to 2.x.
		upgraded, ok, err := provider.FindSource(t.Context(), FindSourceRequest{StoredFilePath: legacyShared})
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, filepath.Clean(sharedMeta), filepath.Clean(upgraded.DisplayPath))

		// Changed path on shadowed legacy file yields no source.
		changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: legacyShared})
		require.NoError(t, err)
		assert.Empty(t, changed)

		// Changed path on unshadowed legacy file still resolves.
		changedLegacy, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: legacyOnly})
		require.NoError(t, err)
		require.Len(t, changedLegacy, 1)
	}
}

func TestGrokAgentHostChangedPathAndFingerprint(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000301"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	usagePath := filepath.Join(sessionDir, "usage.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")
	walPath := filepath.Join(sessionDir, "session.sqlite-wal")
	shmPath := filepath.Join(sessionDir, "session.sqlite-shm")

	writeGrokFixtureFile(t, metaPath, `{"schemaVersion":1,"title":"FP test"}`)
	writeGrokFixtureFile(t, usagePath, `{"turns":[]}`)
	writeGrokFixtureFile(t, sqlitePath, "sqlite-v1")
	writeGrokFixtureFile(t, shmPath, "shm-v1")

	provider := newGrokTestProvider(t, root)

	for _, tracked := range []string{metaPath, usagePath, sqlitePath, walPath} {
		if tracked == walPath {
			writeGrokFixtureFile(t, walPath, strings.Repeat("w", 64))
		}
		changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: tracked})
		require.NoError(t, err)
		require.Len(t, changed, 1, "tracked companion %s should map to meta.json", filepath.Base(tracked))
		assert.Equal(t, filepath.Clean(metaPath), filepath.Clean(changed[0].DisplayPath))
	}

	// -shm is mutated by read-only readers and must not trigger watcher events.
	shmChanged, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: shmPath})
	require.NoError(t, err)
	assert.Empty(t, shmChanged)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	// Header-only (<=32-byte) WAL without frames must match absent WAL.
	require.NoError(t, os.Remove(walPath))
	fpNoWAL, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	writeGrokFixtureFile(t, walPath, strings.Repeat("h", 32))
	fpHeaderOnlyWAL, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.Equal(t, fpNoWAL.Hash, fpHeaderOnlyWAL.Hash, "header-only WAL without frames must not change fingerprint")

	// WAL with committed frames (>32 bytes) must change the fingerprint.
	writeGrokFixtureFile(t, walPath, strings.Repeat("w", 64))
	fpWithWAL, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fpNoWAL.Hash, fpWithWAL.Hash)

	// Same-size, same-mtime edit to usage.json must change the content hash.
	stamp := time.Unix(1764590400, 0)
	require.NoError(t, os.WriteFile(usagePath, []byte(`{"turns":[]}`), 0o644))
	require.NoError(t, os.Chtimes(usagePath, stamp, stamp))
	fpBase, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(usagePath, []byte(`{"other":[]}`), 0o644))
	require.NoError(t, os.Chtimes(usagePath, stamp, stamp))
	fpEdited, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fpBase.Hash, fpEdited.Hash)

	// Missing meta.json: companion write returns no source; removing a companion returns meta.json for tombstone handling.
	require.NoError(t, os.Remove(metaPath))
	missingWrite, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path: usagePath, EventKind: "write",
	})
	require.NoError(t, err)
	assert.Empty(t, missingWrite)

	require.NoError(t, os.Remove(usagePath))
	missingRemove, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path: usagePath, EventKind: "remove",
	})
	require.NoError(t, err)
	require.Len(t, missingRemove, 1)
	assert.Equal(t, filepath.Clean(metaPath), filepath.Clean(missingRemove[0].DisplayPath))
}

func TestGrokAgentHostFirstImportAfterTwoCompactions(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "00000000-0000-4000-8000-000000000033")
	store := grokfixture.Open(t, filepath.Join(dir, "session.sqlite"), false)
	meta := filepath.Join(dir, "meta.json")
	writeGrokFixtureFile(t, meta, `{"origin":"host-native"}`)
	u1 := store.PutBlob([]byte(`{"role":"user","content":"<user_query>Read file</user_query>"}`))
	call := store.PutBlob([]byte(`{"role":"assistant","content":[{"type":"tool-call","toolName":"Read","toolCallId":"c1","args":{"path":"test.txt"}}]}`))
	result := store.PutBlob([]byte(`{"role":"tool","content":[{"type":"tool-result","toolCallId":"c1","result":"oak"}]}`))
	reply := store.PutBlob([]byte(`{"role":"assistant","content":"oak"}`))
	s1 := store.PutBlob([]byte(`{"role":"user","content":"[Previous conversation summary]: First."}`))
	u2 := store.PutBlob([]byte(`{"role":"user","content":"<user_query>Repeat</user_query>"}`))
	s2 := store.PutBlob([]byte(`{"role":"user","content":"[Previous conversation summary]: Second."}`))
	// Field 13 points to one record per compaction in chronological order.
	segment := func(summary [32]byte, messages ...[32]byte) [32]byte {
		var data []byte
		for _, id := range messages {
			data = append(data, grokfixture.PBBytes(1, id[:])...)
		}
		return store.PutBlob(append(data, grokfixture.PBBytes(4, summary[:])...))
	}
	first := segment(s1, u1, call, result, reply)
	second := segment(s2, u1, u2, reply)
	root := grokfixture.PBBytes(1, s2[:])
	root = append(root, grokfixture.PBBytes(1, u2[:])...)
	root = append(root, grokfixture.PBBytes(13, first[:])...)
	root = append(root, grokfixture.PBBytes(13, second[:])...)
	id := store.PutBlob(root)
	store.PutItem("sessionManifest", map[string]string{"latestRootBlobIdHex": hex.EncodeToString(id[:])})

	got, err := ParseGrokAgentHostSession(t.Context(), meta, "local")
	require.NoError(t, err)
	assert.Equal(t, 2, got.Session.UserMessageCount)
	require.Len(t, got.Messages, 8)
	assert.Equal(t, "Read file", got.Messages[0].Content)
	require.Len(t, got.Messages[1].ToolCalls, 1)
	assert.Equal(t, "Read", got.Messages[1].ToolCalls[0].ToolName)
	require.Len(t, got.Messages[2].ToolResults, 1)
	assert.Equal(t, "oak", got.Messages[2].ToolResults[0].DecodedContent())
	assert.Equal(t, "oak", got.Messages[3].Content)
	assert.Equal(t, "First.", got.Messages[4].Content)
	assert.Equal(t, "Repeat", got.Messages[5].Content)
	assert.Equal(t, "oak", got.Messages[6].Content)
	assert.Equal(t, "Second.", got.Messages[7].Content)
}
