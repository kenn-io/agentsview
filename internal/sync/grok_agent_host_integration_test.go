package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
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
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764680400000,
		"title": "Usage only Grok 2.x",
		"workspacePaths": ["/workspace/project-alpha"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir1, "usage.json"), []byte(`{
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
		"origin": "host-native",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764594000000,
		"title": "Transcript Grok 2.x",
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

	day1, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From: "2026-12-01", To: "2026-12-01", Agent: "grok",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, day1.Totals.InputTokens)
	assert.Equal(t, 800, day1.Totals.CacheReadTokens)
	assert.Equal(t, 20, day1.Totals.OutputTokens)

	day2, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{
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

	// The middle turn has no billing row, but still counts toward the summary.
	require.NoError(t, os.Remove(filepath.Join(dir1, "usage.json")))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	sess1, err = database.GetSessionFull(t.Context(), "grok:"+idUsageOnly)
	require.NoError(t, err)
	require.NotNil(t, sess1)
	assert.Equal(t, 3, sess1.UserMessageCount)
	assert.Equal(t, 30, sess1.TotalOutputTokens)
	assert.True(t, sess1.HasTotalOutputTokens)
	after, err := database.GetUsageEvents(t.Context(), "grok:"+idUsageOnly)
	require.NoError(t, err)
	require.Len(t, after, 2)
	assert.Equal(t, events1[0].OccurredAt, after[0].OccurredAt)
	assert.Equal(t, events1[1].OccurredAt, after[1].OccurredAt)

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

	require.NoError(t, os.WriteFile(metaPath, []byte(`{"title":"Incremental Grok 2.x"}`), 0o644))
	require.NoError(t, os.WriteFile(usagePath, []byte(`{"turns":[]}`), 0o644))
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

	// A readable prompt and a dangling reply reference are not a complete
	// replacement. Keep the previous transcript and its pin until retry.
	_, err = database.PinMessage(t.Context(), "grok:"+sessionID, msgs[3].ID, new("saved"))
	require.NoError(t, err)
	prompt := writer.PutBlob([]byte(`{"role":"user","content":"<user_query>First prompt</user_query>"}`))
	writer.WriteRoot([][32]byte{prompt, {1}}, nil, "grok-example", 1764590400000)
	require.Positive(t, engine.SyncAll(t.Context(), nil).Failed)
	after, err := database.GetAllMessages(t.Context(), "grok:"+sessionID)
	require.NoError(t, err)
	require.Len(t, after, 4)
	assert.Equal(t, "Second reply", after[3].Content)
	pins, err := database.ListPinnedMessages(t.Context(), "grok:"+sessionID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, new("saved"), pins[0].Note)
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

	legacyUsage := filepath.Join(legacySharedDir, "usage.json")
	const legacyUsageData = `{
		"session":{"turnCount":1},
		"turns":[{"turnNumber":1,"endedAt":"2026-11-30T10:05:00Z",
			"modelUsage":{"grok-example":{"inputTokens":140,"cachedReadTokens":20,"outputTokens":12}}}]
	}`
	require.NoError(t, os.WriteFile(legacyUsage, []byte(legacyUsageData), 0o644))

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
		"origin": "migrated-from-renderer-cas",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764594000000,
		"title": "Unified authoritative title",
		"workspacePaths": ["/workspace/shared-app"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(agentHostRoot, sharedID, "usage.json"), []byte(`{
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

	// Both stores start at turn 1, even with the same model.
	events, err := database.GetUsageEvents(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, 120, events[0].InputTokens)
	assert.Equal(t, 20, events[0].CacheReadInputTokens)
	assert.Equal(t, 12, events[0].OutputTokens)
	assert.Equal(t, 45, events[1].OutputTokens)
	assert.Equal(t, 57, sharedSess.TotalOutputTokens)
	assert.NotEqual(t, events[0].DedupKey, events[1].DedupKey)

	// A late legacy usage record refreshes the unified source. Never add
	// updates.jsonl on top of usage.json when the latter becomes available.
	updates := filepath.Join(legacySharedDir, "updates.jsonl")
	require.NoError(t, os.WriteFile(updates, []byte(`{"timestamp":1796033100,"params":{"update":{"usage":{"modelUsage":{"grok-example":{"outputTokens":7}}}}}}`+"\n"), 0o644))
	require.NoError(t, os.Remove(legacyUsage))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{updates}))
	events, err = database.GetUsageEvents(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, 7, events[0].OutputTokens)
	assert.Equal(t, 45, events[1].OutputTokens)
	// Restore the original 1.x usage while the 2.x file is unavailable.
	require.NoError(t, os.Remove(filepath.Join(agentHostRoot, sharedID, "usage.json")))
	require.NoError(t, os.WriteFile(legacyUsage, []byte(legacyUsageData), 0o644))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{legacyUsage}))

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

	// Pruning the original files must not delete archived billing records.
	require.NoError(t, os.Remove(legacyUsage))
	require.NoError(t, os.Remove(updates))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{legacyUsage}))
	refreshed, err := database.GetSessionFull(t.Context(), "grok:"+sharedID)
	require.NoError(t, err)
	require.NotNil(t, refreshed)
	assert.Equal(t, 57, refreshed.TotalOutputTokens)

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
	require.Len(t, preservedUsage, 2)
	assert.Equal(t, 12, preservedUsage[0].OutputTokens)
	assert.Equal(t, 45, preservedUsage[1].OutputTokens)
}

