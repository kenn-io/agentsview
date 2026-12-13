package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/grokfixture"
	"go.kenn.io/agentsview/internal/sync"
)

func TestGrokAgentHostSyncUsageAndTranscript(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()

	// Session 1: usage-only (meta.json + usage.json, no session.sqlite) spanning two days.
	idUsageOnly := "00000000-0000-4000-8000-000000001001"
	dir1 := filepath.Join(root, idUsageOnly)
	require.NoError(t, os.MkdirAll(dir1, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir1, "meta.json"), []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000001001",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764680400000,
		"title": "Usage only Grok 2.x",
		"isArchived": false,
		"workspacePaths": ["/workspace/project-alpha"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir1, "usage.json"), []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000001001",
		"updatedAt": "2026-12-02T13:00:00.000Z",
		"session": {"turnCount": 3, "primaryModelId": "grok-example"},
		"turns": [
			{
				"turnNumber": 1, "turnId": "t1", "endedAt": "2026-12-01T12:10:00.000Z",
				"modelUsage": {"grok-example": {"inputTokens": 1000, "outputTokens": 20, "cachedReadTokens": 800, "cacheCreationTokens": 0, "reasoningTokens": 6}}
			},
			{
				"turnNumber": 2, "turnId": "t-empty", "endedAt": "2026-12-01T12:20:00.000Z",
				"modelUsage": {}
			},
			{
				"turnNumber": 3, "turnId": "t2", "endedAt": "2026-12-02T12:50:00.000Z",
				"modelUsage": {"grok-example": {"inputTokens": 500, "outputTokens": 10, "cachedReadTokens": 400, "cacheCreationTokens": 0, "reasoningTokens": 4}}
			}
		]
	}`), 0o644))

	// Session 2: full transcript (meta.json + session.sqlite with tool call & structured JSON result).
	idFull := "00000000-0000-4000-8000-000000001002"
	dir2 := filepath.Join(root, idFull)
	require.NoError(t, os.MkdirAll(dir2, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir2, "meta.json"), []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000001002",
		"origin": "host-native",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764594000000,
		"title": "Transcript Grok 2.x",
		"isArchived": false,
		"workspacePaths": ["/workspace/project-beta"]
	}`), 0o644))
	store := grokfixture.Open(t, filepath.Join(dir2, "session.sqlite"), false)
	store.WriteSnapshot("grok-4.7-build", 1764590400000, []string{
		`{"role":"user","content":[{"type":"text","text":"<timestamp>2026-12-01T12:00:00Z</timestamp>\n<user_query>Search for needle in main.go</user_query>"}]}`,
		`{"role":"assistant","content":[{"type":"text","text":"Reading main.go"},{"type":"tool-call","toolCallId":"c1","toolName":"read_file","args":{"target_file":"main.go"}},{"type":"tool-call","toolCallId":"c2","toolName":"spawn_subagent","args":{"prompt":"audit"}}]}`,
		`{"role":"tool","content":[{"type":"tool-result","toolCallId":"c1","toolName":"read_file","result":"func main() {}"},{"type":"tool-result","toolCallId":"c2","toolName":"spawn_subagent","result":{"subagent_id":"00000000-0000-4000-8000-000000001099","status":"done","summary":"audit ok"}}]}`,
	})
	store.Close()

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGrok: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, stats.Synced)
	assert.Zero(t, stats.Failed)

	// Verify session 1 metadata and daily usage bucketing across both dates.
	sess1, err := database.GetSession(t.Context(), "grok:"+idUsageOnly)
	require.NoError(t, err)
	require.NotNil(t, sess1)
	assert.Equal(t, "project_alpha", sess1.Project)
	require.NotNil(t, sess1.DisplayName)
	assert.Equal(t, "Usage only Grok 2.x", *sess1.DisplayName)

	day1, err := database.GetDailyUsage(t.Context(), db.UsageFilter{
		From: "2026-12-01", To: "2026-12-01", Agent: "grok",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, day1.Totals.InputTokens)
	assert.Equal(t, 800, day1.Totals.CacheReadTokens)
	assert.Equal(t, 20, day1.Totals.OutputTokens)

	day2, err := database.GetDailyUsage(t.Context(), db.UsageFilter{
		From: "2026-12-02", To: "2026-12-02", Agent: "grok",
	})
	require.NoError(t, err)
	assert.Equal(t, 100, day2.Totals.InputTokens)
	assert.Equal(t, 400, day2.Totals.CacheReadTokens)
	assert.Equal(t, 10, day2.Totals.OutputTokens)

	events1, err := database.GetUsageEvents(t.Context(), "grok:"+idUsageOnly)
	require.NoError(t, err)
	require.Len(t, events1, 2)
	assert.Equal(t, 6, events1[0].ReasoningTokens)
	assert.Equal(t, 4, events1[1].ReasoningTokens)

	// Verify session 2 transcript messages, tool pairing, and FTS search.
	sess2, err := database.GetSession(t.Context(), "grok:"+idFull)
	require.NoError(t, err)
	require.NotNil(t, sess2)
	assert.Equal(t, "project_beta", sess2.Project)

	msgs2, err := database.GetAllMessages(t.Context(), "grok:"+idFull)
	require.NoError(t, err)
	require.Len(t, msgs2, 2)
	assert.Equal(t, "Search for needle in main.go", msgs2[0].Content)
	require.Len(t, msgs2[1].ToolCalls, 2)
	assert.Equal(t, "read_file", msgs2[1].ToolCalls[0].ToolName)
	assert.Contains(t, msgs2[1].ToolCalls[0].ResultContent, "func main() {}")
	assert.Equal(t, "spawn_subagent", msgs2[1].ToolCalls[1].ToolName)
	assert.Equal(t, "grok:00000000-0000-4000-8000-000000001099", msgs2[1].ToolCalls[1].SubagentSessionID)
	assert.JSONEq(t, `{"subagent_id":"00000000-0000-4000-8000-000000001099","status":"done","summary":"audit ok"}`, msgs2[1].ToolCalls[1].ResultContent)

	searchRes, err := database.Search(t.Context(), db.SearchFilter{
		Query: "needle",
		Limit: 5,
	})
	require.NoError(t, err)
	require.Len(t, searchRes.Results, 1)
	assert.Equal(t, "grok:"+idFull, searchRes.Results[0].SessionID)
}

