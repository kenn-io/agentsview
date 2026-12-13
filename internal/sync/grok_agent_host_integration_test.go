package sync_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func grokTestVarint(v uint64) []byte {
	buf := make([]byte, binary.MaxVarintLen64)
	n := binary.PutUvarint(buf, v)
	return buf[:n]
}

func grokTestPBBytes(fieldNum int, data []byte) []byte {
	var out []byte
	out = append(out, grokTestVarint(uint64(fieldNum<<3)|2)...)
	out = append(out, grokTestVarint(uint64(len(data)))...)
	out = append(out, data...)
	return out
}

func grokTestPBVarint(fieldNum int, val uint64) []byte {
	var out []byte
	out = append(out, grokTestVarint(uint64(fieldNum<<3))...)
	out = append(out, grokTestVarint(val)...)
	return out
}

type liveGrokAgentHostSQLiteWriter struct {
	t    *testing.T
	conn *sql.DB
}

func openLiveGrokAgentHostSQLiteWriter(
	t *testing.T, sqlitePath string, walNoCheckpoint bool,
) *liveGrokAgentHostSQLiteWriter {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(sqlitePath), 0o755))
	conn, err := sql.Open("sqlite3", sqlitePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	if walNoCheckpoint {
		_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
		require.NoError(t, err)
	}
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
	return &liveGrokAgentHostSQLiteWriter{t: t, conn: conn}
}

func (w *liveGrokAgentHostSQLiteWriter) writeSnapshot(
	title, modelID string, createdMs int64, msgJSONs []string,
) {
	w.t.Helper()
	putBlob := func(data []byte) [32]byte {
		sum := sha256.Sum256(data)
		_, execErr := w.conn.ExecContext(
			w.t.Context(),
			`INSERT OR REPLACE INTO cursorDiskKV (key, value) VALUES (?, ?)`,
			"agentKv:blob:"+hex.EncodeToString(sum[:]), data,
		)
		require.NoError(w.t, execErr)
		return sum
	}

	var rootBytes []byte
	for _, msg := range msgJSONs {
		id := putBlob([]byte(msg))
		rootBytes = append(rootBytes, grokTestPBBytes(1, id[:])...)
	}
	rootBytes = append(rootBytes, grokTestPBVarint(26, uint64(createdMs))...)
	rootID := putBlob(rootBytes)

	putItem := func(name string, payload any) {
		raw, mErr := json.Marshal(payload)
		require.NoError(w.t, mErr)
		_, execErr := w.conn.ExecContext(
			w.t.Context(),
			`INSERT OR REPLACE INTO ItemTable (key, value) VALUES (?, ?)`,
			"agentHost:"+name, raw,
		)
		require.NoError(w.t, execErr)
	}
	putItem("sessionManifest", map[string]any{
		"latestRootBlobIdHex": hex.EncodeToString(rootID[:]),
		"createdAtMs":         createdMs,
		"origin":              "cli",
	})
	putItem("listingProjection", map[string]any{"title": title})
	putItem("turnModel", map[string]any{"modelId": modelID})
}