func TestGrokAgentHostSummaryFallbackPreservesArchive(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	const sessionID = "00000000-0000-4000-8000-000000004001"
	const fullID = "grok:" + sessionID
	const syntheticAccessKey = "AKIA" + "7QHWN2DKR4FYPLJM"
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	usagePath := filepath.Join(sessionDir, "usage.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	writeMeta := func(title string) {
		t.Helper()
		require.NoError(t, os.WriteFile(metaPath, []byte(`{
			"createdAtMs": 1764590400000,
			"updatedAtMs": 1764590900000,
			"title": "`+title+`",
			"workspacePaths": ["/workspace/signal-app"]
		}`), 0o644))
	}

	writeMeta("Initial full session")
	require.NoError(t, os.WriteFile(usagePath, []byte(`{
		"turns": [{"turnNumber": 1, "endedAt": "2026-12-01T12:01:00Z", "modelUsage": {"grok-example": {"inputTokens": 500, "outputTokens": 25, "cachedReadTokens": 100}}}]
	}`), 0o644))
	store := grokfixture.Open(t, sqlitePath, false)
	store.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>Inspect key ` + syntheticAccessKey + `</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"Running test."},{"type":"tool-call","toolCallId":"tc-1","toolName":"Bash","args":{"command":"go test ./..."}}]}`,
		`{"role":"tool","content":[{"type":"tool-result","toolCallId":"tc-1","toolName":"Bash","isError":true,"result":"exit status 1"}]}`,
	})
	store.Close()

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	base, err := database.GetSessionFull(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, base)
	require.Positive(t, base.ToolFailureSignalCount)
	require.Positive(t, base.SecretLeakCount)

	// Remove session.sqlite and update meta.json + usage.json; refreshes and
	// forced reparses must preserve archived messages, signals, and findings.
	require.NoError(t, os.Remove(sqlitePath))
	require.NoError(t, os.WriteFile(usagePath, []byte(`{
		"turns": [
			{"turnNumber": 1, "endedAt": "2026-12-01T12:01:00Z", "modelUsage": {"grok-example": {"inputTokens": 500, "outputTokens": 25, "cachedReadTokens": 100}}},
			{"turnNumber": 2, "endedAt": "2026-12-01T12:05:00Z", "modelUsage": {"grok-example": {"inputTokens": 700, "outputTokens": 40, "cachedReadTokens": 200}}}
		]
	}`), 0o644))

	checkPreserved := func(stage, wantTitle string) {
		t.Helper()
		msgs, msgErr := database.GetAllMessages(t.Context(), fullID)
		require.NoError(t, msgErr, stage)
		require.Len(t, msgs, 2, stage)
		assert.Contains(t, msgs[0].Content, "Inspect key", stage)

		sess, sessErr := database.GetSessionFull(t.Context(), fullID)
		require.NoError(t, sessErr, stage)
		require.NotNil(t, sess, stage)
		assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity, stage)
		assert.Equal(t, base.ToolFailureSignalCount, sess.ToolFailureSignalCount, stage)
		assert.Equal(t, base.SecretLeakCount, sess.SecretLeakCount, stage)
		findings, findErr := database.SessionSecretFindings(t.Context(), fullID)
		require.NoError(t, findErr, stage)
		assert.NotEmpty(t, findings, stage)
		assert.Equal(t, 65, sess.TotalOutputTokens, stage)
		require.NotNil(t, sess.DisplayName, stage)
		assert.Equal(t, wantTitle, *sess.DisplayName, stage)
	}

	writeMeta("Updated via SyncAll")
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	checkPreserved("SyncAll", "Updated via SyncAll")

	require.NoError(t, os.WriteFile(usagePath, []byte(" \n"), 0o644))
	writeMeta("Updated via SyncSingleSession")
	require.NoError(t, engine.SyncSingleSessionContext(t.Context(), fullID))
	checkPreserved("SyncSingleSessionContext", "Updated via SyncSingleSession")

	engine.SetSoleArchiveWriter(true)
	writeMeta("Updated via ForceParse")
	require.Zero(t, engine.SyncAllForceParse(t.Context(), nil).Failed)
	checkPreserved("SyncAllForceParse", "Updated via ForceParse")

	writeMeta("Updated via ResyncAll")
	require.Zero(t, engine.ResyncAll(t.Context(), nil).Failed)
	checkPreserved("ResyncAll", "Updated via ResyncAll")

	// When a complete session.sqlite returns, it replaces archived rows cleanly.
	restored := grokfixture.Open(t, sqlitePath, false)
	restored.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>Restored turn 1</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"Restored reply 1"}]}`,
		`{"role":"user","content":"<user_query>Restored turn 2</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"Restored reply 2"}]}`,
	})
	restored.Close()
	writeMeta("Restored full transcript")
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	restoredMsgs, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, restoredMsgs, 4)
	assert.Equal(t, "Restored turn 1", restoredMsgs[0].Content)
	assert.Equal(t, "Restored reply 1", restoredMsgs[1].Content)
	assert.Equal(t, "Restored turn 2", restoredMsgs[2].Content)
	assert.Equal(t, "Restored reply 2", restoredMsgs[3].Content)
	day, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2026-12-01", To: "2026-12-01", Agent: "grok"})
	require.NoError(t, err)
	assert.Equal(t, 65, day.Totals.OutputTokens)

	// An available snapshot with no turns explicitly replaces archived usage.
	require.NoError(t, os.WriteFile(usagePath, []byte(`{"turns":[]}`), 0o644))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	events, err := database.GetUsageEvents(t.Context(), fullID)
	require.NoError(t, err)
	assert.Empty(t, events)
}