func TestGrokAgentHostIncrementalUpdatesAndWAL(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	sessionID := "00000000-0000-4000-8000-000000002001"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	usagePath := filepath.Join(sessionDir, "usage.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")
	walPath := sqlitePath + "-wal"
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	require.NoError(t, os.WriteFile(metaPath, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000002001",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590500000,
		"title": "Incremental Grok 2.x",
		"workspacePaths": ["/workspace/inc-app"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(usagePath, []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000002001",
		"turns": [{
			"turnNumber": 1, "endedAt": "2026-12-01T12:01:00Z",
			"modelUsage": {"grok-example": {"inputTokens": 500, "outputTokens": 20, "cachedReadTokens": 100}}
		}]
	}`), 0o644))
	writer := grokfixture.Open(t, sqlitePath, true)
	writer.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>First prompt</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"First reply"}]}`,
	})

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGrok: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{usagePath}))
	assert.Equal(t, 1, engine.LastSyncStats().Synced)

	// Re-syncing unchanged files must be a no-op.
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{usagePath}))
	assert.Zero(t, engine.LastSyncStats().Synced)

	// Keep the writer open with autocheckpoint disabled and leave usage.json
	// untouched so turn 2 lives exclusively in session.sqlite-wal.
	mainBefore, err := os.ReadFile(sqlitePath)
	require.NoError(t, err)
	writer.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>First prompt</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"First reply"}]}`,
		`{"role":"user","content":"<user_query>Second prompt</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"Second reply"}]}`,
	})
	mainAfter, err := os.ReadFile(sqlitePath)
	require.NoError(t, err)
	require.Equal(t, mainBefore, mainAfter, "turn 2 must remain uncheckpointed in the WAL")
	walInfo, err := os.Stat(walPath)
	require.NoError(t, err)
	require.Positive(t, walInfo.Size())

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{walPath}))
	assert.Equal(t, 1, engine.LastSyncStats().Synced)

	msgs, err := database.GetAllMessages(t.Context(), "grok:"+sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.Equal(t, "Second prompt", msgs[2].Content)
	assert.Equal(t, "Second reply", msgs[3].Content)
}