func writeGrokAgentHostSQLite(
	t *testing.T,
	sqlitePath string,
	walMode bool,
	title, modelID string,
	createdMs int64,
	msgJSONs []string,
) {
	t.Helper()
	w := openLiveGrokAgentHostSQLiteWriter(t, sqlitePath, walMode)
	w.writeSnapshot(title, modelID, createdMs, msgJSONs)
	require.NoError(t, w.conn.Close())
}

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

	// Session 2: full transcript (meta.json + usage.json + session.sqlite with tool call & result).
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
	writeGrokAgentHostSQLite(
		t,
		filepath.Join(dir2, "session.sqlite"),
		false,
		"Transcript Grok 2.x",
		"grok-4.7-build",
		1764590400000,
		[]string{
			`{"role":"user","content":[{"type":"text","text":"<timestamp>2026-12-01T12:00:00Z</timestamp>\n<user_query>Search for needle in main.go</user_query>"}]}`,
			`{"role":"assistant","content":[{"type":"text","text":"Reading main.go"},{"type":"tool-call","toolCallId":"c1","toolName":"read_file","args":{"target_file":"main.go"}},{"type":"tool-call","toolCallId":"c2","toolName":"spawn_subagent","args":{"prompt":"audit"}}]}`,
			`{"role":"tool","content":[{"type":"tool-result","toolCallId":"c1","toolName":"read_file","result":"func main() {}"},{"type":"tool-result","toolCallId":"c2","toolName":"spawn_subagent","result":{"subagent_id":"00000000-0000-4000-8000-000000001099","status":"done","summary":"audit ok"}}]}`,
		},
	)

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
	dir := filepath.Join(root, sessionID)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	metaPath := filepath.Join(dir, "meta.json")
	usagePath := filepath.Join(dir, "usage.json")
	sqlitePath := filepath.Join(dir, "session.sqlite")
	walPath := sqlitePath + "-wal"

	require.NoError(t, os.WriteFile(metaPath, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000002001",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590460000,
		"title": "Incremental Grok 2.x",
		"workspacePaths": ["/workspace/inc-app"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(usagePath, []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000002001",
		"turns": [{
			"turnNumber": 1, "turnId": "t1", "endedAt": "2026-12-01T12:01:00Z",
			"modelUsage": {"grok-example": {"inputTokens": 500, "outputTokens": 20, "cachedReadTokens": 100}}
		}]
	}`), 0o644))
	writer := openLiveGrokAgentHostSQLiteWriter(t, sqlitePath, true)
	writer.writeSnapshot(
		"Incremental Grok 2.x", "grok-example", 1764590400000,
		[]string{
			`{"role":"user","content":"<user_query>First prompt</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"First reply"}]}`,
		},
	)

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
	writer.writeSnapshot(
		"Incremental Grok 2.x", "grok-example", 1764590400000,
		[]string{
			`{"role":"user","content":"<user_query>First prompt</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"First reply"}]}`,
			`{"role":"user","content":"<user_query>Second prompt</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"Second reply"}]}`,
		},
	)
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

	// Now remove session.sqlite, update meta.json + usage.json, and exercise
	// both batch/changed-path sync and explicit SyncSingleSessionContext.
	require.NoError(t, writer.conn.Close())
	require.NoError(t, os.Remove(sqlitePath))
	_ = os.Remove(walPath)
	_ = os.Remove(sqlitePath + "-shm")
	require.NoError(t, os.WriteFile(metaPath, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000002001",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764591000000,
		"title": "Updated after sqlite gone",
		"workspacePaths": ["/workspace/inc-app"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(usagePath, []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000002001",
		"turns": [
			{
				"turnNumber": 1, "turnId": "t1", "endedAt": "2026-12-01T12:01:00Z",
				"modelUsage": {"grok-example": {"inputTokens": 500, "outputTokens": 20, "cachedReadTokens": 100}}
			},
			{
				"turnNumber": 2, "turnId": "t2", "endedAt": "2026-12-01T12:05:00Z",
				"modelUsage": {"grok-example": {"inputTokens": 600, "outputTokens": 35, "cachedReadTokens": 200}}
			}
		]
	}`), 0o644))

	require.NoError(t, engine.SyncSingleSessionContext(t.Context(), "grok:"+sessionID))

	msgs, err = database.GetAllMessages(t.Context(), "grok:"+sessionID)
	require.NoError(t, err)
	require.Len(t, msgs, 4, "explicit single-session refresh after losing session.sqlite must preserve archived messages")

	events, err := database.GetUsageEvents(t.Context(), "grok:"+sessionID)
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, 400, events[0].InputTokens)
	assert.Equal(t, 400, events[1].InputTokens)
	assert.Equal(t, 35, events[1].OutputTokens)

	stored, err := database.GetSessionFull(t.Context(), "grok:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Nil(t, stored.SourceMissingAt)
	require.NotNil(t, stored.DisplayName)
	assert.Equal(t, "Updated after sqlite gone", *stored.DisplayName)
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
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(sharedMeta), "usage.json"), []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000003001",
		"turns": [{
			"turnNumber": 1, "turnId": "t1", "endedAt": "2026-12-01T12:10:00Z",
			"modelUsage": {"grok-example": {"inputTokens": 900, "outputTokens": 45, "cachedReadTokens": 300}}
		}]
	}`), 0o644))
	writeGrokAgentHostSQLite(
		t,
		filepath.Join(filepath.Dir(sharedMeta), "session.sqlite"),
		false,
		"Unified authoritative title",
		"grok-example",
		1764590400000,
		[]string{
			`{"role":"user","content":"<user_query>legacy prompt</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"unified follow-up reply"}]}`,
		},
	)

	unifiedOnlyMeta := filepath.Join(agentHostRoot, unifiedOnlyID, "meta.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(unifiedOnlyMeta), 0o755))
	require.NoError(t, os.WriteFile(unifiedOnlyMeta, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000003003",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764591000000,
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
	require.NoError(t, os.WriteFile(filepath.Join(legacySharedDir, "summary.json"), []byte(`{
		"summary": "Legacy modified later",
		"firstPrompt": "legacy prompt",
		"createdAt": "2026-11-30T10:00:00Z",
		"updatedAt": "2026-12-03T10:05:00Z",
		"cwd": "/workspace/shared-app"
	}`), 0o644))
	legacySummary := filepath.Join(legacySharedDir, "summary.json")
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
	require.NotNil(t, afterTouch.FilePath)
	assert.Equal(t, filepath.Clean(sharedMeta), filepath.Clean(*afterTouch.FilePath))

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

func TestGrokAgentHostPreservesArchiveAndSignalsWithoutSQLite(t *testing.T) {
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

	writeMeta := func(title string, updatedMs int64) {
		t.Helper()
		require.NoError(t, os.MkdirAll(sessionDir, 0o755))
		payload, err := json.Marshal(map[string]any{
			"schemaVersion":  1,
			"sessionId":      sessionID,
			"origin":         "cli",
			"createdAtMs":    1764590400000,
			"updatedAtMs":    updatedMs,
			"title":          title,
			"workspacePaths": []string{"/workspace/signal-app"},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(metaPath, payload, 0o644))
	}
	writeUsage := func(turns []map[string]any) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"sessionId": sessionID,
			"turns":     turns,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(usagePath, payload, 0o644))
	}

	turn1 := map[string]any{
		"turnNumber": 1, "turnId": "t1", "endedAt": "2026-12-01T12:01:00Z",
		"modelUsage": map[string]any{
			"grok-example": map[string]any{
				"inputTokens": 500, "outputTokens": 25, "cachedReadTokens": 100,
			},
		},
	}
	turn2 := map[string]any{
		"turnNumber": 2, "turnId": "t2", "endedAt": "2026-12-01T12:05:00Z",
		"modelUsage": map[string]any{
			"grok-example": map[string]any{
				"inputTokens": 700, "outputTokens": 40, "cachedReadTokens": 200,
			},
		},
	}
	turn3 := map[string]any{
		"turnNumber": 3, "turnId": "t3", "endedAt": "2026-12-01T12:10:00Z",
		"modelUsage": map[string]any{
			"grok-example": map[string]any{
				"inputTokens": 900, "outputTokens": 55, "cachedReadTokens": 300,
			},
		},
	}

	writeMeta("Initial full session", 1764590500000)
	writeUsage([]map[string]any{turn1})
	writer := openLiveGrokAgentHostSQLiteWriter(t, sqlitePath, false)
	writer.writeSnapshot(
		"Initial full session", "grok-example", 1764590400000,
		[]string{
			`{"role":"user","content":"<user_query>Inspect deploy key ` + syntheticAccessKey + `</user_query>"}`,
			`{"role":"assistant","content":[` +
				`{"type":"text","text":"Running verification command."},` +
				`{"type":"tool-call","toolCallId":"tc-1","toolName":"Bash","args":{"command":"go test ./..."}}` +
				`]}`,
			`{"role":"tool","content":[` +
				`{"type":"tool-result","toolCallId":"tc-1","toolName":"Bash","isError":true,"result":"exit status 1: FAIL"}` +
				`]}`,
			`{"role":"user","content":"<user_query>Summarize what broke</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"Unit test exited with status 1."}]}`,
		},
	)
	require.NoError(t, writer.conn.Close())

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGrok: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	require.Zero(t, stats.Failed)

	baselineSess, err := database.GetSessionFull(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, baselineSess)
	assert.Equal(t, parser.TranscriptFidelityFull, baselineSess.TranscriptFidelity)
	assert.Equal(t, 4, baselineSess.MessageCount)
	assert.Equal(t, 2, baselineSess.UserMessageCount)
	require.Positive(t, baselineSess.ToolFailureSignalCount, "baseline must record failed tool call signal")
	require.Positive(t, baselineSess.SecretLeakCount, "baseline must record exposed secret finding")

	baselineFindings, err := database.SessionSecretFindings(t.Context(), fullID)
	require.NoError(t, err)
	require.NotEmpty(t, baselineFindings)

	assertArchivedPreserved := func(
		stage, wantTitle string, wantTurns, wantTotalOutput int,
	) {
		t.Helper()
		msgs, msgErr := database.GetAllMessages(t.Context(), fullID)
		require.NoError(t, msgErr, stage)
		require.Len(t, msgs, 4, "%s: archived messages must stay intact", stage)
		assert.Contains(t, msgs[0].Content, "Inspect deploy key", stage)
		assert.Equal(t, "Unit test exited with status 1.", msgs[3].Content, stage)
		require.Len(t, msgs[1].ToolCalls, 1, stage)
		assert.Contains(t, msgs[1].ToolCalls[0].ResultContent, "exit status 1", stage)

		sess, sessErr := database.GetSessionFull(t.Context(), fullID)
		require.NoError(t, sessErr, stage)
		require.NotNil(t, sess, stage)
		assert.Nil(t, sess.SourceMissingAt, stage)
		assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity, stage)
		assert.Equal(t, 4, sess.MessageCount, stage)
		assert.Equal(t, 2, sess.UserMessageCount, stage)
		assert.Equal(t, baselineSess.ToolFailureSignalCount, sess.ToolFailureSignalCount,
			"%s: tool failure signal must survive summary-only refresh", stage)
		assert.Equal(t, baselineSess.Outcome, sess.Outcome,
			"%s: outcome indicator must survive summary-only refresh", stage)
		assert.Equal(t, baselineSess.SecretLeakCount, sess.SecretLeakCount,
			"%s: secret leak count must survive summary-only refresh", stage)
		require.NotNil(t, sess.FirstMessage, stage)
		assert.Contains(t, *sess.FirstMessage, "Inspect deploy key", stage)
		require.NotNil(t, sess.DisplayName, stage)
		assert.Equal(t, wantTitle, *sess.DisplayName, stage)
		assert.Equal(t, wantTotalOutput, sess.TotalOutputTokens, stage)

		findings, findErr := database.SessionSecretFindings(t.Context(), fullID)
		require.NoError(t, findErr, stage)
		assert.Len(t, findings, len(baselineFindings),
			"%s: secret findings must survive summary-only refresh", stage)

		events, usageErr := database.GetUsageEvents(t.Context(), fullID)
		require.NoError(t, usageErr, stage)
		assert.Len(t, events, wantTurns, stage)
	}

	// Remove session.sqlite and update meta.json + usage.json.
	require.NoError(t, os.Remove(sqlitePath))
	writeMeta("Title updated during ordinary refresh", 1764590700000)
	writeUsage([]map[string]any{turn1, turn2})

	// 1. Ordinary refresh (SyncAll) preserves messages, signals, and secret findings.
	ordinaryStats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, ordinaryStats.Synced)
	require.Zero(t, ordinaryStats.Failed)
	assertArchivedPreserved("ordinary SyncAll", "Title updated during ordinary refresh", 2, 65)

	// 2. Explicit single-session refresh preserves messages, signals, and findings.
	writeMeta("Title updated during single-session sync", 1764590800000)
	require.NoError(t, engine.SyncSingleSessionContext(t.Context(), fullID))
	assertArchivedPreserved("SyncSingleSessionContext", "Title updated during single-session sync", 2, 65)

	// 3. Forced reparse (same forceReplace path as forced remote imports).
	writeMeta("Title updated during forced reparse", 1764590900000)
	forceStats := engine.SyncAllForceParse(t.Context(), nil)
	require.Zero(t, forceStats.Failed)
	assertArchivedPreserved("SyncAllForceParse", "Title updated during forced reparse", 2, 65)

	// 4. Full rebuild (ResyncAll reading prior from archiveStore).
	writeMeta("Title updated during full resync", 1764591000000)
	resyncStats := engine.ResyncAll(t.Context(), nil)
	require.Zero(t, resyncStats.Failed)
	assertArchivedPreserved("ResyncAll", "Title updated during full resync", 2, 65)

	// 5. Source revival: remove the session directory and mark source_missing_at,
	// then restore only meta.json + usage.json (no session.sqlite) so revival
	// forces replacement (upsertResult.sourceMissing == true) in session_batch.go.
	require.NoError(t, os.RemoveAll(sessionDir))
	marked, err := database.MarkSessionSourceMissing(
		t.Context(), "local", string(parser.AgentGrok), fullID, metaPath,
	)
	require.NoError(t, err)
	require.True(t, marked)
	missingSess, err := database.GetSessionFull(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, missingSess)
	require.NotNil(t, missingSess.SourceMissingAt, "session must be marked source_missing_at before revival")

	writeMeta("Revived metadata without sqlite", 1764591200000)
	writeUsage([]map[string]any{turn1, turn2, turn3})
	revivalStats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, revivalStats.Synced)
	require.Zero(t, revivalStats.Failed)
	assertArchivedPreserved("source revival", "Revived metadata without sqlite", 3, 120)

	// 6. When a complete session.sqlite returns with new turns, it replaces normally.
	writer2 := openLiveGrokAgentHostSQLiteWriter(t, sqlitePath, false)
	writer2.writeSnapshot(
		"Restored full transcript", "grok-example", 1764590400000,
		[]string{
			`{"role":"user","content":"<user_query>Turn 1 restored</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"Reply 1 restored"}]}`,
			`{"role":"user","content":"<user_query>Turn 2 restored</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"Reply 2 restored"}]}`,
			`{"role":"user","content":"<user_query>Turn 3 restored</user_query>"}`,
			`{"role":"assistant","content":[{"type":"text","text":"Reply 3 restored"}]}`,
		},
	)
	require.NoError(t, writer2.conn.Close())
	writeMeta("Restored full transcript", 1764591400000)
	restoreStats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, restoreStats.Synced)
	require.Zero(t, restoreStats.Failed)

	restoredMsgs, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, restoredMsgs, 6, "complete session.sqlite must replace archived messages")
	assert.Equal(t, "Turn 1 restored", restoredMsgs[0].Content)
	assert.Equal(t, "Reply 1 restored", restoredMsgs[1].Content)
	assert.Equal(t, "Turn 2 restored", restoredMsgs[2].Content)
	assert.Equal(t, "Reply 2 restored", restoredMsgs[3].Content)
	assert.Equal(t, "Turn 3 restored", restoredMsgs[4].Content)
	assert.Equal(t, "Reply 3 restored", restoredMsgs[5].Content)
}