func TestGrokAgentHostCompactionMergesArchivedHistory(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) { checkGrokCompaction(t, policy) })
	}
}

func checkGrokCompaction(t *testing.T, policy config.ArchiveContent) {
	t.Helper()
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	const sessionID = "00000000-0000-4000-8000-000000004002"
	const fullID = "grok:" + sessionID
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	require.NoError(t, os.WriteFile(metaPath, []byte(`{"title":"Compacted live session"}`), 0o644))

	// Initial full import: 6 messages (ordinals 0..5).
	store := grokfixture.Open(t, sqlitePath, false)
	u0 := `{"role":"user","content":"<user_query>Turn 1 prompt</user_query>","providerOptions":{"cursor":{"requestId":"r1"}}}`
	a0 := `{"role":"assistant","content":[{"type":"text","text":"Turn 1 reply"}]}`
	u1 := `{"role":"user","content":"<user_query>Turn 2 prompt</user_query>","providerOptions":{"cursor":{"requestId":"r2"}}}`
	a1 := `{"role":"assistant","content":[{"type":"text","text":"Turn 2 reply"}]}`
	u2 := `{"role":"user","content":"<user_query>Turn 3 prompt</user_query>","providerOptions":{"cursor":{"requestId":"r3"}}}`
	a2 := `{"role":"assistant","content":[{"type":"text","text":"Turn 3 reply"}]}`
	store.WriteSnapshot("grok-example", 1764590400000, []string{u0, a0, u1, a1, u2, a2})

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs:      map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:        "local",
		ArchiveContent: policy,
	})
	t.Cleanup(engine.Close)
	engine.SetSoleArchiveWriter(true)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	initial, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, initial, 6)
	if !policy.UsageOnly() {
		_, err = database.PinMessage(t.Context(), fullID, initial[1].ID, new("keep first"))
		require.NoError(t, err)
	}

	// Grok compacts the 6-message transcript into a shorter 4-message snapshot
	// (summary + replayed prompt + new turn). Ordinary SyncAll must retain all
	// 6 pre-compaction messages and append the boundary + new turn with
	// contiguous ordinals 0..8.
	s1 := `{"role":"user","content":"[Previous conversation summary]: Covered turns 1-3."}`
	u3 := `{"role":"user","content":"<user_query>Turn 4 after compaction</user_query>","providerOptions":{"cursor":{"requestId":"r4"}}}`
	a3 := a0 // identical reply on the other side of the boundary
	store.WriteSnapshot("grok-example", 1764590400000, []string{s1, u0, u3, a3})
	require.NoError(t, os.Chtimes(sqlitePath, time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC), time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)))

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	afterCompact, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, afterCompact, 9)
	for i := range afterCompact {
		assert.Equal(t, i, afterCompact[i].Ordinal)
	}
	assert.True(t, afterCompact[6].IsCompactBoundary)
	assert.NotEqual(t, afterCompact[1].SourceUUID, afterCompact[8].SourceUUID)
	require.NoError(t, os.WriteFile(metaPath, []byte(`{"title":"Renamed"}`), 0o644))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	refreshed, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, refreshed, 9)
	assert.Equal(t, afterCompact[8].SourceUUID, refreshed[8].SourceUUID)
	session, err := database.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 4, session.UserMessageCount)
	assert.Equal(t, 9, session.MessageCount)
	if policy.UsageOnly() {
		for _, m := range refreshed {
			assert.Empty(t, m.Content)
		}
	} else {
		assert.Equal(t, "Turn 1 prompt", afterCompact[0].Content)
		assert.Equal(t, "Turn 3 reply", afterCompact[5].Content)
		assert.Contains(t, afterCompact[6].Content, "Covered turns 1-3.")
		assert.Equal(t, "Turn 4 after compaction", afterCompact[7].Content)
		assert.Equal(t, "Turn 1 reply", afterCompact[8].Content)
		pins, err := database.ListPinnedMessages(t.Context(), fullID, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Equal(t, 1, pins[0].Ordinal)
		assert.Equal(t, new("keep first"), pins[0].Note)
	}

	// Another turn after the same compaction boundary updates cleanly without
	// duplicating pre-compaction messages or the boundary.
	u4 := `{"role":"user","content":"<user_query>Turn 5 follow-up</user_query>","providerOptions":{"cursor":{"requestId":"r5"}}}`
	a4 := `{"role":"assistant","content":[{"type":"text","text":"Turn 5 reply"}]}`
	store.WriteSnapshot("grok-example", 1764590400000, []string{s1, u0, u3, a3, u4, a4})
	require.NoError(t, os.Chtimes(sqlitePath, time.Date(2026, 12, 1, 12, 10, 0, 0, time.UTC), time.Date(2026, 12, 1, 12, 10, 0, 0, time.UTC)))

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	afterFollowUp, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, afterFollowUp, 11)
	if !policy.UsageOnly() {
		assert.Equal(t, "Turn 5 follow-up", afterFollowUp[9].Content)
		assert.Equal(t, "Turn 5 reply", afterFollowUp[10].Content)
	}
	assert.Equal(t, 10, afterFollowUp[10].Ordinal)

	// A second compaction appends after the first post-compaction turns.
	s2 := `{"role":"user","content":"[Previous conversation summary]: Covered turns 1-5."}`
	u5 := `{"role":"user","content":"<user_query>Turn 6 after second compaction</user_query>","providerOptions":{"cursor":{"requestId":"r6"}}}`
	a5 := `{"role":"assistant","content":[{"type":"text","text":"Turn 6 reply"}]}`
	store.WriteSnapshot("grok-example", 1764590400000, []string{s2, u4, u5, a5})
	require.NoError(t, os.Chtimes(sqlitePath, time.Date(2026, 12, 1, 12, 15, 0, 0, time.UTC), time.Date(2026, 12, 1, 12, 15, 0, 0, time.UTC)))

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	afterSecond, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, afterSecond, 14)
	assert.True(t, afterSecond[11].IsCompactBoundary)
	if !policy.UsageOnly() {
		assert.Contains(t, afterSecond[11].Content, "Covered turns 1-5.")
		assert.Equal(t, "Turn 6 after second compaction", afterSecond[12].Content)
		assert.Equal(t, "Turn 6 reply", afterSecond[13].Content)
	}
}