func TestGrokAgentHostDeduplicatesMigratedLegacySession(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	legacyRoot := t.TempDir()
	agentHostRoot := t.TempDir()

	sharedID := "00000000-0000-4000-8000-000000003001"
	legacyOnlyID := "00000000-0000-4000-8000-000000003002"
	unifiedOnlyID := "00000000-0000-4000-8000-000000003003"

	// Write 1.x legacy sessions (sharedID + legacyOnlyID).
	legacySharedDir := filepath.Join(legacyRoot, "%2Fworkspace%2Fshared-app", sharedID)
	require.NoError(t, os.MkdirAll(legacySharedDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacySharedDir, "summary.json"), []byte(`{
		"summary": "Legacy stale title",
		"firstPrompt": "legacy prompt",
		"createdAt": "2026-11-30T10:00:00Z",
		"updatedAt": "2026-11-30T10:05:00Z",
		"cwd": "/workspace/shared-app"
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(legacySharedDir, "chat_history.jsonl"), []byte(
		`{"type":"user","content":"legacy prompt"}`+"\n",
	), 0o644))

	legacyOnlyDir := filepath.Join(legacyRoot, "%2Fworkspace%2Flegacy-app", legacyOnlyID)
	require.NoError(t, os.MkdirAll(legacyOnlyDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacyOnlyDir, "summary.json"), []byte(`{
		"summary": "Legacy only session",
		"firstPrompt": "only in 1.x",
		"createdAt": "2026-11-29T10:00:00Z",
		"updatedAt": "2026-11-29T10:05:00Z",
		"cwd": "/workspace/legacy-app"
	}`), 0o644))

	// Write 2.x sessions (sharedID migrated + unifiedOnlyID).
	sharedMeta := filepath.Join(agentHostRoot, sharedID, "meta.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(sharedMeta), 0o755))
	require.NoError(t, os.WriteFile(sharedMeta, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000003001",
		"origin": "migrated-from-renderer-cas",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764594000000,
		"title": "Unified authoritative title",
		"workspacePaths": ["/workspace/shared-app"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(agentHostRoot, sharedID, "usage.json"), []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000003001",
		"turns": [{
			"turnNumber": 1, "endedAt": "2026-12-01T12:15:00Z",
			"modelUsage": {"grok-example": {"inputTokens": 900, "outputTokens": 45, "cachedReadTokens": 100}}
		}]
	}`), 0o644))
	store := grokfixture.Open(t, filepath.Join(agentHostRoot, sharedID, "session.sqlite"), false)
	store.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>unified follow-up prompt</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"unified follow-up reply"}]}`,
	})
	store.Close()

	unifiedMeta := filepath.Join(agentHostRoot, unifiedOnlyID, "meta.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(unifiedMeta), 0o755))
	require.NoError(t, os.WriteFile(unifiedMeta, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000003003",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590500000,
		"title": "Unified only session",
		"workspacePaths": ["/workspace/unified-app"]
	}`), 0o644))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		// Intentionally list legacyRoot first to verify 2.x precedence is order-independent.
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGrok: {legacyRoot, agentHostRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 3, stats.Synced)
	assert.Zero(t, stats.Failed)

	// Shared UUID must use 2.x source and title, not legacy.
	sharedSess, err := database.GetSessionFull(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.NotNil(t, sharedSess)
	require.NotNil(t, sharedSess.DisplayName)
	assert.Equal(t, "Unified authoritative title", *sharedSess.DisplayName)
	require.NotNil(t, sharedSess.FilePath)
	assert.Equal(t, filepath.Clean(sharedMeta), filepath.Clean(*sharedSess.FilePath))

	// Watcher event on shadowed 1.x summary must not overwrite the 2.x session.
	legacySummary := filepath.Join(legacySharedDir, "summary.json")
	require.NoError(t, os.WriteFile(legacySummary, []byte(`{
		"summary": "Legacy modified later",
		"firstPrompt": "legacy prompt",
		"createdAt": "2026-11-30T10:00:00Z",
		"updatedAt": "2026-12-03T10:05:00Z",
		"cwd": "/workspace/shared-app"
	}`), 0o644))
	stamp := time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(legacySummary, stamp, stamp))
	plan, err := engine.PlanChangedPathsContext(t.Context(), []string{legacySummary})
	require.NoError(t, err)
	assert.Empty(t, plan.Files, "shadowed legacy summary must not be scheduled when 2.x meta.json exists")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{legacySummary}))

	afterTouch, err := database.GetSessionFull(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.NotNil(t, afterTouch)
	require.NotNil(t, afterTouch.DisplayName)
	assert.Equal(t, "Unified authoritative title", *afterTouch.DisplayName)

	// Both non-colliding sessions exist.
	legacyOnly, err := database.GetSession(t.Context(), "grok:"+legacyOnlyID)
	require.NoError(t, err)
	require.NotNil(t, legacyOnly)
	assert.Equal(t, "legacy_app", legacyOnly.Project)

	unifiedOnly, err := database.GetSession(t.Context(), "grok:"+unifiedOnlyID)
	require.NoError(t, err)
	require.NotNil(t, unifiedOnly)
	assert.Equal(t, "unified_app", unifiedOnly.Project)

	// Removing the 2.x directory while the older 1.x directory remains must not
	// let the 1.x copy overwrite the archived 2.x transcript or usage.
	require.NoError(t, os.RemoveAll(filepath.Dir(sharedMeta)))
	engine.SyncAll(t.Context(), nil)

	preserved, err := database.GetSessionFull(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.NotNil(t, preserved)
	require.NotNil(t, preserved.DisplayName)
	assert.Equal(t, "Unified authoritative title", *preserved.DisplayName)
	require.NotNil(t, preserved.FilePath)
	assert.Equal(t, filepath.Clean(sharedMeta), filepath.Clean(*preserved.FilePath))

	preservedMsgs, err := database.GetAllMessages(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.Len(t, preservedMsgs, 2)
	assert.Equal(t, "unified follow-up reply", preservedMsgs[1].Content)

	preservedUsage, err := database.GetUsageEvents(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.Len(t, preservedUsage, 1)
	assert.Equal(t, 45, preservedUsage[0].OutputTokens)
}