func TestGrokAgentHostFirstTimeSummaryOnlyImport(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	const sessionID = "00000000-0000-4000-8000-000000004002"
	const fullID = "grok:" + sessionID
	sessionDir := filepath.Join(root, sessionID)
	metaPath := filepath.Join(sessionDir, "meta.json")
	usagePath := filepath.Join(sessionDir, "usage.json")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))

	require.NoError(t, os.WriteFile(metaPath, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000004002",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590500000,
		"title": "Summary-only first import",
		"workspacePaths": ["/workspace/summary-app"]
	}`), 0o644))
	require.NoError(t, os.WriteFile(usagePath, []byte(`{
		"sessionId": "00000000-0000-4000-8000-000000004002",
		"turns": [{
			"turnNumber": 1, "turnId": "t1", "endedAt": "2026-12-01T12:01:00Z",
			"modelUsage": {"grok-example": {"inputTokens": 400, "outputTokens": 30, "cachedReadTokens": 50}}
		}]
	}`), 0o644))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGrok: {root},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	require.Zero(t, stats.Failed)

	sess, err := database.GetSessionFull(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, parser.TranscriptFidelitySummary, sess.TranscriptFidelity)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	require.NotNil(t, sess.DisplayName)
	assert.Equal(t, "Summary-only first import", *sess.DisplayName)

	msgs, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Summary-only first import", msgs[0].Content)

	initialSearch, err := database.Search(t.Context(), db.SearchFilter{Query: "Summary-only first import"})
	require.NoError(t, err)
	require.Len(t, initialSearch.Results, 1)
	assert.Equal(t, fullID, initialSearch.Results[0].SessionID)

	// An ordinary SyncAll after renaming a summary-only session must replace the
	// stored title message and update full-text search results.
	require.NoError(t, os.WriteFile(metaPath, []byte(`{
		"schemaVersion": 1,
		"sessionId": "00000000-0000-4000-8000-000000004002",
		"origin": "cli",
		"createdAtMs": 1764590400000,
		"updatedAtMs": 1764590900000,
		"title": "Summary-only renamed lighthouse",
		"workspacePaths": ["/workspace/summary-app"]
	}`), 0o644))
	renameStats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, renameStats.Synced)
	require.Zero(t, renameStats.Failed)

	sessAfter, err := database.GetSessionFull(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, sessAfter)
	assert.Equal(t, parser.TranscriptFidelitySummary, sessAfter.TranscriptFidelity)
	require.NotNil(t, sessAfter.DisplayName)
	assert.Equal(t, "Summary-only renamed lighthouse", *sessAfter.DisplayName)

	msgsAfter, err := database.GetAllMessages(t.Context(), fullID)
	require.NoError(t, err)
	require.Len(t, msgsAfter, 1)
	assert.Equal(t, "Summary-only renamed lighthouse", msgsAfter[0].Content)

	renamedSearch, err := database.Search(t.Context(), db.SearchFilter{Query: "lighthouse"})
	require.NoError(t, err)
	require.Len(t, renamedSearch.Results, 1)
	assert.Equal(t, fullID, renamedSearch.Results[0].SessionID)

	staleSearch, err := database.Search(t.Context(), db.SearchFilter{Query: "\"first import\""})
	require.NoError(t, err)
	assert.Empty(t, staleSearch.Results, "stale summary title must no longer match search after rename")
}