func TestGrokAgentHostMigratedPin(t *testing.T) {
	t.Parallel()
	const full, transcripts = config.ArchiveContentFull, config.ArchiveContentTranscripts
	t.Run("full", func(t *testing.T) { checkGrokMigratedPin(t, false, full, full) })
	t.Run("compacted", func(t *testing.T) { checkGrokMigratedPin(t, true, full, full) })
	t.Run("redacted tools", func(t *testing.T) { checkGrokMigratedPin(t, true, transcripts, transcripts) })
	t.Run("tightened policy", func(t *testing.T) { checkGrokMigratedPin(t, true, full, transcripts) })
}

func checkGrokMigratedPin(t *testing.T, compacted bool, initial, policy config.ArchiveContent) {
	t.Helper()
	t.Parallel()
	const id = "00000000-0000-4000-8000-000000001300"
	const sid = "grok:" + id
	root := t.TempDir()
	legacy := filepath.Join(root, "example", id)
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "summary.json"), []byte(`{"summary":"Example","firstPrompt":"inspect","cwd":"/example"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "chat_history.jsonl"), []byte(`{"type":"user","content":"inspect"}
{"type":"assistant","content":"okay","model_id":"old","tool_calls":[{"id":"a","name":"run_terminal_command","arguments":"{\"command\":\"echo sample\"}"}]}
{"type":"user","content":"legacy only"}
`), 0o644))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		ArchiveContent: initial,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	engine.SetSoleArchiveWriter(true)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	msgs, err := database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	require.Len(t, msgs, 3)
	_, err = database.PinMessage(t.Context(), sid, msgs[1].ID, new("original note"))
	require.NoError(t, err)

	database.SetArchiveContent(policy)
	dir := filepath.Join(root, id)
	store := grokfixture.Open(t, filepath.Join(dir, "session.sqlite"), false)
	snapshot := []string{
		`{"role":"user","content":"<user_query>inspect</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"okay"},{"type":"tool-call","toolCallId":"a","toolName":"run_terminal_command","args":{"command":"echo sample"}}],"id":"first"}`,
		`{"role":"user","content":"[Previous conversation summary]: Earlier work"}`,
		`{"role":"user","content":"<user_query>next</user_query>"}`,
		`{"role":"assistant","content":[{"type":"text","text":"okay"},{"type":"tool-call","toolCallId":"b","toolName":"run_terminal_command","args":{"command":"echo sample"}}],"id":"second"}`,
	}
	if !compacted {
		snapshot = append(snapshot[:2], snapshot[3:]...)
	}
	store.WriteSnapshot("new", 1764590400000, snapshot)
	store.Close()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"origin":"migrated-from-renderer-cas"}`), 0o644))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	msgs, err = database.GetAllMessages(t.Context(), sid)
	require.NoError(t, err)
	if compacted {
		require.Len(t, msgs, 6)
		assert.Equal(t, "legacy only", msgs[2].Content)
	} else {
		require.Len(t, msgs, 4)
		assert.Equal(t, "next", msgs[2].Content)
	}
	require.NotEmpty(t, msgs[1].SourceUUID)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "a", msgs[1].ToolCalls[0].ToolUseID)
	if policy == config.ArchiveContentTranscripts {
		assert.NotContains(t, msgs[1].Content, "echo sample")
		assert.Empty(t, msgs[1].ToolCalls[0].InputJSON)
	}
	pins, err := database.ListPinnedMessages(t.Context(), sid, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 1, pins[0].Ordinal)
	assert.Equal(t, new("original note"), pins[0].Note)
	assert.False(t, pins[0].Unresolved)
}

func TestGrokAgentHostMigratedSignalTokens(t *testing.T) {
	t.Parallel()
	t.Run("archived", func(t *testing.T) { checkGrokMigratedSignalTokens(t, true) })
	t.Run("first import", func(t *testing.T) { checkGrokMigratedSignalTokens(t, false) })
}

func checkGrokMigratedSignalTokens(t *testing.T, archived bool) {
	t.Helper()
	t.Parallel()
	const id = "00000000-0000-4000-8000-000000001302"
	root := t.TempDir()
	legacy, dir := filepath.Join(root, "example", id), filepath.Join(root, id)
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	check := func(want int) {
		t.Helper()
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		s, err := database.GetSessionFull(t.Context(), "grok:"+id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, want, s.TotalOutputTokens)
		assert.Equal(t, want > 0, s.HasTotalOutputTokens)
	}
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "summary.json"), []byte(`{"summary":"Example"}`), 0o644))
	signals := filepath.Join(legacy, "signals.json")
	require.NoError(t, os.WriteFile(signals, []byte(`{"tokenUsage":{"totalOutputTokens":321}}`), 0o644))
	if archived {
		check(321)
		require.NoError(t, os.Remove(signals))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"origin":"migrated-from-renderer-cas","title":"Example"}`), 0o644))
	usage := filepath.Join(dir, "usage.json")
	require.NoError(t, os.WriteFile(usage, []byte(`{"turns":[{"modelUsage":{"new":{"outputTokens":7}}}]}`), 0o644))
	check(328)
	require.NoError(t, os.Remove(usage))
	check(328)
	require.NoError(t, os.WriteFile(usage, []byte(`{"turns":[{"modelUsage":{"new":{"outputTokens":9}}}]}`), 0o644))
	check(330)
	if !archived {
		require.NoError(t, os.WriteFile(signals, []byte(`{"tokenUsage":{"totalOutputTokens":400}}`), 0o644))
		check(409)
	}
	oldUsage := filepath.Join(legacy, "usage.json")
	require.NoError(t, os.WriteFile(oldUsage, []byte(`{"turns":[{"modelUsage":{"old":{"outputTokens":10}}}]}`), 0o644))
	check(19)
	require.NoError(t, os.Remove(oldUsage))
	check(19)
	require.NoError(t, os.WriteFile(oldUsage, []byte(`{"turns":[]}`), 0o644))
	check(9)
}

