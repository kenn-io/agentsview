package parser

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

type grokAgentHostSQLiteFixture struct {
	t      *testing.T
	db     *sql.DB
	dbPath string
}

func newGrokAgentHostSQLiteFixture(t *testing.T, dbPath string) *grokAgentHostSQLiteFixture {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS cursorDiskKV (
			key TEXT UNIQUE ON CONFLICT REPLACE,
			value BLOB
		);
		CREATE TABLE IF NOT EXISTS ItemTable (
			key TEXT UNIQUE ON CONFLICT REPLACE,
			value BLOB
		);
	`)
	require.NoError(t, err)
	return &grokAgentHostSQLiteFixture{t: t, db: conn, dbPath: dbPath}
}

func (f *grokAgentHostSQLiteFixture) putBlob(data []byte) [32]byte {
	f.t.Helper()
	sum := sha256.Sum256(data)
	key := grokAgentHostBlobPrefix + hex.EncodeToString(sum[:])
	_, err := f.db.ExecContext(
		f.t.Context(),
		`INSERT OR REPLACE INTO cursorDiskKV (key, value) VALUES (?, ?)`,
		key, data,
	)
	require.NoError(f.t, err)
	return sum
}

func (f *grokAgentHostSQLiteFixture) putJSON(payload any) [32]byte {
	f.t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(f.t, err)
	return f.putBlob(raw)
}

func (f *grokAgentHostSQLiteFixture) putItem(name string, payload any) {
	f.t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(f.t, err)
	_, err = f.db.ExecContext(
		f.t.Context(),
		`INSERT OR REPLACE INTO ItemTable (key, value) VALUES (?, ?)`,
		"agentHost:"+name, raw,
	)
	require.NoError(f.t, err)
}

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
			"primaryModelId": "grok-example",
			"modelUsage": {
				"grok-example": {
					"inputTokens": 1500,
					"outputTokens": 30,
					"cachedReadTokens": 1200,
					"cacheCreationTokens": 0,
					"reasoningTokens": 10,
					"totalTokens": 1530,
					"modelCalls": 5
				},
				"claude-example": {
					"inputTokens": 1000,
					"outputTokens": 40,
					"cachedReadTokens": 300,
					"cacheCreationTokens": 200,
					"reasoningTokens": 5,
					"totalTokens": 1040,
					"modelCalls": 1
				}
			}
		},
		"turns": [
			{
				"turnNumber": 1,
				"endedAt": "2026-12-01T12:10:00.000Z",
				"turnId": "t1",
				"inputTokens": 1000,
				"outputTokens": 20,
				"cachedReadTokens": 800,
				"cacheCreationTokens": 0,
				"reasoningTokens": 6,
				"totalTokens": 1020,
				"modelCalls": 3,
				"turnCount": 1,
				"primaryModelId": "grok-example",
				"modelUsage": {
					"grok-example": {
						"inputTokens": 1000,
						"outputTokens": 20,
						"cachedReadTokens": 800,
						"cacheCreationTokens": 0,
						"reasoningTokens": 6,
						"totalTokens": 1020,
						"modelCalls": 3,
						"costUsdTicks": 500000000
					}
				}
			},
			{
				"turnNumber": 2,
				"endedAt": "2026-12-01T12:20:00.000Z",
				"turnId": "t-empty",
				"inputTokens": 0,
				"outputTokens": 0,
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
						"reasoningTokens": 4,
						"totalTokens": 510,
						"modelCalls": 2
					},
					"claude-example": {
						"inputTokens": 1000,
						"outputTokens": 40,
						"cachedReadTokens": 300,
						"cacheCreationTokens": 200,
						"reasoningTokens": 5,
						"totalTokens": 1040,
						"modelCalls": 1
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
						"reasoningTokens": 3,
						"totalTokens": 262,
						"modelCalls": 1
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

	// Turn 1: grok-example with costUsdTicks.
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
		DedupKey:                 "session:grok:" + sessionID + ":t1:grok-example",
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
		DedupKey:                 "session:grok:" + sessionID + ":t2:claude-example",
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
		DedupKey:                 "session:grok:" + sessionID + ":t2:grok-example",
	}, result.UsageEvents[2])

	// Turn 4: usage:* turn is retained so subagent/stopped-turn billed usage is not lost.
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
		DedupKey:                 "session:grok:" + sessionID + ":usage:sub-1:grok-example",
	}, result.UsageEvents[3])
}

func TestGrokAgentHostUsageDedupAndFallbacks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000002"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")

	writeGrokFixtureFile(t, metaPath, `{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000002",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590460000,
		"workspacePaths": ["/workspace/dedup-app"]
	}`)
	// Duplicate turnId uses last-wins dedupe; turn without turnId falls back to turnNumber.
	writeGrokFixtureFile(t, filepath.Join(sessionDir, "usage.json"), `{
		"sessionId": "00000000-0000-4000-8000-000000000002",
		"turns": [
			{
				"turnNumber": 1,
				"turnId": "dup-turn",
				"endedAt": "2026-12-01T12:01:00Z",
				"modelUsage": {
					"grok-example": {"inputTokens": 100, "outputTokens": 10}
				}
			},
			{
				"turnNumber": 1,
				"turnId": "dup-turn",
				"endedAt": "2026-12-01T12:02:00Z",
				"modelUsage": {
					"grok-example": {"inputTokens": 300, "outputTokens": 30}
				}
			},
			{
				"turnNumber": 2,
				"modelUsage": {
					"grok-example": {"inputTokens": 200, "outputTokens": 20}
				}
			}
		]
	}`)

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)
	require.Len(t, result.UsageEvents, 2)
	assert.Equal(t, 300, result.UsageEvents[0].InputTokens)
	assert.Equal(t, 30, result.UsageEvents[0].OutputTokens)
	assert.Equal(t, "2026-12-01T12:02:00Z", result.UsageEvents[0].OccurredAt)
	assert.Equal(t, "session:grok:"+sessionID+":turn-2:grok-example", result.UsageEvents[1].DedupKey)
	assert.Equal(t, time.UnixMilli(1764590460000).UTC().Format(time.RFC3339Nano), result.UsageEvents[1].OccurredAt)
}

func TestGrokAgentHostParseSQLiteTranscript(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000010"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")

	f := newGrokAgentHostSQLiteFixture(t, sqlitePath)

	// Message blobs (AI-SDK JSON).
	sysBlob := f.putBlob([]byte(`{"role":"system","content":"You are a coding assistant."}`))
	envBlob := f.putBlob([]byte(`{"role":"user","content":"<user_info>OS: linux</user_info>\n<system_reminder>context</system_reminder>"}`))
	userBlob := f.putBlob([]byte(`{
		"role": "user",
		"content": [
			{"type": "text", "text": "<manually_attached_skills>skill-a</manually_attached_skills>"},
			{"type": "text", "text": "<timestamp>2026-12-01T12:00:00Z</timestamp>\n<user_query>Inspect parser.go and run tests</user_query>"}
		],
		"providerOptions": {"cursor": {"requestId": "req-1"}}
	}`))
	assistantCallBlob := f.putBlob([]byte(`{
		"role": "assistant",
		"content": [
			{"type": "reasoning", "text": "Checking parser.go first."},
			{"type": "text", "text": "I will read parser.go now."},
			{"type": "tool-call", "toolCallId": "call-read-1", "toolName": "read_file", "args": {"target_file": "parser.go"}},
			{"type": "tool-call", "toolCallId": "call-spawn-1", "toolName": "spawn_subagent", "args": {"prompt": "audit"}}
		],
		"providerOptions": {"cursor": {"modelName": "grok-4.7-build"}}
	}`))
	toolResultBlob := f.putBlob([]byte(`{
		"role": "tool",
		"content": [
			{"type": "tool-result", "toolCallId": "call-read-1", "toolName": "read_file", "result": "package parser"},
			{"type": "tool-result", "toolCallId": "call-spawn-1", "toolName": "spawn_subagent", "result": {"subagent_id": "00000000-0000-4000-8000-000000000099"}}
		]
	}`))
	assistantErrCallBlob := f.putBlob([]byte(`{
		"role": "assistant",
		"content": [
			{"type": "reasoning", "text": ""},
			{"type": "tool-call", "toolCallId": "call-cmd-1", "toolName": "run_terminal_command", "args": {"command": "go test ./..."}}
		]
	}`))
	toolErrResultBlob := f.putBlob([]byte(`{
		"role": "tool",
		"content": [
			{"type": "tool-result", "toolCallId": "call-cmd-1", "toolName": "run_terminal_command", "result": "exit status 1"}
		],
		"providerOptions": {"cursor": {"highLevelToolCallResult": {"outputDigest": {"failure": {"exitCode": 1}}}}}
	}`))
	compactionBlob := f.putBlob([]byte(`{
		"role": "user",
		"content": "[Previous conversation summary]: Read parser.go and saw failing tests."
	}`))
	finalAssistantBlob := f.putBlob([]byte(`{
		"role": "assistant",
		"content": [{"type": "text", "text": "All issues fixed."}]
	}`))

	// Turn timing protobuf blobs.
	promptTime := time.Date(2026, 12, 1, 12, 0, 10, 0, time.UTC).UnixMilli()
	readStart := time.Date(2026, 12, 1, 12, 0, 12, 0, time.UTC).UnixMilli()
	readDone := time.Date(2026, 12, 1, 12, 0, 14, 0, time.UTC).UnixMilli()
	thoughtTime := time.Date(2026, 12, 1, 12, 0, 20, 0, time.UTC).UnixMilli()
	cmdStart := time.Date(2026, 12, 1, 12, 0, 21, 0, time.UTC).UnixMilli()
	cmdDone := time.Date(2026, 12, 1, 12, 0, 25, 0, time.UTC).UnixMilli()
	finalTextTime := time.Date(2026, 12, 1, 12, 0, 30, 0, time.UTC).UnixMilli()

	promptProto := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: []byte("Inspect parser.go and run tests")},
		{num: 25, wire: pbWireVarint, varint: uint64(promptTime)},
	}))
	stepRead := f.putBlob(encodePB([]pbField{
		{num: 2, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 57, wire: pbWireBytes, bytes: []byte("call-read-1")},
			{num: 59, wire: pbWireVarint, varint: uint64(readStart)},
			{num: 60, wire: pbWireVarint, varint: uint64(readDone)},
		})},
	}))
	stepThink := f.putBlob(encodePB([]pbField{
		{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("Run tests to verify the fix.")},
			{num: 3, wire: pbWireVarint, varint: uint64(thoughtTime)},
		})},
	}))
	stepCmd := f.putBlob(encodePB([]pbField{
		{num: 2, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 57, wire: pbWireBytes, bytes: []byte("call-cmd-1")},
			{num: 59, wire: pbWireVarint, varint: uint64(cmdStart)},
			{num: 60, wire: pbWireVarint, varint: uint64(cmdDone)},
		})},
	}))
	stepFinal := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("All issues fixed.")},
			{num: 2, wire: pbWireVarint, varint: uint64(finalTextTime)},
		})},
	}))
	turnBlob := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: promptProto[:]},
			{num: 2, wire: pbWireBytes, bytes: stepRead[:]},
			{num: 2, wire: pbWireBytes, bytes: stepThink[:]},
			{num: 2, wire: pbWireBytes, bytes: stepCmd[:]},
			{num: 2, wire: pbWireBytes, bytes: stepFinal[:]},
			{num: 3, wire: pbWireBytes, bytes: []byte("req-1")},
		})},
	}))

	rootBlob := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: sysBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: envBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: userBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: assistantCallBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: toolResultBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: assistantErrCallBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: toolErrResultBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: compactionBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: finalAssistantBlob[:]},
		{num: 8, wire: pbWireBytes, bytes: turnBlob[:]},
		{num: 9, wire: pbWireBytes, bytes: []byte("file:///workspace/sqlite-fallback-project")},
		{num: 26, wire: pbWireVarint, varint: uint64(promptTime)},
	}))
	rootHex := hex.EncodeToString(rootBlob[:])

	f.putItem("sessionManifest", map[string]any{
		"latestRootBlobIdHex": rootHex,
		"createdAtMs":         promptTime,
		"origin":              "host-native",
	})
	f.putItem("listingProjection", map[string]any{
		"title": "SQLite fallback title",
	})
	f.putItem("turnModel", map[string]any{
		"modelId": "grok-4.7-turn-default",
	})

	// meta.json intentionally omits title and workspacePaths to exercise SQLite fallbacks.
	writeGrokFixtureFile(t, metaPath, `{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000010",
		"origin": "host-native",
		"createdAtMs": 0,
		"updatedAtMs": 0,
		"isArchived": false,
		"workspacePaths": []
	}`)

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)

	sess := result.Session
	assert.Equal(t, "grok:"+sessionID, sess.ID)
	assert.Equal(t, "sqlite_fallback_project", sess.Project)
	assert.Equal(t, filepath.FromSlash("/workspace/sqlite-fallback-project"), sess.Cwd)
	assert.Equal(t, "SQLite fallback title", sess.SessionName)
	assert.Equal(t, "Inspect parser.go and run tests", sess.FirstMessage)
	assert.Equal(t, TranscriptFidelityFull, sess.TranscriptFidelity)
	assert.Equal(t, "grok-agent-host-v1", sess.SourceVersion)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, 8, sess.MessageCount)
	assert.True(t, result.replacesStored)
	assert.Equal(t, time.UnixMilli(promptTime).UTC(), sess.StartedAt)
	assert.Equal(t, time.UnixMilli(finalTextTime).UTC(), sess.EndedAt)

	require.Len(t, result.Messages, 8)

	// 0: User prompt extracted from <user_query>.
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
	assert.Equal(t, "read_file", m1.ToolCalls[0].ToolName)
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
	assert.Equal(t, "call-read-1", result.Messages[2].ToolResults[0].ToolUseID)
	assert.Equal(t, "package parser", result.Messages[2].ToolResults[0].DecodedContent())
	require.Len(t, result.Messages[3].ToolResults, 1)
	assert.Equal(t, "call-spawn-1", result.Messages[3].ToolResults[0].ToolUseID)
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

	// 6: Compaction boundary.
	assert.True(t, result.Messages[6].IsCompactBoundary)
	assert.True(t, result.Messages[6].IsSystem)
	assert.Contains(t, result.Messages[6].Content, "Read parser.go and saw failing tests.")

	// 7: Final assistant message timed by STEP_ASSISTANT.
	assert.Equal(t, RoleAssistant, result.Messages[7].Role)
	assert.Equal(t, "All issues fixed.", result.Messages[7].Content)
	assert.Equal(t, time.UnixMilli(finalTextTime).UTC(), result.Messages[7].Timestamp)
}

func TestGrokAgentHostParseSQLiteRepeatedReplies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000012"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")

	f := newGrokAgentHostSQLiteFixture(t, sqlitePath)

	promptTime := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC).UnixMilli()
	firstThoughtTime := time.Date(2026, 12, 1, 13, 0, 5, 0, time.UTC).UnixMilli()
	firstReplyTime := time.Date(2026, 12, 1, 13, 0, 6, 0, time.UTC).UnixMilli()
	toolStartTime := time.Date(2026, 12, 1, 13, 0, 10, 0, time.UTC).UnixMilli()
	toolDoneTime := time.Date(2026, 12, 1, 13, 0, 12, 0, time.UTC).UnixMilli()
	secondThoughtTime := time.Date(2026, 12, 1, 13, 0, 20, 0, time.UTC).UnixMilli()
	secondReplyTime := time.Date(2026, 12, 1, 13, 0, 22, 0, time.UTC).UnixMilli()
	thirdReplyTime := time.Date(2026, 12, 1, 13, 0, 30, 0, time.UTC).UnixMilli()

	userBlob := f.putJSON(map[string]any{
		"role":            "user",
		"content":         "<user_query>Run two checks</user_query>",
		"providerOptions": map[string]any{"cursor": map[string]any{"requestId": "req-repeat"}},
	})
	firstReplyBlob := f.putJSON(map[string]any{
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "Checking status."}},
	})
	toolCallBlob := f.putJSON(map[string]any{
		"role": "assistant",
		"content": []any{
			map[string]any{
				"type":       "tool-call",
				"toolCallId": "call-check-1",
				"toolName":   "run_command",
				"args":       map[string]any{"command": "echo ok"},
			},
		},
	})
	toolResultBlob := f.putJSON(map[string]any{
		"role": "tool",
		"content": []any{
			map[string]any{
				"type":       "tool-result",
				"toolCallId": "call-check-1",
				"toolName":   "run_command",
				"result":     "ok",
			},
		},
	})
	secondReplyBlob := f.putJSON(map[string]any{
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "Checking status."}},
	})
	thirdReplyBlob := f.putJSON(map[string]any{
		"role":    "assistant",
		"content": "Checking status.",
	})

	promptProto := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: []byte("Run two checks")},
		{num: 25, wire: pbWireVarint, varint: uint64(promptTime)},
	}))
	stepThink1 := f.putBlob(encodePB([]pbField{
		{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("Initial reasoning before tool call.")},
			{num: 3, wire: pbWireVarint, varint: uint64(firstThoughtTime)},
		})},
	}))
	stepReply1 := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("Checking status.")},
			{num: 2, wire: pbWireVarint, varint: uint64(firstReplyTime)},
		})},
	}))
	stepTool := f.putBlob(encodePB([]pbField{
		{num: 2, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 57, wire: pbWireBytes, bytes: []byte("call-check-1")},
			{num: 59, wire: pbWireVarint, varint: uint64(toolStartTime)},
			{num: 60, wire: pbWireVarint, varint: uint64(toolDoneTime)},
		})},
	}))
	stepThink2 := f.putBlob(encodePB([]pbField{
		{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("Follow-up reasoning after tool call.")},
			{num: 3, wire: pbWireVarint, varint: uint64(secondThoughtTime)},
		})},
	}))
	stepReply2 := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("Checking status.")},
			{num: 2, wire: pbWireVarint, varint: uint64(secondReplyTime)},
		})},
	}))
	stepReply3 := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: []byte("Checking status.")},
			{num: 2, wire: pbWireVarint, varint: uint64(thirdReplyTime)},
		})},
	}))

	turnBlob := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 1, wire: pbWireBytes, bytes: promptProto[:]},
			{num: 2, wire: pbWireBytes, bytes: stepThink1[:]},
			{num: 2, wire: pbWireBytes, bytes: stepReply1[:]},
			{num: 2, wire: pbWireBytes, bytes: stepTool[:]},
			{num: 2, wire: pbWireBytes, bytes: stepThink2[:]},
			{num: 2, wire: pbWireBytes, bytes: stepReply2[:]},
			{num: 2, wire: pbWireBytes, bytes: stepReply3[:]},
			{num: 3, wire: pbWireBytes, bytes: []byte("req-repeat")},
		})},
	}))

	rootBlob := f.putBlob(encodePB([]pbField{
		{num: 1, wire: pbWireBytes, bytes: userBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: firstReplyBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: toolCallBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: toolResultBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: secondReplyBlob[:]},
		{num: 1, wire: pbWireBytes, bytes: thirdReplyBlob[:]},
		{num: 8, wire: pbWireBytes, bytes: turnBlob[:]},
		{num: 26, wire: pbWireVarint, varint: uint64(promptTime)},
	}))
	f.putItem("sessionManifest", map[string]any{
		"latestRootBlobIdHex": hex.EncodeToString(rootBlob[:]),
		"createdAtMs":         promptTime,
		"origin":              "cli",
	})
	writeGrokFixtureFile(t, metaPath, `{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000012",
		"origin": "cli",
		"createdAtMs": 1764594000000,
		"updatedAtMs": 1764594022000,
		"title": "Repeated replies",
		"workspacePaths": ["/workspace/repeat-app"]
	}`)

	result, err := ParseGrokAgentHostSession(t.Context(), metaPath, "test-machine")
	require.NoError(t, err)
	require.Len(t, result.Messages, 6)

	// First identical reply gets only its own thinking and timestamp.
	first := result.Messages[1]
	assert.Equal(t, RoleAssistant, first.Role)
	assert.Equal(t, "Initial reasoning before tool call.", first.ThinkingText)
	require.NotNil(t, first.DialogueText)
	assert.Equal(t, "Checking status.", *first.DialogueText)
	assert.Equal(t, time.UnixMilli(firstThoughtTime).UTC(), first.Timestamp)

	// Second identical reply after the tool call gets only the follow-up thinking and timestamp.
	second := result.Messages[4]
	assert.Equal(t, RoleAssistant, second.Role)
	assert.Equal(t, "Follow-up reasoning after tool call.", second.ThinkingText)
	require.NotNil(t, second.DialogueText)
	assert.Equal(t, "Checking status.", *second.DialogueText)
	assert.Equal(t, time.UnixMilli(secondThoughtTime).UTC(), second.Timestamp)

	// Third identical reply without thinking gets its own STEP_ASSISTANT timestamp and no leaked thinking.
	third := result.Messages[5]
	assert.Equal(t, RoleAssistant, third.Role)
	assert.Empty(t, third.ThinkingText)
	assert.Equal(t, "Checking status.", third.Content)
	assert.Equal(t, time.UnixMilli(thirdReplyTime).UTC(), third.Timestamp)
}

func TestGrokAgentHostEmptyRootFallsBackToSummary(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000000011"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")

	f := newGrokAgentHostSQLiteFixture(t, sqlitePath)
	f.putItem("sessionManifest", map[string]any{
		"latestRootBlobIdHex": grokAgentHostEmptyBlobHex,
		"createdAtMs":         1764590400000,
		"origin":              "cli",
	})

	writeGrokFixtureFile(t, metaPath, `{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000000011",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590500000,
		"title": "Empty root with usage",
		"workspacePaths": ["/workspace/empty-root"],
		"latestRootBlobIdHex": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	}`)
	writeGrokFixtureFile(t, filepath.Join(sessionDir, "usage.json"), `{
		"sessionId": "00000000-0000-4000-8000-000000000011",
		"turns": [{
			"turnNumber": 1,
			"turnId": "t1",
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
}

func TestGrokAgentHostDiscoveryAndPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("separate roots prefer 2.x regardless of root order", func(t *testing.T) {
		t.Parallel()
		legacyRoot := t.TempDir()
		agentHostRoot := t.TempDir()

		sharedID := "00000000-0000-4000-8000-000000000101"
		legacyOnlyID := "00000000-0000-4000-8000-000000000102"
		unifiedOnlyID := "00000000-0000-4000-8000-000000000103"

		// Legacy 1.x root also contains Grok 2.x prompt_history.jsonl, which must be ignored.
		writeGrokFixtureFile(t, filepath.Join(legacyRoot, "%2Fworkspace%2Fapp", "prompt_history.jsonl"), `{"prompt":"hello"}`+"\n")
		writeGrokFixtureFile(t, grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", sharedID), `{"summary":"Legacy copy"}`)
		writeGrokFixtureFile(t, grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", legacyOnlyID), `{"summary":"Legacy only"}`)

		sharedMeta := filepath.Join(agentHostRoot, sharedID, "meta.json")
		unifiedMeta := filepath.Join(agentHostRoot, unifiedOnlyID, "meta.json")
		writeGrokFixtureFile(t, sharedMeta, `{"schemaVersion":1,"sessionId":"`+sharedID+`","title":"Unified copy","workspacePaths":["/workspace/app"]}`)
		writeGrokFixtureFile(t, unifiedMeta, `{"schemaVersion":1,"sessionId":"`+unifiedOnlyID+`","title":"Unified only","workspacePaths":["/workspace/app"]}`)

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
				filepath.Clean(grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", legacyOnlyID)),
			}, paths)

			// FindSource by rawID prefers 2.x for sharedID.
			found, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: sharedID})
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, filepath.Clean(sharedMeta), filepath.Clean(found.DisplayPath))

			// Changed path on shadowed legacy file yields no source.
			changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
				Path: grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", sharedID),
			})
			require.NoError(t, err)
			assert.Empty(t, changed)

			// Changed path on unshadowed legacy file still resolves.
			changedLegacy, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
				Path: grokSummaryPath(legacyRoot, "%2Fworkspace%2Fapp", legacyOnlyID),
			})
			require.NoError(t, err)
			require.Len(t, changedLegacy, 1)
		}
	})

	t.Run("grok home root discovers both subtrees and prefers 2.x", func(t *testing.T) {
		t.Parallel()
		grokHome := t.TempDir()
		sharedID := "00000000-0000-4000-8000-000000000201"
		legacyOnlyID := "00000000-0000-4000-8000-000000000202"

		legacyShared := filepath.Join(grokHome, "sessions", "proj", sharedID, "summary.json")
		legacyOnly := filepath.Join(grokHome, "sessions", "proj", legacyOnlyID, "summary.json")
		unifiedShared := filepath.Join(grokHome, "agent-host", "sessions", sharedID, "meta.json")
		writeGrokFixtureFile(t, legacyShared, `{"summary":"Legacy copy"}`)
		writeGrokFixtureFile(t, legacyOnly, `{"summary":"Legacy only"}`)
		writeGrokFixtureFile(t, unifiedShared, `{"schemaVersion":1,"sessionId":"`+sharedID+`","title":"Unified copy"}`)

		provider := newGrokTestProvider(t, grokHome)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		paths := make([]string, len(sources))
		for i, s := range sources {
			paths[i] = filepath.Clean(s.DisplayPath)
		}
		assert.ElementsMatch(t, []string{
			filepath.Clean(unifiedShared),
			filepath.Clean(legacyOnly),
		}, paths)

		changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
			Path: filepath.Join(grokHome, "agent-host", "sessions", sharedID, "usage.json"),
		})
		require.NoError(t, err)
		require.Len(t, changed, 1)
		assert.Equal(t, filepath.Clean(unifiedShared), filepath.Clean(changed[0].DisplayPath))
	})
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
	modelPath := filepath.Join(sessionDir, "grok-session-model")

	writeGrokFixtureFile(t, metaPath, `{"schemaVersion":1,"sessionId":"`+sessionID+`","title":"FP test"}`)
	writeGrokFixtureFile(t, usagePath, `{"turns":[]}`)
	writeGrokFixtureFile(t, sqlitePath, "sqlite-v1")
	writeGrokFixtureFile(t, walPath, "wal-v1")
	writeGrokFixtureFile(t, shmPath, "shm-v1")
	writeGrokFixtureFile(t, modelPath, "grok-a")

	provider := newGrokTestProvider(t, root)

	for _, tracked := range []string{metaPath, usagePath, sqlitePath, walPath, modelPath} {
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

	fp1, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, fp1.Hash)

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

	// Changing WAL content must change the fingerprint.
	require.NoError(t, os.WriteFile(walPath, []byte("wal-v2-longer"), 0o644))
	fpWAL, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	assert.NotEqual(t, fpEdited.Hash, fpWAL.Hash)

	// Missing meta.json: companion write returns no source; removing meta.json or a companion returns meta.json for tombstone handling.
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

func TestGrokAgentHostFileURIPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		uri    string
		want   string
		wantOK bool
	}{
		{
			name:   "percent-encoded space",
			uri:    "file:///workspace/hello%20world",
			want:   filepath.FromSlash("/workspace/hello world"),
			wantOK: true,
		},
		{
			name:   "literal percent before text",
			uri:    "file:///workspace/100%25done",
			want:   filepath.FromSlash("/workspace/100%done"),
			wantOK: true,
		},
		{
			name:   "literal percent before hex digits",
			uri:    "file:///workspace/a%2520b",
			want:   filepath.FromSlash("/workspace/a%20b"),
			wantOK: true,
		},
		{
			name:   "non-file scheme rejected",
			uri:    "https://example.com/workspace",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := grokAgentHostFileURIPath(tt.uri)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