func TestGrokAgentHostMigratedSummaryCounts(t *testing.T) {
	t.Parallel()
	const id = "00000000-0000-4000-8000-000000001301"
	root := t.TempDir()
	legacy, dir := filepath.Join(root, "example", id), filepath.Join(root, id)
	require.NoError(t, os.MkdirAll(legacy, 0o755))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "summary.json"), []byte(`{"summary":"Example","cwd":"/example"}`), 0o644))
	updates := filepath.Join(legacy, "updates.jsonl")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	meta, usage := filepath.Join(dir, "meta.json"), filepath.Join(dir, "usage.json")
	check := func(title string, prompts int) {
		t.Helper()
		require.NoError(t, os.WriteFile(meta, []byte(`{"origin":"migrated-from-renderer-cas","title":"`+title+`"}`), 0o644))
		require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		session, err := database.GetSessionFull(t.Context(), "grok:"+id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, new(title), session.DisplayName)
		assert.Equal(t, prompts, session.UserMessageCount)
		assert.Equal(t, 2*prompts, session.MessageCount)
	}
	// The first 2.x import may have only the archived 1.x summary.
	signals := filepath.Join(legacy, "signals.json")
	require.NoError(t, os.WriteFile(signals, []byte(`{"userMessageCount":3}`), 0o644))
	const first = `{"params":{"update":{"prompt_id":"a","usage":{"outputTokens":3}}}}
`
	require.NoError(t, os.WriteFile(updates, []byte(first), 0o644))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	away := filepath.Join(t.TempDir(), id)
	require.NoError(t, os.Rename(legacy, away))
	require.NoError(t, os.WriteFile(usage, []byte(`{"session":{"turnCount":1}}`), 0o644))
	check("First import", 4)
	check("Refreshed", 4)

	require.NoError(t, os.Rename(away, legacy))
	require.NoError(t, os.Remove(signals))
	require.NoError(t, os.WriteFile(updates, []byte(first+`{"params":{"update":{"prompt_id":"b","usage":{"modelUsage":{"one":{"outputTokens":1},"two":{"outputTokens":2}}}}}}
`), 0o644))
	check("Migrated", 4)
	require.NoError(t, os.Remove(updates))
	check("Renamed", 4)
	require.NoError(t, os.WriteFile(usage, []byte(`{"session":{"turnCount":2}}`), 0o644))
	check("Continued", 5)

	// Only one of three legacy turns has billing rows.
	oldUsage := filepath.Join(legacy, "usage.json")
	require.NoError(t, os.WriteFile(oldUsage, []byte(`{"session":{"turnCount":3},"turns":[
		{"turnNumber":1,"modelUsage":{"old":{"outputTokens":3}}},{"turnNumber":2},{"turnNumber":3}
	]}`), 0o644))
	check("Recovered", 5)
	require.NoError(t, os.Remove(oldUsage))
	require.NoError(t, os.WriteFile(updates, []byte(first), 0o644))
	check("Archived", 5)
	events, err := database.GetUsageEvents(t.Context(), "grok:"+id)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.NoError(t, os.Remove(updates))
	require.NoError(t, os.WriteFile(usage, []byte(`{"session":{"turnCount":3}}`), 0o644))
	check("More turns", 6)
	require.NoError(t, os.Remove(usage))
	check("Both archived", 6)
	require.NoError(t, os.WriteFile(oldUsage, []byte(`{"session":{"turnCount":4}}`), 0o644))
	check("Legacy restored", 7)
	require.NoError(t, os.WriteFile(usage, []byte(`{"turns":[]}`), 0o644))
	check("Unified cleared", 4)
	require.NoError(t, os.WriteFile(signals, []byte(`{"userMessageCount":3}`), 0o644))
	require.NoError(t, os.WriteFile(updates, []byte(first), 0o644))
	require.NoError(t, os.WriteFile(oldUsage, []byte(`{"turns":[]}`), 0o644))
	require.NoError(t, os.WriteFile(usage, []byte(`{"session":{"turnCount":1}}`), 0o644))
	check("Legacy cleared", 1)
	events, err = database.GetUsageEvents(t.Context(), "grok:"+id)
	require.NoError(t, err)
	require.Len(t, events, 1)

	// Without a saved count, the legacy signals include unbilled prompts.
	require.NoError(t, os.Remove(oldUsage))
	check("Legacy signals", 4)
	require.NoError(t, os.WriteFile(signals, []byte(`{"userMessageCount":4}`), 0o644))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{signals}))
	session, err := database.GetSessionFull(t.Context(), "grok:"+id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 5, session.UserMessageCount)
}

func TestGrokResyncUnderDropKeepsImagesMergedFromArchive(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	const sessionID = "00000000-0000-4000-8000-000000004003"
	const fullID = "grok:" + sessionID
	sessionDir := filepath.Join(root, sessionID)
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "meta.json"), []byte(`{"title":"Screenshot"}`), 0o644))
	store := grokfixture.Open(t, sqlitePath, false)
	store.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>Take a screenshot</user_query>"}`,
		`{"role":"assistant","content":[{"type":"tool-call","toolCallId":"tc-1","toolName":"Bash","args":{}}]}`,
		`{"role":"tool","content":[{"type":"tool-result","toolCallId":"tc-1","toolName":"Bash","result":"ok"}]}`,
	})
	store.Close()

	database := dbtest.OpenTestDB(t)
	config1 := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, config1)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()

	// Save images in the archived rows, then lose the transcript. meta.json
	// stays, so the resync merges the archived messages into a reparse.
	const prompt = `![image](data:image/png;base64,AAEC)`
	const result = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	messages, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	messages[0].Content, messages[0].ContentLength = prompt, len(prompt)
	require.Len(t, messages[1].ToolCalls, 1)
	messages[1].ToolCalls[0].ResultContent = result
	messages[1].ToolCalls[0].ResultContentLength = len(result)
	messages[1].ToolCalls[0].ResultEvents = nil
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), fullID, messages))
	require.NoError(t, os.Remove(sqlitePath))

	database.SetToolResultImages(config.ToolResultImagesDrop)
	config1.ToolResultImages = config.ToolResultImagesDrop
	dropping := sync.NewEngine(t.Context(), database, config1)
	t.Cleanup(dropping.Close)
	stats := dropping.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)

	messages, err = database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, prompt, messages[0].Content)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, result, messages[1].ToolCalls[0].ResultContent)
}

// Ordinary sync has to preserve images that come back from the archive the
// same way an explicit resync does.
func TestGrokSyncUnderDropKeepsImagesMergedFromArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const sessionID = "00000000-0000-4000-8000-000000004003"
	const fullID = "grok:" + sessionID
	sessionDir := filepath.Join(root, sessionID)
	sqlitePath := filepath.Join(sessionDir, "session.sqlite")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "meta.json"), []byte(`{"title":"Screenshot"}`), 0o644))
	store := grokfixture.Open(t, sqlitePath, false)
	store.WriteSnapshot("grok-example", 1764590400000, []string{
		`{"role":"user","content":"<user_query>Take a screenshot</user_query>"}`,
		`{"role":"assistant","content":[{"type":"tool-call","toolCallId":"tc-1","toolName":"Bash","args":{}}]}`,
		`{"role":"tool","content":[{"type":"tool-result","toolCallId":"tc-1","toolName":"Bash","result":"ok"}]}`,
	})
	store.Close()

	database := dbtest.OpenTestDB(t)
	config1 := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, config1)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	engine.Close()

	// Save images in the archived rows, then lose the transcript. meta.json
	// stays, so the next sync merges the archived messages into a reparse.
	const prompt = `![image](data:image/png;base64,AAEC)`
	const result = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	messages, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	messages[0].Content, messages[0].ContentLength = prompt, len(prompt)
	require.Len(t, messages[1].ToolCalls, 1)
	messages[1].ToolCalls[0].ResultContent = result
	messages[1].ToolCalls[0].ResultContentLength = len(result)
	messages[1].ToolCalls[0].ResultEvents = nil
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), fullID, messages))
	require.NoError(t, os.Remove(sqlitePath))

	database.SetToolResultImages(config.ToolResultImagesDrop)
	config1.ToolResultImages = config.ToolResultImagesDrop
	dropping := sync.NewEngine(t.Context(), database, config1)
	t.Cleanup(dropping.Close)
	stats := dropping.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)

	messages, err = database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, prompt, messages[0].Content)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, result, messages[1].ToolCalls[0].ResultContent)
}
